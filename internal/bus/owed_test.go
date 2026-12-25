package bus

// A handler writes to the maintenance database while its claim commits on the
// eventstream database (qits-4319). A failed write must leave the event owed,
// a redelivery must converge on the state of one clean delivery, and a write
// the database rejects for the event's own data must be settled rather than
// block the listener.

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbom"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

// errUnreachable stands for a store that will not answer.
var errUnreachable = errors.New("dial tcp: connection refused")

// failingDB passes calls through to inner until the failAt-th call (counting
// from 1); that call and every later one fail with err. failAt 0 never fails.
type failingDB struct {
	inner  store.DBTX
	failAt int
	err    error
	calls  int
}

func (f *failingDB) fail() bool {
	f.calls++
	return f.failAt > 0 && f.calls >= f.failAt
}

func (f *failingDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if f.fail() {
		return pgconn.CommandTag{}, f.err
	}
	return f.inner.Exec(ctx, sql, args...)
}

func (f *failingDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if f.fail() {
		return nil, f.err
	}
	return f.inner.Query(ctx, sql, args...)
}

func (f *failingDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if f.fail() {
		return errRow{f.err}
	}
	return f.inner.QueryRow(ctx, sql, args...)
}

// Begin opens a transaction whose statements count toward, and fail with,
// the same failAt as the handle's own, so a write inside one is broken like
// any other.
func (f *failingDB) Begin(ctx context.Context) (pgx.Tx, error) {
	if f.fail() {
		return nil, f.err
	}
	b, ok := f.inner.(interface {
		Begin(context.Context) (pgx.Tx, error)
	})
	if !ok {
		return nil, store.ErrNoTransactions
	}
	tx, err := b.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return failingTx{Tx: tx, f: f}, nil
}

type failingTx struct {
	pgx.Tx
	f *failingDB
}

func (t failingTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if t.f.fail() {
		return pgconn.CommandTag{}, t.f.err
	}
	return t.Tx.Exec(ctx, sql, args...)
}

func (t failingTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if t.f.fail() {
		return nil, t.f.err
	}
	return t.Tx.Query(ctx, sql, args...)
}

func (t failingTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if t.f.fail() {
		return errRow{t.f.err}
	}
	return t.Tx.QueryRow(ctx, sql, args...)
}

type errRow struct{ err error }

func (r errRow) Scan(...any) error { return r.err }

// depsOver builds every service of the listeners over one DBTX.
func depsOver(dbtx store.DBTX) Deps {
	q := store.New(dbtx)
	g := graph.Service{Q: q}
	return Deps{
		Q:              q,
		Graph:          g,
		Scan:           scan.Service{Q: q, Graph: g},
		Sbom:           sbom.Service{Q: q, Graph: g},
		GoModulePrefix: "qits.wohlben.eu",
		Later:          atOnce,
	}
}

// owedScenario is one event, delivered through its listener, over a database
// prepared by seed; wire, when set, completes the listeners' services.
type owedScenario struct {
	name     string
	consumer string
	frame    eventstream.Frame
	seed     func(t *testing.T, pool *db.Pool)
	wire     func(d *Deps)
	// singleWrite: the handler makes one store call, so a failure at any
	// write is the failure at the first.
	singleWrite bool
}

