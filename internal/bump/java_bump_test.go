package bump_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// bJProducers makes every "<x>-lib" the artifact of repository x, for the
// candidates built with cand.
func bJProducers(cs []bump.Candidate) map[string]string {
	out := map[string]string{}
	for _, c := range cs {
		out["maven "+c.Repository+"-lib"] = c.Repository
	}
	out["maven h-lib"] = "h"
	return out
}

// TestJavaBumpOrder ports the Java BumpOrderTest scenarios that TestNextUpTo
// does not already state: which owed repositories go next for a given
// dispatch limit, and which one, if any, breaks a knot.
func TestJavaBumpOrder(t *testing.T) {
	cases := []struct {
		name       string
		candidates []bump.Candidate
		limit      int
		want       []string
		cycleBreak string // the pick that breaks a knot, "" for none
	}{
		{name: "the deepest upstream goes first whatever the listing order is",
			candidates: []bump.Candidate{cand("c", false, "b-lib"), cand("b", false, "a-lib"), cand("a", false)},
			limit:      1, want: []string{"a"}},
		{name: "a package named like a repository is not a submodule",
			candidates: []bump.Candidate{{Repository: "a", Changes: []pending.Change{{Ecosystem: "maven", Name: "b", To: "2"}}}, cand("b", false)},
			limit:      2, want: []string{"a", "b"}},
		{name: "a candidate whose upstream is held still waits",
			candidates: []bump.Candidate{cand("a", false, "h-lib"), cand("h", true)},
			limit:      3, want: []string{}},
		{name: "everything held dispatches nothing",
			candidates: []bump.Candidate{cand("a", true), cand("b", true, "a-lib")},
			limit:      3, want: []string{}},
		{name: "a cycle breaks once even with a large limit",
			candidates: []bump.Candidate{cand("a", false, "b-lib"), cand("b", false, "a-lib")},
			limit:      5, want: []string{"a"}, cycleBreak: "a"},
		{name: "a cycle through a held candidate is not broken whatever the limit",
			candidates: []bump.Candidate{cand("a", false, "b-lib"), cand("b", false, "d-lib"), cand("d", true, "a-lib")},
			limit:      10, want: []string{}},
		{name: "limit of one is exactly next",
			candidates: []bump.Candidate{cand("a", false), cand("b", false)},
			limit:      1, want: []string{"a"}},
		{name: "a knot is broken beside ready work when there is room left",
			candidates: []bump.Candidate{cand("r", false), cand("a", false, "b-lib"), cand("b", false, "a-lib")},
			limit:      2, want: []string{"r", "a"}, cycleBreak: "a"},
		{name: "ready work that fills the room leaves no break",
			candidates: []bump.Candidate{cand("r1", false), cand("r2", false), cand("a", false, "b-lib"), cand("b", false, "a-lib")},
			limit:      2, want: []string{"r1", "r2"}},
		{name: "limit of one prefers ready work",
			candidates: []bump.Candidate{cand("a", false, "b-lib"), cand("b", false, "a-lib"), cand("r", false)},
			limit:      1, want: []string{"r"}},
		{name: "limit of one still breaks a knot alone",
			candidates: []bump.Candidate{cand("a", false, "b-lib"), cand("b", false, "a-lib")},
			limit:      1, want: []string{"a"}, cycleBreak: "a"},
		{name: "a candidate waiting only on a held one is never picked",
			candidates: []bump.Candidate{cand("x", false, "h-lib"), cand("h", true), cand("r", false)},
			limit:      5, want: []string{"r"}},
		{name: "a release in flight elsewhere does not forbid breaking a knot",
			candidates: []bump.Candidate{cand("h", true), cand("a", false, "b-lib"), cand("b", false, "a-lib")},
			limit:      2, want: []string{"a"}, cycleBreak: "a"},
		{name: "the consumer of a knot is not a break",
			candidates: []bump.Candidate{cand("c", false, "a-lib"), cand("a", false, "b-lib"), cand("b", false, "a-lib")},
			limit:      3, want: []string{"a"}, cycleBreak: "a"},
		{name: "the consumer of a ready repository is not a break",
			candidates: []bump.Candidate{cand("c", false, "r-lib"), cand("r", false)},
			limit:      3, want: []string{"r"}},
		{name: "a knot member also waiting on a release leaves the break to its partner",
			candidates: []bump.Candidate{cand("a", false, "b-lib", "h-lib"), cand("b", false, "a-lib"), cand("h", true)},
			limit:      3, want: []string{"b"}, cycleBreak: "b"},
		{name: "a longer ring is a knot too",
			candidates: []bump.Candidate{cand("a", false, "b-lib"), cand("b", false, "c-lib"), cand("c", false, "a-lib")},
			limit:      3, want: []string{"a"}, cycleBreak: "a"},
		{name: "two knots are broken one at a time",
			candidates: []bump.Candidate{cand("a", false, "b-lib"), cand("b", false, "a-lib"), cand("x", false, "y-lib"), cand("y", false, "x-lib")},
			limit:      4, want: []string{"a"}, cycleBreak: "a"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			picks := bump.NextUpTo(c.candidates, bJProducers(c.candidates), c.limit)
			if got := pickNames(picks); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("picks = %v, want %v", got, c.want)
			}
			for _, p := range picks {
				if p.CycleBroken != (p.Candidate.Repository == c.cycleBreak) {
					t.Fatalf("%s cycleBroken = %v, want the break at %q", p.Candidate.Repository, p.CycleBroken, c.cycleBreak)
				}
			}
		})
	}
}

