package bump_test

import (
	"context"
	"reflect"
	"sort"
	"testing"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// fakePublished is the registries' published versions by coordinate; a
// coordinate it does not know answers a failed lookup.
type fakePublished map[string][]string

func (f fakePublished) Published(context.Context) pending.PublishedVersions { return f }

func (f fakePublished) Lookup(_, _, name string) pending.PublishedLookup {
	vs, ok := f[name]
	if !ok {
		return pending.PublishedLookup{Error: "unknown"}
	}
	return pending.PublishedLookup{OK: true, Versions: vs}
}

func holding(globs string) repoOpt {
	return func(p *store.UpsertRepositoryParams) { p.Holds = &globs }
}

// pin records a Maven pin of lib in repo at ver, read through location, with
// its mt_latest row at latest ("" for none).
func (e *estate) pin(repo, lib, ver, location, latest string) {
	e.t.Helper()
	ctx := context.Background()
	if latest != "" {
		if err := e.q.UpsertLatest(ctx, store.UpsertLatestParams{ID: uuid.NewString(), Ecosystem: "maven",
			Name: lib, Latest: &latest, CheckedAt: noon}); err != nil {
			e.t.Fatal(err)
		}
	}
	if err := e.q.InsertPin(ctx, store.InsertPinParams{ID: uuid.NewString(), Repository: repo,
		ManifestPath: "pom.xml", Ecosystem: "maven", Name: lib, Version: ver,
		Kind: "INTERNAL", Location: location}); err != nil {
		e.t.Fatal(err)
	}
}

func openedNames(rel *scripted) []string {
	var out []string
	for _, o := range rel.opens {
		for _, c := range o.changes {
			out = append(out, o.repoID+" "+c.Name+" "+c.To)
		}
	}
	sort.Strings(out)
	return out
}

// A dependency maintenance.yml holds is never dispatched; the repository's
// other changes still are, and a repository whose every change is held has
// nothing to dispatch (qits-4318).
func TestHeldDependenciesAreNotDispatched(t *testing.T) {
	e := newEstate(t)
	e.repo("app", catalog("cat-app"), holding(`["org.springframework:*"]`))
	e.behind("app", "org.springframework:spring-core")
	e.behind("app", "eu.wohlben.qits:free-lib")
	e.repo("frozen", catalog("cat-frozen"), holding(`["eu.wohlben.qits:frozen-*"]`))
	e.behind("frozen", "eu.wohlben.qits:frozen-lib")

	rel := &scripted{mainOnly: bump.RequestOutcome{Outcome: "REQUESTED"}}
	now := noon
	if _, err := newDispatcher(e, rel, roomMB(16000), &now).Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{"cat-app eu.wohlben.qits:free-lib 2026.1210.1"}
	if got := openedNames(rel); !reflect.DeepEqual(got, want) {
		t.Fatalf("opened %v, want %v", got, want)
	}
	if r := e.repository("frozen"); r.OwedSince != nil {
		t.Errorf("frozen is stamped owed at %v with every change held", r.OwedSince)
	}
}

// A shared property moves only to the highest version every reader of it
// has published, once for the property; with one reader up to date and only
// the other behind, the up-to-date reader still counts (qits-4318).
func TestSharedPropertiesAreDispatchedAtTheCommonVersion(t *testing.T) {
	const (
		loc    = "property:qits.eventstream.version"
		api    = "eu.wohlben.qits:eventstream-api"
		client = "eu.wohlben.qits:eventstream-client"
	)
	seed := func(t *testing.T) *estate {
		e := newEstate(t)
		e.repo("app", catalog("cat-app"))
		e.pin("app", api, "2026.1201.1", loc, "2026.1210.1")
		e.pin("app", client, "2026.1201.1", loc, "2026.1201.1") // up to date
		return e
	}

	t.Run("one reader never published at the newer version is not dispatched", func(t *testing.T) {
		e := seed(t)
		rel := &scripted{mainOnly: bump.RequestOutcome{Outcome: "REQUESTED"}}
		now := noon
		d := newDispatcher(e, rel, roomMB(16000), &now)
		d.Published = fakePublished{
			api:    {"2026.1201.1", "2026.1205.1", "2026.1210.1"},
			client: {"2026.1201.1"},
		}
		if _, err := d.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(rel.opens) != 0 {
			t.Fatalf("opened %v, want nothing", openedNames(rel))
		}
	})

	t.Run("both published is dispatched once at the highest common version", func(t *testing.T) {
		e := seed(t)
		rel := &scripted{mainOnly: bump.RequestOutcome{Outcome: "REQUESTED"}}
		now := noon
		d := newDispatcher(e, rel, roomMB(16000), &now)
		d.Published = fakePublished{
			api:    {"2026.1201.1", "2026.1205.1", "2026.1210.1"},
			client: {"2026.1201.1", "2026.1205.1", "2026.1211.1-SNAPSHOT"},
		}
		if _, err := d.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(rel.opens) != 1 {
			t.Fatalf("opens = %d, want 1", len(rel.opens))
		}
		want := []pending.Change{{Ecosystem: "maven", ManifestPath: "pom.xml", Name: api,
			From: ptr("2026.1201.1"), To: "2026.1205.1", Location: ptr(loc)}}
		if got := rel.opens[0].changes; !reflect.DeepEqual(got, want) {
			t.Fatalf("changes = %+v, want %+v", got, want)
		}
	})
}
