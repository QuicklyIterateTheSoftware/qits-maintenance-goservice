package memtrigger_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/ids"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/apigen"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/memlimit"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/memtrigger"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

var now = time.Date(2026, 12, 20, 18, 0, 0, 0, time.UTC)

// decider answers fixed decisions, filtered by repository as the service does.
type decider struct {
	ds    []memlimit.Decision
	calls int
}

func (d *decider) Decisions(_ context.Context, repository string) (memlimit.Answer, error) {
	d.calls++
	ans := memlimit.Answer{}
	for _, x := range d.ds {
		if repository == "" || x.Repository == repository {
			ans.Decisions = append(ans.Decisions, x)
		}
	}
	return ans, nil
}

// releases is qits-release: requests per catalog id, and the answers of
// the asks in order (202 once they run out).
type releases struct {
	requests map[string][]bump.ListedRequest
	answers  []memtrigger.AskAnswer
	asked    []string // requestIDs
	opened   []string // catalog ids
	nextID   string
}

func (r *releases) ListRequests(_ context.Context, repoID string) bump.RequestListing {
	return bump.RequestListing{Readable: true, Requests: r.requests[repoID]}
}

func (r *releases) OpenMainOnly(_ context.Context, repoID, branch string) bump.RequestOutcome {
	r.opened = append(r.opened, repoID)
	id := r.nextID + "-" + repoID
	r.requests[repoID] = append(r.requests[repoID], bump.ListedRequest{ID: id, State: "FOLDED", Open: true})
	return bump.RequestOutcome{Outcome: "REQUESTED", RequestID: id, Placement: "CREATED"}
}

func (r *releases) AskMemoryLimit(_ context.Context, repoID, requestID string) memtrigger.AskAnswer {
	r.asked = append(r.asked, requestID)
	if len(r.answers) == 0 {
		return memtrigger.AskAnswer{Status: http.StatusAccepted}
	}
	a := r.answers[0]
	r.answers = r.answers[1:]
	return a
}

type room struct {
	ok  bool
	why string
}

func (r room) Room(context.Context) (bool, string) { return r.ok, r.why }

func ptr[T any](v T) *T { return &v }

func raise(repo, app, from, to string) memlimit.Decision {
	return memlimit.Decision{Repository: repo, File: ".config/qits/deployments.yml", Application: app,
		Current: ptr(from), Proposed: ptr(to), Reason: apigen.MemoryLimitDecisionDtoReasonRaiseOom}
}

