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

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// issues is qits-projects.
type issues struct {
	mu       sync.Mutex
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
	if i.fail != nil {
		return "", i.fail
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
	for _, part := range []string{"3 repositories: r1, r2 and r3.", "**Why:** qits-release does not say which nodes have room for a release (qits-release answered 503).",
		"**Since:** 2026-12-20 12:00 UTC.", "`qits maintenance bumps`", "`qits deployments list`"} {
		if !strings.Contains(i.texts[0], part) {
			t.Errorf("the text lacks %q", part)
		}
	}
	t.Log(i.texts[0])
	pass(t, d, &now, time.Hour)
	d = watching(e, rel, silent, &now, i)
	pass(t, d, &now, time.Hour)
	i.want(t, "after two more hours and a restart", 1, 0)

	d.CIRoom = slots(4)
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
	pass(t, watching(e, takes(), slots(4), &now, i), &now, time.Minute)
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
	one.CIRoom = slots(4)
	two.CIRoom = slots(4)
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
	d.CIRoom = slots(4)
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
	d.CIRoom = slots(0)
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
	if want := "no node takes a release: laptop is in maintenance, workstation is in maintenance and main has no memory set aside for releases."; !strings.Contains(i.texts[0], want) ||
		!strings.Contains(i.texts[0], "`qits targets maintenance end`") {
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
		{"its last release ended an hour ago", slots(0), func(e *estate, _ *scripted, _ *bump.Dispatcher) {
			e.owes("app", catalog("cat-app"), long)
			e.finalized("app", noon.Add(-time.Hour))
		}},
		{"its last request was withdrawn an hour ago", slots(0), func(e *estate, _ *scripted, _ *bump.Dispatcher) {
			e.owes("app", catalog("cat-app"), long)
			e.memo(store.UpsertReleaseRequestMemoParams{RequestID: "m1", Repository: "app", Purpose: ptr("INLINE"),
				UpdatedAt: noon.Add(-9 * time.Hour), WithdrawnAt: ptrTime(noon.Add(-time.Hour)), WithdrawnReason: ptr("Withdrawn by alice")})
		}},
		{"it waited for an upstream that was released an hour ago", fixedRoom{Readable: true, Targets: slots(1).Targets}, func(e *estate, r *scripted, _ *bump.Dispatcher) {
			e.repo("lib", catalog("cat-lib"))
			e.produces("lib", "lib-out")
			e.memo(store.UpsertReleaseRequestMemoParams{RequestID: "m1", Repository: "lib", Purpose: ptr("INLINE"), UpdatedAt: noon.Add(-9 * time.Hour)})
			e.finalized("lib", noon.Add(-time.Hour))
			e.repo("app", catalog("cat-app"), long)
			e.behind("app", "lib-out")
			r.mainOnly = bump.RequestOutcome{Outcome: "RETRY", Message: "HTTP 503"}
		}},
		{"the queue is long, but it moves", slots(0), func(e *estate, _ *scripted, _ *bump.Dispatcher) {
			e.owes("app", catalog("cat-app"), long)
			e.dispatched("another", noon.Add(-time.Hour))
		}},
		{"quiet hours", slots(4), func(e *estate, _ *scripted, d *bump.Dispatcher) {
			e.owes("app", catalog("cat-app"), owedSince(noon.Add(-3*time.Hour)))
			d.Cfg.BumpQuietHours = "11:00-13:00"
		}},
		{"switched off", slots(4), func(e *estate, _ *scripted, d *bump.Dispatcher) {
			e.owes("app", catalog("cat-app"), long)
			d.Cfg.BumpInternalAuto = false
		}},
		{"a passing state", silent, func(e *estate, _ *scripted, d *bump.Dispatcher) {
			e.owes("app", catalog("cat-app"), long)
			n := 0
			d.CIRoom = roomFunc(func() bump.CIRoomReading {
				if n++; n%4 == 0 {
					return bump.CIRoomReading(slots(4))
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
		{"the nodes are full", slots(0), func(e *estate, _ *scripted) { e.owes("app", catalog("cat-app"), long) },
			[]string{"no node has a place free for a bump: 1 release(s) run, 0 more would fit", "`qits release-request list`", "one repository: app."}},
		{"no node is known", fixedRoom{Readable: true}, func(e *estate, _ *scripted) { e.owes("app", catalog("cat-app"), long) },
			[]string{"qits-release knows no node", "`qits nodes list`"}},
		{"the nodes are away", fixedRoom{Readable: true, Targets: []bump.TargetInfo{{Name: "a", Reason: "AWAY"}, {Name: "b", Reason: "QUARANTINED"}, {Name: "c", Reason: "UNKNOWN"}, {Name: "d", Reason: "NEW"}}},
			func(e *estate, _ *scripted) { e.owes("app", catalog("cat-app"), long) },
			[]string{"a is away, b is in quarantine, c does not report its load and d does not take any (NEW)"}},
		{"qits-release answers nothing at all", silent, func(e *estate, r *scripted) {
			e.owes("app", catalog("cat-app"), long)
			r.listings["cat-app"] = bump.RequestListing{}
		}, []string{"qits-release answered 503"}},
		{"only the requests cannot be read", slots(4), func(e *estate, r *scripted) {
			e.owes("app", catalog("cat-app"), long)
			r.listings["cat-app"] = bump.RequestListing{}
		}, []string{"qits-release does not say which releases of these repositories are open", "`qits deployments list`"}},
		{"one is refused while others open", slots(4), func(e *estate, r *scripted) {
			e.owes("app", catalog("cat-app"), long)
			r.mainOnly = bump.RequestOutcome{Outcome: "REFUSED", Message: "HTTP 400: no\nsuch branch"}
			e.dispatched("another", noon)
		}, []string{"the update of app cannot be opened: qits-release refused its release request (HTTP 400: no such branch)", "The log of qits-maintenance"}},
		{"one is not taken, and the next waits for it", slots(4), func(e *estate, r *scripted) {
			e.owes("lib", catalog("cat-lib"), long)
			e.produces("lib", "lib-out")
			e.owes("app", catalog("cat-app"), owedSince(noon.Add(-4*time.Hour)))
			e.behind("app", "lib-out")
			r.mainOnly = bump.RequestOutcome{Outcome: "RETRY", Message: "HTTP 502"}
		}, []string{"2 repositories: app and lib.", "the updates whose turn it is cannot be opened (lib: qits-release did not take its release request (HTTP 502))"}},
		{"it is in no catalogue", slots(4), func(e *estate, _ *scripted) { e.owes("app", long) },
			[]string{"its id in the catalogue of qits-githost is not known"}},
		{"many", slots(0), func(e *estate, _ *scripted) {
			for n := range 7 {
				e.owes(fmt.Sprintf("r%d", n), catalog(fmt.Sprintf("cat-%d", n)), long)
			}
		}, []string{"7 repositories: r0, r1, r2, r3, r4 and 2 more."}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEstate(t)
			now, i, rel := noon, &issues{}, takes()
			c.seed(e, rel)
			pass(t, watching(e, rel, c.room, &now, i), &now, 10*time.Minute)
			i.want(t, "after 10 minutes", 1, 0)
			for _, want := range c.want {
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
	d.CIRoom = slots(0)
	lines("full", "outcome=CI_BUSY")
	d.CIRoom = slots(4)
	lines("not taken", "nothing holds up the dependency bumps any more", "did not take its release request (HTTP 503)")
	rel.mainOnly.Outcome = "REQUESTED"
	lines("opened", "opened main-only bump release request", "outcome=WAITING_ON_RELEASES")
}
