package sbom_test

// Scenario parity with the retired Java CycloneDxParserTest, SbomIngestServiceTest
// and the sbom-row half of SbomGraphStoreTest (qits-4301).

import (
	"context"
	"testing"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbom"
)

// --- CycloneDxParserTest -----------------------------------------------------------

func TestJavaCycloneDxParser_EveryPurlIsReadIntoTheSpellingMtPinUsesAndTheStringIsKept(t *testing.T) {
	p := sbom.ParseCycloneDX([]byte(`{
	  "metadata": {"component": {"bom-ref": "root"}},
	  "components": [
	    {"bom-ref": "m", "purl": "pkg:maven/org.example/lib@1.2.3?type=jar"},
	    {"bom-ref": "u", "name": "requests", "version": "2.0", "purl": "pkg:pypi/requests@2.0"}
	  ]
	}`))
	if len(p.Components) != 2 {
		t.Fatalf("components = %+v", p.Components)
	}
	m := p.Components[0]
	if str(m.Ecosystem) != "maven" || m.Name != "org.example:lib" || str(m.Version) != "1.2.3" {
		t.Errorf("maven component = %s %s %s", str(m.Ecosystem), m.Name, str(m.Version))
	}
	if str(m.Purl) != "pkg:maven/org.example/lib@1.2.3?type=jar" {
		t.Errorf("purl string = %q, want it kept as written", str(m.Purl))
	}
	// anUnmappablePurlIsKeptWithANullEcosystemAndTheStringSurvives
	u := p.Components[1]
	if u.Ecosystem != nil || u.Name != "requests" || str(u.Version) != "2.0" || str(u.Purl) != "pkg:pypi/requests@2.0" {
		t.Errorf("unmappable component = eco %s name %s ver %s purl %s", str(u.Ecosystem), u.Name, str(u.Version), str(u.Purl))
	}
}

func TestJavaCycloneDxParser_AnNpmDocumentLandsUnderTheScopedSpelling(t *testing.T) {
	p := sbom.ParseCycloneDX([]byte(`{
	  "metadata": {"component": {"bom-ref": "root"}},
	  "components": [
	    {"bom-ref": "a", "name": "ui", "group": "@qits", "purl": "pkg:npm/%40qits/ui@2.0.0"},
	    {"bom-ref": "b", "name": "left-pad", "purl": "pkg:npm/left-pad@1.3.0"}
	  ],
	  "dependencies": [{"ref": "root", "dependsOn": ["a"]}]
	}`))
	if len(p.Components) != 2 {
		t.Fatalf("components = %+v", p.Components)
	}
	for i, want := range [][3]string{{"npm", "@qits/ui", "2.0.0"}, {"npm", "left-pad", "1.3.0"}} {
		c := p.Components[i]
		if got := [3]string{str(c.Ecosystem), c.Name, str(c.Version)}; got != want {
			t.Errorf("component %d = %v, want %v", i, got, want)
		}
	}
	if !p.Components[0].Direct || p.Components[1].Direct {
		t.Errorf("direct flags = %v %v", p.Components[0].Direct, p.Components[1].Direct)
	}
}

func TestJavaCycloneDxParser_ACycleInTheAdjacencyIsRecordedRatherThanRefused(t *testing.T) {
	p := sbom.ParseCycloneDX([]byte(`{
	  "metadata": {"component": {"bom-ref": "root"}},
	  "components": [{"bom-ref": "a", "name": "a"}, {"bom-ref": "b", "name": "b"}],
	  "dependencies": [
	    {"ref": "root", "dependsOn": ["a"]},
	    {"ref": "a", "dependsOn": ["b"]},
	    {"ref": "b", "dependsOn": ["a"]}
	  ]
	}`))
	want := []sbom.Edge{{Parent: -1, Child: 0}, {Parent: 0, Child: 1}, {Parent: 1, Child: 0}}
	if len(p.Edges) != len(want) {
		t.Fatalf("edges = %+v, want %+v", p.Edges, want)
	}
	for i := range want {
		if p.Edges[i] != want[i] {
			t.Errorf("edge %d = %+v, want %+v", i, p.Edges[i], want[i])
		}
	}
	if len(p.Problems) != 0 {
		t.Errorf("a cycle is not a problem: %v", p.Problems)
	}
}

