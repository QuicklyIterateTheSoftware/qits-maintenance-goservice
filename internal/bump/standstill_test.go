package bump_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// issues is qits-projects, with what it refuses: internal/work/create.go (requireShortIssue, intake) and move.go
// (requireIssueMove) of qits-projects-goservice.
type issues struct {
	mu       sync.Mutex
	tries    int
	titles   []string // by id, from issue-1
	texts    []string
	projects []string
	resolved map[string]string
	fail     error
	hook     func() // runs while an issue is being filed
}

func (i *issues) OpenIssue(_ context.Context, project, title, text string) (string, error) {
	if i.hook != nil {
		i.hook()
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.tries++
	if i.fail != nil {
		return "", i.fail
	}
	switch {
	case strings.TrimSpace(title) == "":
		return "", errors.New("projects create issue HTTP 400: title is required")
	case utf8.RuneCountInString(text) > 280:
		return "", errors.New("projects create issue HTTP 400: An issue's description holds at most 280 characters. Put the analysis on the related work item.")
	}
	i.projects, i.titles, i.texts = append(i.projects, project), append(i.titles, title), append(i.texts, text)
	return fmt.Sprintf("issue-%d", len(i.titles)), nil
}

func (i *issues) FindOpenIssue(_ context.Context, start string) (string, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.fail != nil {
		return "", i.fail
	}
	for n, title := range i.titles {
		id := fmt.Sprintf("issue-%d", n+1)
		if _, closed := i.resolved[id]; !closed && strings.HasPrefix(title, start) {
			return id, nil
		}
	}
	return "", nil
}

func (i *issues) ResolveIssue(_ context.Context, id, reason string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.fail != nil {
		return i.fail
	}
	if strings.TrimSpace(reason) == "" || strings.ContainsAny(strings.TrimSpace(reason), "\n\r") {
		return errors.New("projects resolve issue HTTP 400: Moving an issue to RESOLVED needs a one-line reason.")
	}
	if i.resolved == nil {
		i.resolved = map[string]string{}
	}
	i.resolved[id] = reason
	return nil
}

// want checks how many issues were filed and resolved.
func (i *issues) want(t *testing.T, when string, filed, resolved int) {
	t.Helper()
	if len(i.titles) != filed || len(i.resolved) != resolved {
		t.Fatalf("%s: %d issue(s) filed and %d resolved, want %d and %d: %q %v", when, len(i.titles), len(i.resolved), filed, resolved, i.titles, i.resolved)
	}
}

// pass ticks every minute until so much time has passed.
func pass(t *testing.T, d *bump.Dispatcher, now *time.Time, by time.Duration) {
	t.Helper()
	for end := now.Add(by); ; *now = now.Add(time.Minute) {
		if _, err := d.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !now.Before(end) {
			return
		}
	}
}

func watching(e *estate, rel bump.ReleaseClient, room bump.CIRoomReader, now *time.Time, i *issues) *bump.Dispatcher {
	d := newDispatcher(e, rel, room, now)
	d.Issues = i
	return d
}

func takes() *scripted {
	return &scripted{mainOnly: bump.RequestOutcome{Outcome: "REQUESTED"}, askAns: bump.RequestOutcome{Outcome: "REQUESTED"}, listings: map[string]bump.RequestListing{}}
}

func (e *estate) finalized(repo string, at time.Time) {
	e.t.Helper()
	if err := e.q.UpsertFinalizedRelease(context.Background(), store.UpsertFinalizedReleaseParams{
		ID: uuid.NewString(), Repository: repo, Version: at.Format("2006.0102.150405"), FinalizedAt: at}); err != nil {
		e.t.Fatal(err)
	}
}

var (
	silent      = fixedRoom{Error: "qits-release answered 503"}
	maintenance = fixedRoom{Readable: true, Targets: []bump.TargetInfo{{Name: "laptop", Reason: "MAINTENANCE"}, {Name: "workstation", Reason: "MAINTENANCE"}, {Name: "main", Reason: "NOT_OFFERED"}}}
)

// After 2 hours one issue says what waits, why, since when and where to look, also when the service was
// restarted meanwhile. It resolves itself when bumps open again (qits-5844).
func TestAStandstillIsToldOfAndSettled(t *testing.T) {
	e := newEstate(t)
	for _, r := range []string{"r1", "r2", "r3"} {
		e.owes(r, catalog("cat-"+r))
	}
	now, i, rel := noon, &issues{}, takes()
	pass(t, watching(e, rel, silent, &now, i), &now, time.Hour)
	d := watching(e, rel, silent, &now, i) // restarted
	pass(t, d, &now, 59*time.Minute)
	i.want(t, "after 1:59", 0, 0)
	pass(t, d, &now, 7*time.Minute)
	i.want(t, "after 2:06", 1, 0)
	if i.projects[0] != "qits" || i.titles[0] != "Automatic dependency updates have waited since 2026-12-20 12:00 UTC and do not start" {
		t.Fatalf("filed in %s: %s", i.projects[0], i.titles[0])
	}
	if want := "Automatic dependency updates of r1 and 2 more repositories have not started since 2026-12-20 12:00 UTC. " +
		"Why: qits-release does not say which nodes have room (qits-release answered 503). " +
		"Look with `qits maintenance bumps`. This issue resolves itself."; i.texts[0] != want {
		t.Fatalf("text = %s", i.texts[0])
	}
	pass(t, d, &now, time.Hour)
	d = watching(e, rel, silent, &now, i)
	pass(t, d, &now, time.Hour)
	i.want(t, "after two more hours and a restart", 1, 0)

	d.CIRoom = roomMB(16000)
	pass(t, d, &now, 0)
	if len(rel.opens) != 3 {
		t.Fatalf("opened %d, want 3", len(rel.opens))
	}
	i.want(t, "once they opened", 1, 1)
	if why := i.resolved["issue-1"]; why != "Automatic dependency updates start again." {
		t.Fatalf("resolved with %q", why)
	}
}

// The process that filed the issue may be gone when it is over.
func TestTheIssueOfAProcessBeforeIsResolved(t *testing.T) {
	e := newEstate(t)
	now := noon
	i := &issues{titles: []string{"Something else", "Automatic dependency updates have waited since 2026-12-20 08:00 UTC and do not start"}}
	pass(t, watching(e, takes(), roomMB(16000), &now, i), &now, time.Minute)
	if len(i.resolved) != 1 || i.resolved["issue-2"] != "No automatic dependency update waits any more." {
		t.Fatalf("resolved %v", i.resolved)
	}
}

// Two processes run side by side in a deploy.
func TestTwoProcessesFileOneIssue(t *testing.T) {
	e := newEstate(t)
	e.owes("app", catalog("cat-app"), owedSince(noon.Add(-3*time.Hour)))
	i := &issues{}
	now, other := noon, noon
	one, two := watching(e, takes(), silent, &now, i), watching(e, takes(), silent, &other, i)
	pass(t, one, &now, 4*time.Minute)
	pass(t, two, &other, 4*time.Minute)
	i.want(t, "before", 0, 0)
	hooked := 0
	i.hook = func() { // while the first one files it
		if hooked++; hooked == 1 {
			pass(t, two, &other, 2*time.Minute)
		}
	}
	pass(t, one, &now, 2*time.Minute)
	if hooked != 1 {
		t.Fatalf("filed %d times", hooked)
	}
	pass(t, two, &other, 10*time.Minute)
	i.want(t, "after both", 1, 0)
	one.CIRoom = roomMB(16000)
	two.CIRoom = roomMB(16000)
	pass(t, one, &now, time.Minute)
	pass(t, two, &other, time.Minute)
	i.want(t, "after both opened", 1, 1)
}

// qits-projects may be away at both ends, and an issue that somebody closed is not filed again.
func TestTheIssueIsTriedAgain(t *testing.T) {
	e := newEstate(t)
	e.owes("app", catalog("cat-app"), owedSince(noon.Add(-3*time.Hour)))
	now, i := noon, &issues{fail: errors.New("qits-projects answered 503")}
	d := watching(e, takes(), silent, &now, i)
	pass(t, d, &now, 10*time.Minute)
	i.want(t, "while it is away", 0, 0)
	i.fail = nil
	pass(t, d, &now, 3*time.Minute)
	i.want(t, "once it is back", 1, 0)

	i.fail = errors.New("qits-projects answered 503")
	d.CIRoom = roomMB(16000)
	pass(t, d, &now, 5*time.Minute)
	i.want(t, "while it is away again", 1, 0)
	i.fail = nil
	pass(t, d, &now, 3*time.Minute)
	i.want(t, "at the end", 1, 1)

	e.owes("other", catalog("cat-other"))
	d.CIRoom = silent
	pass(t, d, &now, 3*time.Hour)
	i.want(t, "a second standstill", 2, 1)
	i.resolved["issue-2"] = "closed by somebody"
	pass(t, d, &now, time.Hour)
	i.want(t, "closed by somebody", 2, 2)
}

// A maintenance of all nodes was asked for: it is told of only when it seems forgotten, and what waits after it
// has 2 hours to open.
func TestAMaintenanceOfAllNodesIsNoStandstillAtOnce(t *testing.T) {
	e := newEstate(t)
	e.owes("app", catalog("cat-app"))
	now, i := noon, &issues{}
	d := watching(e, takes(), maintenance, &now, i)
	pass(t, d, &now, 5*time.Hour)
	d.CIRoom = roomMB(0)
	pass(t, d, &now, time.Hour+50*time.Minute)
	i.want(t, "within 2 hours after it", 0, 0)
	pass(t, d, &now, 20*time.Minute)
	i.want(t, "2 hours after it", 1, 0)

	now, i = noon, &issues{}
	d = watching(e, takes(), maintenance, &now, i)
	pass(t, d, &now, 11*time.Hour+59*time.Minute)
	i.want(t, "after 11:59 of maintenance", 0, 0)
	pass(t, d, &now, 10*time.Minute)
	i.want(t, "after 12:09 of maintenance", 1, 0)
	if want := "Why: no node takes a release (laptop is in maintenance, workstation is in maintenance, main has no memory set aside for releases)."; !strings.Contains(i.texts[0], want) {
		t.Fatalf("text = %s", i.texts[0])
	}

	// One node that is away was not asked for.
	now, i = noon, &issues{}
	d = watching(e, takes(), fixedRoom{Readable: true, Targets: []bump.TargetInfo{{Name: "laptop", Reason: "MAINTENANCE"}, {Name: "ws-proof", Reason: "AWAY"}}}, &now, i)
	pass(t, d, &now, 2*time.Hour+6*time.Minute)
	i.want(t, "with one node away", 1, 0)
}

// What waits on purpose, or is on its way, is no standstill, however long owed_since is ago.
func TestWhatIsNoStandstill(t *testing.T) {
	long := owedSince(noon.Add(-100 * time.Hour))
	open := bump.RequestListing{Readable: true, Requests: []bump.ListedRequest{{ID: "r1", Open: true, Placed: true}}}
	for _, c := range []struct {
		name string
		room fixedRoom
		seed func(*estate, *scripted, *bump.Dispatcher)
	}{
		{"nothing is owed", silent, func(*estate, *scripted, *bump.Dispatcher) {}},
		{"the next release takes the pact states", silent, func(e *estate, _ *scripted, _ *bump.Dispatcher) {
			e.repo("app", catalog("cat-app"), long)
			e.behind("app", "qits-ci-golden-masters")
		}},
		{"a release carries it, and one waits for that", silent, func(e *estate, r *scripted, _ *bump.Dispatcher) {
			e.owes("lib", catalog("cat-lib"), long)
			e.produces("lib", "lib-out")
			e.owes("app", catalog("cat-app"), long)
			e.behind("app", "lib-out")
			r.listings["cat-lib"] = open
		}},
		{"its last release ended an hour ago", roomMB(0), func(e *estate, _ *scripted, _ *bump.Dispatcher) {
			e.owes("app", catalog("cat-app"), long)
			e.finalized("app", noon.Add(-time.Hour))
		}},
		{"its last request was withdrawn an hour ago", roomMB(0), func(e *estate, _ *scripted, _ *bump.Dispatcher) {
			e.owes("app", catalog("cat-app"), long)
			e.memo(store.UpsertReleaseRequestMemoParams{RequestID: "m1", Repository: "app", Purpose: ptr("INLINE"),
				UpdatedAt: noon.Add(-9 * time.Hour), WithdrawnAt: ptrTime(noon.Add(-time.Hour)), WithdrawnReason: ptr("Withdrawn by alice")})
		}},
		{"it waited for an upstream that was released an hour ago", fixedRoom{Readable: true, Targets: roomMB(4000).Targets}, func(e *estate, r *scripted, _ *bump.Dispatcher) {
			e.repo("lib", catalog("cat-lib"))
			e.produces("lib", "lib-out")
			e.memo(store.UpsertReleaseRequestMemoParams{RequestID: "m1", Repository: "lib", Purpose: ptr("INLINE"), UpdatedAt: noon.Add(-9 * time.Hour)})
			e.finalized("lib", noon.Add(-time.Hour))
			e.repo("app", catalog("cat-app"), long)
			e.behind("app", "lib-out")
			r.mainOnly = bump.RequestOutcome{Outcome: "RETRY", Message: "HTTP 503"}
		}},
		{"the queue is long, but it moves", roomMB(0), func(e *estate, _ *scripted, _ *bump.Dispatcher) {
			e.owes("app", catalog("cat-app"), long)
			e.dispatched("another", noon.Add(-time.Hour))
		}},
		{"quiet hours", roomMB(16000), func(e *estate, _ *scripted, d *bump.Dispatcher) {
			e.owes("app", catalog("cat-app"), owedSince(noon.Add(-3*time.Hour)))
			d.Cfg.BumpQuietHours = "11:00-13:00"
		}},
		{"switched off", roomMB(16000), func(e *estate, _ *scripted, d *bump.Dispatcher) {
			e.owes("app", catalog("cat-app"), long)
			d.Cfg.BumpInternalAuto = false
		}},
		{"a passing state", silent, func(e *estate, _ *scripted, d *bump.Dispatcher) {
			e.owes("app", catalog("cat-app"), long)
			n := 0
			d.CIRoom = roomFunc(func() bump.CIRoomReading {
				if n++; n%4 == 0 {
					return bump.CIRoomReading(roomMB(16000))
				}
				return bump.CIRoomReading(silent)
			})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEstate(t)
			now, i, rel := noon, &issues{}, takes()
			d := watching(e, rel, c.room, &now, i)
			c.seed(e, rel, d)
			pass(t, d, &now, 30*time.Minute)
			i.want(t, "after 30 minutes", 0, 0)
		})
	}
}

type roomFunc func() bump.CIRoomReading

func (f roomFunc) ReadCIRoom(context.Context) bump.CIRoomReading { return f() }

// Each cause is told of in words.
func TestWhyBumpsStandStill(t *testing.T) {
	long := owedSince(noon.Add(-3 * time.Hour))
	for _, c := range []struct {
		name string
		room fixedRoom
		seed func(*estate, *scripted)
		want []string
	}{
		{"the nodes are full", roomMB(0), func(e *estate, _ *scripted) { e.owes("app", catalog("cat-app"), long) },
			[]string{"updates of app have not started since 2026-12-20 09:00 UTC. Why: no node has a place free for them (releases running: 1)."}},
		{"no node is known", fixedRoom{Readable: true}, func(e *estate, _ *scripted) { e.owes("app", catalog("cat-app"), long) },
			[]string{"Why: qits-release knows no node."}},
		{"the nodes are away", fixedRoom{Readable: true, Targets: []bump.TargetInfo{{Name: "a", Reason: "AWAY"}, {Name: "b", Reason: "QUARANTINED"}, {Name: "c", Reason: "UNKNOWN"}, {Name: "d", Reason: "NEW"}}},
			func(e *estate, _ *scripted) { e.owes("app", catalog("cat-app"), long) },
			[]string{"Why: no node takes a release (a is away, b is in quarantine, c does not report its load, d does not take any (NEW))."}},
		{"qits-release answers nothing at all", silent, func(e *estate, r *scripted) {
			e.owes("app", catalog("cat-app"), long)
			r.listings["cat-app"] = bump.RequestListing{}
		}, []string{"qits-release answered 503"}},
		{"only the requests cannot be read", roomMB(16000), func(e *estate, r *scripted) {
			e.owes("app", catalog("cat-app"), long)
			r.listings["cat-app"] = bump.RequestListing{}
		}, []string{"Why: qits-release does not say if it has a release open."}},
		{"one is refused while others open", roomMB(16000), func(e *estate, r *scripted) {
			e.owes("app", catalog("cat-app"), long)
			r.mainOnly = bump.RequestOutcome{Outcome: "REFUSED", Message: "HTTP 400: no\nsuch branch"}
			e.dispatched("another", noon)
		}, []string{"updates of app have", "Why: qits-release refused its request (HTTP 400: no such branch)."}},
		{"one is not taken, and the next waits for it", roomMB(16000), func(e *estate, r *scripted) {
			e.owes("lib", catalog("cat-lib"), long)
			e.produces("lib", "lib-out")
			e.owes("app", catalog("cat-app"), owedSince(noon.Add(-4*time.Hour)))
			e.behind("app", "lib-out")
			r.mainOnly = bump.RequestOutcome{Outcome: "RETRY", Message: "HTTP 502"}
		}, []string{"updates of lib and 1 more repository have", "Why: for the first, qits-release did not take its request (HTTP 502)."}},
		{"it is in no catalogue", roomMB(16000), func(e *estate, _ *scripted) { e.owes("app", long) },
			[]string{"Why: its id in qits-githost is not known."}},
		{"many", roomMB(0), func(e *estate, _ *scripted) {
			for n := range 7 {
				e.owes(fmt.Sprintf("r%d", n), catalog(fmt.Sprintf("cat-%d", n)), long)
			}
		}, []string{"updates of r0 and 6 more repositories have"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEstate(t)
			now, i, rel := noon, &issues{}, takes()
			c.seed(e, rel)
			pass(t, watching(e, rel, c.room, &now, i), &now, 10*time.Minute)
			i.want(t, "after 10 minutes", 1, 0)
			t.Logf("%d: %s", utf8.RuneCountInString(i.texts[0]), i.texts[0])
			for _, want := range append(c.want, "Look with `qits maintenance bumps`. This issue resolves itself.") {
				if !strings.Contains(i.texts[0], want) {
					t.Errorf("the text lacks %q:\n%s", want, i.texts[0])
				}
			}
		})
	}
}

// A bump whose request may still be open is not told of after 2 hours when qits-release goes silent.
func TestARequestThatMayBeOpen(t *testing.T) {
	e := newEstate(t)
	e.owes("app", catalog("cat-app"), owedSince(noon.Add(-10*time.Hour)))
	e.memo(store.UpsertReleaseRequestMemoParams{RequestID: "m1", Repository: "app", Purpose: ptr("INLINE"), UpdatedAt: noon.Add(-9 * time.Hour)})
	now, i, rel := noon, &issues{}, takes()
	rel.listings["cat-app"] = bump.RequestListing{}
	d := watching(e, rel, silent, &now, i)
	pass(t, d, &now, 2*time.Hour+50*time.Minute)
	i.want(t, "11:50 after the request", 0, 0)
	pass(t, d, &now, 20*time.Minute)
	i.want(t, "12:10 after the request", 1, 0)
}

// The log has a reason once, however often it is found and whatever its detail is (qits-5844).
func TestAReasonIsLoggedOnce(t *testing.T) {
	e := newEstate(t)
	e.owes("app", catalog("cat-app"))
	now, rel := noon, takes()
	rel.mainOnly = bump.RequestOutcome{Outcome: "RETRY", Message: "HTTP 503"}
	port := 40000
	d := newDispatcher(e, rel, roomFunc(func() bump.CIRoomReading {
		port++
		return bump.CIRoomReading{Error: fmt.Sprintf("qits-release unreachable: read tcp 10.0.0.1:%d: reset", port)}
	}), &now)
	var log bytes.Buffer
	d.Log = slog.New(slog.NewTextHandler(&log, nil))
	lines := func(when string, want ...string) {
		t.Helper()
		pass(t, d, &now, 5*time.Minute)
		got := strings.Split(strings.TrimSpace(log.String()), "\n")
		log.Reset()
		if len(got) != len(want) {
			t.Fatalf("%s: %d lines, want %d:\n%s", when, len(got), len(want), strings.Join(got, "\n"))
		}
		for n := range want {
			if !strings.Contains(got[n], want[n]) {
				t.Errorf("%s: %s, want %q", when, got[n], want[n])
			}
		}
	}
	lines("unreachable", "qits-release unreachable")
	d.CIRoom = silent
	lines("503", "qits-release answered 503")
	d.CIRoom = maintenance
	lines("maintenance", "laptop: MAINTENANCE")
	d.CIRoom = roomMB(0)
	lines("full", "outcome=CI_BUSY")
	d.CIRoom = roomMB(16000)
	lines("not taken", "nothing holds up the dependency bumps any more", "did not take its request (HTTP 503)")
	rel.mainOnly.Outcome = "REQUESTED"
	lines("opened", "opened main-only bump release request", "outcome=WAITING_ON_RELEASES")
}

// mixed is a qits-release that answers for one repository in another way than for the others.
type mixed struct {
	*scripted
	stuck string
	out   *bump.RequestOutcome
}

func (m *mixed) RequestMainOnly(ctx context.Context, id, branch string, changes []pending.Change) bump.RequestOutcome {
	if id == m.stuck && m.out != nil {
		return *m.out
	}
	return m.scripted.RequestMainOnly(ctx, id, branch, changes)
}

// busy is room that comes and goes: so many ticks each way, 0 for room all the time.
func busy(every int) roomFunc {
	n := 0
	return func() bump.CIRoomReading {
		if n++; every > 0 && (n/every)%2 == 1 {
			return bump.CIRoomReading(roomMB(0))
		}
		return bump.CIRoomReading(roomMB(16000))
	}
}

// among ticks for so many hours, and each hour another repository has a bump that opens.
func among(t *testing.T, e *estate, d *bump.Dispatcher, now *time.Time, hours int) {
	t.Helper()
	for range hours {
		name := "o" + now.Format("021504")
		e.owes(name, catalog("cat-"+name))
		pass(t, d, now, 59*time.Minute)
		*now = now.Add(time.Minute)
	}
}

// One repository that stands still while others open has one issue, however the room on the nodes changes, until
// it opens itself.
func TestOneIsStuckAmongOthers(t *testing.T) {
	for _, outcome := range []string{"RETRY", "REFUSED", "UNREAD"} {
		for _, every := range []int{0, 3, 20} {
			t.Run(fmt.Sprintf("%s-%d", outcome, every), func(t *testing.T) {
				e := newEstate(t)
				e.owes("stuck", catalog("cat-stuck"), owedSince(noon.Add(-3*time.Hour)))
				now, i := noon, &issues{}
				rel := &mixed{scripted: takes(), stuck: "cat-stuck"}
				if outcome == "UNREAD" {
					rel.listings["cat-stuck"] = bump.RequestListing{}
				} else {
					rel.out = &bump.RequestOutcome{Outcome: outcome, Message: "HTTP 500"}
				}
				d := watching(e, rel, busy(every), &now, i)
				among(t, e, d, &now, 12)
				i.want(t, "after 12 hours", 1, 0)
				if !strings.HasPrefix(i.texts[0], "Automatic dependency updates of stuck have not started since 2026-12-20 09:00 UTC. Why: qits-release ") {
					t.Errorf("text = %s", i.texts[0])
				}
				d = watching(e, rel, busy(every), &now, i) // restarted
				among(t, e, d, &now, 12)
				i.want(t, "after a restart and 12 more hours", 1, 0)

				rel.out = nil
				rel.listings["cat-stuck"] = bump.RequestListing{Readable: true}
				d.Cfg.BumpRefusalTTL = time.Minute
				among(t, e, d, &now, 1)
				i.want(t, "once it opened", 1, 1)
			})
		}
	}
}

// A bump that is not taken for some minutes, after it waited in a long queue that moves, does not stand still.
func TestAShortFailureAfterALongQueue(t *testing.T) {
	for _, c := range []struct {
		name string
		fail func(*mixed)
	}{
		{"not taken", func(m *mixed) { m.out = &bump.RequestOutcome{Outcome: "RETRY", Message: "HTTP 503"} }},
		{"unread", func(m *mixed) { m.listings["cat-app"] = bump.RequestListing{} }},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEstate(t)
			e.owes("app", catalog("cat-app"), owedSince(noon.Add(-11*time.Hour)))
			e.dispatched("another", noon.Add(-time.Minute))
			now, i := noon, &issues{}
			rel := &mixed{scripted: takes(), stuck: "cat-app"}
			c.fail(rel)
			d := watching(e, rel, roomMB(16000), &now, i)
			pass(t, d, &now, 20*time.Minute)
			// A maintenance that begins then was asked for.
			d.CIRoom = maintenance
			pass(t, d, &now, 10*time.Hour)
			rel.listings["cat-app"] = bump.RequestListing{Readable: true}
			d.CIRoom = roomMB(16000)
			pass(t, d, &now, 30*time.Minute)
			i.want(t, "at the end", 0, 0)
		})
	}
}