func owedScenarios() []owedScenario {
	seedRepos := func(t *testing.T, pool *db.Pool) {
		t.Helper()
		ctx := context.Background()
		for _, stmt := range []string{
			`INSERT INTO mt_repository (name, catalog_id, archetype, status, dependency_bumps)
			 VALUES ('qits-lib', 'cat-1', 'LIBRARY', 'OK', true), ('qits-app', 'cat-2', 'SERVICE', 'OK', true)`,
			`INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, kind, location)
			 VALUES (gen_random_uuid(), 'qits-app', 'pom.xml', 'maven', 'eu.wohlben:lib', '1.0.0', 'INTERNAL', 'dep')`,
			`INSERT INTO mt_group (id, repository, name, ordinal, patterns, source)
			 VALUES (gen_random_uuid(), 'qits-app', 'dependencies', 0, '[]', 'DEFAULT')`,
			`INSERT INTO mt_published_artifact (id, repository, ecosystem, name, version, published_at)
			 VALUES (gen_random_uuid(), 'cat-1', 'maven', 'eu.wohlben:lib', '2.0.0', now()),
			        (gen_random_uuid(), 'cat-1', 'npm', '@qits/lib', '2.0.0', now())`,
			`INSERT INTO mt_finalized_release (id, repository, version, finalized_at)
			 VALUES (gen_random_uuid(), 'cat-1', '3.0.0', now())`,
		} {
			if _, err := pool.Exec(ctx, stmt); err != nil {
				t.Fatal(err)
			}
		}
	}
	return []owedScenario{
		{
			name:     "SoftwareRelease",
			consumer: ConsumerInternalLatest,
			frame: eventstream.Frame{ID: "e-release", Name: "SoftwareRelease",
				Payload: `{"packageType":"maven","packageName":"eu.wohlben:lib","version":"3.0.0","projectId":"qits","repoName":"qits-lib","section":"service"}`},
			seed: seedRepos,
		},
		{
			name:     "ReleaseRequestStateChanged",
			consumer: ConsumerReleaseFinalized,
			frame: eventstream.Frame{ID: "e-finalized", Name: "ReleaseRequestStateChanged",
				Payload: `{"state":"FINALIZED","projectSlug":"qits","repoName":"qits-lib","version":"2.0.0"}`},
			seed: seedRepos,
		},
		{
			name:     "SCMRelease",
			consumer: ConsumerReleaseLedger,
			frame: scmReleaseFrame("qits", "cat-1", "qits-lib", "2.0.0", "abc123",
				time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)),
			seed: seedRepos,
			wire: func(d *Deps) {
				gh := newGitHost()
				gh.trees["abc123"] = serviceTree()
				d.Scan.GitHost = gh
				d.Scan.Ownership = ownedHere
			},
		},
		{
			name:     "ReleaseRequestStateChanged/WITHDRAWN",
			consumer: ConsumerReleaseReleased,
			frame: eventstream.Frame{ID: "e-withdrawn", Name: "ReleaseRequestStateChanged",
				Payload: `{"state":"WITHDRAWN","releaseRequestQualifiedId":"rr-1","detail":"Withdrawn by alice","changedAt":"2026-12-21T09:30:00Z"}`},
			seed: func(t *testing.T, pool *db.Pool) {
				t.Helper()
				seedRepos(t, pool)
				if _, err := pool.Exec(context.Background(), `INSERT INTO mt_release_request
					(request_id, repository, opened, purpose, changes, opened_at, updated_at)
					VALUES ('rr-1', 'qits-app', true, 'MAIN_ONLY', '[]', now(), now())`); err != nil {
					t.Fatal(err)
				}
			},
			singleWrite: true,
		},
		{
			name:     "RepositoryDeleted",
			consumer: ConsumerRepositoryLifecycle,
			frame: eventstream.Frame{ID: "e-deleted", Name: "RepositoryDeleted",
				Payload: `{"repositoryId":"cat-2"}`},
			seed: seedRepos,
		},
		{
			name:     "RepositoryUnarchived",
			consumer: ConsumerRepositoryLifecycle,
			frame: eventstream.Frame{ID: "e-unarchived", Name: "RepositoryUnarchived",
				Payload: `{"oldName":"qits-app","newName":"qits-app-restored"}`},
			seed: seedRepos,
		},
		{
			name:     "RepositoryArchived",
			consumer: ConsumerRepositoryLifecycle,
			frame: eventstream.Frame{ID: "e-archived", Name: "RepositoryArchived",
				Payload: `{"oldName":"qits-app","newName":"archived_qits-app"}`},
			seed: seedRepos,
		},
	}
}

func listenerOf(t *testing.T, d Deps, consumer string) eventstream.Listener {
	t.Helper()
	for _, l := range Listeners(d) {
		if l.ConsumerID == consumer {
			return l
		}
	}
	t.Fatalf("no %s listener", consumer)
	return eventstream.Listener{}
}