// The standing names a knot's members CYCLE, and a repository that only
// consumes a knot BLOCKED.
func TestJavaBumpOrder_TheConsumerOfAKnotStandsBlocked(t *testing.T) {
	cs := []bump.Candidate{cand("c", false, "a-lib"), cand("a", false, "b-lib", "h-lib"), cand("b", false, "a-lib"), cand("h", true)}
	got := map[string]string{}
	for _, s := range bump.Standing(cs, bJProducers(cs)) {
		got[s.Candidate.Repository] = s.Reason
	}
	want := map[string]string{"c": "BLOCKED", "a": "CYCLE", "b": "CYCLE", "h": "HELD"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("standing = %v, want %v", got, want)
	}
}

// TestJavaQuietHours ports the Java QuietHoursTest scenarios
// TestCoversQuietHours does not already state.
func TestJavaQuietHours(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 12, 20, h, m, 0, 0, time.UTC) }
	cases := []struct {
		name, spec string
		now        time.Time
		want       bool
	}{
		{"a range covers its start", "09:00-17:00", at(9, 0), true},
		{"a range stops at its end", "09:00-17:00", at(17, 0), false},
		{"a range covers the minute before its end", "09:00-17:00", at(16, 59), true},
		{"a range that wraps midnight covers midnight", "22:00-06:00", at(0, 0), true},
		{"several ranges: the first", "01:00-02:00,11:00-13:00", at(1, 30), true},
		{"several ranges: the second", "01:00-02:00,11:00-13:00", at(12, 0), true},
		{"several ranges: between them", "01:00-02:00,11:00-13:00", at(5, 0), false},
		{"two equal ends cover nothing", "10:00-10:00", at(10, 0), false},
		{"two equal ends cover nothing later either", "10:00-10:00", at(22, 0), false},
		{"an unparseable entry is ignored and the rest still hold", "nonsense, 25:00-26:00, 11:00-13:00", at(12, 0), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := bump.CoversQuietHours(c.spec, "UTC", c.now); got != c.want {
				t.Fatalf("CoversQuietHours(%q at %s) = %v, want %v", c.spec, c.now.Format("15:04"), got, c.want)
			}
		})
	}
}

// TestJavaBumpQuietHours_AQuietHourOpensNothingAndSaysWhy: a tick in the
// quiet hours opens no request, and the standing says the hour is quiet.
func TestJavaBumpQuietHours_AQuietHourOpensNothingAndSaysWhy(t *testing.T) {
	e := newEstate(t)
	e.owes("app", catalog("cat-app"))
	rel := &scripted{mainOnly: bump.RequestOutcome{Outcome: "REQUESTED"}}
	now := noon
	d := newDispatcher(e, rel, roomMB(16000), &now)
	d.Cfg.BumpQuietHours = "11:00-13:00"
	if opened, err := d.Tick(context.Background()); err != nil || len(opened) != 0 || len(rel.opens) != 0 {
		t.Fatalf("quiet tick opened %v (%d asks), %v", opened, len(rel.opens), err)
	}
	s := standing(t, d)
	if s.Outcome != "QUIET_HOURS" || !strings.Contains(s.Summary, "quiet-hours=11:00-13:00") {
		t.Fatalf("standing = %s %q", s.Outcome, s.Summary)
	}
}

