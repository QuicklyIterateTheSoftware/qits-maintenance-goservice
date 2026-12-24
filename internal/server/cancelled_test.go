package server_test

// A request its caller cancelled is no fault of the service, so no door logs
// it as an ERROR (qits-4743). Every other failure is still one.

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/server"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

// debugLog is a logger that keeps every line, down to DEBUG. Read the buffer
// only after the handler returned.
func debugLog() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})), &buf
}

func wantLevel(t *testing.T, log, level string) {
	t.Helper()
	if !strings.Contains(log, "level="+level) {
		t.Errorf("no %s line: %q", level, log)
	}
	if level != "ERROR" && strings.Contains(log, "level=ERROR") {
		t.Errorf("an ERROR line: %q", log)
	}
}

func TestNoDoorLogsACancelledRequestAsAnError(t *testing.T) {
	pool := testkit.OpenDB(t)
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	for _, door := range failingDoors {
		t.Run(door.method+" "+door.path, func(t *testing.T) {
			log, lines := debugLog()
			rec := httptest.NewRecorder()
			server.New(depsOn(pool, log)).ServeHTTP(rec,
				httptest.NewRequest(door.method, door.path, strings.NewReader(door.body)).WithContext(gone))
			if rec.Code != door.status {
				t.Errorf("status %d, want %d", rec.Code, door.status)
			}
			wantLevel(t, lines.String(), "DEBUG")
		})
	}
}

func TestEveryDoorLogsAFailingQueryAsAnError(t *testing.T) {
	d := brokenDeps(t)
	for _, door := range failingDoors {
		t.Run(door.method+" "+door.path, func(t *testing.T) {
			var lines *bytes.Buffer
			d.Log, lines = debugLog()
			server.New(d).ServeHTTP(httptest.NewRecorder(),
				httptest.NewRequest(door.method, door.path, strings.NewReader(door.body)))
			wantLevel(t, lines.String(), "ERROR")
		})
	}
}

// The caller hangs up over a real connection while the query runs.
func TestACallerThatHangsUpDuringAQueryIsNoError(t *testing.T) {
	pool := testkit.OpenDB(t)
	log, lines := debugLog()
	h, done := server.New(depsOn(pool, log)), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()

	deadline, stop := context.WithTimeout(context.Background(), 30*time.Second)
	defer stop()
	lock, err := pool.Begin(deadline)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback(context.Background()) }()
	if _, err := lock.Exec(deadline, "LOCK TABLE mt_repository IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}

	ctx, hangUp := context.WithCancel(deadline)
	defer hangUp()
	answered := make(chan error, 1)
	go func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/maintenance/api/deployed-pacts?provider=x", nil)
		if err == nil {
			var res *http.Response
			if res, err = http.DefaultClient.Do(req); err == nil {
				res.Body.Close()
			}
		}
		answered <- err
	}()
	for waiting := false; !waiting; time.Sleep(5 * time.Millisecond) {
		if err := pool.QueryRow(deadline, `SELECT EXISTS (SELECT FROM pg_locks
			WHERE NOT granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database()))`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	hangUp()
	if err := <-answered; !errors.Is(err, context.Canceled) {
		t.Fatalf("the caller was answered: %v", err)
	}
	select {
	case <-done:
	case <-deadline.Done():
		t.Fatal("the handler did not end")
	}
	wantLevel(t, lines.String(), "DEBUG")
}

// projectsAnswer is a qits-projects whose call ends as the test says.
type projectsAnswer func() error

func (f projectsAnswer) ProjectSlugs(context.Context, string) ([]string, error) { return nil, f() }

func TestOnlyTheCallersOwnCancellationIsNoError(t *testing.T) {
	for _, c := range []struct {
		name  string
		gone  bool
		err   error
		level string
	}{
		{"the caller went away", true, context.Canceled, "DEBUG"},
		{"the call beneath was cancelled, the caller waits", false, context.Canceled, "ERROR"},
		{"the call beneath timed out, the caller waits", false, context.DeadlineExceeded, "ERROR"},
		{"the call beneath timed out, then the caller went away", true, context.DeadlineExceeded, "ERROR"},
		{"a real failure, and the caller went away", true, errors.New("refused"), "ERROR"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			log, lines := debugLog()
			rec := httptest.NewRecorder()
			server.New(server.Deps{Log: log, Projects: projectsAnswer(func() error {
				if c.gone {
					cancel()
				}
				return c.err
			})}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/maintenance/api/adoption/latest?project=alpha", nil).WithContext(ctx))
			if rec.Code != http.StatusServiceUnavailable {
				t.Errorf("status %d", rec.Code)
			}
			wantLevel(t, lines.String(), c.level)
		})
	}
}