// A queue in which a bump opens now and then has no issue while the pauses are short, and one when they are long.
func TestASlowQueueHasOneIssue(t *testing.T) {
	for gap, filed := range map[int]int{90: 0, 150: 1} {
		t.Run(fmt.Sprint(gap), func(t *testing.T) {
			e := newEstate(t)
			for n := range 10 {
				e.owes(fmt.Sprintf("r%02d", n), catalog(fmt.Sprintf("cat-%d", n)))
			}
			now, i, n := noon, &issues{}, 0
			d := watching(e, takes(), roomFunc(func() bump.CIRoomReading {
				if n++; n%gap == 0 {
					return bump.CIRoomReading(roomMB(4000))
				}
				return bump.CIRoomReading(roomMB(0))
			}), &now, i)
			pass(t, d, &now, 14*time.Hour)
			i.want(t, "while it is slow", filed, 0)
			d = watching(e, takes(), roomMB(0), &now, i) // restarted
			pass(t, d, &now, 10*time.Minute)
			i.want(t, "after a restart", filed, 0)
			d.CIRoom = roomMB(16000)
			pass(t, d, &now, 5*time.Minute)
			i.want(t, "once all opened", filed, filed)
		})
	}
}

// Bumps that open steadily for 4 hours after a standstill settle it, though some of that time still wait.
func TestAQueueThatMovesAgainIsSettled(t *testing.T) {
	e := newEstate(t)
	for n := range 12 {
		e.owes(fmt.Sprintf("r%02d", n), catalog(fmt.Sprintf("cat-%d", n)))
	}
	now, i, n := noon, &issues{}, 0
	d := watching(e, takes(), silent, &now, i)
	pass(t, d, &now, 3*time.Hour)
	i.want(t, "after 3 hours", 1, 0)
	d.CIRoom = roomFunc(func() bump.CIRoomReading {
		if n++; n%60 == 1 {
			return bump.CIRoomReading(roomMB(4000))
		}
		return bump.CIRoomReading(roomMB(0))
	})
	pass(t, d, &now, 3*time.Hour)
	i.want(t, "3 hours after it", 1, 0)
	pass(t, d, &now, time.Hour+10*time.Minute)
	i.want(t, "4 hours after it", 1, 1)
}

