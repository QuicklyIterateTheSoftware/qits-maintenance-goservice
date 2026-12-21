package deployedpacts_test

// Scenario parity with the retired Java DeployedPactsApiTest,
// DeployedPactInteractionsApiTest and UserflowTracesApiTest (qits-4301).

import (
	"encoding/json"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/deployedpacts"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

const (
	eJPConsumer = "qits-c-service"
	eJPProvider = "qits-p-service"
	eJPPinner   = "qits-r-service"
	eJPPactVer  = "2026.1101.1"
	eJPCarried  = "2026.1120.1"
)

// eJPArtifact records an artifact with an explicit section.
func eJPArtifact(f *fixture, eco, name, ver, repo string, section *string) {
	f.t.Helper()
	if _, err := f.q.UpsertArtifact(f.ctx, store.UpsertArtifactParams{
		ID: uuid.NewString(), Ecosystem: eco, Name: name, Version: ver, Repository: sp(repo), Section: section, OccurredAt: released,
	}); err != nil {
		f.t.Fatal(err)
	}
}

// eJPSeedCarrierConsumer seeds a consumer of eJPProvider that is not deployed as
// an application: it can only be served through an internal pin on something it
// released at eJPCarried, whose release published the image qits/qits-c.
func eJPSeedCarrierConsumer(f *fixture) {
	f.repo(eJPConsumer, nil, nil, "OK")
	f.repo(eJPPinner, nil, nil, "OK")
	f.artifact("maven", "eu.wohlben.qits:"+eJPConsumer+"-pacts-"+eJPProvider, eJPPactVer, sp(eJPConsumer), released)
	f.artifact("docker", "qits/qits-c", eJPCarried, sp(eJPConsumer), released)
}

// DeployedPactsApiTest: aVersionAPinCarriesAnImageAtServesLikeADeployedOne (control),
// aPinOfAContractCarriesNoVersion, aPinOfAPactJarAnnouncedAsAnArtifactCarriesNoVersion,
// aPinOfAGoldenMastersPackageAnnouncedAsAnArtifactCarriesNoVersion,
// aPinWhoseReleaseHasNoImageAddsNothing.
func TestJavaDeployedPactsApi_PinCarriage(t *testing.T) {
	cases := []struct {
		name    string
		pinned  string
		version string
		section *string
		want    []string
	}{
		{"a library pinned at a version whose release has an image serves it", "eu.wohlben.qits:qits-c-api", eJPCarried, nil, []string{eJPCarried}},
		{"a pin of a contract carries no version", "eu.wohlben.qits:qits-c-contract", eJPCarried, sp("contracts"), nil},
		{"a pin of a pact jar announced as an artifact carries no version", "eu.wohlben.qits:" + eJPConsumer + "-pacts-qits-x-service", eJPCarried, nil, nil},
		{"a pin of a golden masters package announced as an artifact carries no version", "eu.wohlben.qits:qits-c-golden-masters", eJPCarried, nil, nil},
		{"a pin whose release has no image adds nothing", "eu.wohlben.qits:qits-c-api", "2026.1130.1", nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			eJPSeedCarrierConsumer(f)
			eJPArtifact(f, "maven", c.pinned, c.version, eJPConsumer, c.section)
			f.pin(eJPPinner, "maven", c.pinned, c.version, "INTERNAL")

			got, err := f.svc.Of(f.ctx, eJPProvider)
			if err != nil {
				t.Fatal(err)
			}
			if c.want == nil {
				if len(got.Pacts) != 0 {
					t.Fatalf("pacts = %+v, want none", got.Pacts)
				}
				return
			}
			if len(got.Pacts) != 1 || !reflect.DeepEqual(got.Pacts[0].DeployedVersions, c.want) || got.Pacts[0].PactVersion != eJPPactVer {
				t.Fatalf("pacts = %+v, want one at %s serving %v", got.Pacts, eJPPactVer, c.want)
			}
		})
	}
}