// --- SbomIngestServiceTest -----------------------------------------------------------

func TestJavaSbomIngestService_ReleasesByType(t *testing.T) {
	const bom = `{"metadata":{"component":{"bom-ref":"root"}},
	  "components":[{"bom-ref":"x","purl":"pkg:golang/golang.org/x/text@v0.20.0"},{"bom-ref":"y","name":"busybox","version":"1.36"}],
	  "dependencies":[{"ref":"root","dependsOn":["x","y"]}]}`
	for _, tc := range []struct {
		name, typ, art string
		ans            sbom.FetchAnswer
		wantStatus     string
		wantComponents int
	}{
		// aGoModuleIsReadUnderItsDeclaredNameAndIngested
		{"go module ingested", "go", "qits.example.test/qits-x-golib", sbom.FetchAnswer{Outcome: sbom.OutcomeFound, Body: []byte(bom)}, "INGESTED", 2},
		// aGoModuleWithNoDocumentIsMissing
		{"go module without document", "go", "qits.example.test/qits-x-golib", sbom.FetchAnswer{Outcome: sbom.OutcomeMissing}, "MISSING", 0},
		// aDaemonReleaseIsPendingThenIngestedWithItsComponents
		{"daemon ingested", "daemon", "qits-x-daemon", sbom.FetchAnswer{Outcome: sbom.OutcomeFound, Body: []byte(bom)}, "INGESTED", 2},
		// aDaemonWithNoDocumentIsMissing
		{"daemon without document", "daemon", "qits-x-daemon", sbom.FetchAnswer{Outcome: sbom.OutcomeMissing}, "MISSING", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			svc, q, f, subs, row := newSvc(t)
			f.answers[tc.typ+" "+tc.art+" 2026.1220.1"] = tc.ans
			id, err := svc.Announced(ctx, tc.typ, tc.art, "2026.1220.1", sp("repo-x"), svc.Clock(), sbom.ReleaseOrigin{})
			if err != nil {
				t.Fatal(err)
			}
			if a, _ := q.GetArtifact(ctx, id); a.SbomStatus != "PENDING" || a.Ecosystem != tc.typ || a.Name != tc.art {
				t.Fatalf("announced row = %+v", a)
			}
			subs.drain(ctx)
			if len(f.calls) != 1 || f.calls[0] != tc.typ+" "+tc.art+" 2026.1220.1" {
				t.Fatalf("fetched = %v", f.calls)
			}
			a, _ := q.GetArtifact(ctx, id)
			if a.SbomStatus != tc.wantStatus || a.SbomError != nil {
				t.Fatalf("row = %s %v, want %s", a.SbomStatus, a.SbomError, tc.wantStatus)
			}
			var comps int
			_ = row(`SELECT count(*) FROM mt_artifact_component WHERE artifact_id=$1`, id).Scan(&comps)
			if comps != tc.wantComponents {
				t.Errorf("components = %d, want %d", comps, tc.wantComponents)
			}
		})
	}
}