// TestJavaSystemTarget ports the Java SystemTargetTest and the room scenarios
// of BumpDispatchTest: the room for bumps is the sum of what qits-release says
// fits across all release nodes, with no per-node reserve.
func TestJavaSystemTarget(t *testing.T) {
	node := func(atOnce, free, running int) bump.TargetInfo {
		return bump.TargetInfo{
			TakesRequests: free > 0 && atOnce > 0,
			AtMost:        atOnce,
			Fits:          free,
			Running:       running,
			FreeMB:        free * 4000,
		}
	}
	cases := []struct {
		name    string
		targets []bump.TargetInfo
		outcome string
		free    int
	}{
		{"a target without release memory offers no room", []bump.TargetInfo{{Reason: "NOT_OFFERED"}}, "NO_NODES", 0},
		{"zero total offers no room even with a cap", []bump.TargetInfo{node(0, 3, 0)}, "NO_NODES", 0},
		{"a full node is busy", []bump.TargetInfo{node(6, 0, 6)}, "CI_BUSY", 0},
		{"the room is what qits-release answers", []bump.TargetInfo{node(6, 2, 1)}, "DISPATCH", 2},
		{"a node with three of six requests provisioned takes three bumps", []bump.TargetInfo{node(6, 3, 3)}, "DISPATCH", 3},
		{"a single idle node that fits one opens one bump", []bump.TargetInfo{node(2, 1, 0)}, "DISPATCH", 1},
		{"two idle sub-24-CPU nodes that each fit one open two bumps",
			[]bump.TargetInfo{node(2, 1, 0), node(2, 1, 0)}, "DISPATCH", 2},
		{"a node with one free request opens one bump", []bump.TargetInfo{node(6, 1, 5)}, "DISPATCH", 1},
		{"room sums across nodes", []bump.TargetInfo{node(4, 2, 2), node(4, 2, 2)}, "DISPATCH", 4},
		{"a full node does not take room from another", []bump.TargetInfo{node(4, 3, 1), node(4, 0, 4)}, "DISPATCH", 3},
		{"three idle nodes of three take nine bumps",
			[]bump.TargetInfo{node(3, 3, 0), node(3, 3, 0), node(3, 3, 0)}, "DISPATCH", 9},
		{"nodes of two, three and six open all free requests",
			[]bump.TargetInfo{node(2, 2, 0), node(3, 3, 0), node(6, 6, 0)}, "DISPATCH", 11},
		{"a quarantined or disconnected target is ignored",
			[]bump.TargetInfo{{Reason: "AWAY"}, {Reason: "QUARANTINED", Running: 1}, node(2, 2, 0)},
			"DISPATCH", 2},
	}
	e := newEstate(t)
	repos := []string{"r0", "r1", "r2", "r3", "r4", "r5", "r6", "r7", "r8", "r9", "r10", "r11"}
	for _, r := range repos {
		e.owes(r)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			now := noon
			d := newDispatcher(e, nil, fixedRoom{Readable: true, TypicalMB: 4000, BeginMB: 2048, Targets: c.targets}, &now)
			s := standing(t, d)
			if s.Outcome != c.outcome || s.Free == nil || int(*s.Free) != c.free {
				t.Fatalf("standing = %s free %v %q, want %s free %d", s.Outcome, deref(s.Free), s.Summary, c.outcome, c.free)
			}
			if len(s.Picks) != c.free {
				t.Fatalf("picks = %d, want %d", len(s.Picks), c.free)
			}
		})
	}
}

// TestJavaBumpDispatch_NothingIsOpenedWhenNothingIsOwed: a tick with nothing
// owed asks qits-release for nothing.
func TestJavaBumpDispatch_NothingIsOpenedWhenNothingIsOwed(t *testing.T) {
	e := newEstate(t)
	e.repo("current", catalog("cat-current"))
	rel := &scripted{mainOnly: bump.RequestOutcome{Outcome: "REQUESTED"}}
	now := noon
	opened, err := newDispatcher(e, rel, roomMB(16000), &now).Tick(context.Background())
	if err != nil || len(opened) != 0 || len(rel.opens) != 0 || len(rel.asks) != 0 {
		t.Fatalf("opened %v, opens %d asks %d, %v", opened, len(rel.opens), len(rel.asks), err)
	}
}

