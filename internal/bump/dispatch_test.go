package bump_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-integrations-golib/db"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/config"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

var noon = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

// emptyFold is qits-release's empty-fold withdrawal detail (EmptyFoldDetail),
// as the live ReleaseRequestStateChanged carries it.
const emptyFold = "Withdrawn: the fold adds nothing to main once its source automations ran; nothing to build or release (publish only if changed)"

// estate is a migrated database plus the helpers that seed owed repositories.
type estate struct {
	t    *testing.T
	pool *db.Pool
	q    *store.Queries
}

func newEstate(t *testing.T) *estate {
	pool := testkit.OpenDB(t)
	return &estate{t: t, pool: pool, q: store.New(pool)}
}

type repoOpt func(*store.UpsertRepositoryParams)

func catalog(id string) repoOpt { return func(p *store.UpsertRepositoryParams) { p.CatalogID = &id } }
func branch(b string) repoOpt   { return func(p *store.UpsertRepositoryParams) { p.MainBranch = &b } }
func status(s string) repoOpt   { return func(p *store.UpsertRepositoryParams) { p.Status = s } }
func noBumps() repoOpt          { return func(p *store.UpsertRepositoryParams) { p.DependencyBumps = false } }
func owedSince(at time.Time) repoOpt {
	return func(p *store.UpsertRepositoryParams) { p.OwedSince = &at }
}
func reofferedAt(at time.Time) repoOpt {
	return func(p *store.UpsertRepositoryParams) { p.ReofferOwedAt = &at }
}

// repo declares a repository with an internal group.
func (e *estate) repo(name string, opts ...repoOpt) {
	e.t.Helper()
	ctx := context.Background()
	p := store.UpsertRepositoryParams{Name: name, Project: ptr("qits"), Status: "OK", DependencyBumps: true}
	for _, o := range opts {
		o(&p)
	}
	if err := e.q.UpsertRepository(ctx, p); err != nil {
		e.t.Fatal(err)
	}
	_ = e.q.DeleteGroupsByRepository(ctx, name)
	if err := e.q.InsertGroup(ctx, store.InsertGroupParams{ID: uuid.NewString(), Repository: name, Name: "internal",
		Patterns: "", Source: "DEFAULT", Kind: ptr("INTERNAL")}); err != nil {
		e.t.Fatal(err)
	}
}

// behind pins lib in repo one version behind its latest.
func (e *estate) behind(repo, lib string) {
	e.t.Helper()
	ctx := context.Background()
	if err := e.q.UpsertLatest(ctx, store.UpsertLatestParams{ID: uuid.NewString(), Ecosystem: "maven",
		Name: lib, Latest: ptr("2026.1210.1"), CheckedAt: noon}); err != nil {
		e.t.Fatal(err)
	}
	if err := e.q.InsertPin(ctx, store.InsertPinParams{ID: uuid.NewString(), Repository: repo,
		ManifestPath: "pom.xml", Ecosystem: "maven", Name: lib, Version: "2026.1201.1",
		Kind: "INTERNAL", Location: "property:" + lib}); err != nil {
		e.t.Fatal(err)
	}
}

// owes declares a repository owed a bump of its own "<name>-dep" library.
func (e *estate) owes(name string, opts ...repoOpt) {
	e.t.Helper()
	e.repo(name, opts...)
	e.behind(name, name+"-dep")
}

// produces records repo as the producer of lib.
func (e *estate) produces(repo, lib string) {
	e.t.Helper()
	if _, err := e.q.UpsertArtifact(context.Background(), store.UpsertArtifactParams{ID: uuid.NewString(), Ecosystem: "maven",
		Name: lib, Version: "2026.1210.1", Repository: &repo, OccurredAt: noon}); err != nil {
		e.t.Fatal(err)
	}
}

// dispatched records that the dispatch reached repo at: a main-only release
// request it opened, carrying no changes so it holds nothing.
func (e *estate) dispatched(repo string, at time.Time) {
	e.t.Helper()
	e.memo(store.UpsertReleaseRequestMemoParams{RequestID: "dispatched-" + repo + "-" + at.Format(time.RFC3339),
		Repository: repo, Opened: true, Purpose: ptr("MAIN_ONLY"), OpenedAt: ptrTime(at)})
}

func (e *estate) memo(p store.UpsertReleaseRequestMemoParams) {
	e.t.Helper()
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = noon
	}
	if err := e.q.UpsertReleaseRequestMemo(context.Background(), p); err != nil {
		e.t.Fatal(err)
	}
}