func deliver(t *testing.T, dbtx store.DBTX, s owedScenario) error {
	t.Helper()
	d := depsOver(dbtx)
	if s.wire != nil {
		s.wire(&d)
	}
	return listenerOf(t, d, s.consumer).Handle(context.Background(), nil, s.frame)
}

// snapshot reads every maintenance table as a set of rows: ids are left out,
// and a timestamp only says whether it is set. The adoption generation is left
// out too, since a redelivery may bump it once more, which only invalidates a
// cache, as is the extra mt_scan row a redelivery may request (the set keeps
// one).
func snapshot(t *testing.T, pool *db.Pool) map[string][]string {
	t.Helper()
	ctx := context.Background()
	rows, err := pool.Query(ctx, `
		SELECT table_name FROM information_schema.tables
		 WHERE table_schema = 'public' AND table_name LIKE 'mt\_%' AND table_name <> 'mt_adoption_generation'
		 ORDER BY table_name`)
	if err != nil {
		t.Fatal(err)
	}
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for _, table := range tables {
		rows, err := pool.Query(ctx, `SELECT to_jsonb(t)::text FROM `+pgx.Identifier{table}.Sanitize()+` t`)
		if err != nil {
			t.Fatal(err)
		}
		docs, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		out[table] = []string{}
		set := map[string]bool{}
		for _, doc := range docs {
			var m map[string]any
			if err := json.Unmarshal([]byte(doc), &m); err != nil {
				t.Fatal(err)
			}
			delete(m, "id")
			for k, v := range m {
				// A reference to another row's id is as random as the id.
				if str, ok := v.(string); ok && strings.HasSuffix(k, "_id") {
					if _, isUUID := canonicalUUID(str); isUUID {
						delete(m, k)
					}
				}
			}
			for k, v := range m {
				if strings.HasSuffix(k, "_at") {
					m[k] = v != nil
				}
			}
			b, _ := json.Marshal(m)
			set[string(b)] = true
		}
		for row := range set {
			out[table] = append(out[table], row)
		}
		sort.Strings(out[table])
	}
	return out
}

func diffSnapshots(t *testing.T, label string, got, want map[string][]string) {
	t.Helper()
	for table, w := range want {
		g, ok := got[table]
		if !ok {
			t.Errorf("%s: no table %s", label, table)
		}
		if strings.Join(g, "\n") != strings.Join(w, "\n") {
			t.Errorf("%s: %s differs\n got: %v\nwant: %v", label, table, g, w)
		}
	}
}

// SoftwareReleaseListenerTest.aStoreThatWillNotAnswerIsLeftToThrowSoTheReleaseStaysOwed,
// ReleaseFinalizedListenerTest.aStoreThatWillNotAnswerIsLeftToThrowSoTheFinalizationStaysOwed,
// ScmEventListenerTest.aStoreThatWillNotAnswerIsLeftToThrowSoTheEventStaysOwed, and the
// same rule for the repository lifecycle listener: a store that will not
// answer fails the handler, so the claim rolls back and the event stays owed.
func TestJavaListeners_AStoreThatWillNotAnswerIsLeftToThrowSoTheEventStaysOwed(t *testing.T) {
	pool := testkit.OpenDB(t)
	for _, s := range owedScenarios() {
		t.Run(s.name, func(t *testing.T) {
			err := deliver(t, &failingDB{inner: pool, failAt: 1, err: errUnreachable}, s)
			if !errors.Is(err, errUnreachable) {
				t.Errorf("handler answered %v, want the store's error so the event stays owed", err)
			}
		})
	}
}