// TestJavaBumpDispatch_AnEndedRequestLeavesTheBumpToAMainOnlyRequest: a
// request that ended (a person's, withdrawn or finalized) holds nothing, so
// the tick opens a main-only request for the owed bump.
func TestJavaBumpDispatch_AnEndedRequestLeavesTheBumpToAMainOnlyRequest(t *testing.T) {
	for _, state := range []string{"WITHDRAWN", "FINALIZED", "OBSOLETE"} {
		t.Run(state, func(t *testing.T) {
			e := newEstate(t)
			e.owes("app", catalog("cat-app"))
			rel := &scripted{mainOnly: bump.RequestOutcome{Outcome: "REQUESTED"}, listings: map[string]bump.RequestListing{
				"cat-app": {Readable: true, Requests: []bump.ListedRequest{{ID: "persons", State: state}}},
			}}
			now := noon
			opened, err := newDispatcher(e, rel, roomMB(16000), &now).Tick(context.Background())
			if err != nil || len(opened) != 1 || len(rel.opens) != 1 || len(rel.asks) != 0 {
				t.Fatalf("opened %v, opens %d asks %d, %v", opened, len(rel.opens), len(rel.asks), err)
			}
		})
	}
}

// TestJavaBumpDispatch_RepositoryStatus: an undeclared repository is never
// dispatched and does not block its consumer; an unreachable one stands on
// its kept pins and is dispatched; one whose maintenance.yml is broken
// (CONFIG_ERROR) is not assessed at all.
func TestJavaBumpDispatch_RepositoryStatus(t *testing.T) {
	e := newEstate(t)
	e.owes("retired", status("UNDECLARED"))
	e.produces("retired", "retired-out")
	e.owes("app")
	e.behind("app", "retired-out")
	e.owes("gone", status("UNREACHABLE"))
	e.owes("broken", status("CONFIG_ERROR"))
	now := noon
	s := standing(t, newDispatcher(e, nil, roomMB(20000), &now))
	if got, want := reasons(s), map[string]string{"app": "READY", "gone": "READY"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("standing = %v, want %v", got, want)
	}
	picks := map[string]bool{}
	for _, p := range s.Picks {
		picks[p.Repository] = true
	}
	if !picks["app"] || !picks["gone"] || picks["retired"] || picks["broken"] {
		t.Fatalf("picks = %+v", s.Picks)
	}
}

// TestJavaBumpDispatch_Ordering ports the queue-order scenarios: how long a
// repository is owed beats when it was last reached, an unreached repository
// goes before a reached one whatever its name, and only main-only requests
// the dispatch opened count as reaching a repository (an ask onto an open
// request does not).
func TestJavaBumpDispatch_Ordering(t *testing.T) {
	t.Run("the repository owed longest goes first even when it was dispatched most recently", func(t *testing.T) {
		e := newEstate(t)
		e.owes("recent", owedSince(noon.Add(-72*time.Hour)))
		e.dispatched("recent", noon.Add(-time.Minute))
		e.owes("long-ago", owedSince(noon.Add(-time.Hour)))
		e.dispatched("long-ago", noon.Add(-100*time.Hour))
		now := noon
		if got := repoOrder(standing(t, newDispatcher(e, nil, roomMB(0), &now))); !reflect.DeepEqual(got, []string{"recent", "long-ago"}) {
			t.Fatalf("order = %v", got)
		}
	})
	t.Run("the repository reached longest ago goes first, and only main-only requests reach", func(t *testing.T) {
		e := newEstate(t)
		e.owes("a-reached")
		e.memo(store.UpsertReleaseRequestMemoParams{RequestID: "m-a", Repository: "a-reached", Opened: true,
			Purpose: ptr("MAIN_ONLY"), OpenedAt: ptrTime(noon.Add(-time.Hour))})
		e.owes("b-asked")
		e.memo(store.UpsertReleaseRequestMemoParams{RequestID: "m-b", Repository: "b-asked", Opened: false,
			Purpose: ptr("INLINE"), OpenedAt: ptrTime(noon.Add(-time.Minute))})
		e.owes("z-never")
		now := noon
		want := []string{"b-asked", "z-never", "a-reached"}
		if got := repoOrder(standing(t, newDispatcher(e, nil, roomMB(0), &now))); !reflect.DeepEqual(got, want) {
			t.Fatalf("order = %v, want %v", got, want)
		}
	})
	t.Run("an owed upstream goes before its consumer whatever the queue and the wait", func(t *testing.T) {
		e := newEstate(t)
		e.owes("app", owedSince(noon.Add(-100*time.Hour)))
		e.behind("app", "lib-out")
		e.owes("lib")
		e.produces("lib", "lib-out")
		now := noon
		s := standing(t, newDispatcher(e, nil, roomMB(20000), &now))
		if got := repoOrder(s); got[0] != "app" {
			t.Fatalf("order = %v", got)
		}
		if len(s.Picks) != 1 || s.Picks[0].Repository != "lib" || reasons(s)["app"] != "BLOCKED" {
			t.Fatalf("picks = %+v, standing = %v", s.Picks, reasons(s))
		}
	})
}

