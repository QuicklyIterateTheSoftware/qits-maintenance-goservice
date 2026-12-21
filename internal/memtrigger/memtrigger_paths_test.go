package memtrigger_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/memlimit"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/memtrigger"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

var errBoom = errors.New("boom")

// faultStore wraps the real store and fails the operations whose error is set.
type faultStore struct {
	memtrigger.Store
	getRepo, getAsk, upsert, listFiles, book, due, listAsks error
}

func (f faultStore) GetRepository(ctx context.Context, n string) (store.MtRepository, error) {
	if f.getRepo != nil {
		return store.MtRepository{}, f.getRepo
	}
	return f.Store.GetRepository(ctx, n)
}

func (f faultStore) GetMemoryLimitAsk(ctx context.Context, r string) (store.MtMemoryLimitAsk, error) {
	if f.getAsk != nil {
		return store.MtMemoryLimitAsk{}, f.getAsk
	}
	return f.Store.GetMemoryLimitAsk(ctx, r)
}

func (f faultStore) UpsertMemoryLimitAsk(ctx context.Context, a store.UpsertMemoryLimitAskParams) error {
	if f.upsert != nil {
		return f.upsert
	}
	return f.Store.UpsertMemoryLimitAsk(ctx, a)
}

func (f faultStore) ListDeploymentFiles(ctx context.Context) ([]store.MtDeploymentFile, error) {
	if f.listFiles != nil {
		return nil, f.listFiles
	}
	return f.Store.ListDeploymentFiles(ctx)
}

func (f faultStore) BookMemoryLimitRecheck(ctx context.Context, a store.BookMemoryLimitRecheckParams) error {
	if f.book != nil {
		return f.book
	}
	return f.Store.BookMemoryLimitRecheck(ctx, a)
}

func (f faultStore) ListDueMemoryLimitRechecks(ctx context.Context, t time.Time) ([]store.MtMemoryLimitRecheck, error) {
	if f.due != nil {
		return nil, f.due
	}
	return f.Store.ListDueMemoryLimitRechecks(ctx, t)
}

func (f faultStore) ListMemoryLimitAsks(ctx context.Context) ([]store.MtMemoryLimitAsk, error) {
	if f.listAsks != nil {
		return nil, f.listAsks
	}
	return f.Store.ListMemoryLimitAsks(ctx)
}

// failingDecider always errors.
type failingDecider struct{}

func (failingDecider) Decisions(context.Context, string) (memlimit.Answer, error) {
	return memlimit.Answer{}, errBoom
}

// scripted wraps releases with a scripted listing and open outcome.
type scripted struct {
	*releases
	unreadable bool
	open       bump.RequestOutcome
	openedWith []string
}

func (s *scripted) ListRequests(ctx context.Context, id string) bump.RequestListing {
	if s.unreadable {
		return bump.RequestListing{}
	}
	return s.releases.ListRequests(ctx, id)
}

func (s *scripted) OpenMainOnly(_ context.Context, id, branch string) bump.RequestOutcome {
	s.openedWith = append(s.openedWith, id+"@"+branch)
	return s.open
}

func TestCheckPropagatesDeciderFailure(t *testing.T) {
	tr, _, _, _ := setup(t, "svc")
	tr.Decide = failingDecider{}
	if _, err := tr.Check(context.Background(), "", "test"); !errors.Is(err, errBoom) {
		t.Fatalf("got %v", err)
	}
}

