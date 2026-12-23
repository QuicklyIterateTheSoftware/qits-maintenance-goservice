package deployedpacts_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// The tools a person runs from a clone of main (qits-4840) and the apps people
// install from the APK store (qits-5010): no deployment, no pin and no image
// names the version in use.
const (
	bootstrap     = "qits-bootstrap-cli"
	bootstrapPact = "eu.wohlben.qits:" + bootstrap + "-pacts-" + runnerProvider
)

// tool is a repository of archetype with a pact against runnerProvider at
// 2026.1201.1 and 2026.1220.1, released at versions, oldest first.
func (f *fixture) tool(name, archetype, status string, versions ...string) {
	f.t.Helper()
	if err := f.q.UpsertRepository(f.ctx, store.UpsertRepositoryParams{
		Name: name, Project: sp("p"), Archetype: sp(archetype), CatalogID: sp("id-" + name), Status: status, DependencyBumps: true,
	}); err != nil {
		f.t.Fatal(err)
	}
	f.edges(name, runnerProvider)
	for _, ver := range []string{"2026.1201.1", "2026.1220.1"} {
		f.seedPact(name, runnerProvider, ver, []row{
			uiRow("tool", "ask", "", "GET", "/egress/api/credentials", "getCredential", "a credential")})
	}
	for i, ver := range versions {
		if _, err := f.q.UpsertRelease(f.ctx, store.UpsertReleaseParams{
			ID: uuid.NewString(), Repository: name, Version: ver, Sha: "abc", OccurredAt: released.Add(time.Duration(i) * time.Hour), OnMain: true,
		}); err != nil {
			f.t.Fatal(err)
		}
		f.releaseProviders(name, ver, runnerProvider)
	}
}

func TestAToolRunFromItsMainCountsAtItsNewestRelease(t *testing.T) {
	const older, newest = "2026.1202.9", "2026.1223.70824"
	inUse := map[string][]string{bootstrap + "@2026.1220.1": {newest}}
	cases := []struct {
		name string
		seed func(f *fixture)
		want map[string][]string
	}{
		{"releases that carry only contracts", func(f *fixture) {
			f.tool(bootstrap, "CLI", "OK", older, newest)
			f.artifact("maven", "eu.wohlben.qits:qits-bootstrap-golden-masters", newest, sp(bootstrap), released)
		}, inUse},
		{"the pact is older than the release: published only when it changed", func(f *fixture) {
			f.tool(bootstrap, "CLI", "OK", older)
		}, map[string][]string{bootstrap + "@2026.1201.1": {older}}},
		{"no release yet", func(f *fixture) { f.tool(bootstrap, "CLI", "OK") }, map[string][]string{}},
		{"an archived tool", func(f *fixture) { f.tool(bootstrap, "CLI", "ARCHIVED", newest) }, map[string][]string{}},
		{"a tool whose releases carry an image is deployed or not", func(f *fixture) {
			f.tool(bootstrap, "CLI", "OK", newest)
			f.artifact("docker", "qits/tool", older, sp(bootstrap), released)
		}, map[string][]string{}},
		{"a binary recorded under the catalogue id", func(f *fixture) {
			f.tool(bootstrap, "CLI", "OK", newest)
			f.artifact("daemon", "tool", older, sp("id-"+bootstrap), released)
		}, map[string][]string{}},
		{"a library's pacts travel inside its consumers", func(f *fixture) {
			f.tool("qits-some-javalib", "LIBRARY", "OK", newest)
		}, map[string][]string{}},
		{"an app installed from the APK store", func(f *fixture) {
			f.tool("qits-some-kotlinapp", "APP", "OK", older, newest)
		}, map[string][]string{"qits-some-kotlinapp@2026.1220.1": {newest}}},
		{"an app whose APK is recorded", func(f *fixture) {
			f.tool("qits-some-kotlinapp", "APP", "OK", newest)
			f.artifact("apk", "qits-some-kotlinapp", newest, sp("qits-some-kotlinapp"), released)
		}, map[string][]string{"qits-some-kotlinapp@2026.1220.1": {newest}}},
		{"an app whose releases carry an image is deployed or not", func(f *fixture) {
			f.tool("qits-some-app", "APP", "OK", newest)
			f.artifact("docker", "qits/some-app", older, sp("qits-some-app"), released)
		}, map[string][]string{}},
		{"the newest release no longer calls the provider", func(f *fixture) {
			f.tool(bootstrap, "CLI", "OK", older, newest)
			f.releaseProviders(bootstrap, newest, "qits-another-service")
		}, map[string][]string{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			c.seed(f)
			if got := servedPacts(t, f); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("pacts = %v, want %v", got, c.want)
			}
		})
	}
}

// The keep-set holds the pact jar, or the gc would delete what a build fetches.
func TestAToolsPactIsInTheKeepSet(t *testing.T) {
	f := newFixture(t)
	f.tool(bootstrap, "CLI", "OK", "2026.1223.1")
	pins, err := f.svc.DeployedPactPins(f.ctx, nil)
	if err != nil || len(pins) != 1 || pins[0].GroupID+":"+pins[0].ArtifactID != bootstrapPact || pins[0].PactVersion != "2026.1220.1" {
		t.Fatalf("pins = %+v (%v)", pins, err)
	}
	inter, err := f.svc.Interactions(f.ctx, runnerProvider)
	if err != nil || len(inter.Pacts) != 1 || inter.Pacts[0].ConsumerRepository != bootstrap || len(inter.Pacts[0].Interactions) != 1 {
		t.Fatalf("interactions = %+v (%v)", inter, err)
	}
}