// A delivery that fails at any one write, followed by a redelivery of the same
// frame, leaves the state one clean delivery leaves.
func TestOwedEventRedeliveredAfterAFailureAtAnyWriteConverges(t *testing.T) {
	for _, s := range owedScenarios() {
		t.Run(s.name, func(t *testing.T) {
			clean := testkit.OpenDB(t)
			s.seed(t, clean)
			counter := &failingDB{inner: clean}
			if err := deliver(t, counter, s); err != nil {
				t.Fatalf("clean delivery: %v", err)
			}
			want := snapshot(t, clean)
			writes := counter.calls
			if writes < 2 && !s.singleWrite {
				t.Fatalf("the scenario makes %d store calls; it proves nothing", writes)
			}

			for at := 1; at <= writes; at++ {
				pool := testkit.OpenDB(t)
				s.seed(t, pool)
				if err := deliver(t, &failingDB{inner: pool, failAt: at, err: errUnreachable}, s); !errors.Is(err, errUnreachable) {
					t.Fatalf("failing at call %d of %d: handler answered %v, want the store's error", at, writes, err)
				}
				if err := deliver(t, pool, s); err != nil {
					t.Fatalf("redelivery after a failure at call %d: %v", at, err)
				}
				diffSnapshots(t, "failure at call "+strconv.Itoa(at), snapshot(t, pool), want)
			}

			// Delivered twice cleanly, too.
			if err := deliver(t, clean, s); err != nil {
				t.Fatalf("second clean delivery: %v", err)
			}
			diffSnapshots(t, "delivered twice", snapshot(t, clean), want)
		})
	}
}

// A write the database rejects because of the event's own data (a data
// exception, class 22, or an integrity violation, class 23) can never
// succeed: owing it would block the listener at that event for good, so it is
// logged and settled. Any other database error stays owed.
func TestAStoreErrorFromTheEventsOwnDataIsSettled(t *testing.T) {
	pool := testkit.OpenDB(t)
	for _, s := range owedScenarios() {
		for code, settled := range map[string]bool{
			"22001": true,  // string data right truncation
			"22P02": true,  // invalid text representation
			"23505": true,  // unique violation
			"23503": true,  // foreign key violation
			"40001": false, // serialization failure
			"57P01": false, // admin shutdown
			"53300": false, // too many connections
		} {
			t.Run(s.name+"/"+code, func(t *testing.T) {
				err := deliver(t, &failingDB{inner: pool, failAt: 1, err: &pgconn.PgError{Code: code, Message: "rejected"}}, s)
				if settled && err != nil {
					t.Errorf("%s: handler answered %v, want the event settled", code, err)
				}
				if !settled && err == nil {
					t.Errorf("%s: the event was settled, want it owed", code)
				}
			})
		}
	}
}

// The handlers wrap the store's error with the step that failed; the rule
// still reads the SQLSTATE through the wrapping.
func TestSettleOrOweReadsAWrappedPgError(t *testing.T) {
	f := eventstream.Frame{ID: "e", Name: "SoftwareRelease"}
	wrapped := errors.Join(errors.New("record published"), &pgconn.PgError{Code: "22001"})
	if err := settleOrOwe(Deps{}, f, wrapped); err != nil {
		t.Errorf("a wrapped 22001 answered %v, want settled", err)
	}
	if err := settleOrOwe(Deps{}, f, errUnreachable); !errors.Is(err, errUnreachable) {
		t.Errorf("an unreachable store answered %v, want owed", err)
	}
	if err := settleOrOwe(Deps{}, f, nil); err != nil {
		t.Errorf("no error answered %v", err)
	}
}

// ScmEventListenerTest.aStoreThatWillNotAnswerIsLeftToThrowSoTheEventStaysOwed
// for maintenance-branch-tracking, which since qits-4316 only queues the
// rescan: a scan request the store refuses leaves the event owed.
func TestBranchTrackingAScanRequestTheStoreRefusesStaysOwed(t *testing.T) {
	pool := testkit.OpenDB(t)
	for name, payload := range map[string]string{
		"SCMRelease":       `{"repositoryName":"qits-lib","version":"2.0.0","commitSha":"abc123"}`,
		"SCMPublishCommit": `{"repoName":"qits-lib","branch":"main"}`,
	} {
		t.Run(name, func(t *testing.T) {
			s := owedScenario{consumer: ConsumerBranchTracking, frame: eventstream.Frame{ID: "e-" + name, Name: name, Payload: payload}}
			if err := deliver(t, &failingDB{inner: pool, failAt: 1, err: errUnreachable}, s); !errors.Is(err, errUnreachable) {
				t.Errorf("handler answered %v, want the store's error so the event stays owed", err)
			}
			if err := deliver(t, pool, s); err != nil {
				t.Errorf("redelivery: %v", err)
			}
		})
	}
}
