package bump_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

const (
	adoptedPact = "eu.wohlben.qits:cons-pacts-prov"
	siblingPact = "eu.wohlben.qits:other-pacts-prov"
	adoptedAt   = "2026.1210.1"
)

// pactEdge records that consumer declares a pact against provider.
func (e *estate) pactEdge(consumer, provider string) {
	e.t.Helper()
	if err := e.q.InsertPactEdge(context.Background(), store.InsertPactEdgeParams{ID: uuid.NewString(),
		ConsumerRepository: consumer, ProviderRepository: provider}); err != nil {
		e.t.Fatal(err)
	}
}

// latest records lib's mt_latest row at v.
func (e *estate) latest(lib, v string) {
	e.t.Helper()
	if err := e.q.UpsertLatest(context.Background(), store.UpsertLatestParams{ID: uuid.NewString(), Ecosystem: "maven",
		Name: lib, Latest: &v, CheckedAt: noon}); err != nil {
		e.t.Fatal(err)
	}
}

// pactEstate is a provider "prov" that already pins one sibling pact jar
// (other-pacts-prov, up to date) and whose consumer "cons" declares a pact
// against it that prov does not pin yet, published at adoptedAt.
func pactEstate(t *testing.T, opts ...repoOpt) *estate {
	e := newEstate(t)
	e.repo("prov", append([]repoOpt{catalog("cat-prov")}, opts...)...)
	e.repo("cons", catalog("cat-cons"))
	e.pin("prov", siblingPact, "1.0", "dep:other", "")
	e.pactEdge("cons", "prov")
	e.latest(adoptedPact, adoptedAt)
	return e
}

func adoptionChange() pending.Change {
	return pending.Change{Ecosystem: "maven", ManifestPath: "pom.xml", Name: adoptedPact,
		From: nil, To: adoptedAt, Location: ptr(pending.LocationPrefixPactAdopt + adoptedPact)}
}

func publishedPact() fakePublished {
	return fakePublished{adoptedPact: {"2026.1201.1", adoptedAt}}
}

func tick(t *testing.T, e *estate, published bump.PublishedSource) *scripted {
	t.Helper()
	rel := &scripted{mainOnly: bump.RequestOutcome{Outcome: "REQUESTED"}}
	now := noon
	d := newDispatcher(e, rel, roomMB(16000), &now)
	d.Published = published
	if _, err := d.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	return rel
}

// A provider that owes only a first-pin pact adoption is a candidate, and
// the adoption is dispatched with no From at the published latest
// (qits-4333).
func TestAdoptionOnlyProviderIsDispatched(t *testing.T) {
	e := pactEstate(t)
	rel := tick(t, e, publishedPact())
	if len(rel.opens) != 1 || rel.opens[0].repoID != "cat-prov" {
		t.Fatalf("opens = %+v, want one for cat-prov", rel.opens)
	}
	want := []pending.Change{adoptionChange()}
	if got := rel.opens[0].changes; !reflect.DeepEqual(got, want) {
		t.Fatalf("changes = %+v, want %+v", got, want)
	}
}

// A provider behind on a pin and owing an adoption dispatches both.
func TestBehindPinAndAdoptionAreDispatchedTogether(t *testing.T) {
	e := pactEstate(t)
	e.pin("prov", "eu.wohlben.qits:lib-y", "2026.1201.1", "", "2026.1210.1")
	rel := tick(t, e, publishedPact())
	if len(rel.opens) != 1 {
		t.Fatalf("opens = %d, want 1", len(rel.opens))
	}
	got := map[string]pending.Change{}
	for _, c := range rel.opens[0].changes {
		got[c.Name] = c
	}
	if len(got) != 2 {
		t.Fatalf("changes = %+v, want lib-y and the adoption", rel.opens[0].changes)
	}
	if c := got["eu.wohlben.qits:lib-y"]; c.From == nil || *c.From != "2026.1201.1" || c.To != "2026.1210.1" {
		t.Fatalf("lib-y change = %+v", c)
	}
	if c := got[adoptedPact]; !reflect.DeepEqual(c, adoptionChange()) {
		t.Fatalf("adoption change = %+v, want %+v", c, adoptionChange())
	}
}

