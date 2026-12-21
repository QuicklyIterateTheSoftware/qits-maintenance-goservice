package bus

// Scenario parity with the retired Java listeners (qits-4301, group C): the
// foreign event contracts, the SoftwareRelease, ReleaseRequestStateChanged,
// SCM and repository lifecycle listeners.

import (
	"context"
	"testing"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/ids"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

func cJFinalize(t *testing.T, pool *db.Pool, repo string, versions ...string) {
	t.Helper()
	for _, v := range versions {
		if _, err := pool.Exec(context.Background(),
			`INSERT INTO mt_finalized_release (id, repository, version, finalized_at) VALUES ($1, $2, $3, now())`, ids.New(), repo, v); err != nil {
			t.Fatal(err)
		}
	}
}

func cJRelease(typ, name, ver, repo string) eventstream.Frame {
	return eventstream.Frame{Name: "SoftwareRelease", Payload: `{"packageType":"` + typ + `","packageName":"` + name +
		`","version":"` + ver + `","repository":"` + repo + `"}`}
}

func cJCount(t *testing.T, pool *db.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

type cJArtifact struct {
	repository, project, section, runID, status string
}

func cJArtifactRow(t *testing.T, pool *db.Pool, eco, name, ver string) (cJArtifact, bool) {
	t.Helper()
	var repo, project, section, run *string
	var a cJArtifact
	err := pool.QueryRow(context.Background(), `
		SELECT repository, project_id, section, run_id::text, sbom_status FROM mt_artifact
		 WHERE ecosystem = $1 AND name = $2 AND version = $3`, eco, name, ver).Scan(&repo, &project, &section, &run, &a.status)
	if err != nil {
		return a, false
	}
	a.repository, a.project, a.section, a.runID = deref(repo), deref(project), deref(section), deref(run)
	return a, true
}

// ForeignEventContractTest.theConsumerIdsAreStorageKeysAndAreSpelledOut: the
// consumer ids key the claims and watermarks, so they are pinned as literals.
func TestJavaForeignEventContract_TheConsumerIdsAreStorageKeysAndAreSpelledOut(t *testing.T) {
	for got, want := range map[string]string{
		ConsumerInternalLatest:      "maintenance-internal-latest",
		ConsumerBranchTracking:      "maintenance-branch-tracking",
		ConsumerReleaseFinalized:    "maintenance-release-finalized",
		ConsumerReleaseReleased:     "maintenance-release-released",
		ConsumerRepositoryLifecycle: "maintenance-repository-lifecycle",
		ConsumerCertificates:        "maintenance-certificates",
		ConsumerMemoryLimit:         "maintenance-memory-limit",
	} {
		if got != want {
			t.Errorf("consumer id %q, want %q", got, want)
		}
	}
	seen := map[string]bool{}
	for _, l := range Listeners(Deps{Certificate: holder(t)}) {
		if seen[l.ConsumerID] {
			t.Errorf("two listeners claim %s", l.ConsumerID)
		}
		seen[l.ConsumerID] = true
	}
}

// ForeignEventContractTest.anScmPublishCommitBindsIntoTheFiveFieldRecordDespiteCarryingNineFieldsMore.
func TestJavaForeignEventContract_AnScmPushBindsDespiteCarryingMoreFields(t *testing.T) {
	d, pool := releaseDeps(t)
	handlerOf(t, d, ConsumerBranchTracking)(eventstream.Frame{Name: "SCMPush", Payload: `{
		"projectId":"qits","repositoryId":"cat-1","repositoryName":"qits-a","branch":"main",
		"before":"0000000","after":"abc1234","pusher":"wohlben","forced":false,"commits":[{"id":"abc1234","message":"x"}],
		"headCommit":{"id":"abc1234"},"ref":"refs/heads/main","compare":"http://x","size":1,"distinctSize":1}`})
	if n := scansRequested(t, pool, "qits-a"); n != 1 {
		t.Errorf("scans = %d, want 1", n)
	}
}

// ForeignEventContractTest.identityAndTimeTravelInTheEnvelopeAndNeverInAPayload:
// the occurrence time and the frame id come from the envelope; a payload
// carrying either is not read.
func TestJavaForeignEventContract_IdentityAndTimeTravelInTheEnvelope(t *testing.T) {
	d, pool := releaseDeps(t)
	cJFinalize(t, pool, "cat-1", "2026.1220.1")
	envelope := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	frameID := ids.New().String()
	handlerOf(t, d, ConsumerInternalLatest)(eventstream.Frame{ID: frameID, Name: "SoftwareRelease", OccurredAt: envelope,
		Payload: `{"id":"payload-id","eventId":"payload-id","occurredAt":"2001-01-01T00:00:00Z",
		"packageType":"npm","packageName":"@qits/ui","version":"2026.1220.1","repository":"cat-1"}`})

	var at time.Time
	if err := pool.QueryRow(context.Background(), `SELECT occurred_at FROM mt_artifact`).Scan(&at); err != nil {
		t.Fatal(err)
	}
	if !at.Equal(envelope) {
		t.Errorf("occurred_at = %v, want the envelope's %v", at, envelope)
	}
	if v, src := latest(t, pool, "npm", "@qits/ui"); v != "2026.1220.1" || src != "event:"+frameID {
		t.Errorf("latest = %q from %q, want the envelope's frame id", v, src)
	}
}

// SoftwareReleaseListenerTest: theProjectSectionAndRunOfTheReleaseReachTheRow,
// aFrameWithoutTheOriginFieldsIsRecordedWithNone,
// aRunIdThatIsNotAUuidIsDroppedRatherThanFailingTheDecode,
// aUuidIsKeptEvenWhenTheRepositoryIsUnknown; and ForeignEventContractTest.
// aSoftwareReleaseCarryingProjectSectionAndRunBindsThemToo.
func TestJavaSoftwareReleaseListener_Origin(t *testing.T) {
	const run = "00000000-0000-4000-8000-000000000009"
	const project = "0f9d4a1c-1111-4c3e-9a55-0000000000aa"
	for name, tc := range map[string]struct {
		origin string
		want   cJArtifact
	}{
		// A slug the unknown repository cannot resolve is stored as none, never verbatim (qits-4319).
		"project section and run reach the row": {`,"projectId":"qits","section":"main","runId":"` + run + `"`,
			cJArtifact{"qits-unknown", "", "main", run, "PENDING"}},
		"without origin fields: none": {``, cJArtifact{"qits-unknown", "", "", "", "PENDING"}},
		"a run id that is not a uuid is dropped": {`,"projectId":"qits","section":"main","runId":"run-42"`,
			cJArtifact{"qits-unknown", "", "main", "", "PENDING"}},
		"a uuid project with an unknown repository is kept": {`,"projectId":"` + project + `"`,
			cJArtifact{"qits-unknown", project, "", "", "PENDING"}},
	} {
		t.Run(name, func(t *testing.T) {
			d, pool := releaseDeps(t)
			handlerOf(t, d, ConsumerInternalLatest)(eventstream.Frame{Name: "SoftwareRelease",
				Payload: `{"packageType":"daemon","packageName":"qits-x-daemon","version":"2026.1220.1","repository":"qits-unknown"` + tc.origin + `}`})
			got, ok := cJArtifactRow(t, pool, "daemon", "qits-x-daemon", "2026.1220.1")
			if !ok {
				t.Fatal("no artifact row")
			}
			if got != tc.want {
				t.Errorf("artifact = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// SoftwareReleaseListenerTest: aDaemonReleaseNamingItsProjectBySlugIsStoredUnderTheUuid,
// aSlugThatDoesNotResolveIsStoredWithNoProjectRatherThanVerbatim,
// aUuidIsKeptEvenWhenTheRepositoryIsUnknown (qits-4319). A release's project
// is resolved through its repository's row, whose project is the UUID.
func TestJavaSoftwareReleaseListener_TheProjectIsItsUuidNeverASlug(t *testing.T) {
	const project = "0f9d4a1c-1111-4c3e-9a55-0000000000aa"
	const other = "7c1e2b3a-2222-4c3e-9a55-0000000000bb"
	for name, tc := range map[string]struct {
		repoProject string // "" seeds no repository row
		origin      string
		want        string
	}{
		"a daemon release naming its project by slug is stored under the uuid": {project, `,"projectId":"qits"`, project},
		"a release naming no project takes its repository's":                   {project, ``, project},
		"a slug that does not resolve is stored with no project":               {"", `,"projectId":"qits"`, ""},
		"a repository whose own project is a slug resolves nothing":            {"qits", `,"projectId":"qits"`, ""},
		"a uuid is kept even when the repository is unknown":                   {"", `,"projectId":"` + project + `"`, project},
		"a uuid the release names wins over the repository's":                  {other, `,"projectId":"` + project + `"`, project},
		"a uuid in capitals is stored in its canonical spelling":               {"", `,"projectId":"0F9D4A1C-1111-4C3E-9A55-0000000000AA"`, project},
	} {
		t.Run(name, func(t *testing.T) {
			d, pool := releaseDeps(t)
			if tc.repoProject != "" {
				if _, err := pool.Exec(context.Background(), `
					INSERT INTO mt_repository (name, project, catalog_id, archetype, status, dependency_bumps)
					VALUES ('qits-x-daemon', $1, 'cat-1', 'DAEMON', 'OK', true)`, tc.repoProject); err != nil {
					t.Fatal(err)
				}
			}
			handlerOf(t, d, ConsumerInternalLatest)(eventstream.Frame{Name: "SoftwareRelease",
				Payload: `{"packageType":"daemon","packageName":"qits-x-daemon","version":"2026.1220.1","repository":"qits-x-daemon"` + tc.origin + `}`})
			got, ok := cJArtifactRow(t, pool, "daemon", "qits-x-daemon", "2026.1220.1")
			if !ok {
				t.Fatal("no artifact row")
			}
			if got.project != tc.want {
				t.Errorf("project = %q, want %q", got.project, tc.want)
			}
		})
	}
}

// SoftwareReleaseListenerTest.theThreeInternalNamesLandUnderTheSpellingMtPinUses:
// a maven, npm and docker release key mt_latest by the name a pin carries.
func TestJavaSoftwareReleaseListener_TheInternalNamesLandUnderThePinSpelling(t *testing.T) {
	d, pool := releaseDeps(t)
	cJFinalize(t, pool, "cat-1", "2026.1220.1")
	h := handlerOf(t, d, ConsumerInternalLatest)
	for _, c := range [][2]string{{"maven", "eu.wohlben.qits:qits-lib"}, {"npm", "@qits/ui"}, {"docker", "qits/base"}} {
		h(cJRelease(c[0], c[1], "2026.1220.1", "cat-1"))
		if v, _ := latest(t, pool, c[0], c[1]); v != "2026.1220.1" {
			t.Errorf("latest %s %s = %q", c[0], c[1], v)
		}
	}
	if n := cJCount(t, pool, `SELECT count(*) FROM mt_latest`); n != 3 {
		t.Errorf("mt_latest rows = %d, want 3", n)
	}
}

// SoftwareReleaseListenerTest.anEqualVersionSettlesQuietlyAndWritesNothing.
func TestJavaSoftwareReleaseListener_AnEqualVersionWritesNothing(t *testing.T) {
	d, pool := releaseDeps(t)
	cJFinalize(t, pool, "cat-1", "2026.1220.1")
	h := handlerOf(t, d, ConsumerInternalLatest)
	first := cJRelease("maven", "eu.wohlben.qits:qits-lib", "2026.1220.1", "cat-1")
	first.ID = ids.New().String()
	h(first)
	var checked time.Time
	_ = pool.QueryRow(context.Background(), `SELECT checked_at FROM mt_latest`).Scan(&checked)

	h(cJRelease("maven", "eu.wohlben.qits:qits-lib", "2026.1220.1", "cat-1"))

	var again time.Time
	_ = pool.QueryRow(context.Background(), `SELECT checked_at FROM mt_latest`).Scan(&again)
	if _, src := latest(t, pool, "maven", "eu.wohlben.qits:qits-lib"); src != "event:"+first.ID || !again.Equal(checked) {
		t.Errorf("an equal version rewrote the latest: source %q, checked %v (was %v)", src, again, checked)
	}
}

// SoftwareReleaseListenerTest.theForwardGuardIsTheEcosystemsOwnOrder: 1.10.0
// is past 1.9.0 in maven although not as a string, and an npm prerelease of
// the recorded version is behind it.
func TestJavaSoftwareReleaseListener_TheForwardGuardIsTheEcosystemsOwnOrder(t *testing.T) {
	d, pool := releaseDeps(t)
	cJFinalize(t, pool, "cat-1", "1.9.0", "1.10.0", "2.0.0", "2.0.0-rc.1")
	h := handlerOf(t, d, ConsumerInternalLatest)
	h(cJRelease("maven", "eu.wohlben.qits:qits-lib", "1.9.0", "cat-1"))
	h(cJRelease("maven", "eu.wohlben.qits:qits-lib", "1.10.0", "cat-1"))
	h(cJRelease("npm", "@qits/ui", "2.0.0", "cat-1"))
	h(cJRelease("npm", "@qits/ui", "2.0.0-rc.1", "cat-1"))
	if v, _ := latest(t, pool, "maven", "eu.wohlben.qits:qits-lib"); v != "1.10.0" {
		t.Errorf("maven latest = %q, want 1.10.0", v)
	}
	if v, _ := latest(t, pool, "npm", "@qits/ui"); v != "2.0.0" {
		t.Errorf("npm latest = %q, want 2.0.0", v)
	}
}

// SoftwareReleaseListenerTest.aPackageTypeThisInventoryDoesNotHoldSettlesWithoutAWrite.
func TestJavaSoftwareReleaseListener_APackageTypeThisInventoryDoesNotHoldWritesNoRow(t *testing.T) {
	d, pool := releaseDeps(t)
	cJFinalize(t, pool, "cat-1", "1.0.0")
	handlerOf(t, d, ConsumerInternalLatest)(cJRelease("pypi", "qits-tool", "1.0.0", "cat-1"))
	for _, table := range []string{"mt_artifact", "mt_published_artifact", "mt_latest"} {
		if n := cJCount(t, pool, `SELECT count(*) FROM `+table); n != 0 {
			t.Errorf("%s rows = %d, want 0", table, n)
		}
	}
}

// SoftwareReleaseListenerTest: aGoReleaseIsRecordedUnderTheModulePathAndGoVersionAConsumerPins,
// aGoNameAlreadyCarryingThePrefixIsKept, aGoSubmoduleKeepsItsPathBelowThePrefix.
func TestJavaSoftwareReleaseListener_GoModulePaths(t *testing.T) {
	for in, want := range map[string]string{
		"qits-x-golib":                    "qits.wohlben.eu/qits-x-golib",
		"qits.wohlben.eu/qits-x-golib":    "qits.wohlben.eu/qits-x-golib",
		"qits-x-golib/v2":                 "qits.wohlben.eu/qits-x-golib/v2",
		"qits.wohlben.eu/qits-x-golib/v2": "qits.wohlben.eu/qits-x-golib/v2",
	} {
		t.Run(in, func(t *testing.T) {
			d, pool := releaseDeps(t)
			cJFinalize(t, pool, "cat-1", "2026.1220.81632")
			handlerOf(t, d, ConsumerInternalLatest)(cJRelease("go", in, "2026.1220.81632", "cat-1"))
			if _, ok := cJArtifactRow(t, pool, "go", want, "2026.1220.81632"); !ok {
				t.Errorf("no artifact under %s", want)
			}
			v, _ := latest(t, pool, "go", want)
			// The latest is the version a consumer's go.mod pins, in Go's order.
			if v == "" || version.Compare("go", v, "v0.20261220.81632") != 0 {
				t.Errorf("latest %s = %q, want v0.20261220.81632 in Go's order", want, v)
			}
		})
	}
}

// SoftwareReleaseListenerTest: aReleaseAlsoOpensThePendingArtifactRowTheIngestPicksUp,
// aRedeliveredReleaseOffersTheSameCoordinateAndNothingElse,
// aFrameThatMovesNoColumnStillOpensItsArtifactRow.
func TestJavaSoftwareReleaseListener_TheArtifactRow(t *testing.T) {
	d, pool := releaseDeps(t)
	cJFinalize(t, pool, "cat-1", "2026.1220.1", "2026.1101.1")
	h := handlerOf(t, d, ConsumerInternalLatest)
	frame := cJRelease("npm", "@qits/ui", "2026.1220.1", "cat-1")
	frame.ID = ids.New().String()
	h(frame)
	h(frame) // redelivered

	if a, ok := cJArtifactRow(t, pool, "npm", "@qits/ui", "2026.1220.1"); !ok || a.status != "PENDING" {
		t.Errorf("artifact = %+v (%v), want a PENDING row", a, ok)
	}
	if n := cJCount(t, pool, `SELECT count(*) FROM mt_artifact`); n != 1 {
		t.Errorf("artifacts after a redelivery = %d, want 1", n)
	}
	if got := publishedRows(t, pool); len(got) != 1 {
		t.Errorf("published after a redelivery = %+v, want one row", got)
	}

	// An older release moves no latest column and still opens its row.
	h(cJRelease("npm", "@qits/ui", "2026.1101.1", "cat-1"))
	if v, _ := latest(t, pool, "npm", "@qits/ui"); v != "2026.1220.1" {
		t.Errorf("latest = %q", v)
	}
	if _, ok := cJArtifactRow(t, pool, "npm", "@qits/ui", "2026.1101.1"); !ok {
		t.Error("the stale frame opened no artifact row")
	}
}

// SoftwareReleaseListenerTest: aRepositoryNamedByItsCatalogRowIdIsStoredUnderItsName,
// aRepositoryAlreadyNamedByTheCatalogPassesThroughUnchanged.
func TestJavaSoftwareReleaseListener_TheRepositorySpelling(t *testing.T) {
	d, pool := releaseDeps(t)
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO mt_repository (name, catalog_id, archetype, status) VALUES ('qits-ui-frontend', 'cat-7', 'FRONTEND', 'OK')`); err != nil {
		t.Fatal(err)
	}
	h := handlerOf(t, d, ConsumerInternalLatest)
	h(cJRelease("npm", "@qits/ui", "1.0.0", "cat-7"))
	h(cJRelease("npm", "@qits/ui", "1.0.1", "qits-ui-frontend"))
	for _, v := range []string{"1.0.0", "1.0.1"} {
		if a, _ := cJArtifactRow(t, pool, "npm", "@qits/ui", v); a.repository != "qits-ui-frontend" {
			t.Errorf("%s: repository %q, want qits-ui-frontend", v, a.repository)
		}
	}
}

// SoftwareReleaseListenerTest: aDaemonReleaseMovesNoLatestColumn,
// daemonIsNotAnEcosystemAndAskingForOneStillAnswersEmpty.
func TestJavaSoftwareReleaseListener_ADaemonReleaseMovesNoLatest(t *testing.T) {
	d, pool := releaseDeps(t)
	cJFinalize(t, pool, "cat-1", "2026.1220.1")
	handlerOf(t, d, ConsumerInternalLatest)(cJRelease("daemon", "qits-x-daemon", "2026.1220.1", "cat-1"))
	if n := cJCount(t, pool, `SELECT count(*) FROM mt_latest`); n != 0 {
		t.Errorf("mt_latest rows = %d, want 0", n)
	}
	if eco, ok := pending.KnownEcosystem("daemon"); ok || eco != "" {
		t.Errorf("KnownEcosystem(daemon) = %q, %v; want empty", eco, ok)
	}
}

// SoftwareReleaseListenerTest.aReleaseAboveWhatItsRepositoryFinalizedWaits.
func TestJavaSoftwareReleaseListener_AReleaseAboveWhatItsRepositoryFinalizedWaits(t *testing.T) {
	d, pool := releaseDeps(t)
	cJFinalize(t, pool, "cat-1", "2026.1101.1")
	handlerOf(t, d, ConsumerInternalLatest)(cJRelease("maven", "eu.wohlben.qits:qits-lib", "2026.1220.1", "cat-1"))
	if got := publishedRows(t, pool); len(got) != 1 || got[0].adopted {
		t.Errorf("published = %+v, want one unadopted row", got)
	}
	if v, _ := latest(t, pool, "maven", "eu.wohlben.qits:qits-lib"); v != "" {
		t.Errorf("latest = %q, want none", v)
	}
}

// SoftwareReleaseListenerTest.aReleaseAtOrBelowWhatItsRepositoryFinalizedIsAdoptedAtOnce.
func TestJavaSoftwareReleaseListener_AReleaseAtOrBelowWhatItsRepositoryFinalizedIsAdoptedAtOnce(t *testing.T) {
	d, pool := releaseDeps(t)
	cJFinalize(t, pool, "cat-1", "2026.1101.1", "2026.1220.1")
	handlerOf(t, d, ConsumerInternalLatest)(cJRelease("maven", "eu.wohlben.qits:qits-lib", "2026.1201.1", "cat-1"))
	if got := publishedRows(t, pool); len(got) != 1 || !got[0].adopted {
		t.Errorf("published = %+v, want one adopted row", got)
	}
	if v, _ := latest(t, pool, "maven", "eu.wohlben.qits:qits-lib"); v != "2026.1201.1" {
		t.Errorf("latest = %q, want 2026.1201.1", v)
	}
}

// ReleaseFinalizedListenerTest.aStateOtherThanFinalizedAdoptsNothing.
func TestJavaReleaseFinalizedListener_AStateOtherThanFinalizedAdoptsNothing(t *testing.T) {
	d, pool := releaseDeps(t)
	handlerOf(t, d, ConsumerInternalLatest)(cJRelease("npm", "@qits/ui", "2026.1220.1", "cat-1"))
	h := handlerOf(t, d, ConsumerReleaseFinalized)
	for _, state := range []string{"OPEN", "RELEASED", "REJECTED", "WITHDRAWN"} {
		h(eventstream.Frame{Name: "ReleaseRequestStateChanged",
			Payload: `{"state":"` + state + `","repoId":"cat-1","repoName":"qits-ui-frontend","version":"2026.1220.1"}`})
	}
	if n := cJCount(t, pool, `SELECT count(*) FROM mt_finalized_release`); n != 0 {
		t.Errorf("finalized rows = %d, want 0", n)
	}
	if got := publishedRows(t, pool); len(got) != 1 || got[0].adopted {
		t.Errorf("published = %+v, want it unadopted", got)
	}
	if v, _ := latest(t, pool, "npm", "@qits/ui"); v != "" {
		t.Errorf("latest = %q, want none", v)
	}
}

// ReleaseReleasedListenerTest.releasedAndOtherStatesSettleCleanly.
func TestJavaReleaseReleasedListener_ReleasedAndOtherStatesSettleCleanly(t *testing.T) {
	d, pool := releaseDeps(t)
	before := generation(t, pool)
	h := handlerOf(t, d, ConsumerReleaseReleased)
	for _, state := range []string{"RELEASED", "FINALIZED", "OPEN", "REJECTED", ""} {
		h(eventstream.Frame{Name: "ReleaseRequestStateChanged",
			Payload: `{"state":"` + state + `","repoId":"cat-1","repoName":"qits-a","version":"1"}`})
	}
	if generation(t, pool) != before || cJCount(t, pool, `SELECT count(*) FROM mt_scan`) != 0 ||
		cJCount(t, pool, `SELECT count(*) FROM mt_finalized_release`) != 0 {
		t.Error("the released listener wrote something")
	}
}

// RepositoryLifecycleListenerTest.repositoryArchivedHandlesCollisionWhenNewNameRowAlreadyExists:
// an archive whose archived_ name already has a row retires the old row and
// leaves the existing one in place.
func TestJavaRepositoryLifecycleListener_ArchivedWhenTheNewNameRowAlreadyExists(t *testing.T) {
	d, pool := lifecycleDeps(t, map[string]string{"qits-a": "cat-1"})
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO mt_repository (name, catalog_id, archetype, status) VALUES ('archived_qits-a', 'cat-0', 'SERVICE', 'ARCHIVED')`); err != nil {
		t.Fatal(err)
	}
	handlerOf(t, d, ConsumerRepositoryLifecycle)(eventstream.Frame{Name: "RepositoryArchived",
		Payload: `{"repositoryId":"cat-1","oldName":"qits-a","newName":"archived_qits-a"}`})
	assertRetired(t, pool, "qits-a", "ARCHIVED")
	if n := cJCount(t, pool, `SELECT count(*) FROM mt_repository WHERE name = 'archived_qits-a' AND status = 'ARCHIVED'`); n != 1 {
		t.Errorf("archived_qits-a rows = %d, want the existing one", n)
	}
	if n := scansRequested(t, pool, "archived_qits-a"); n != 1 {
		t.Errorf("scans of the new name = %d, want 1", n)
	}
}

// RepositoryLifecycleListenerTest.repositoryUnarchivedRenamesBackMovesOutOfArchivedAndQueuesImmediateScan
// (qits-4319): the archived_ row is retired and the restored name is scanned
// at once, rather than on its next push or full scan. Go keys a row by its
// name and lets the scan rebuild the restored one from the catalog instead of
// renaming the row back (diverged by design).
func TestJavaRepositoryLifecycleListener_UnarchivedRetiresTheArchivedRowAndScansTheRestoredName(t *testing.T) {
	d, pool := lifecycleDeps(t, map[string]string{"archived_qits-a": "cat-1", "qits-other": "cat-2"})
	if _, err := pool.Exec(context.Background(), `UPDATE mt_repository SET status = 'ARCHIVED' WHERE name = 'archived_qits-a'`); err != nil {
		t.Fatal(err)
	}
	handlerOf(t, d, ConsumerRepositoryLifecycle)(eventstream.Frame{Name: "RepositoryUnarchived",
		Payload: `{"projectId":"qits","repositoryId":"cat-1","oldName":"archived_qits-a","newName":"qits-a"}`})
	assertRetired(t, pool, "archived_qits-a", "ABSENT")
	assertRetired(t, pool, "qits-other", "OK")
	if n := scansRequested(t, pool, "qits-a"); n != 1 {
		t.Errorf("scans of the restored name = %d, want 1", n)
	}
}

// qits-githost publishes RepositoryUnarchived and then RepositoryRenamed with
// the same names; the pair, each delivered twice, leaves what one Unarchived
// leaves, apart from the repeated scan requests.
func TestRepositoryUnarchivedThenRenamedDeliveredTwiceConverges(t *testing.T) {
	d, pool := lifecycleDeps(t, map[string]string{"archived_qits-a": "cat-1"})
	handle := handlerOf(t, d, ConsumerRepositoryLifecycle)
	payload := `{"repositoryId":"cat-1","oldName":"archived_qits-a","newName":"qits-a"}`
	for range 2 {
		handle(eventstream.Frame{Name: "RepositoryUnarchived", Payload: payload})
		handle(eventstream.Frame{Name: "RepositoryRenamed", Payload: payload})
	}
	assertRetired(t, pool, "archived_qits-a", "ABSENT")
	if n := cJCount(t, pool, `SELECT count(*) FROM mt_repository WHERE name = 'qits-a'`); n != 0 {
		t.Errorf("rows of the restored name = %d, want none until its scan", n)
	}
	if n := scansRequested(t, pool, "qits-a"); n != 4 {
		t.Errorf("scans of the restored name = %d, want one per delivery", n)
	}
}

// ScmEventListenerTest.aReleaseRecordsTheLedgerAtItsTagsCommitAndMovesNoGitlinkLatest
// and anOlderReleaseArrivingLateStillGetsItsLedgerRow.
func TestJavaScmEventListener_AReleaseRecordsTheLedgerAndMovesNoGitlinkLatest(t *testing.T) {
	d, pool := releaseDeps(t)
	h := handlerOf(t, d, ConsumerBranchTracking)
	h(eventstream.Frame{Name: "SCMRelease", Payload: `{"repositoryName":"qits-a","version":"2026.1220.1","sha":"bbbbbbb"}`})
	h(eventstream.Frame{Name: "SCMRelease", Payload: `{"repositoryName":"qits-a","version":"2026.1101.1","sha":"aaaaaaa"}`}) // late
	for ver, sha := range map[string]string{"2026.1220.1": "bbbbbbb", "2026.1101.1": "aaaaaaa"} {
		var got string
		if err := pool.QueryRow(context.Background(),
			`SELECT sha FROM mt_release WHERE repository = 'qits-a' AND version = $1`, ver).Scan(&got); err != nil || got != sha {
			t.Errorf("release %s: sha %q (%v), want %s", ver, got, err, sha)
		}
	}
	if n := cJCount(t, pool, `SELECT count(*) FROM mt_latest`); n != 0 {
		t.Errorf("mt_latest rows = %d, want no gitlink latest", n)
	}
	if n := cJCount(t, pool, `SELECT count(*) FROM mt_branch`); n != 0 {
		t.Errorf("mt_branch rows = %d, want none", n)
	}
}