// The same refusal is in the log once, however often filing is tried.
func TestARefusedIssueIsLoggedOnce(t *testing.T) {
	e := newEstate(t)
	e.owes("app", catalog("cat-app"), owedSince(noon.Add(-3*time.Hour)))
	now, i := noon, &issues{fail: errors.New("projects create issue HTTP 400: no")}
	d := watching(e, takes(), silent, &now, i)
	var log bytes.Buffer
	d.Log = slog.New(slog.NewTextHandler(&log, nil))
	pass(t, d, &now, time.Hour)
	i.fail = errors.New("projects create issue HTTP 403: not you")
	pass(t, d, &now, time.Hour)
	if n := strings.Count(log.String(), "no issue could be filed"); n != 2 ||
		!strings.Contains(log.String(), "HTTP 400: no") || !strings.Contains(log.String(), "HTTP 403: not you") {
		t.Fatalf("%d lines:\n%s", n, log.String())
	}
	i.fail = nil
	pass(t, d, &now, 3*time.Minute)
	i.want(t, "once it is taken", 1, 0)
}

// With the longest names and messages an issue is filed too.
func TestTheLongestIssueIsTaken(t *testing.T) {
	long := owedSince(noon.Add(-3 * time.Hour))
	name := strings.Repeat("very-long-", 9)
	words := strings.Repeat("ünknown wörds ", 60)
	var closed []bump.TargetInfo
	for n := range 30 {
		closed = append(closed, bump.TargetInfo{Name: fmt.Sprintf("node-with-a-long-name-%d", n), Reason: "NOT_OFFERED"})
	}
	for _, c := range []struct {
		name string
		room fixedRoom
		out  bump.RequestOutcome
	}{
		{"silent", fixedRoom{Error: "qits-release unreachable: " + words}, bump.RequestOutcome{}},
		{"closed", fixedRoom{Readable: true, Targets: closed}, bump.RequestOutcome{}},
		{"full", roomMB(0), bump.RequestOutcome{}},
		{"not taken", roomMB(800000), bump.RequestOutcome{Outcome: "RETRY", Message: words}},
		{"refused", roomMB(800000), bump.RequestOutcome{Outcome: "REFUSED", Message: words}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEstate(t)
			for n := range 101 {
				e.owes(fmt.Sprintf("%s%d", name, n), catalog(fmt.Sprintf("cat-%d", n)), long)
			}
			now, i, rel := noon, &issues{}, takes()
			rel.mainOnly = c.out
			pass(t, watching(e, rel, c.room, &now, i), &now, 6*time.Minute)
			i.want(t, "after 6 minutes", 1, 0)
			t.Logf("%d: %s", utf8.RuneCountInString(i.texts[0]), i.texts[0])
			if !strings.Contains(i.texts[0], " and 100 more repositories have") || !strings.HasSuffix(i.texts[0], "). Look with `qits maintenance bumps`. This issue resolves itself.") {
				t.Errorf("text = %s", i.texts[0])
			}
		})
	}
}