func (e *estate) repository(name string) store.MtRepository {
	e.t.Helper()
	r, err := e.q.GetRepository(context.Background(), name)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

// changesJSON is the stored form of the one change owes(name) plans.
func changesJSON(t *testing.T, repo string) string {
	t.Helper()
	b, err := json.Marshal([]pending.Change{{Ecosystem: "maven", ManifestPath: "pom.xml", Name: repo + "-dep",
		From: ptr("2026.1201.1"), To: "2026.1210.1", Location: ptr("property:" + repo + "-dep")}})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// scripted is qits-release with a listing per catalog id and fixed answers.
type scripted struct {
	listings map[string]bump.RequestListing
	mainOnly bump.RequestOutcome
	askAns   bump.RequestOutcome
	lists    int
	opens    []ask
	asks     []ask
}

func (s *scripted) ListRequests(_ context.Context, repoID string) bump.RequestListing {
	s.lists++
	if l, ok := s.listings[repoID]; ok {
		return l
	}
	return bump.RequestListing{Readable: true}
}

func (s *scripted) RequestMainOnly(_ context.Context, repoID, br string, changes []pending.Change) bump.RequestOutcome {
	s.opens = append(s.opens, ask{repoID, br, changes})
	out := s.mainOnly
	if out.Outcome == "REQUESTED" && out.RequestID == "" {
		out.RequestID = uuid.NewString()
	}
	return out
}

func (s *scripted) AskBump(_ context.Context, repoID, br string, changes []pending.Change) bump.RequestOutcome {
	s.asks = append(s.asks, ask{repoID, br, changes})
	return s.askAns
}

func roomMB(freeMB ...int) fixedRoom {
	r := fixedRoom{Readable: true, CIQueued: 2, TypicalMB: 4000, BeginMB: 2048}
	for _, mb := range freeMB {
		t := bump.TargetInfo{
			Name:          "node",
			TakesRequests: mb > 0,
			AtMost:        max(4, (mb+3999)/4000),
			Fits:          mb / 4000,
			Running:       1,
			FreeMB:        mb,
		}
		if mb <= 0 {
			t.Reason = "FULL"
		}
		r.Targets = append(r.Targets, t)
	}
	return r
}

func newDispatcher(e *estate, rel bump.ReleaseClient, room bump.CIRoomReader, now *time.Time) *bump.Dispatcher {
	d := &bump.Dispatcher{Q: e.q, Releases: rel, CIRoom: room, Clock: func() time.Time { return *now },
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Cfg: config.Config{BumpEnabled: true, BumpInternalAuto: true, TimeZone: "UTC"}}
	return d
}

func standing(t *testing.T, d *bump.Dispatcher) bump.StandingDTO {
	t.Helper()
	s, err := d.Standing(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func reasons(s bump.StandingDTO) map[string]string {
	out := map[string]string{}
	for _, e := range s.Standing {
		out[e.Repository] = e.Reason
	}
	return out
}

func repoOrder(s bump.StandingDTO) []string {
	out := []string{}
	for _, e := range s.Standing {
		out = append(out, e.Repository)
	}
	return out
}

// The standing explains why the dispatch would or would not open a request now.
func TestStandingOutcomes(t *testing.T) {
	cases := []struct {
		name     string
		owe      bool
		mutate   func(*estate, *bump.Dispatcher)
		outcome  string
		summary  string
		capacity *int
		free     *int
		ciQueued *int
		picks    []string
	}{
		{name: "bumps disabled", owe: true, mutate: func(_ *estate, d *bump.Dispatcher) { d.Cfg.BumpEnabled = false },
			outcome: "DISABLED", summary: "bump.enabled is false"},
		{name: "internal auto off", owe: true, mutate: func(_ *estate, d *bump.Dispatcher) { d.Cfg.BumpInternalAuto = false },
			outcome: "DISABLED", summary: "internal.auto is false"},
		{name: "nothing owed", outcome: "NOTHING_OWED", summary: "nothing is owed"},
		{name: "quiet hours", owe: true, mutate: func(_ *estate, d *bump.Dispatcher) { d.Cfg.BumpQuietHours = "11:00-13:00" },
			outcome: "QUIET_HOURS", summary: "1 bump(s) are owed, and this hour is quiet"},
		{name: "no qits-release", owe: true, mutate: func(_ *estate, d *bump.Dispatcher) { d.CIRoom = nil },
			outcome: "CI_UNREADABLE", summary: "not configured"},
		{name: "qits-release unreadable", owe: true,
			mutate: func(_ *estate, d *bump.Dispatcher) {
				d.CIRoom = fixedRoom{Error: "qits-release answered 502", CIQueued: 7}
			},
			outcome: "CI_UNREADABLE", summary: "qits-release answered 502, which counts as busy", ciQueued: iptr(7)},
		{name: "no target takes a request", owe: true,
			mutate: func(_ *estate, d *bump.Dispatcher) {
				d.CIRoom = fixedRoom{Readable: true, CIQueued: 1, Targets: []bump.TargetInfo{
					{Name: "laptop", Reason: "AWAY"},
					{Name: "ws-proof", Reason: "UNKNOWN", Running: 2},
				}}
			},
			outcome: "NO_NODES", summary: "no node takes a release request (laptop: AWAY, ws-proof: UNKNOWN); nothing may be dispatched", capacity: iptr(0), free: iptr(0), ciQueued: iptr(1)},
		// Every node is full or overloaded, whichever home it has (qits-5764).
		{name: "no node has room for one more", owe: true,
			mutate: func(_ *estate, d *bump.Dispatcher) {
				d.CIRoom = fixedRoom{Readable: true, TypicalMB: 4000, BeginMB: 2048, Targets: []bump.TargetInfo{
					{Name: "laptop", Reason: "FULL", AtMost: 3, Running: 3}, {Name: "ws-proof", Reason: "BUSY", AtMost: 5, Running: 1}}}
			},
			outcome: "CI_BUSY", summary: "no release memory is free for a bump: 0 MB free across nodes (4 running), and 0 unplaced bump request(s) wait for a node", capacity: iptr(8), free: iptr(0), ciQueued: iptr(0)},
		{name: "two idle nodes that each have free memory", owe: true,
			mutate: func(_ *estate, d *bump.Dispatcher) {
				d.CIRoom = fixedRoom{Readable: true, TypicalMB: 4000, BeginMB: 2048, Targets: []bump.TargetInfo{
					{Name: "laptop", TakesRequests: true, AtMost: 2, Fits: 1, Running: 0, FreeMB: 4000},
					{Name: "ws-proof", TakesRequests: true, AtMost: 2, Fits: 1, Running: 0, FreeMB: 4000},
				}}
			},
			outcome: "DISPATCH", summary: "the next bump is app (4000 MB) (8000 MB free across 2 node(s))",
			capacity: iptr(4), free: iptr(2), ciQueued: iptr(0), picks: []string{"app"}},
		{name: "dispatch", owe: true, mutate: func(_ *estate, d *bump.Dispatcher) { d.CIRoom = roomMB(8000) },
			outcome: "DISPATCH", summary: "the next bump is app (4000 MB) (8000 MB free across 1 node(s))",
			capacity: iptr(4), free: iptr(2), ciQueued: iptr(2), picks: []string{"app"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEstate(t)
			if c.owe {
				e.owes("app")
			}
			now := noon
			d := newDispatcher(e, nil, roomMB(16000), &now)
			if c.mutate != nil {
				c.mutate(e, d)
			}
			s := standing(t, d)
			if s.Outcome != c.outcome || !strings.Contains(s.Summary, c.summary) {
				t.Fatalf("outcome %s %q, want %s containing %q", s.Outcome, s.Summary, c.outcome, c.summary)
			}
			for _, f := range []struct {
				name string
				got  *int32
				want *int
			}{{"capacity", s.Capacity, c.capacity}, {"free", s.Free, c.free}, {"ciQueued", s.CiQueued, c.ciQueued}} {
				if (f.got == nil) != (f.want == nil) || (f.got != nil && int(*f.got) != *f.want) {
					t.Fatalf("%s = %v, want %v", f.name, deref(f.got), deref(f.want))
				}
			}
			var picks []string
			for _, p := range s.Picks {
				picks = append(picks, p.Repository)
			}
			if !reflect.DeepEqual(picks, c.picks) {
				t.Fatalf("picks = %v, want %v", picks, c.picks)
			}
			if s.Refused == nil || len(s.Refused) != 0 {
				t.Fatalf("refused = %#v", s.Refused)
			}
			wantOwed := 0
			if c.owe {
				wantOwed = 1
				ch := s.Standing[0].Changes
				if len(ch) != 1 || ch[0].Name != "app-dep" || ch[0].From == nil || *ch[0].From != "2026.1201.1" || ch[0].To != "2026.1210.1" {
					t.Fatalf("changes = %+v", ch)
				}
			}
			if int(s.Owed) != wantOwed || len(s.Standing) != wantOwed {
				t.Fatalf("owed = %d standing = %d, want %d", s.Owed, len(s.Standing), wantOwed)
			}
		})
	}
}

func iptr(i int) *int { return &i }

func deref[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

// Several picks, and a cycle-break, are named in the summary; the standing
// classifies each owed repository.
func TestStandingDispatchesSeveralAndBreaksACycle(t *testing.T) {
	e := newEstate(t)
	e.owes("lib-a")
	e.owes("lib-b")
	e.produces("lib-a", "lib-a-out")
	e.produces("lib-b", "lib-b-out")
	e.produces("ignored", "lib-a-out") // older spelling never wins over the first producer row
	e.owes("app")
	e.behind("app", "lib-a-out")
	e.owes("x")
	e.owes("y")
	e.behind("x", "y-out")
	e.behind("y", "x-out")
	e.produces("x", "x-out")
	e.produces("y", "y-out")

	now := noon
	d := newDispatcher(e, nil, roomMB(36000), &now)
	s := standing(t, d)
	want := map[string]string{"lib-a": "READY", "lib-b": "READY", "app": "BLOCKED", "x": "CYCLE", "y": "CYCLE"}
	if got := reasons(s); !reflect.DeepEqual(got, want) {
		t.Fatalf("standing = %v, want %v", got, want)
	}
	if s.Outcome != "DISPATCH" || len(s.Picks) != 3 || !strings.HasPrefix(s.Summary, "the next 3 bumps are lib-a (4000 MB), lib-b (4000 MB), x (4000 MB, breaking a cycle, it waits on y)") {
		t.Fatalf("standing = %s %q %+v", s.Outcome, s.Summary, s.Picks)
	}
	if p := s.Picks[2]; !p.CycleBroken || !reflect.DeepEqual(p.BlockedBy, []string{"y"}) {
		t.Fatalf("cycle pick = %+v", p)
	}
}

// Owed repositories are ordered: re-offered first, then by how long they are
// owed, then by when they were last dispatched, then by name; repositories
// that cannot be bumped are not owed at all.
func TestStandingOrderAndExclusions(t *testing.T) {
	e := newEstate(t)
	e.owes("d-never-owed")
	e.owes("c-never-owed")
	e.owes("b-dispatched-earlier")
	e.dispatched("b-dispatched-earlier", noon.Add(-48*time.Hour))
	e.owes("a-dispatched-later")
	e.dispatched("a-dispatched-later", noon.Add(-time.Hour))
	e.owes("owed-long", owedSince(noon.Add(-72*time.Hour)))
	e.owes("owed-short", owedSince(noon.Add(-24*time.Hour)))
	e.owes("z-reoffered", reofferedAt(noon.Add(-time.Minute)))
	e.owes("archived", status("ARCHIVED"))
	e.owes("absent", status("absent"))
	e.owes("opted-out", noBumps())
	e.repo("ungrouped")
	_ = e.q.DeleteGroupsByRepository(context.Background(), "ungrouped")
	e.behind("ungrouped", "ungrouped-dep")
	e.repo("current")
	if err := e.q.InsertPin(context.Background(), store.InsertPinParams{ID: uuid.NewString(), Repository: "current",
		ManifestPath: "pom.xml", Ecosystem: "maven", Name: "z-external", Version: "1.0", Kind: "EXTERNAL", Location: "x"}); err != nil {
		t.Fatal(err)
	}
	if err := e.q.UpsertLatest(context.Background(), store.UpsertLatestParams{ID: uuid.NewString(), Ecosystem: "maven",
		Name: "z-external", Latest: ptr("2.0"), CheckedAt: noon}); err != nil {
		t.Fatal(err)
	}

	now := noon
	s := standing(t, newDispatcher(e, nil, roomMB(0), &now))
	// Never dispatched counts as dispatched longest ago.
	want := []string{"z-reoffered", "owed-long", "owed-short", "c-never-owed", "d-never-owed", "b-dispatched-earlier", "a-dispatched-later"}
	if got := repoOrder(s); !reflect.DeepEqual(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
	if os := s.Standing[1].OwedSince; os == nil || !os.Equal(noon.Add(-72*time.Hour)) {
		t.Fatalf("owedSince = %v", os)
	}
	if s.Standing[0].OwedSince != nil {
		t.Fatalf("standing must not stamp owedSince: %v", s.Standing[0].OwedSince)
	}
}

// A tick opens a main-only request for each pick, remembers it, and clears the
// owed stamps; the next tick holds the repository on that request.
func TestTickOpensMainOnlyRequests(t *testing.T) {
	ctx := context.Background()
	e := newEstate(t)
	e.owes("app", catalog("cat-app"), branch(" develop "), reofferedAt(noon.Add(-time.Hour)))
	e.owes("lib", catalog("cat-lib"))
	e.owes("uncatalogued")
	e.repo("settled", owedSince(noon.Add(-time.Hour)))
	rel := &scripted{mainOnly: bump.RequestOutcome{Outcome: "REQUESTED"}}
	now := noon
	d := newDispatcher(e, rel, roomMB(20000), &now)

	opened, err := d.Tick(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(opened) != 2 || len(rel.opens) != 2 {
		t.Fatalf("opened %v, asks to open %+v", opened, rel.opens)
	}
	if o := rel.opens[0]; o.repoID != "cat-app" || o.branch != "develop" || len(o.changes) != 1 || o.changes[0].Name != "app-dep" {
		t.Fatalf("open = %+v", o)
	}
	if rel.opens[1].branch != "main" {
		t.Fatalf("default branch = %q", rel.opens[1].branch)
	}
	memo, err := e.q.GetReleaseRequestMemo(ctx, opened[0])
	if err != nil || !memo.Opened || *memo.Purpose != "MAIN_ONLY" || *memo.Branch != "develop" || memo.OpenedAt == nil || !memo.OpenedAt.Equal(noon) {
		t.Fatalf("memo = %+v, %v", memo, err)
	}
	for _, name := range []string{"app", "lib", "settled"} {
		if r := e.repository(name); r.OwedSince != nil || r.ReofferOwedAt != nil {
			t.Fatalf("%s keeps its stamps: owedSince %v reoffer %v", name, r.OwedSince, r.ReofferOwedAt)
		}
	}
	if r := e.repository("uncatalogued"); r.OwedSince == nil || !r.OwedSince.Equal(noon) {
		t.Fatalf("uncatalogued owedSince = %v", r.OwedSince)
	}

	// The listing cache was invalidated, so the next tick reads qits-release
	// again and finds the main-only request it opened with the same changes.
	now = noon.Add(time.Minute)
	listed := rel.lists
	if _, err := d.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if rel.lists == listed {
		t.Fatal("the listing was not read again after the request opened")
	}
	if len(rel.opens) != 2 {
		t.Fatalf("a held repository was opened again: %+v", rel.opens)
	}
	got := reasons(standing(t, d))
	if got["app"] != "HELD" || got["lib"] != "HELD" {
		t.Fatalf("standing = %v", got)
	}
}

// A request qits-release asks to retry is tried again; a refused one is left
// alone until the refusal ages out.
func TestTickRetryAndRefusal(t *testing.T) {
	ctx := context.Background()
	e := newEstate(t)
	e.owes("app", catalog("cat-app"))
	rel := &scripted{mainOnly: bump.RequestOutcome{Outcome: "RETRY"}}
	now := noon
	d := newDispatcher(e, rel, roomMB(12000), &now)
	d.Cfg.BumpRefusalTTL = time.Hour

	if opened, err := d.Tick(ctx); err != nil || len(opened) != 0 || len(rel.opens) != 1 {
		t.Fatalf("retry: opened %v err %v opens %d", opened, err, len(rel.opens))
	}
	if s := standing(t, d); len(s.Refused) != 0 || s.Owed != 1 {
		t.Fatalf("a retry is not a refusal: %+v", s)
	}

	rel.mainOnly = bump.RequestOutcome{Outcome: "REFUSED", Message: "no"}
	if _, err := d.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	s := standing(t, d)
	if !reflect.DeepEqual(s.Refused, []string{"app"}) || s.Owed != 0 || s.Outcome != "NOTHING_OWED" {
		t.Fatalf("refused standing = %+v", s)
	}
	if _, err := d.Tick(ctx); err != nil || len(rel.opens) != 2 {
		t.Fatalf("a refused repository was asked again: %d opens, %v", len(rel.opens), err)
	}

	now = noon.Add(2 * time.Hour)
	if s := standing(t, d); len(s.Refused) != 0 || s.Owed != 1 {
		t.Fatalf("the refusal did not age out: %+v", s)
	}

	rel.mainOnly = bump.RequestOutcome{Outcome: "REFUSED"}
	if _, err := d.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	d.ClearCaches()
	if s := standing(t, d); len(s.Refused) != 0 {
		t.Fatalf("ClearCaches kept the refusal: %+v", s)
	}
}

// Without qits-release a tick only records stamps.
func TestTickWithoutReleases(t *testing.T) {
	e := newEstate(t)
	e.owes("app", catalog("cat-app"))
	now := noon
	opened, err := newDispatcher(e, nil, roomMB(12000), &now).Tick(context.Background())
	if err != nil || opened != nil {
		t.Fatalf("opened %v err %v", opened, err)
	}
	if r := e.repository("app"); r.OwedSince == nil {
		t.Fatal("owedSince not stamped")
	}
}

// A repository is held while qits-release cannot be read or has a request
// open or in flight, and while its last main-only request carries the same
// changes, unless that request was withdrawn long enough ago or it was re-offered.
func TestHeld(t *testing.T) {
	type tc struct {
		name    string
		setup   func(*estate, *scripted)
		hold    time.Duration
		held    bool
		outcome string
	}
	cases := []tc{
		{name: "unreadable listing", held: true, outcome: "WAITING_ON_RELEASES",
			setup: func(_ *estate, r *scripted) { r.listings["cat-app"] = bump.RequestListing{} }},
		{name: "in flight", held: true,
			setup: func(_ *estate, r *scripted) {
				r.listings["cat-app"] = bump.RequestListing{Readable: true, Requests: []bump.ListedRequest{{ID: "r1", InFlight: true}}}
			}},
		{name: "nothing known", held: false, outcome: "DISPATCH"},
		{name: "same changes requested", held: true,
			setup: func(e *estate, _ *scripted) {
				e.memo(store.UpsertReleaseRequestMemoParams{RequestID: "m1", Repository: "app", Opened: true,
					Purpose: ptr("MAIN_ONLY"), Changes: ptr(changesJSON(e.t, "app")), OpenedAt: ptrTime(noon.Add(-time.Hour))})
			}},
		{name: "same changes requested more than 24h ago", held: false,
			setup: func(e *estate, _ *scripted) {
				e.memo(store.UpsertReleaseRequestMemoParams{RequestID: "m1", Repository: "app", Opened: true,
					Purpose: ptr("MAIN_ONLY"), Changes: ptr(changesJSON(e.t, "app")), OpenedAt: ptrTime(noon.Add(-25 * time.Hour))})
			}},
		{name: "re-offered", held: false,
			setup: func(e *estate, _ *scripted) {
				if err := e.q.SetRepositoryReofferOwedAt(context.Background(), store.SetRepositoryReofferOwedAtParams{Name: "app", ReofferOwedAt: ptrTime(noon)}); err != nil {
					e.t.Fatal(err)
				}
				e.memo(store.UpsertReleaseRequestMemoParams{RequestID: "m1", Repository: "app", Opened: true,
					Purpose: ptr("MAIN_ONLY"), Changes: ptr(changesJSON(e.t, "app")), OpenedAt: ptrTime(noon.Add(-time.Hour))})
			}},
		{name: "other changes requested", held: false,
			setup: func(e *estate, _ *scripted) {
				e.memo(store.UpsertReleaseRequestMemoParams{RequestID: "m1", Repository: "app", Opened: true,
					Purpose: ptr("MAIN_ONLY"), Changes: ptr(`[]`), OpenedAt: ptrTime(noon.Add(-time.Hour))})
			}},
		{name: "no changes remembered", held: false,
			setup: func(e *estate, _ *scripted) {
				e.memo(store.UpsertReleaseRequestMemoParams{RequestID: "m1", Repository: "app", Opened: true,
					Purpose: ptr("MAIN_ONLY"), OpenedAt: ptrTime(noon.Add(-time.Hour))})
			}},
		{name: "withdrawn recently, default hold", held: true,
			setup: func(e *estate, _ *scripted) {
				e.memo(store.UpsertReleaseRequestMemoParams{RequestID: "m1", Repository: "app", Opened: true,
					Purpose: ptr("MAIN_ONLY"), Changes: ptr(changesJSON(e.t, "app")), OpenedAt: ptrTime(noon.Add(-6 * time.Hour)),
					WithdrawnAt: ptrTime(noon.Add(-5 * time.Hour)), WithdrawnReason: ptr(emptyFold)})
			}},
		{name: "withdrawn beyond the hold", held: false, hold: time.Hour,
			setup: func(e *estate, _ *scripted) {
				e.memo(store.UpsertReleaseRequestMemoParams{RequestID: "m1", Repository: "app", Opened: true,
					Purpose: ptr("MAIN_ONLY"), Changes: ptr(changesJSON(e.t, "app")), OpenedAt: ptrTime(noon.Add(-6 * time.Hour)),
					WithdrawnAt: ptrTime(noon.Add(-2 * time.Hour)), WithdrawnReason: ptr(emptyFold)})
			}},
		{name: "withdrawn by a person", held: false,
			setup: func(e *estate, _ *scripted) {
				e.memo(store.UpsertReleaseRequestMemoParams{RequestID: "m1", Repository: "app", Opened: true,
					Purpose: ptr("MAIN_ONLY"), Changes: ptr(changesJSON(e.t, "app")), OpenedAt: ptrTime(noon.Add(-time.Hour)),
					WithdrawnAt: ptrTime(noon), WithdrawnReason: ptr("Withdrawn by alice")})
			}},
		{name: "withdrawn without a reason", held: false,
			setup: func(e *estate, _ *scripted) {
				e.memo(store.UpsertReleaseRequestMemoParams{RequestID: "m1", Repository: "app", Opened: true,
					Purpose: ptr("MAIN_ONLY"), Changes: ptr(changesJSON(e.t, "app")), OpenedAt: ptrTime(noon.Add(-time.Hour)),
					WithdrawnAt: ptrTime(noon)})
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEstate(t)
			e.owes("app", catalog("cat-app"))
			rel := &scripted{listings: map[string]bump.RequestListing{}}
			if c.setup != nil {
				c.setup(e, rel)
			}
			now := noon
			d := newDispatcher(e, rel, roomMB(8000), &now)
			d.Cfg.BumpNothingFoundHold = c.hold
			s := standing(t, d)
			if got := s.Held == 1; got != c.held {
				t.Fatalf("held = %v, want %v (%+v)", got, c.held, s.Standing)
			}
			if c.outcome != "" && s.Outcome != c.outcome {
				t.Fatalf("outcome = %s %q, want %s", s.Outcome, s.Summary, c.outcome)
			}
		})
	}
}

func ptrTime(t time.Time) *time.Time { return &t }

// Requests the dispatcher opened that no node took yet count against the room.
func TestUnplacedBumpsTakeTheRoom(t *testing.T) {
	e := newEstate(t)
	e.owes("app", catalog("cat-app"))
	e.owes("waiting", catalog("cat-waiting"))
	e.owes("joined", catalog("cat-joined"))
	e.memo(store.UpsertReleaseRequestMemoParams{RequestID: "opened-by-us", Repository: "waiting", Opened: true, Purpose: ptr("MAIN_ONLY")})
	e.memo(store.UpsertReleaseRequestMemoParams{RequestID: "someone-elses", Repository: "joined", Opened: false, Purpose: ptr("INLINE")})
	rel := &scripted{listings: map[string]bump.RequestListing{
		"cat-waiting": {Readable: true, Requests: []bump.ListedRequest{{ID: "opened-by-us", Open: true}, {ID: "placed", Open: true, Placed: true}}},
		"cat-joined":  {Readable: true, Requests: []bump.ListedRequest{{ID: "someone-elses", Open: true}, {ID: "unknown", Open: true}}},
	}}
	now := noon
	d := newDispatcher(e, rel, roomMB(4000), &now)
	s := standing(t, d)
	if s.Outcome != "CI_BUSY" || !strings.Contains(s.Summary, "and 1 unplaced bump request(s) wait for a node") {
		t.Fatalf("standing = %s %q", s.Outcome, s.Summary)
	}

	// A cached listing is reused within the TTL; past it, qits-release is read again.
	lists := rel.lists
	standing(t, d)
	if rel.lists != lists {
		t.Fatalf("listing read again within the TTL: %d -> %d", lists, rel.lists)
	}
	now = noon.Add(2 * time.Minute)
	standing(t, d)
	if rel.lists == lists {
		t.Fatal("listing not read again after the TTL")
	}
}

// The inline ask: a retry asks again next time, a refusal is remembered, an
// ask that opened a new request records it as main-only, and a missing
// request id falls back to the open request.
func TestInlineAskOutcomes(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T, answer bump.RequestOutcome) (*estate, *scripted, *bump.Dispatcher) {
		e := newEstate(t)
		e.owes("app", catalog("cat-app"), branch("trunk"))
		rel := &scripted{askAns: answer, listings: map[string]bump.RequestListing{
			"cat-app": {Readable: true, Requests: []bump.ListedRequest{{ID: "closed"}, {ID: "open-1", Open: true, Placed: true}}},
		}}
		now := noon
		d := newDispatcher(e, rel, roomMB(0), &now)
		return e, rel, d
	}

	t.Run("retry", func(t *testing.T) {
		e, rel, d := setup(t, bump.RequestOutcome{Outcome: "RETRY"})
		if _, err := d.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		if len(rel.asks) != 1 || rel.asks[0].branch != "trunk" {
			t.Fatalf("asks = %+v", rel.asks)
		}
		if _, err := e.q.GetReleaseRequestMemo(ctx, "open-1"); err == nil {
			t.Fatal("a retried ask was remembered")
		}
		d.ClearCaches()
		if _, err := d.Tick(ctx); err != nil || len(rel.asks) != 2 {
			t.Fatalf("retry not asked again: %d, %v", len(rel.asks), err)
		}
	})

	t.Run("refused", func(t *testing.T) {
		_, rel, d := setup(t, bump.RequestOutcome{Outcome: "REFUSED", Message: "not now"})
		if _, err := d.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		if s := standing(t, d); !reflect.DeepEqual(s.Refused, []string{"app"}) {
			t.Fatalf("refused = %v", s.Refused)
		}
		if _, err := d.Tick(ctx); err != nil || len(rel.asks) != 1 {
			t.Fatalf("a refused ask was asked again: %d, %v", len(rel.asks), err)
		}
	})

	t.Run("created a new request", func(t *testing.T) {
		e, _, d := setup(t, bump.RequestOutcome{Outcome: "REQUESTED", RequestID: "new-1", Placement: "CREATED"})
		if _, err := d.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		memo, err := e.q.GetReleaseRequestMemo(ctx, "new-1")
		if err != nil || !memo.Opened || *memo.Purpose != "MAIN_ONLY" || *memo.Branch != "trunk" || memo.OpenedAt == nil {
			t.Fatalf("memo = %+v, %v", memo, err)
		}
	})

	t.Run("no request id", func(t *testing.T) {
		e, _, d := setup(t, bump.RequestOutcome{Outcome: "REQUESTED", Placement: "JOINED"})
		if _, err := d.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		memo, err := e.q.GetReleaseRequestMemo(ctx, "open-1")
		if err != nil || memo.Opened || *memo.Purpose != "INLINE" || *memo.Changes != changesJSON(t, "app") {
			t.Fatalf("memo = %+v, %v", memo, err)
		}
	})

	t.Run("unreadable listing is not asked", func(t *testing.T) {
		_, rel, d := setup(t, bump.RequestOutcome{Outcome: "REQUESTED"})
		rel.listings["cat-app"] = bump.RequestListing{}
		if _, err := d.Tick(ctx); err != nil || len(rel.asks) != 0 {
			t.Fatalf("asks = %d, %v", len(rel.asks), err)
		}
	})
}

// A failing store surfaces as an error from Standing and Tick.
func TestStoreFailures(t *testing.T) {
	for _, table := range []string{"mt_artifact", "mt_group", "mt_latest", "mt_repository"} {
		t.Run(table, func(t *testing.T) {
			e := newEstate(t)
			e.owes("app")
			if _, err := e.pool.Exec(context.Background(), "drop table "+table+" cascade"); err != nil {
				t.Fatal(err)
			}
			now := noon
			d := newDispatcher(e, &scripted{}, roomMB(8000), &now)
			if _, err := d.Standing(context.Background()); err == nil {
				t.Fatal("Standing: want an error")
			}
			if _, err := d.Tick(context.Background()); err == nil {
				t.Fatal("Tick: want an error")
			}
		})
	}
}

// The dispatcher's clock defaults to the wall clock.
func TestRoomOnTheWallClock(t *testing.T) {
	e := newEstate(t)
	d := &bump.Dispatcher{Q: e.q, CIRoom: roomMB(0)}
	if ok, why := d.Room(context.Background()); ok || !strings.Contains(why, "no release room is free") {
		t.Fatalf("room = %v %q", ok, why)
	}
}
