package bump_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/config"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const catalogID = "00000000-0000-4000-8000-000000000042"

type ask struct {
	repoID, branch string
	changes        []pending.Change
}

// fakeRelease is qits-release: one listing, and every ask it is sent.
type fakeRelease struct {
	listing bump.RequestListing
	answer  bump.RequestOutcome
	asks    []ask
	opens   []ask
}

func (f *fakeRelease) ListRequests(context.Context, string) bump.RequestListing { return f.listing }

func (f *fakeRelease) RequestMainOnly(_ context.Context, repoID, branch string, changes []pending.Change) bump.RequestOutcome {
	f.opens = append(f.opens, ask{repoID, branch, changes})
	return bump.RequestOutcome{Outcome: "REQUESTED", RequestID: uuid.NewString(), Placement: "CREATED"}
}

func (f *fakeRelease) AskBump(_ context.Context, repoID, branch string, changes []pending.Change) bump.RequestOutcome {
	f.asks = append(f.asks, ask{repoID, branch, changes})
	return f.answer
}

func ptr(s string) *string { return &s }

// owed seeds a repository whose one internal pin is behind latest.
func owed(t *testing.T, q *store.Queries, latest string) {
	t.Helper()
	ctx := context.Background()
	if err := q.UpsertRepository(ctx, store.UpsertRepositoryParams{Name: "app-svc", Project: ptr("qits"), CatalogID: ptr(catalogID),
		Archetype: ptr("SERVICE"), MainBranch: ptr("main"), Status: "OK", DependencyBumps: true}); err != nil {
		t.Fatal(err)
	}
	_ = q.DeleteGroupsByRepository(ctx, "app-svc")
	if err := q.InsertGroup(ctx, store.InsertGroupParams{ID: uuid.NewString(), Repository: "app-svc", Name: "internal",
		Patterns: "", Source: "DEFAULT", Kind: ptr("INTERNAL")}); err != nil {
		t.Fatal(err)
	}
	if err := q.UpsertLatest(ctx, store.UpsertLatestParams{ID: uuid.NewString(), Ecosystem: "maven",
		Name: "eu.wohlben.qits:lib", Latest: ptr(latest), CheckedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

func pin(t *testing.T, q *store.Queries) {
	t.Helper()
	if err := q.InsertPin(context.Background(), store.InsertPinParams{ID: uuid.NewString(), Repository: "app-svc",
		ManifestPath: "pom.xml", Ecosystem: "maven", Name: "eu.wohlben.qits:lib", Version: "2026.1201.1",
		Kind: "INTERNAL", Location: "property:lib.version"}); err != nil {
		t.Fatal(err)
	}
}

func dispatcher(q *store.Queries, rel *fakeRelease, now *time.Time) *bump.Dispatcher {
	return &bump.Dispatcher{Q: q, Releases: rel, Clock: func() time.Time { return *now },
		Cfg: config.Config{BumpEnabled: true, BumpInternalAuto: true, BumpReleaseStateTTL: time.Minute}}
}

// An owed repository with an open request is asked to carry its bump in that
// request, once per list, with no priority; a newer list is asked again.
func TestOpenRequestIsAskedForItsOwedBump(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.OpenDB(t))
	owed(t, q, "2026.1210.1")
	pin(t, q)
	openID := uuid.NewString()
	rel := &fakeRelease{
		listing: bump.RequestListing{Readable: true, Requests: []bump.ListedRequest{{ID: openID, State: "PENDING", Open: true}}},
		answer:  bump.RequestOutcome{Outcome: "REQUESTED", RequestID: openID, Placement: "JOINED"},
	}
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	d := dispatcher(q, rel, &now)

	if _, err := d.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if len(rel.asks) != 1 || len(rel.opens) != 0 {
		t.Fatalf("want one ask and no open, got asks %d opens %d", len(rel.asks), len(rel.opens))
	}
	if a := rel.asks[0]; a.repoID != catalogID || a.branch != "main" || len(a.changes) != 1 || a.changes[0].To != "2026.1210.1" {
		t.Fatalf("ask = %+v", a)
	}
	memo, err := q.GetReleaseRequestMemo(ctx, openID)
	if err != nil || memo.Opened || memo.Purpose == nil || *memo.Purpose != "INLINE" {
		t.Fatalf("memo = %+v, %v", memo, err)
	}

	now = now.Add(2 * time.Minute)
	if _, err := d.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if len(rel.asks) != 1 {
		t.Fatalf("the same list was asked again: %d asks", len(rel.asks))
	}

	owed(t, q, "2026.1211.1")
	now = now.Add(2 * time.Minute)
	if _, err := d.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if len(rel.asks) != 2 || rel.asks[1].changes[0].To != "2026.1211.1" {
		t.Fatalf("a newer list was not asked: %+v", rel.asks)
	}
}

// An open request is asked for pact states once; newer ones do not start it over.
func TestOpenRequestIsAskedForPactStatesOnce(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.OpenDB(t))
	states := func(latest string) {
		if err := q.UpsertLatest(ctx, store.UpsertLatestParams{ID: uuid.NewString(), Ecosystem: "maven",
			Name: "eu.wohlben.qits:up-golden-masters", Latest: ptr(latest), CheckedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	owed(t, q, "2026.1210.1")
	states("2026.1210.1")
	if err := q.InsertPin(ctx, store.InsertPinParams{ID: uuid.NewString(), Repository: "app-svc", ManifestPath: "pom.xml",
		Ecosystem: "maven", Name: "eu.wohlben.qits:up-golden-masters", Version: "2026.1201.1", Kind: "INTERNAL",
		Location: "property:up.version"}); err != nil {
		t.Fatal(err)
	}
	openID := uuid.NewString()
	rel := &fakeRelease{
		listing: bump.RequestListing{Readable: true, Requests: []bump.ListedRequest{{ID: openID, State: "PENDING", Open: true}}},
		answer:  bump.RequestOutcome{Outcome: "REQUESTED", RequestID: openID, Placement: "JOINED"},
	}
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	d := dispatcher(q, rel, &now)
	tick := func(want int, what string) {
		t.Helper()
		if _, err := d.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		if len(rel.asks) != want || len(rel.opens) != 0 {
			t.Fatalf("%s: asks %+v opens %+v", what, rel.asks, rel.opens)
		}
		now = now.Add(2 * time.Minute)
	}
	tick(1, "the open request takes the pact states")
	states("2026.1211.1")
	tick(1, "newer pact states")
	pin(t, q)
	tick(2, "an owed change beside them")
	if len(rel.asks[1].changes) != 2 {
		t.Fatalf("changes = %+v", rel.asks[1].changes)
	}
}

// The request the dispatcher opened keeps its memo when it is asked again.
func TestAskKeepsTheMainOnlyMemo(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.OpenDB(t))
	owed(t, q, "2026.1211.1")
	pin(t, q)
	openID := uuid.NewString()
	opened := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
	old, _ := json.Marshal([]pending.Change{{Ecosystem: "maven", ManifestPath: "pom.xml", Name: "eu.wohlben.qits:lib", To: "2026.1210.1"}})
	if err := q.UpsertReleaseRequestMemo(ctx, store.UpsertReleaseRequestMemoParams{RequestID: openID, Repository: "app-svc",
		Opened: true, Purpose: ptr("MAIN_ONLY"), Branch: ptr("main"), Changes: ptr(string(old)), OpenedAt: &opened, UpdatedAt: opened}); err != nil {
		t.Fatal(err)
	}
	rel := &fakeRelease{
		listing: bump.RequestListing{Readable: true, Requests: []bump.ListedRequest{{ID: openID, State: "FOLDED", Open: true}}},
		answer:  bump.RequestOutcome{Outcome: "REQUESTED", RequestID: openID, Placement: "PRESENT"},
	}
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	if _, err := dispatcher(q, rel, &now).Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if len(rel.asks) != 1 {
		t.Fatalf("want one ask, got %d", len(rel.asks))
	}
	memo, err := q.GetReleaseRequestMemo(ctx, openID)
	if err != nil || !memo.Opened || *memo.Purpose != "MAIN_ONLY" || memo.OpenedAt == nil || !memo.OpenedAt.Equal(opened) {
		t.Fatalf("memo lost what it was: %+v, %v", memo, err)
	}
	var stored []pending.Change
	_ = json.Unmarshal([]byte(*memo.Changes), &stored)
	if len(stored) != 1 || stored[0].To != "2026.1211.1" {
		t.Fatalf("memo changes = %s", *memo.Changes)
	}
}

// An open request whose memo holds the same change at another location is asked
// again: the pin moved (a parser fix), and the bump step anchors on the location.
func TestAskedAgainWhenOnlyTheLocationChanged(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.OpenDB(t))
	owed(t, q, "2026.1210.1")
	if err := q.InsertPin(ctx, store.InsertPinParams{ID: uuid.NewString(), Repository: "app-svc",
		ManifestPath: "pom.xml", Ecosystem: "maven", Name: "eu.wohlben.qits:lib", Version: "2026.1201.1",
		Kind: "INTERNAL", Location: "arg:BROWSER_BASE"}); err != nil {
		t.Fatal(err)
	}
	openID := uuid.NewString()
	opened := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
	old, _ := json.Marshal([]pending.Change{{Ecosystem: "maven", ManifestPath: "pom.xml", Name: "eu.wohlben.qits:lib",
		To: "2026.1210.1", Location: ptr("FROM:qits/build-images/node-browser-base")}})
	if err := q.UpsertReleaseRequestMemo(ctx, store.UpsertReleaseRequestMemoParams{RequestID: openID, Repository: "app-svc",
		Opened: false, Purpose: ptr("INLINE"), Branch: ptr("main"), Changes: ptr(string(old)), UpdatedAt: opened}); err != nil {
		t.Fatal(err)
	}
	rel := &fakeRelease{
		listing: bump.RequestListing{Readable: true, Requests: []bump.ListedRequest{{ID: openID, State: "PENDING", Open: true}}},
		answer:  bump.RequestOutcome{Outcome: "REQUESTED", RequestID: openID, Placement: "JOINED"},
	}
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	if _, err := dispatcher(q, rel, &now).Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if len(rel.asks) != 1 {
		t.Fatalf("want one ask, got %d", len(rel.asks))
	}
	if ch := rel.asks[0].changes; len(ch) != 1 || ch[0].Location == nil || *ch[0].Location != "arg:BROWSER_BASE" {
		t.Fatalf("ask = %+v", rel.asks[0])
	}
	memo, err := q.GetReleaseRequestMemo(ctx, openID)
	if err != nil || memo.Changes == nil {
		t.Fatalf("memo = %+v, %v", memo, err)
	}
	var got []pending.Change
	_ = json.Unmarshal([]byte(*memo.Changes), &got)
	if len(got) != 1 || got[0].Location == nil || *got[0].Location != "arg:BROWSER_BASE" {
		t.Fatalf("memo changes = %s", *memo.Changes)
	}
}

// A release in flight is not asked: its tag is cut.
func TestNoAskWhileOnlyAReleaseIsInFlight(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.OpenDB(t))
	owed(t, q, "2026.1210.1")
	pin(t, q)
	rel := &fakeRelease{listing: bump.RequestListing{Readable: true,
		Requests: []bump.ListedRequest{{ID: uuid.NewString(), State: "RELEASED", InFlight: true}}}}
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	if _, err := dispatcher(q, rel, &now).Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if len(rel.asks) != 0 || len(rel.opens) != 0 {
		t.Fatalf("want nothing asked, got asks %d opens %d", len(rel.asks), len(rel.opens))
	}
}

// With bumps switched off, nothing is asked.
func TestNoAskWhenBumpsAreOff(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.OpenDB(t))
	owed(t, q, "2026.1210.1")
	pin(t, q)
	rel := &fakeRelease{listing: bump.RequestListing{Readable: true,
		Requests: []bump.ListedRequest{{ID: uuid.NewString(), State: "PENDING", Open: true}}}}
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	d := dispatcher(q, rel, &now)
	d.Cfg.BumpInternalAuto = false
	if _, err := d.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if len(rel.asks) != 0 {
		t.Fatalf("want no ask, got %d", len(rel.asks))
	}
}