// A finalized MAIN_ONLY memo whose main branch is never rescanned stops holding
// the bump after 24 hours so a missed scan does not hide it forever (qits-5886).
func TestStaleMainOnlyMemoStopsHidingBump(t *testing.T) {
	e := newEstate(t)
	e.owes("app", catalog("cat-app"), owedSince(noon.Add(-2*time.Hour)))
	e.memo(store.UpsertReleaseRequestMemoParams{
		RequestID: "m1", Repository: "app", Opened: true, Purpose: ptr("MAIN_ONLY"),
		Changes: ptr(changesJSON(t, "app")), OpenedAt: ptrTime(noon), UpdatedAt: noon,
	})
	e.finalized("app", noon.Add(10*time.Minute))
	now, i, rel := noon, &issues{}, takes()
	rel.mainOnly = bump.RequestOutcome{Outcome: "RETRY", Message: "HTTP 503"}
	d := watching(e, rel, roomMB(16000), &now, i)

	// While under 24h, the memo holds the bump and nothing is tried or filed.
	pass(t, d, &now, 23*time.Hour+50*time.Minute)
	i.want(t, "before 24h", 0, 0)
	if len(rel.opens) != 0 {
		t.Fatalf("opened %d times before 24h, want 0", len(rel.opens))
	}

	// Past 24h, the stale memo stops holding: the dispatcher tries to open (and
	// surfaces as stuck when it still cannot open).
	pass(t, d, &now, 2*time.Hour+20*time.Minute)
	i.want(t, "after 24h and stuck", 1, 0)
	if len(rel.opens) == 0 {
		t.Fatal("expected dispatcher to retry after 24h")
	}
}