// TestJavaBumpDispatch_HeldStamps: a held repository is not stamped owed
// afresh, keeps a stamp it already had, and a repository owed nothing loses
// its stamp.
func TestJavaBumpDispatch_HeldStamps(t *testing.T) {
	e := newEstate(t)
	stamped := noon.Add(-5 * time.Hour)
	e.owes("held", catalog("cat-held"))
	e.owes("held-stamped", catalog("cat-stamped"), owedSince(stamped))
	e.repo("settled", owedSince(stamped))
	open := bump.RequestListing{Readable: true, Requests: []bump.ListedRequest{{ID: "open", State: "PENDING", Open: true}}}
	rel := &scripted{askAns: bump.RequestOutcome{Outcome: "RETRY"}, listings: map[string]bump.RequestListing{
		"cat-held": open, "cat-stamped": open,
	}}
	now := noon
	if _, err := newDispatcher(e, rel, roomMB(16000), &now).Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r := e.repository("held"); r.OwedSince != nil {
		t.Fatalf("held stamped afresh: %v", r.OwedSince)
	}
	if r := e.repository("held-stamped"); r.OwedSince == nil || !r.OwedSince.Equal(stamped) {
		t.Fatalf("held-stamped = %v, want %v", r.OwedSince, stamped)
	}
	if r := e.repository("settled"); r.OwedSince != nil {
		t.Fatalf("settled keeps %v", r.OwedSince)
	}
	if len(rel.opens) != 0 {
		t.Fatalf("a held repository was opened: %+v", rel.opens)
	}
}

// TestJavaBumpDispatch_AReofferIsStillHeldByAnOpenRequest: a re-offer mark
// does not lift the hold of an open request.
func TestJavaBumpDispatch_AReofferIsStillHeldByAnOpenRequest(t *testing.T) {
	e := newEstate(t)
	e.owes("app", catalog("cat-app"), reofferedAt(noon.Add(-time.Minute)))
	rel := &scripted{listings: map[string]bump.RequestListing{
		"cat-app": {Readable: true, Requests: []bump.ListedRequest{{ID: "open", State: "FOLDED", Open: true}}},
	}}
	now := noon
	if got := reasons(standing(t, newDispatcher(e, rel, roomMB(16000), &now))); got["app"] != "HELD" {
		t.Fatalf("standing = %v", got)
	}
}

// TestJavaBumpDispatch_TheStandingDoorShowsTheDecisionAndSendsNothing: the
// standing shows the decision and the owed set, and neither opens nor asks
// for a request nor stamps anything.
func TestJavaBumpDispatch_TheStandingDoorShowsTheDecisionAndSendsNothing(t *testing.T) {
	e := newEstate(t)
	e.owes("app", catalog("cat-app"))
	e.owes("held", catalog("cat-held"))
	rel := &scripted{mainOnly: bump.RequestOutcome{Outcome: "REQUESTED"}, askAns: bump.RequestOutcome{Outcome: "REQUESTED"},
		listings: map[string]bump.RequestListing{
			"cat-held": {Readable: true, Requests: []bump.ListedRequest{{ID: "open", State: "PENDING", Open: true}}},
		}}
	now := noon
	s := standing(t, newDispatcher(e, rel, roomMB(16000), &now))
	if s.Outcome != "DISPATCH" || s.Owed != 2 || s.Held != 1 || len(s.Picks) != 1 || s.Picks[0].Repository != "app" {
		t.Fatalf("standing = %+v", s)
	}
	if len(rel.opens) != 0 || len(rel.asks) != 0 {
		t.Fatalf("the standing sent opens %d asks %d", len(rel.opens), len(rel.asks))
	}
	if r := e.repository("app"); r.OwedSince != nil {
		t.Fatalf("the standing stamped %v", r.OwedSince)
	}
}