// DeployedPactsApiTest.aDeployedPactPinCarriesNoImage: the keep-set's pact row
// derives no docker row, even when the consumer released an image at the pact's version.
func TestJavaDeployedPactsApi_ADeployedPactPinCarriesNoImage(t *testing.T) {
	f := newFixture(t)
	eJPSeedCarrierConsumer(f)
	eJPArtifact(f, "maven", "eu.wohlben.qits:qits-c-api", eJPCarried, eJPConsumer, nil)
	f.artifact("docker", "qits/qits-c", eJPPactVer, sp(eJPConsumer), released)
	f.pin(eJPPinner, "maven", "eu.wohlben.qits:qits-c-api", eJPCarried, "INTERNAL")

	inv := inventory.Service{
		Q:             f.q,
		Graph:         graph.Service{Q: f.q},
		Deployed:      f.deployed,
		DeployedPacts: f.svc,
		Log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	src, err := inv.Pins(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var pactPin, carriedImage bool
	for _, p := range src.Pins {
		switch {
		case p.Ecosystem == "maven" && p.Name == "eu.wohlben.qits:"+eJPConsumer+"-pacts-"+eJPProvider && p.Version == eJPPactVer:
			pactPin = true
		case p.Ecosystem == "docker" && p.Version == eJPCarried:
			carriedImage = true
		case p.Ecosystem == "docker" && p.Version == eJPPactVer:
			t.Fatalf("the pact pin derived an image row: %+v", p)
		}
	}
	if !pactPin || !carriedImage {
		t.Fatalf("pact pin %v, carried image %v in %+v", pactPin, carriedImage, src.Pins)
	}
}

// DeployedPactsApiTest.onlyPublishedPactVersionsAreNamed: a served version names
// the published pact it floors to, never itself or an unpublished version.
func TestJavaDeployedPactsApi_OnlyPublishedPactVersionsAreNamed(t *testing.T) {
	f := newFixture(t)
	f.artifact("maven", "eu.wohlben.qits:"+eJPConsumer+"-pacts-"+eJPProvider, "2026.1101.1", sp(eJPConsumer), released)
	f.artifact("maven", "eu.wohlben.qits:"+eJPConsumer+"-pacts-"+eJPProvider, "2026.1301.1", sp(eJPConsumer), released)
	f.deploy(eJPConsumer, "qits-c", "2026.1201.5")

	pins, err := f.svc.DeployedPactPins(f.ctx, f.deployed.byApp)
	if err != nil {
		t.Fatal(err)
	}
	if len(pins) != 1 || pins[0].PactVersion != "2026.1101.1" || !reflect.DeepEqual(pins[0].DeployedVersions, []string{"2026.1201.5"}) {
		t.Fatalf("pins = %+v", pins)
	}
}

// DeployedPactInteractionsApiTest.anArchivedConsumerIsExcludedFromInteractions
func TestJavaDeployedPactInteractionsApi_AnArchivedConsumerIsExcluded(t *testing.T) {
	f := newFixture(t)
	const old = "qits-old-app"
	f.repo(eJPConsumer, nil, nil, "OK")
	f.repo(old, nil, nil, "ARCHIVED")
	for _, c := range []string{eJPConsumer, old} {
		f.edges(c, eJPProvider)
		f.seedPact(c, eJPProvider, eJPPactVer, []row{opRow("x", "GET", "/p/api/things", "listThings", "some things")})
		f.deploy(c, c, "2026.1201.1")
	}

	got, err := f.svc.Interactions(f.ctx, eJPProvider)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Pacts) != 1 || got.Pacts[0].ConsumerRepository != eJPConsumer || len(got.Pacts[0].Interactions) != 1 {
		t.Fatalf("pacts = %+v", got.Pacts)
	}
	if n := f.jars.calls[old+"-pacts-"+eJPProvider+":"+eJPPactVer]; n != 0 {
		t.Fatalf("the archived consumer's jar was downloaded %d times", n)
	}
}

// DeployedPactInteractionsApiTest.aJarWithoutAPactOnTheProviderFailsTheAnswer
func TestJavaDeployedPactInteractionsApi_AJarWithoutAPactOnTheProviderFails(t *testing.T) {
	f := newFixture(t)
	f.edges(eJPConsumer, eJPProvider)
	f.artifact("maven", "eu.wohlben.qits:"+eJPConsumer+"-pacts-"+eJPProvider, eJPPactVer, sp(eJPConsumer), released)
	f.jars.jars[eJPConsumer+"-pacts-"+eJPProvider+":"+eJPPactVer] = buildJar(t, map[string]string{
		"pacts/" + eJPConsumer + "_qits-other-service.json": pactJSON(eJPConsumer, "qits-other-service", nil),
	})
	f.deploy(eJPConsumer, "qits-c", "2026.1201.1")

	_, err := f.svc.Interactions(f.ctx, eJPProvider)
	requireDomainError(t, err, deployedpacts.ErrPactJarUnreadable, "")
	if !strings.Contains(err.Error(), "the jar holds no pacts/*_"+eJPProvider+".json") {
		t.Fatalf("message = %q", err.Error())
	}
}

// UserflowTracesApiTest.aTriggerNamesTheEventItStartsWithAndAWildcardReactsToNothing
func TestJavaUserflowTracesApi_EventTriggersAndWildcard(t *testing.T) {
	f := newFixture(t)
	const (
		ui       = "qits-ui-app"
		prov     = "qits-p-service"
		other    = "qits-o-service"
		listener = "qits-listener-service"
		wild     = "qits-wild-service"
		ver      = "2026.1201.1"
	)
	for _, r := range []string{ui, prov, other, listener, wild} {
		f.deploy(r, r, "2026.1201.100")
	}
	f.edges(ui, prov)
	f.edges(listener, other)
	f.edges(wild, other)
	f.seedPact(ui, prov, ver, []row{uiRow(ui, "go", "", "POST", "/p/api/do", "doIt", "s")})
	f.seedPact(listener, other, ver, []row{evRow("Happened when status=done", "GET", "/o/api/a", "getA", "a")})
	f.seedPact(wild, other, ver, []row{evRow("*", "GET", "/o/api/b", "getB", "b")})
	f.seedGM(prov, "qits-p-golden-masters", ver,
		`{"publishesRecorded":true,"states":[{"name":"s","operations":[{"operationId":"doIt","publishes":["Happened"]}]}]}`)

	got, err := f.svc.Traces(f.ctx, ui, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Traces) != 1 || len(got.Traces[0].Calls) != 1 {
		t.Fatalf("traces = %+v", got.Traces)
	}
	call := got.Traces[0].Calls[0]
	if !call.EventsRecorded || len(call.Publishes) != 1 || call.Publishes[0].Event != "Happened" {
		t.Fatalf("publishes = %+v", call.Publishes)
	}
	reactions := call.Publishes[0].Reactions
	if len(reactions) != 1 || reactions[0].Consumer != listener || *reactions[0].OperationID != "getA" {
		t.Fatalf("reactions = %+v", reactions)
	}
}

// UserflowTracesApiTest.theAnswerIsByteIdenticalAcrossTwoCalls
func TestJavaUserflowTracesApi_TheAnswerIsByteIdenticalAcrossTwoCalls(t *testing.T) {
	f := newFixture(t)
	seedTraceScenario(f)
	var answers [][]byte
	for range 2 {
		got, err := f.svc.Traces(f.ctx, "qits-landing-app", "")
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		answers = append(answers, raw)
		f.svc.ForgetCaches()
	}
	if string(answers[0]) != string(answers[1]) {
		t.Fatalf("answers differ:\n%s\n%s", answers[0], answers[1])
	}
}

// UserflowTracesApiTest.noConsumerIsABadRequestAndAnUnknownOneIsEmpty (the unknown half).
func TestJavaUserflowTracesApi_AnUnknownConsumerIsEmpty(t *testing.T) {
	f := newFixture(t)
	f.deployed.err = io.ErrUnexpectedEOF // an unknown consumer never needs to ask
	got, err := f.svc.Traces(f.ctx, "qits-nobody", "")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(got)
	if string(raw) != `{"consumer":"qits-nobody","traces":[],"unresolved":[]}` {
		t.Fatalf("answer = %s", raw)
	}
}