// When the repositories that first stood still leave the queue (e.g. carried by
// someone else's release) while other repositories are still due in the same
// standstill, the existing issue stays open instead of settling and filing a
// second issue (qits-5886).
func TestStandstillKeepsOneIssueWhenFirstBumpsLeave(t *testing.T) {
	e := newEstate(t)
	e.owes("r1", catalog("cat-r1"))
	e.owes("r2", catalog("cat-r2"))
	now, i, rel := noon, &issues{}, takes()
	d := watching(e, rel, silent, &now, i)

	// r1 and r2 trigger the standstill issue.
	pass(t, d, &now, 2*time.Hour+10*time.Minute)
	i.want(t, "initial standstill", 1, 0)

	// r3 and r4 become owed and also wait past the alarm.
	e.owes("r3", catalog("cat-r3"))
	e.owes("r4", catalog("cat-r4"))
	pass(t, d, &now, 2*time.Hour+10*time.Minute)
	i.want(t, "more repos join", 1, 0)

	// Someone opens release requests for r1 and r2, so every repo in the original
	// d.still.about leaves waits while r3 and r4 remain due.
	open := bump.RequestListing{Readable: true, Requests: []bump.ListedRequest{{ID: "other", Open: true, Placed: true}}}
	rel.listings["cat-r1"] = open
	rel.listings["cat-r2"] = open
	pass(t, d, &now, 30*time.Minute)
	i.want(t, "first repos carried away while r3 and r4 still due", 1, 0)

	// Once room returns and r3, r4 open, the single issue settles.
	d.CIRoom = roomMB(16000)
	pass(t, d, &now, 5*time.Minute)
	i.want(t, "after r3 and r4 open", 1, 1)
}