// withdraw records a withdrawal on a request's memo, as the
// maintenance-release-released consumer does (qits-4317).
func (e *estate) withdraw(id, reason string, at time.Time) {
	e.t.Helper()
	n, err := e.q.MarkReleaseRequestWithdrawn(context.Background(), store.MarkReleaseRequestWithdrawnParams{
		RequestID: id, WithdrawnAt: &at, WithdrawnReason: &reason, UpdatedAt: at})
	if err != nil || n != 1 {
		e.t.Fatalf("withdraw %s: %d rows, %v", id, n, err)
	}
}

// onlyOpened ticks and answers the one request it opened.
func onlyOpened(t *testing.T, d *bump.Dispatcher) string {
	t.Helper()
	opened, err := d.Tick(context.Background())
	if err != nil || len(opened) != 1 {
		t.Fatalf("opened %v, %v; want one", opened, err)
	}
	return opened[0]
}

// TestJavaBumpDispatch_Withdrawals ports BumpDispatchTest's withdrawal
// scenarios (qits-4317): only qits-release's empty-fold withdrawal holds the
// same pending set, and only for the nothing-found hold; any other withdrawal
// frees the repository on the next tick.
func TestJavaBumpDispatch_Withdrawals(t *testing.T) {
	cases := []struct {
		name   string
		reason string
		ago    time.Duration
		opens  int // requests opened by the second tick
	}{
		// The pre-run's own "nothing to write" reaches qits-release as an empty
		// fold, which qits-release withdraws with EmptyFoldDetail.
		{"aRequestItsPreRunWithdrewHoldsTheSamePendingSet", emptyFold, 0, 0},
		{"aRequestQitsReleaseWithdrewAsEmptyHoldsTheSamePendingSet", emptyFold, 0, 0},
		{"aWithdrawalYoungerThanTheNothingFoundHoldStillHolds", emptyFold, 5 * time.Hour, 0},
		{"aWithdrawalOlderThanTheNothingFoundHoldNoLongerHolds", emptyFold, 7 * time.Hour, 1},
		{"aRequestAPersonWithdrewFreesTheRepository", "Withdrawn by alice", 0, 1},
		// Go keeps no automation history of a qits-release request; a fold
		// that carried a bump is never withdrawn as empty, so its withdrawal
		// carries another reason and does not hold.
		{"aWithdrawalThatCarriedABumpDoesNotHoldTheRepository", "nothing to bump", 0, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEstate(t)
			e.owes("app", catalog("cat-app"))
			rel := &scripted{mainOnly: bump.RequestOutcome{Outcome: "REQUESTED"}, listings: map[string]bump.RequestListing{}}
			now := noon.Add(-8 * time.Hour)
			d := newDispatcher(e, rel, roomMB(16000), &now)
			id := onlyOpened(t, d)
			now = noon
			e.withdraw(id, c.reason, noon.Add(-c.ago))
			opened, err := d.Tick(context.Background())
			if err != nil || len(opened) != c.opens || len(rel.opens) != 1+c.opens {
				t.Fatalf("second tick opened %v (asks %d), %v; want %d", opened, len(rel.opens), err, c.opens)
			}
		})
	}
}

// fakeMain is main's head per repository, and the rescans it was asked for.
type fakeMain struct {
	heads   map[string]string
	err     error
	rescans []string
}

func (m *fakeMain) HeadSha(_ context.Context, _, repo, _ string) (string, error) {
	if m.err != nil {
		return "", m.err
	}
	return m.heads[repo], nil
}

func (m *fakeMain) Request(_ context.Context, scope, repo, trigger string) (string, error) {
	m.rescans = append(m.rescans, scope+" "+repo+" "+trigger)
	return "scan-" + repo, nil
}