func TestRepositoriesTheTriggerCannotAskFor(t *testing.T) {
	ctx := context.Background()
	tr, q, d, r := setup(t, "svc")
	for _, name := range []string{"nocat", "blankcat", "gone"} {
		if err := q.UpsertRepository(ctx, store.UpsertRepositoryParams{Name: name, Status: "OK"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.UpsertRepository(ctx, store.UpsertRepositoryParams{Name: "blankcat", Status: "OK", CatalogID: ptr("  ")}); err != nil {
		t.Fatal(err)
	}
	if err := q.UpsertRepository(ctx, store.UpsertRepositoryParams{Name: "gone", Status: "archived", CatalogID: ptr("cat-gone")}); err != nil {
		t.Fatal(err)
	}
	d.ds = []memlimit.Decision{
		raise("unknown", "a", "256m", "384m"),
		raise("nocat", "a", "256m", "384m"),
		raise("blankcat", "a", "256m", "384m"),
		raise("gone", "a", "256m", "384m"),
	}
	got := map[string]memtrigger.Outcome{}
	for _, o := range check(t, tr, "") {
		got[o.Repository] = o
	}
	for _, name := range []string{"unknown", "nocat", "blankcat"} {
		if got[name].Action != "FAILED" || !strings.Contains(got[name].Detail, "no catalog id") {
			t.Errorf("%s: %+v", name, got[name])
		}
	}
	if got["gone"].Action != "REFUSED" || !strings.Contains(got["gone"].Detail, "archived") {
		t.Errorf("gone: %+v", got["gone"])
	}
	if len(r.asked)+len(r.opened) != 0 {
		t.Fatalf("asked %v opened %v", r.asked, r.opened)
	}
}

func TestUnreadableRequestsWait(t *testing.T) {
	tr, _, d, r := setup(t, "svc")
	d.ds = []memlimit.Decision{raise("svc", "svc", "256m", "384m")}
	tr.Releases = &scripted{releases: r, unreadable: true}
	if out := check(t, tr, ""); out[0].Action != "WAITING" || !strings.Contains(out[0].Detail, "could not be read") {
		t.Fatalf("out %+v", out)
	}
}

func TestAnAskNotTakenYetIsRetriedByTheNextCheck(t *testing.T) {
	tr, q, d, r := setup(t, "svc")
	d.ds = []memlimit.Decision{raise("svc", "svc", "256m", "384m")}
	r.requests["cat-svc"] = []bump.ListedRequest{{ID: "open-1", State: "FOLDED", Open: true}}
	r.answers = []memtrigger.AskAnswer{{Status: http.StatusServiceUnavailable, Message: " try later "}}
	if out := check(t, tr, ""); out[0].Action != "WAITING" || out[0].Detail != "the ask is retried: try later" {
		t.Fatalf("out %+v", out)
	}
	row, _ := q.GetMemoryLimitAsk(context.Background(), "svc")
	if row.AskedAt != nil || row.LastError == nil || *row.LastError != "try later" {
		t.Fatalf("row %+v", row)
	}
	out := check(t, tr, "")
	if out[0].Action != "ASKED" || out[0].RequestID != "open-1" || len(r.asked) != 2 {
		t.Fatalf("out %+v asked %v", out, r.asked)
	}
}

func TestAskAnswersAreClassified(t *testing.T) {
	cases := []struct {
		name       string
		answer     memtrigger.AskAnswer
		action     string
		taken      bool // the row records the ask as taken
		detailHas  string
		lastErrSet bool
	}{
		{"200 runs", memtrigger.AskAnswer{Status: http.StatusOK}, "ASKED", true, "owes the request's fold", false},
		{"202 runs", memtrigger.AskAnswer{Status: http.StatusAccepted}, "ASKED", true, "owes the request's fold", false},
		{"409 already runs", memtrigger.AskAnswer{Status: http.StatusConflict, Message: "memory-limit Already Runs on this fold"}, "ASKED", true, "Already Runs", false},
		{"409 no fold yet", memtrigger.AskAnswer{Status: http.StatusConflict, Message: "there is no fold yet"}, "WAITING", false, "retried", true},
		{"429", memtrigger.AskAnswer{Status: http.StatusTooManyRequests, Message: "slow down"}, "WAITING", false, "slow down", true},
		{"unreachable", memtrigger.AskAnswer{Status: 0, Message: "connection refused"}, "WAITING", false, "connection refused", true},
		{"500", memtrigger.AskAnswer{Status: 500, Message: "oops"}, "WAITING", false, "oops", true},
		{"404 refused", memtrigger.AskAnswer{Status: 404, Message: " gone "}, "REFUSED", true, "HTTP 404: gone", true},
		{"409 other", memtrigger.AskAnswer{Status: http.StatusConflict, Message: "does not deploy"}, "REFUSED", true, "HTTP 409", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tr, q, d, r := setup(t, "svc")
			d.ds = []memlimit.Decision{raise("svc", "svc", "256m", "384m")}
			r.requests["cat-svc"] = []bump.ListedRequest{{ID: "open-1", State: "FOLDED", Open: true}}
			r.answers = []memtrigger.AskAnswer{c.answer}
			out := check(t, tr, "")
			if out[0].Action != c.action || !strings.Contains(out[0].Detail, c.detailHas) {
				t.Fatalf("out %+v", out[0])
			}
			row, err := q.GetMemoryLimitAsk(context.Background(), "svc")
			if err != nil {
				t.Fatal(err)
			}
			if (row.AskedAt != nil) != c.taken || (row.LastError != nil) != c.lastErrSet || row.Attempts != 1 {
				t.Fatalf("row %+v", row)
			}
		})
	}
}

func TestOpeningARequestFailsOrIsRefused(t *testing.T) {
	cases := []struct {
		name    string
		outcome bump.RequestOutcome
		action  string
	}{
		{"retry", bump.RequestOutcome{Outcome: "RETRY", Message: "busy"}, "FAILED"},
		{"requested without id", bump.RequestOutcome{Outcome: "REQUESTED"}, "FAILED"},
		{"refused", bump.RequestOutcome{Outcome: "REFUSED", Message: "no"}, "REFUSED"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			tr, q, d, r := setup(t, "svc")
			if err := q.UpsertRepository(ctx, store.UpsertRepositoryParams{
				Name: "svc", CatalogID: ptr("cat-svc"), Status: "OK", MainBranch: ptr(" trunk "),
			}); err != nil {
				t.Fatal(err)
			}
			d.ds = []memlimit.Decision{raise("svc", "svc", "256m", "384m")}
			s := &scripted{releases: r, open: c.outcome}
			tr.Releases = s
			tr.Room = nil // no room policy means always room
			out := check(t, tr, "")
			if out[0].Action != c.action || !strings.Contains(out[0].Detail, "opening a main-only request: "+c.outcome.Outcome) {
				t.Fatalf("out %+v", out[0])
			}
			if len(s.openedWith) != 1 || s.openedWith[0] != "cat-svc@trunk" {
				t.Fatalf("opened %v, want the repository's own main branch", s.openedWith)
			}
			if _, err := q.GetMemoryLimitAsk(ctx, "svc"); err == nil {
				t.Fatal("nothing should be remembered")
			}
		})
	}
}

func TestJoinedRequestIsNotMarkedOpened(t *testing.T) {
	tr, q, d, r := setup(t, "svc")
	d.ds = []memlimit.Decision{raise("svc", "svc", "256m", "384m")}
	tr.Releases = &scripted{releases: r, open: bump.RequestOutcome{Outcome: "REQUESTED", RequestID: "joined-1", Placement: "JOINED"}}
	r.answers = []memtrigger.AskAnswer{{Status: http.StatusAccepted}}
	out := check(t, tr, "")
	if out[0].Action != "OPENED" || out[0].RequestID != "joined-1" || !strings.Contains(out[0].Detail, "opened a main-only request") {
		t.Fatalf("out %+v", out[0])
	}
	row, _ := q.GetMemoryLimitAsk(context.Background(), "svc")
	if row.Opened || row.AskedAt == nil {
		t.Fatalf("row %+v", row)
	}
}

func TestOpenedRequestTheReleaseRefusesStaysRemembered(t *testing.T) {
	tr, q, d, r := setup(t, "svc")
	d.ds = []memlimit.Decision{raise("svc", "svc", "256m", "384m")}
	r.answers = []memtrigger.AskAnswer{{Status: 404, Message: "no such request"}}
	out := check(t, tr, "")
	if out[0].Action != "REFUSED" || !strings.Contains(out[0].Detail, "HTTP 404") {
		t.Fatalf("out %+v", out[0])
	}
	row, _ := q.GetMemoryLimitAsk(context.Background(), "svc")
	if row.AskedAt == nil || !row.Opened {
		t.Fatalf("a refused ask on our own request is kept so it is not repeated: %+v", row)
	}
}

func TestStoreFailuresDuringCheck(t *testing.T) {
	t.Run("reading the pending ask", func(t *testing.T) {
		tr, _, d, _ := setup(t, "svc")
		d.ds = []memlimit.Decision{raise("svc", "svc", "256m", "384m")}
		tr.Q = faultStore{Store: tr.Q, getAsk: errBoom}
		if out := check(t, tr, ""); out[0].Action != "FAILED" || out[0].Detail != errBoom.Error() {
			t.Fatalf("out %+v", out[0])
		}
	})
	t.Run("remembering the opened request", func(t *testing.T) {
		tr, _, d, r := setup(t, "svc")
		d.ds = []memlimit.Decision{raise("svc", "svc", "256m", "384m")}
		tr.Q = faultStore{Store: tr.Q, upsert: errBoom}
		if out := check(t, tr, ""); out[0].Action != "FAILED" || out[0].Detail != errBoom.Error() || len(r.asked) != 0 {
			t.Fatalf("out %+v asked %v", out[0], r.asked)
		}
	})
	t.Run("remembering the ask", func(t *testing.T) {
		tr, _, d, r := setup(t, "svc")
		d.ds = []memlimit.Decision{raise("svc", "svc", "256m", "384m")}
		r.requests["cat-svc"] = []bump.ListedRequest{{ID: "open-1", State: "FOLDED", Open: true}}
		tr.Q = faultStore{Store: tr.Q, upsert: errBoom}
		if out := check(t, tr, ""); out[0].Action != "FAILED" || out[0].Detail != errBoom.Error() {
			t.Fatalf("out %+v", out[0])
		}
	})
}

func TestDeployedFailuresAndDefaults(t *testing.T) {
	ctx := context.Background()

	t.Run("listing deployment files", func(t *testing.T) {
		tr, _, _, _ := setup(t, "svc")
		tr.Q = faultStore{Store: tr.Q, listFiles: errBoom}
		if err := tr.Deployed(ctx, "svc", now); !errors.Is(err, errBoom) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("booking the recheck", func(t *testing.T) {
		tr, _, d, _ := setup(t, "svc")
		tr.Q = faultStore{Store: tr.Q, book: errBoom}
		if err := tr.Deployed(ctx, "svc", now); !errors.Is(err, errBoom) || d.calls != 0 {
			t.Fatalf("got %v, decisions %d", err, d.calls)
		}
	})
	t.Run("the check after the deploy fails", func(t *testing.T) {
		tr, _, _, _ := setup(t, "svc")
		tr.Decide = failingDecider{}
		if err := tr.Deployed(ctx, "svc", now); !errors.Is(err, errBoom) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("zero finish time and zero recheck delay use the clock and the gate", func(t *testing.T) {
		tr, q, _, _ := setup(t, "svc")
		tr.RecheckAfter = 0
		if err := tr.Deployed(ctx, " svc ", time.Time{}); err != nil {
			t.Fatal(err)
		}
		want := now.Add(memlimit.Gate)
		if due, _ := q.ListDueMemoryLimitRechecks(ctx, want.Add(-time.Second)); len(due) != 0 {
			t.Fatalf("due too early: %+v", due)
		}
		due, _ := q.ListDueMemoryLimitRechecks(ctx, want)
		if len(due) != 1 || !due[0].DueAt.Equal(want) {
			t.Fatalf("due %+v, want %v", due, want)
		}
	})
}

func TestFollowRetriesAndCleansUp(t *testing.T) {
	ctx := context.Background()

	t.Run("store failures", func(t *testing.T) {
		tr, _, _, _ := setup(t, "svc")
		real := tr.Q
		tr.Q = faultStore{Store: real, due: errBoom}
		if err := tr.Follow(ctx); !errors.Is(err, errBoom) {
			t.Fatalf("due: %v", err)
		}
		tr.Q = faultStore{Store: real, listAsks: errBoom}
		if err := tr.Follow(ctx); !errors.Is(err, errBoom) {
			t.Fatalf("asks: %v", err)
		}
	})

	t.Run("a due check that fails stays booked", func(t *testing.T) {
		tr, q, _, _ := setup(t, "svc")
		if err := q.BookMemoryLimitRecheck(ctx, store.BookMemoryLimitRecheckParams{Repository: "svc", DueAt: now.Add(-time.Minute), Reason: "gate"}); err != nil {
			t.Fatal(err)
		}
		tr.Decide = failingDecider{}
		if err := tr.Follow(ctx); err != nil {
			t.Fatal(err)
		}
		if due, _ := q.ListDueMemoryLimitRechecks(ctx, now); len(due) != 1 {
			t.Fatalf("the booking must survive a failed check: %+v", due)
		}
	})

	t.Run("kill switch", func(t *testing.T) {
		tr, _, _, _ := setup(t, "svc")
		tr.Enabled = false
		tr.Q = faultStore{Store: tr.Q, due: errBoom}
		if err := tr.Follow(ctx); err != nil {
			t.Fatalf("disabled follow must do nothing, got %v", err)
		}
	})

	t.Run("retry paths", func(t *testing.T) {
		tr, q, _, r := setup(t, "svc", "other")
		put := func(repo, req string, taken bool) {
			p := store.UpsertMemoryLimitAskParams{Repository: repo, RequestID: req, Proposals: "[]", CreatedAt: now}
			if taken {
				p.AskedAt = &now
			}
			if err := q.UpsertMemoryLimitAsk(ctx, p); err != nil {
				t.Fatal(err)
			}
		}
		put("svc", "live-1", false)
		put("other", "ended-1", false)
		put("ghost", "ghost-1", false) // no repository row at all
		put("taken", "taken-1", true)  // already taken: never retried
		r.requests["cat-svc"] = []bump.ListedRequest{{ID: "live-1", State: "FOLDED", InFlight: true}}
		r.requests["cat-other"] = []bump.ListedRequest{{ID: "ended-1", State: "WITHDRAWN"}}

		if err := tr.Follow(ctx); err != nil {
			t.Fatal(err)
		}
		if len(r.asked) != 1 || r.asked[0] != "live-1" {
			t.Fatalf("asked %v", r.asked)
		}
		if row, _ := q.GetMemoryLimitAsk(ctx, "svc"); row.AskedAt == nil || row.Attempts != 1 {
			t.Fatalf("svc row %+v", row)
		}
		if _, err := q.GetMemoryLimitAsk(ctx, "other"); err == nil {
			t.Fatal("the ask on an ended request must be dropped")
		}
		if _, err := q.GetMemoryLimitAsk(ctx, "ghost"); err != nil {
			t.Fatalf("an unknown repository keeps its row: %v", err)
		}
		if _, err := q.GetMemoryLimitAsk(ctx, "taken"); err != nil {
			t.Fatalf("a taken ask keeps its row: %v", err)
		}
	})

	t.Run("unreadable listing keeps the row", func(t *testing.T) {
		tr, q, _, r := setup(t, "svc")
		if err := q.UpsertMemoryLimitAsk(ctx, store.UpsertMemoryLimitAskParams{Repository: "svc", RequestID: "live-1", Proposals: "[]", CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
		tr.Releases = &scripted{releases: r, unreadable: true}
		if err := tr.Follow(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := q.GetMemoryLimitAsk(ctx, "svc"); err != nil {
			t.Fatalf("row dropped: %v", err)
		}
		if len(r.asked) != 0 {
			t.Fatalf("asked %v", r.asked)
		}
	})
}

func TestTriggerDefaultsClockAndLogger(t *testing.T) {
	tr, q, d, r := setup(t, "svc")
	tr.Clock, tr.Log = nil, nil
	d.ds = []memlimit.Decision{raise("svc", "svc", "256m", "384m")}
	r.requests["cat-svc"] = []bump.ListedRequest{{ID: "open-1", State: "FOLDED", Open: true}}
	before := time.Now().Add(-time.Minute)
	if out := check(t, tr, ""); out[0].Action != "ASKED" {
		t.Fatalf("out %+v", out)
	}
	row, _ := q.GetMemoryLimitAsk(context.Background(), "svc")
	if row.AskedAt == nil || row.AskedAt.Before(before) {
		t.Fatalf("asked at %v should be wall-clock now", row.AskedAt)
	}
}