// A dependency ring whose members all wait on an external HELD release files no
// standstill issue, whereas one whose external blockers are in waits (READY or
// UNREAD) still does (qits-5886).
func TestCycleWaitingOnHeldReleaseFilesNoIssue(t *testing.T) {
	long := owedSince(noon.Add(-3 * time.Hour))
	open := bump.RequestListing{Readable: true, Requests: []bump.ListedRequest{{ID: "h-open", Open: true, Placed: true}}}

	t.Run("ring waiting on held release", func(t *testing.T) {
		e := newEstate(t)
		e.owes("h", catalog("cat-h"), long)
		e.produces("h", "h-out")
		e.owes("a", catalog("cat-a"), long)
		e.produces("a", "a-out")
		e.owes("b", catalog("cat-b"), long)
		e.produces("b", "b-out")
		e.behind("a", "b-out")
		e.behind("a", "h-out")
		e.behind("b", "a-out")
		e.behind("b", "h-out")

		now, i, rel := noon, &issues{}, takes()
		rel.listings["cat-h"] = open
		d := watching(e, rel, roomMB(16000), &now, i)
		pass(t, d, &now, 5*time.Hour)
		i.want(t, "ring waiting on held h", 0, 0)
	})

	t.Run("ring waiting on unread release", func(t *testing.T) {
		e := newEstate(t)
		e.owes("u", catalog("cat-u"), long)
		e.produces("u", "u-out")
		e.owes("a", catalog("cat-a"), long)
		e.produces("a", "a-out")
		e.owes("b", catalog("cat-b"), long)
		e.produces("b", "b-out")
		e.behind("a", "b-out")
		e.behind("a", "u-out")
		e.behind("b", "a-out")
		e.behind("b", "u-out")

		now, i, rel := noon, &issues{}, takes()
		rel.listings["cat-u"] = bump.RequestListing{}
		d := watching(e, rel, roomMB(16000), &now, i)
		pass(t, d, &now, 3*time.Hour)
		i.want(t, "ring waiting on unread u", 1, 0)
		if !strings.Contains(i.texts[0], "and 2 more repositories") {
			t.Errorf("expected ring members included in issue count, got: %s", i.texts[0])
		}
	})

	t.Run("ring waiting on ready release when CI is busy", func(t *testing.T) {
		e := newEstate(t)
		e.owes("r", catalog("cat-r"), long)
		e.produces("r", "r-out")
		e.owes("a", catalog("cat-a"), long)
		e.produces("a", "a-out")
		e.owes("b", catalog("cat-b"), long)
		e.produces("b", "b-out")
		e.behind("a", "b-out")
		e.behind("a", "r-out")
		e.behind("b", "a-out")
		e.behind("b", "r-out")

		now, i, rel := noon, &issues{}, takes()
		d := watching(e, rel, roomMB(0), &now, i)
		pass(t, d, &now, 10*time.Minute)
		i.want(t, "ring waiting on ready r", 1, 0)
		if !strings.Contains(i.texts[0], "and 2 more repositories") {
			t.Errorf("expected ring members included in issue count, got: %s", i.texts[0])
		}
	})

	t.Run("ring with one breakable member and one waiting on held", func(t *testing.T) {
		e := newEstate(t)
		e.owes("h", catalog("cat-h"), long)
		e.produces("h", "h-out")
		e.owes("a", catalog("cat-a"), long)
		e.produces("a", "a-out")
		e.owes("b", catalog("cat-b"), long)
		e.produces("b", "b-out")
		e.behind("a", "b-out")
		e.behind("b", "a-out")
		e.behind("b", "h-out")

		now, i := noon, &issues{}
		rel := &mixed{scripted: takes(), stuck: "cat-a", out: &bump.RequestOutcome{Outcome: "RETRY", Message: "HTTP 502"}}
		rel.listings["cat-h"] = open
		d := watching(e, rel, roomMB(16000), &now, i)
		pass(t, d, &now, 3*time.Hour)
		i.want(t, "breakable a fails", 1, 0)
		if strings.Contains(i.texts[0], "more repositor") {
			t.Errorf("b waits on held h and should not be counted, got: %s", i.texts[0])
		}
	})
}