// Without any sibling pact pin the provider has not opted into pacts, so
// nothing is owed and it is no candidate.
func TestProviderWithoutSiblingPactOwesNoAdoption(t *testing.T) {
	e := newEstate(t)
	e.repo("prov", catalog("cat-prov"))
	e.repo("cons", catalog("cat-cons"))
	e.pactEdge("cons", "prov")
	e.latest(adoptedPact, adoptedAt)

	rel := tick(t, e, publishedPact())
	if len(rel.opens) != 0 {
		t.Fatalf("opened %v, want nothing", openedNames(rel))
	}
	now := noon
	if s := standing(t, newDispatcher(e, nil, roomMB(16000), &now)); s.Owed != 0 {
		t.Fatalf("owed = %d, want 0: %+v", s.Owed, s.Standing)
	}
}

// An adoption whose coordinate is not published, has no latest, or is held
// is not dispatched, and a provider owing nothing else is no candidate.
func TestUnpublishedOrHeldAdoptionsAreNotDispatched(t *testing.T) {
	cases := []struct {
		name      string
		seed      func(t *testing.T) *estate
		published bump.PublishedSource
	}{
		{name: "registry does not know the coordinate", seed: func(t *testing.T) *estate { return pactEstate(t) },
			published: fakePublished{}},
		{name: "registry lacks the latest version", seed: func(t *testing.T) *estate { return pactEstate(t) },
			published: fakePublished{adoptedPact: {"2026.1201.1"}}},
		{name: "no latest row", published: publishedPact(), seed: func(t *testing.T) *estate {
			e := newEstate(t)
			e.repo("prov", catalog("cat-prov"))
			e.repo("cons", catalog("cat-cons"))
			e.pin("prov", siblingPact, "1.0", "dep:other", "")
			e.pactEdge("cons", "prov")
			return e
		}},
		{name: "held by maintenance.yml", published: publishedPact(), seed: func(t *testing.T) *estate {
			return pactEstate(t, holding(`["eu.wohlben.qits:*-pacts-*"]`))
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := c.seed(t)
			rel := tick(t, e, c.published)
			if len(rel.opens) != 0 {
				t.Fatalf("opened %v, want nothing", openedNames(rel))
			}
			if r := e.repository("prov"); r.OwedSince != nil {
				t.Errorf("prov is stamped owed at %v with nothing to dispatch", r.OwedSince)
			}
		})
	}
}

// Inventory's pending count and the dispatcher's changes agree on the same
// estate: what one shows as owed the other dispatches.
func TestInventoryPendingAgreesWithDispatchedChanges(t *testing.T) {
	e := pactEstate(t)
	e.pin("prov", "eu.wohlben.qits:lib-y", "2026.1201.1", "", "2026.1210.1")
	published := publishedPact()

	inv := inventory.Service{Q: e.q, Published: published}
	repos, err := inv.Repositories(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	pendingByRepo := map[string]int{}
	for _, r := range repos {
		pendingByRepo[r.Name] = int(r.Pending)
	}

	rel := tick(t, e, published)
	changesByRepo := map[string]int{}
	for _, o := range rel.opens {
		changesByRepo[o.repoID] += len(o.changes)
	}
	if pendingByRepo["prov"] != 2 || changesByRepo["cat-prov"] != pendingByRepo["prov"] {
		t.Fatalf("inventory pending %v, dispatched changes %v", pendingByRepo, changesByRepo)
	}
	if pendingByRepo["cons"] != 0 || changesByRepo["cat-cons"] != 0 {
		t.Fatalf("cons: inventory pending %d, dispatched %d", pendingByRepo["cons"], changesByRepo["cat-cons"])
	}
}