func TestJavaSbomIngestService_ARequeueIsTheOnlyThingThatMovesAMissingRow(t *testing.T) {
	ctx := context.Background()
	svc, q, f, subs, _ := newSvc(t)
	f.answers["maven g:a 1"] = sbom.FetchAnswer{Outcome: sbom.OutcomeMissing}
	id, err := svc.Announced(ctx, "maven", "g:a", "1", nil, svc.Clock(), sbom.ReleaseOrigin{})
	if err != nil {
		t.Fatal(err)
	}
	subs.drain(ctx)
	if a, _ := q.GetArtifact(ctx, id); a.SbomStatus != "MISSING" {
		t.Fatalf("status = %s", a.SbomStatus)
	}

	// The document appears; nothing but a requeue asks again.
	f.answers["maven g:a 1"] = sbom.FetchAnswer{Outcome: sbom.OutcomeFound, Body: []byte(ingestBOM)}
	f.calls = nil
	if err := svc.Ingest(ctx, id); err != nil {
		t.Fatal(err)
	}
	if again, err := svc.Announced(ctx, "maven", "g:a", "1", nil, svc.Clock(), sbom.ReleaseOrigin{}); err != nil || again != id {
		t.Fatalf("re-announce = %q %v", again, err)
	}
	subs.drain(ctx)
	if err := svc.SweepPending(ctx, 10); err != nil {
		t.Fatal(err)
	}
	subs.drain(ctx)
	if a, _ := q.GetArtifact(ctx, id); a.SbomStatus != "MISSING" || len(f.calls) != 0 {
		t.Fatalf("status = %s after ingest, re-announcement and sweep; fetched %v", a.SbomStatus, f.calls)
	}

	if rq, err := svc.Requeue(ctx, "maven", "g:a", "1", nil); err != nil || rq != id {
		t.Fatalf("requeue = %q %v", rq, err)
	}
	if a, _ := q.GetArtifact(ctx, id); a.SbomStatus != "PENDING" {
		t.Fatalf("requeued status = %s", a.SbomStatus)
	}
	subs.drain(ctx)
	if a, _ := q.GetArtifact(ctx, id); a.SbomStatus != "INGESTED" || len(f.calls) != 1 {
		t.Fatalf("status = %s, fetched %v", a.SbomStatus, f.calls)
	}
}

// aSecondAnnouncementOfOneReleaseLeavesAnAnsweredRowAlone, and its daemon form
// aRedeliveredDaemonReleaseLeavesTheRowAloneRatherThanDuplicatingIt.
func TestJavaSbomIngestService_ASecondAnnouncementLeavesAnAnsweredRowAlone(t *testing.T) {
	for _, typ := range []string{"maven", "daemon"} {
		t.Run(typ, func(t *testing.T) {
			ctx := context.Background()
			svc, q, f, subs, row := newSvc(t)
			f.answers[typ+" n 1"] = sbom.FetchAnswer{Outcome: sbom.OutcomeFound, Body: []byte(ingestBOM)}
			id, err := svc.Announced(ctx, typ, "n", "1", sp("r"), svc.Clock(), sbom.ReleaseOrigin{})
			if err != nil {
				t.Fatal(err)
			}
			subs.drain(ctx)
			first, _ := q.GetArtifact(ctx, id)

			f.calls = nil
			again, err := svc.Announced(ctx, typ, "n", "1", sp("other"), svc.Clock().Add(time.Hour), sbom.ReleaseOrigin{ProjectID: sp("p")})
			if err != nil || again != id {
				t.Fatalf("second announcement = %q %v, want %q", again, err, id)
			}
			subs.drain(ctx)
			if len(f.calls) != 0 {
				t.Errorf("an answered row was fetched again: %v", f.calls)
			}
			a, _ := q.GetArtifact(ctx, id)
			if a.SbomStatus != "INGESTED" || !a.IngestedAt.Equal(*first.IngestedAt) || !a.OccurredAt.Equal(first.OccurredAt) || *a.Repository != "r" {
				t.Errorf("row moved: %+v", a)
			}
			var rows, comps int
			_ = row(`SELECT count(*) FROM mt_artifact WHERE ecosystem=$1 AND name='n'`, typ).Scan(&rows)
			_ = row(`SELECT count(*) FROM mt_artifact_component WHERE artifact_id=$1`, id).Scan(&comps)
			if rows != 1 || comps != 3 {
				t.Errorf("rows = %d components = %d, want 1 and 3", rows, comps)
			}
		})
	}
}