// A single stuck or unread repository still files an issue across hourly
// restarts while other repositories keep opening (qits-5886).
func TestOneStuckOrUnreadAcrossHourlyRestarts(t *testing.T) {
	for _, outcome := range []string{"RETRY", "UNREAD"} {
		t.Run(outcome, func(t *testing.T) {
			e := newEstate(t)
			e.owes("stuck", catalog("cat-stuck"), owedSince(noon.Add(-3*time.Hour)))
			now, i := noon, &issues{}
			rel := &mixed{scripted: takes(), stuck: "cat-stuck"}
			if outcome == "UNREAD" {
				rel.listings["cat-stuck"] = bump.RequestListing{}
			} else {
				rel.out = &bump.RequestOutcome{Outcome: "RETRY", Message: "HTTP 500"}
			}

			// Restart every 50 minutes (shorter than standstillAlarm = 2h) while
			// another repository opens each cycle so allDue stays false.
			for round := range 4 {
				d := watching(e, rel, roomMB(16000), &now, i)
				other := fmt.Sprintf("other-%d", round)
				e.owes(other, catalog("cat-"+other))
				pass(t, d, &now, 49*time.Minute)
				now = now.Add(time.Minute)
			}
			i.want(t, "after 3h20m with hourly restarts", 1, 0)
			if r := e.repository("stuck"); r.BumpStuckSince == nil {
				t.Fatal("expected bump_stuck_since to be persisted")
			}

			// Recovering clears bump_stuck_since and settles the issue.
			rel.out = nil
			rel.listings["cat-stuck"] = bump.RequestListing{Readable: true}
			d := watching(e, rel, roomMB(16000), &now, i)
			pass(t, d, &now, 5*time.Minute)
			i.want(t, "after recovery", 1, 1)
			if r := e.repository("stuck"); r.BumpStuckSince != nil {
				t.Fatalf("expected bump_stuck_since cleared on open, got %v", *r.BumpStuckSince)
			}
		})
	}
}

// When an unread repository becomes readable again (even while CI is busy), its
// persisted bump_stuck_since is cleared so a later short blip does not fire.
func TestUnreadClearedWhenReadableAgain(t *testing.T) {
	e := newEstate(t)
	e.owes("app", catalog("cat-app"), owedSince(noon.Add(-4*time.Hour)))
	e.dispatched("another", noon)
	now, i := noon, &issues{}
	rel := &mixed{scripted: takes(), stuck: "cat-app"}
	rel.listings["cat-app"] = bump.RequestListing{}
	d := watching(e, rel, roomMB(16000), &now, i)

	pass(t, d, &now, 20*time.Minute)
	if r := e.repository("app"); r.BumpStuckSince == nil {
		t.Fatal("expected bump_stuck_since persisted while unread")
	}

	// Becomes readable while CI is busy (does not open yet).
	rel.listings["cat-app"] = bump.RequestListing{Readable: true}
	d.CIRoom = roomMB(0)
	pass(t, d, &now, 5*time.Minute)
	if r := e.repository("app"); r.BumpStuckSince != nil {
		t.Fatalf("expected bump_stuck_since cleared when readable again, got %v", *r.BumpStuckSince)
	}
}