func scannedAt(sha string) repoOpt { return func(p *store.UpsertRepositoryParams) { p.HeadSha = &sha } }

// TestJavaBumpDispatch_MainHead ports BumpDispatchTest's main-head scenarios
// (qits-3995, qits-4317): a request opens only on the commit the pins were
// read at.
func TestJavaBumpDispatch_MainHead(t *testing.T) {
	setup := func(t *testing.T, m *fakeMain) (*bump.Dispatcher, *scripted, *time.Time) {
		e := newEstate(t)
		e.owes("app", catalog("cat-app"), scannedAt("aa11"))
		rel := &scripted{mainOnly: bump.RequestOutcome{Outcome: "REQUESTED"}, listings: map[string]bump.RequestListing{}}
		now := noon
		d := newDispatcher(e, rel, roomMB(16000), &now)
		d.Main, d.Rescan = m, m
		return d, rel, &now
	}
	t.Run("aMainThatMovedPastThePinsOpensNothingAndIsScannedAgain", func(t *testing.T) {
		m := &fakeMain{heads: map[string]string{"app": "bb22"}}
		d, rel, now := setup(t, m)
		for i := 0; i < 2; i++ {
			if opened, err := d.Tick(context.Background()); err != nil || len(opened) != 0 {
				t.Fatalf("tick %d opened %v, %v", i, opened, err)
			}
		}
		if len(rel.opens) != 0 || !reflect.DeepEqual(m.rescans, []string{"INTERNAL app EVENT"}) {
			t.Fatalf("opens %d, rescans %v; want none and one rescan for the head", len(rel.opens), m.rescans)
		}
		// A scan can fail: past RescanAgain the same head is scanned once more.
		*now = noon.Add(bump.RescanAgain)
		_, _ = d.Tick(context.Background())
		if len(m.rescans) != 2 {
			t.Fatalf("rescans %v, want a second past RescanAgain", m.rescans)
		}
		// Main moved again: a new head is scanned at once.
		m.heads["app"] = "cc33"
		_, _ = d.Tick(context.Background())
		if len(m.rescans) != 3 || len(rel.opens) != 0 {
			t.Fatalf("rescans %v opens %d", m.rescans, len(rel.opens))
		}
	})
	t.Run("anUnreadableMainOpensNothing", func(t *testing.T) {
		for name, m := range map[string]*fakeMain{
			"error": {err: errors.New("githost: 503")},
			"empty": {heads: map[string]string{}},
		} {
			d, rel, _ := setup(t, m)
			if opened, err := d.Tick(context.Background()); err != nil || len(opened) != 0 || len(rel.opens) != 0 || len(m.rescans) != 0 {
				t.Fatalf("%s: opened %v opens %d rescans %v, %v", name, opened, len(rel.opens), m.rescans, err)
			}
		}
	})
	t.Run("aMainStillAtTheScannedCommitOpensTheRequest", func(t *testing.T) {
		m := &fakeMain{heads: map[string]string{"app": "aa11"}}
		d, rel, _ := setup(t, m)
		if opened, err := d.Tick(context.Background()); err != nil || len(opened) != 1 || len(rel.opens) != 1 || len(m.rescans) != 0 {
			t.Fatalf("opened %v opens %d rescans %v, %v", opened, len(rel.opens), m.rescans, err)
		}
	})
}

// RETIRED (qits-3382), recorded here for the port (qits-4317):
// BumpDispatchTest.aRepositoryOwedAReofferGoesBeforeAnOlderDispatchedOneAndItsMarkIsCleared
// and BumpDispatchTest.anEmbeddedSpasReleasePutsTheServiceThatEmbedsItFirst.
// Both set the re-offer mark through MaintenanceStore.markReofferOwed, whose
// only production writers (StrandedBumpReoffer and UpstreamReplan, the
// embedded-SPA hook of qits-1653) qits-3382 deleted from the Java service
// before it retired: qits-release's pre-run carries the bump on whichever
// request is open, so no bump is stranded to re-offer, and an embedded SPA's
// release is a pending gitlink ordered by owed_since like any other debt.
// The Go service has no writer either; the ordering and hold still honour a
// hand-set mark (TestStandingOrderAndExclusions, TestTickOpensMainOnlyRequests,
// TestJavaBumpDispatch_AReofferIsStillHeldByAnOpenRequest).