func setup(t *testing.T, repos ...string) (*memtrigger.Trigger, *store.Queries, *decider, *releases) {
	t.Helper()
	pool := testkit.OpenDB(t)
	q := store.New(pool)
	ctx := context.Background()
	for _, name := range repos {
		if _, err := pool.Exec(ctx, `INSERT INTO mt_repository (name, catalog_id, archetype, status, dependency_bumps)
			VALUES ($1, $2, 'SERVICE', 'OK', true)`, name, "cat-"+name); err != nil {
			t.Fatal(err)
		}
		if err := q.InsertDeploymentFile(ctx, store.InsertDeploymentFileParams{
			ID: ids.New().String(), Repository: name, Path: ".config/qits/deployments.yml", Application: name,
			Memory: ptr("256m"), MemoryLimitEnabled: true, ScannedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	d := &decider{}
	r := &releases{requests: map[string][]bump.ListedRequest{}, nextID: "req"}
	tr := &memtrigger.Trigger{Q: q, Decide: d, Releases: r, Room: room{ok: true}, Enabled: true,
		RecheckAfter: 24 * time.Hour, Clock: func() time.Time { return now }}
	return tr, q, d, r
}

func check(t *testing.T, tr *memtrigger.Trigger, repo string) []memtrigger.Outcome {
	t.Helper()
	out, err := tr.Check(context.Background(), repo, "test")
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestKillSwitchAsksNothing(t *testing.T) {
	tr, _, d, r := setup(t, "svc")
	d.ds = []memlimit.Decision{raise("svc", "svc", "256m", "384m")}
	tr.Enabled = false
	if out := check(t, tr, ""); out != nil || d.calls != 0 || len(r.asked)+len(r.opened) != 0 {
		t.Fatalf("out %+v, decisions %d, asked %v, opened %v", out, d.calls, r.asked, r.opened)
	}
	if err := tr.Deployed(context.Background(), "svc", now); err != nil || d.calls != 0 {
		t.Fatalf("deploy: %v, decisions %d", err, d.calls)
	}
}

func TestNothingIsAskedForKeptHeldOrUndeclaredLimits(t *testing.T) {
	tr, _, d, r := setup(t, "svc")
	held := raise("svc", "svc", "256m", "384m")
	held.HeldBecause = ptr("budget")
	held.Proposed = nil
	d.ds = []memlimit.Decision{
		held,
		{Repository: "svc", Application: "kept", Current: ptr("256m"), Reason: apigen.MemoryLimitDecisionDtoReasonKeep},
		{Repository: "svc", Application: "nolimit", Reason: apigen.MemoryLimitDecisionDtoReasonNoLimit},
	}
	if out := check(t, tr, ""); len(out) != 0 || len(r.asked)+len(r.opened) != 0 {
		t.Fatalf("out %+v, asked %v, opened %v", out, r.asked, r.opened)
	}
}

func TestAnOpenRequestIsJoinedAndNotAskedTwice(t *testing.T) {
	tr, q, d, r := setup(t, "svc")
	d.ds = []memlimit.Decision{raise("svc", "svc", "256m", "384m")}
	r.requests["cat-svc"] = []bump.ListedRequest{{ID: "open-1", State: "FOLDED", Open: true}}

	out := check(t, tr, "")
	if len(out) != 1 || out[0].Action != "ASKED" || out[0].RequestID != "open-1" || len(r.opened) != 0 {
		t.Fatalf("out %+v, opened %v", out, r.opened)
	}
	row, err := q.GetMemoryLimitAsk(context.Background(), "svc")
	if err != nil || row.RequestID != "open-1" || row.AskedAt == nil || row.Opened {
		t.Fatalf("row %+v, %v", row, err)
	}
	out = check(t, tr, "svc")
	if out[0].Action != "PENDING" || len(r.asked) != 1 {
		t.Fatalf("out %+v, asked %v", out, r.asked)
	}
}

func TestANewRequestOpensAndTheAskFollowsItsFold(t *testing.T) {
	tr, q, d, r := setup(t, "svc")
	d.ds = []memlimit.Decision{raise("svc", "svc", "256m", "384m")}
	r.answers = []memtrigger.AskAnswer{{Status: http.StatusConflict, Message: "The automations of csa-rr-1's fold are not decided yet; ask again shortly."}}

	out := check(t, tr, "")
	if len(out) != 1 || out[0].Action != "OPENED" || out[0].RequestID != "req-cat-svc" || len(r.opened) != 1 {
		t.Fatalf("out %+v, opened %v", out, r.opened)
	}
	row, _ := q.GetMemoryLimitAsk(context.Background(), "svc")
	if row.AskedAt != nil || !row.Opened || row.Attempts != 1 {
		t.Fatalf("row %+v", row)
	}
	calls := d.calls
	if err := tr.Follow(context.Background()); err != nil {
		t.Fatal(err)
	}
	row, _ = q.GetMemoryLimitAsk(context.Background(), "svc")
	if row.AskedAt == nil || row.Attempts != 2 || len(r.asked) != 2 || r.asked[1] != "req-cat-svc" || d.calls != calls {
		t.Fatalf("row %+v, asked %v, decisions %d (were %d)", row, r.asked, d.calls, calls)
	}
	// Taken: the next check finds it pending and opens nothing more.
	if out := check(t, tr, ""); out[0].Action != "PENDING" || len(r.opened) != 1 {
		t.Fatalf("out %+v, opened %v", out, r.opened)
	}
}

func TestNoRoomOpensNothing(t *testing.T) {
	tr, q, d, r := setup(t, "svc")
	d.ds = []memlimit.Decision{raise("svc", "svc", "256m", "384m")}
	tr.Room = room{ok: false, why: "this hour is quiet"}
	out := check(t, tr, "")
	if out[0].Action != "NO_ROOM" || out[0].Detail != "this hour is quiet" || len(r.opened) != 0 {
		t.Fatalf("out %+v, opened %v", out, r.opened)
	}
	if _, err := q.GetMemoryLimitAsk(context.Background(), "svc"); err == nil {
		t.Fatal("a row was remembered")
	}
}

func TestAReleaseInFlightWaits(t *testing.T) {
	tr, _, d, r := setup(t, "svc")
	d.ds = []memlimit.Decision{raise("svc", "svc", "256m", "384m")}
	r.requests["cat-svc"] = []bump.ListedRequest{{ID: "rel-1", State: "RELEASED", InFlight: true}}
	if out := check(t, tr, ""); out[0].Action != "WAITING" || len(r.opened)+len(r.asked) != 0 {
		t.Fatalf("out %+v", out)
	}
}

func TestOneCheckOpensAtMostOneRequest(t *testing.T) {
	tr, _, d, r := setup(t, "a-svc", "b-svc")
	d.ds = []memlimit.Decision{raise("a-svc", "a-svc", "256m", "384m"), raise("b-svc", "b-svc", "256m", "384m")}
	out := check(t, tr, "")
	if len(out) != 2 || out[0].Action != "OPENED" || out[1].Action != "NO_ROOM" || len(r.opened) != 1 {
		t.Fatalf("out %+v, opened %v", out, r.opened)
	}
	out = check(t, tr, "")
	if out[0].Action != "PENDING" || out[1].Action != "OPENED" || len(r.opened) != 2 {
		t.Fatalf("out %+v, opened %v", out, r.opened)
	}
}

func TestAnEndedRequestIsForgottenAndTheChangeAskedAgain(t *testing.T) {
	tr, q, d, r := setup(t, "svc")
	d.ds = []memlimit.Decision{raise("svc", "svc", "256m", "384m")}
	r.requests["cat-svc"] = []bump.ListedRequest{{ID: "open-1", State: "FOLDED", Open: true}}
	check(t, tr, "")
	r.requests["cat-svc"] = []bump.ListedRequest{{ID: "open-1", State: "WITHDRAWN"}, {ID: "open-2", State: "FOLDED", Open: true}}
	out := check(t, tr, "")
	if out[0].Action != "ASKED" || out[0].RequestID != "open-2" {
		t.Fatalf("out %+v", out)
	}
	if row, _ := q.GetMemoryLimitAsk(context.Background(), "svc"); row.RequestID != "open-2" {
		t.Fatalf("row %+v", row)
	}
}

func TestARefusedAskIsNotRepeatedWhileItsRequestLives(t *testing.T) {
	tr, _, d, r := setup(t, "svc")
	d.ds = []memlimit.Decision{raise("svc", "svc", "256m", "384m")}
	r.requests["cat-svc"] = []bump.ListedRequest{{ID: "open-1", State: "FOLDED", Open: true}}
	r.answers = []memtrigger.AskAnswer{{Status: http.StatusConflict, Message: "Memory limit does not apply to csa-rr-1: no .config/qits/deployments.yml."}}
	if out := check(t, tr, ""); out[0].Action != "REFUSED" {
		t.Fatalf("out %+v", out)
	}
	if out := check(t, tr, ""); out[0].Action != "PENDING" || len(r.asked) != 1 {
		t.Fatalf("out %+v, asked %v", out, r.asked)
	}
}

func TestADeployChecksAtOnceAndBooksTheGateCheck(t *testing.T) {
	tr, q, d, r := setup(t, "svc")
	finished := now.Add(-time.Hour)
	if err := tr.Deployed(context.Background(), "svc", finished); err != nil {
		t.Fatal(err)
	}
	if d.calls != 1 {
		t.Fatalf("decisions %d", d.calls)
	}
	ctx := context.Background()
	if due, _ := q.ListDueMemoryLimitRechecks(ctx, now); len(due) != 0 {
		t.Fatalf("due already: %+v", due)
	}
	due, _ := q.ListDueMemoryLimitRechecks(ctx, finished.Add(24*time.Hour))
	if len(due) != 1 || due[0].Repository != "svc" || !due[0].DueAt.Equal(finished.Add(24*time.Hour)) {
		t.Fatalf("due %+v", due)
	}
	// An application no file declares books nothing.
	if err := tr.Deployed(ctx, "qits-network-access", now); err != nil || d.calls != 1 {
		t.Fatalf("%v, decisions %d", err, d.calls)
	}

	// The gate opens: the follow-up runs the check, which now raises.
	d.ds = []memlimit.Decision{raise("svc", "svc", "256m", "384m")}
	tr.Clock = func() time.Time { return finished.Add(24 * time.Hour) }
	if err := tr.Follow(ctx); err != nil {
		t.Fatal(err)
	}
	if d.calls != 2 || len(r.opened) != 1 || len(r.asked) != 1 {
		t.Fatalf("decisions %d, opened %v, asked %v", d.calls, r.opened, r.asked)
	}
	if due, _ := q.ListDueMemoryLimitRechecks(ctx, finished.Add(48*time.Hour)); len(due) != 0 {
		t.Fatalf("still booked: %+v", due)
	}
}