// --- SbomGraphStoreTest (the rows the ingest writes) ----------------------------------

func TestJavaSbomGraphStore_ADaemonRowIsPendingAndTheSweepOffersItLikeAnyOther(t *testing.T) {
	ctx := context.Background()
	svc, q, f, subs, _ := newSvc(t)
	svc.Submit = nil // announce without queueing, as if the process died before ingesting
	id, err := svc.Announced(ctx, "daemon", "qits-x-daemon", "1", nil, svc.Clock(), sbom.ReleaseOrigin{})
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := q.GetArtifact(ctx, id); a.SbomStatus != "PENDING" || a.Ecosystem != "daemon" {
		t.Fatalf("row = %+v", a)
	}
	svc.Submit = subs.submit
	f.answers["daemon qits-x-daemon 1"] = sbom.FetchAnswer{Outcome: sbom.OutcomeFound, Body: []byte(ingestBOM)}
	if err := svc.SweepPending(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if len(subs.labels) != 1 || subs.labels[0] != "sweep pending sbom qits-x-daemon 1" {
		t.Fatalf("queued = %v", subs.labels)
	}
	subs.drain(ctx)
	if a, _ := q.GetArtifact(ctx, id); a.SbomStatus != "INGESTED" {
		t.Fatalf("status = %s", a.SbomStatus)
	}
}

func TestJavaSbomGraphStore_AnUnmappedComponentIsStoredWithANullEcosystem(t *testing.T) {
	ctx := context.Background()
	svc, _, f, subs, row := newSvc(t)
	f.answers["maven g:a 1"] = sbom.FetchAnswer{Outcome: sbom.OutcomeFound, Body: []byte(`{
	  "components": [
	    {"bom-ref": "c", "name": "c", "version": "3"},
	    {"bom-ref": "p", "name": "requests", "version": "2", "purl": "pkg:pypi/requests@2"}
	  ]}`)}
	id, err := svc.Announced(ctx, "maven", "g:a", "1", nil, svc.Clock(), sbom.ReleaseOrigin{})
	if err != nil {
		t.Fatal(err)
	}
	subs.drain(ctx)
	var nullEco int
	var purl string
	_ = row(`SELECT count(*) FROM mt_artifact_component WHERE artifact_id=$1 AND ecosystem IS NULL`, id).Scan(&nullEco)
	_ = row(`SELECT purl FROM mt_artifact_component WHERE artifact_id=$1 AND bom_ref='p'`, id).Scan(&purl)
	if nullEco != 2 || purl != "pkg:pypi/requests@2" {
		t.Fatalf("null-ecosystem components = %d, purl = %q", nullEco, purl)
	}
}

func TestJavaSbomGraphStore_ARequeueClearsTheErrorAndPutsTheRowBackToPending(t *testing.T) {
	ctx := context.Background()
	svc, q, f, subs, _ := newSvc(t)
	f.answers["npm x 1"] = sbom.FetchAnswer{Outcome: sbom.OutcomeFailed, Reason: "the sbom answer did not parse as json"}
	id, err := svc.Announced(ctx, "npm", "x", "1", nil, svc.Clock(), sbom.ReleaseOrigin{})
	if err != nil {
		t.Fatal(err)
	}
	subs.drain(ctx)
	if a, _ := q.GetArtifact(ctx, id); a.SbomStatus != "FAILED" || a.SbomError == nil {
		t.Fatalf("row = %+v", a)
	}
	svc.Submit = nil
	if _, err := svc.Requeue(ctx, "npm", "x", "1", nil); err != nil {
		t.Fatal(err)
	}
	if a, _ := q.GetArtifact(ctx, id); a.SbomStatus != "PENDING" || a.SbomError != nil || a.IngestedAt != nil {
		t.Fatalf("requeued row = %+v", a)
	}
}