// Pact states that come after the request has opened wait for the next one;
// an owed change is still asked for, and takes them along.
func TestLatePactStatesDoNotStartAnOpenRequestOver(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.OpenDB(t))
	owed(t, q, "2026.1201.1") // what is pinned: nothing is owed
	pin(t, q)
	if err := q.InsertPin(ctx, store.InsertPinParams{ID: uuid.NewString(), Repository: "app-svc", ManifestPath: "pom.xml", Ecosystem: "maven",
		Name: "eu.wohlben.qits:up-golden-masters", Version: "2026.1201.1", Kind: "INTERNAL", Location: "property:states.version"}); err != nil {
		t.Fatal(err)
	}
	if err := q.UpsertLatest(ctx, store.UpsertLatestParams{ID: uuid.NewString(), Ecosystem: "maven",
		Name: "eu.wohlben.qits:up-golden-masters", Latest: ptr("2026.1210.1"), CheckedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	openID := uuid.NewString()
	rel := &fakeRelease{
		listing: bump.RequestListing{Readable: true, Requests: []bump.ListedRequest{{ID: openID, State: "FOLDED", Open: true, OpenedAt: now.Add(-bump.Opening - time.Second)}}},
		answer:  bump.RequestOutcome{Outcome: "REQUESTED", RequestID: openID, Placement: "JOINED"},
	}
	d := dispatcher(q, rel, &now)
	tick := func() {
		t.Helper()
		if _, err := d.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if tick(); len(rel.asks)+len(rel.opens) != 0 {
		t.Fatalf("asks %+v, opens %+v, want none", rel.asks, rel.opens)
	}
	owed(t, q, "2026.1211.1")
	now = now.Add(2 * time.Minute)
	if tick(); len(rel.asks) != 1 || len(rel.asks[0].changes) != 2 {
		t.Fatalf("asks = %+v, want one with both changes", rel.asks)
	}
}

// While the request opens, pact states alone still go in.
func TestAnOpeningRequestTakesPactStates(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.OpenDB(t))
	owed(t, q, "2026.1201.1")
	if err := q.InsertPin(ctx, store.InsertPinParams{ID: uuid.NewString(), Repository: "app-svc", ManifestPath: "pom.xml", Ecosystem: "maven",
		Name: "eu.wohlben.qits:up-golden-masters", Version: "2026.1201.1", Kind: "INTERNAL", Location: "property:states.version"}); err != nil {
		t.Fatal(err)
	}
	if err := q.UpsertLatest(ctx, store.UpsertLatestParams{ID: uuid.NewString(), Ecosystem: "maven",
		Name: "eu.wohlben.qits:up-golden-masters", Latest: ptr("2026.1210.1"), CheckedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	openID := uuid.NewString()
	rel := &fakeRelease{
		listing: bump.RequestListing{Readable: true, Requests: []bump.ListedRequest{{ID: openID, State: "FOLDED", Open: true, OpenedAt: now.Add(-time.Minute)}}},
		answer:  bump.RequestOutcome{Outcome: "REQUESTED", RequestID: openID, Placement: "JOINED"},
	}
	if _, err := dispatcher(q, rel, &now).Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if len(rel.asks) != 1 {
		t.Fatalf("asks = %+v, want one", rel.asks)
	}
}
