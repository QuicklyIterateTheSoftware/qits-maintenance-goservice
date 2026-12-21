package store_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

var errBoom = errors.New("boom")

// failMode selects where a failing DBTX breaks a query.
type failMode int

const (
	failQuery   failMode = iota // the statement itself is rejected
	failScan                    // a row arrives but cannot be scanned
	failRowsErr                 // the stream ends with an error
)

type failingDB struct{ mode failMode }

func (f failingDB) Exec(context.Context, string, ...interface{}) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errBoom
}

func (f failingDB) Query(context.Context, string, ...interface{}) (pgx.Rows, error) {
	if f.mode == failQuery {
		return nil, errBoom
	}
	return &failingRows{mode: f.mode}, nil
}

func (f failingDB) QueryRow(context.Context, string, ...interface{}) pgx.Row { return failingRow{} }

type failingRow struct{}

func (failingRow) Scan(...any) error { return errBoom }

type failingRows struct {
	pgx.Rows
	mode failMode
	next bool
}

func (r *failingRows) Next() bool {
	if r.mode == failScan && !r.next {
		r.next = true
		return true
	}
	return false
}
func (r *failingRows) Scan(...any) error { return errBoom }
func (r *failingRows) Close()            {}
func (r *failingRows) Err() error {
	if r.mode == failRowsErr {
		return errBoom
	}
	return nil
}

// TestEveryQueryReportsDatabaseErrors drives every generated method against a
// database that fails at each stage and checks the error is returned, not
// swallowed.
func TestEveryQueryReportsDatabaseErrors(t *testing.T) {
	ctxType := reflect.TypeOf((*context.Context)(nil)).Elem()
	errType := reflect.TypeOf((*error)(nil)).Elem()

	for name, mode := range map[string]failMode{"query": failQuery, "scan": failScan, "rows": failRowsErr} {
		q := reflect.ValueOf(store.New(failingDB{mode: mode}))
		typ := q.Type()
		called := 0
		for i := 0; i < typ.NumMethod(); i++ {
			m := typ.Method(i)
			if m.Name == "WithTx" {
				continue
			}
			mt := m.Type
			args := make([]reflect.Value, 0, mt.NumIn()-1)
			for j := 1; j < mt.NumIn(); j++ {
				if mt.In(j) == ctxType {
					args = append(args, reflect.ValueOf(context.Background()))
				} else {
					args = append(args, reflect.Zero(mt.In(j)))
				}
			}
			out := q.Method(i).Call(args)
			last := out[len(out)-1]
			if mt.Out(mt.NumOut()-1) != errType {
				t.Fatalf("%s: last result is not an error", m.Name)
			}
			// Exec queries never reach scan/rows stages; they fail on Exec in every mode.
			if last.IsNil() {
				// :many queries whose mode reaches no stage (none expected) would land here.
				t.Errorf("%s (%s): error swallowed", m.Name, name)
			}
			called++
		}
		if called < 100 {
			t.Fatalf("only %d methods exercised", called)
		}
	}
}
