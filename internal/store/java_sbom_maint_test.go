package store_test

import (
	"testing"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// Ports of the Java MaintenanceStoreTest scenarios that live in the store's queries.

// aScanThatSawNoCatalogIdLeavesTheOneTheRowAlreadyCarries: the scan passes no
// id at all (nil), not only an empty one.
func TestJavaMaintenanceStore_AScanThatSawNoCatalogIdLeavesTheOneTheRowAlreadyCarries(t *testing.T) {
	ctx, _, q := open(t)
	ok(t, q.UpsertRepository(ctx, store.UpsertRepositoryParams{Name: "r", CatalogID: sp("cat-r"), Status: "OK"}))
	for _, id := range []*string{nil, sp("")} {
		ok(t, q.UpsertRepository(ctx, store.UpsertRepositoryParams{Name: "r", CatalogID: id, Status: "OK"}))
		r, err := q.GetRepository(ctx, "r")
		ok(t, err)
		eqp(t, "catalog id", r.CatalogID, "cat-r")
	}
	// A scan that does see one writes it.
	ok(t, q.UpsertRepository(ctx, store.UpsertRepositoryParams{Name: "r", CatalogID: sp("cat-new"), Status: "OK"}))
	r, _ := q.GetRepository(ctx, "r")
	eqp(t, "catalog id", r.CatalogID, "cat-new")
}

// anArchetypeIsRewrittenByEveryScan_includingBackToNothing
func TestJavaMaintenanceStore_AnArchetypeIsRewrittenByEveryScanIncludingBackToNothing(t *testing.T) {
	ctx, _, q := open(t)
	ok(t, q.UpsertRepository(ctx, store.UpsertRepositoryParams{Name: "r", Archetype: sp("SERVICE"), Status: "OK"}))
	ok(t, q.UpsertRepository(ctx, store.UpsertRepositoryParams{Name: "r", Archetype: sp("LIBRARY"), Status: "OK"}))
	r, _ := q.GetRepository(ctx, "r")
	eqp(t, "archetype", r.Archetype, "LIBRARY")
	ok(t, q.UpsertRepository(ctx, store.UpsertRepositoryParams{Name: "r", Status: "OK"}))
	r, _ = q.GetRepository(ctx, "r")
	if r.Archetype != nil {
		t.Fatalf("archetype = %q, want it rewritten back to nothing", *r.Archetype)
	}
}

// aCatalogIdTwoLiveRowsShareAnswersWithTheNewerScannedOne
func TestJavaMaintenanceStore_ACatalogIdTwoLiveRowsShareAnswersWithTheNewerScannedOne(t *testing.T) {
	ctx, _, q := open(t)
	ok(t, q.UpsertRepository(ctx, store.UpsertRepositoryParams{Name: "a-older", CatalogID: sp("cat"), Status: "OK", LastScanAt: tp(t0)}))
	ok(t, q.UpsertRepository(ctx, store.UpsertRepositoryParams{Name: "z-newer", CatalogID: sp("cat"), Status: "OK", LastScanAt: tp(t0.Add(time.Hour))}))
	r, err := q.ResolveCanonicalRepository(ctx, "cat")
	ok(t, err)
	eq(t, "canonical", r.Repository, "z-newer")
	// Each live row still answers for itself.
	r, _ = q.ResolveCanonicalRepository(ctx, "a-older")
	eq(t, "own name", r.Repository, "a-older")
}

// aGroupsKindSurvivesTheRoundTripAndAGlobGroupCarriesNone
func TestJavaMaintenanceStore_AGroupsKindSurvivesTheRoundTripAndAGlobGroupCarriesNone(t *testing.T) {
	ctx, _, q := open(t)
	ok(t, q.InsertGroup(ctx, store.InsertGroupParams{ID: uid(), Repository: "r", Name: "glob", Ordinal: 0, Patterns: `["eu.wohlben.qits:*"]`, Source: "CONFIGURED"}))
	ok(t, q.InsertGroup(ctx, store.InsertGroupParams{ID: uid(), Repository: "r", Name: "external", Ordinal: 1, Patterns: `[]`, Source: "DEFAULT", Kind: sp("EXTERNAL")}))
	groups, err := q.ListGroupsByRepository(ctx, "r")
	ok(t, err)
	if len(groups) != 2 {
		t.Fatalf("groups = %+v", groups)
	}
	if groups[0].Kind != nil {
		t.Errorf("glob group kind = %q, want none", *groups[0].Kind)
	}
	eq(t, "patterns", groups[0].Patterns, `["eu.wohlben.qits:*"]`)
	eqp(t, "kind", groups[1].Kind, "EXTERNAL")
}

// aConsumerThatLeavesTheProjectIsNoLongerAdoptedWhileALiveOneStillIs: the
// adoption journey walks mt_dependency_edge, which keeps no retired consumer.
func TestJavaMaintenanceStore_AConsumerThatLeavesTheProjectIsNoLongerAdoptedWhileALiveOneStillIs(t *testing.T) {
	ctx, _, q := open(t)
	for _, r := range []store.UpsertRepositoryParams{
		{Name: "lib", CatalogID: sp("cat-lib"), Archetype: sp("LIBRARY"), Status: "OK"},
		{Name: "svc-gone", CatalogID: sp("cat-gone"), Archetype: sp("SERVICE"), Status: "OK"},
		{Name: "svc-live", CatalogID: sp("cat-live"), Archetype: sp("SERVICE"), Status: "OK"},
	} {
		ok(t, q.UpsertRepository(ctx, r))
	}
	_, err := q.UpsertArtifact(ctx, store.UpsertArtifactParams{ID: uid(), Ecosystem: "maven", Name: "g:lib", Version: "1", Repository: sp("lib"), OccurredAt: t0})
	ok(t, err)
	for _, repo := range []string{"svc-gone", "svc-live"} {
		ok(t, q.InsertPin(ctx, store.InsertPinParams{ID: uid(), Repository: repo, ManifestPath: "pom.xml", Ecosystem: "maven", Name: "g:lib", Version: "1", Kind: "INTERNAL", Location: "dep"}))
	}
	closure := func() []string {
		t.Helper()
		ok(t, q.RefreshDependencyEdges(ctx))
		rows, err := q.DownstreamClosure(ctx, store.DownstreamClosureParams{Root: "lib", MaxDepth: 5, MaxRows: 10})
		ok(t, err)
		var out []string
		for _, r := range rows {
			out = append(out, r.Repository)
		}
		return out
	}
	eqStrs(t, "before", closure(), []string{"svc-gone", "svc-live"})

	ok(t, q.SetRepositoryStatus(ctx, store.SetRepositoryStatusParams{Name: "svc-gone", Status: "ABSENT"}))
	eqStrs(t, "after", closure(), []string{"svc-live"})
}

// theChangesAreStoredAsSentAndReadBackWhole: the Go dispatcher keeps the
// changes it asked for on the release-request memo.
func TestJavaMaintenanceStore_TheChangesAreStoredAsSentAndReadBackWhole(t *testing.T) {
	ctx, _, q := open(t)
	changes := `[{"ecosystem":"maven","name":"eu.wohlben.qits:lib","from":"1.0","to":"2.0","manifest":"a/pom.xml"},` +
		`{"ecosystem":"npm","name":"@qits/ui","from":"1","to":"2","note":"ümlaut\nand a newline"}]`
	ok(t, q.UpsertReleaseRequestMemo(ctx, store.UpsertReleaseRequestMemoParams{
		RequestID: "rr-1", Repository: "svc", Opened: true, Purpose: sp("MAIN_ONLY"), Changes: sp(changes), OpenedAt: tp(t0), UpdatedAt: t0,
	}))
	got, err := q.GetReleaseRequestMemo(ctx, "rr-1")
	ok(t, err)
	eqp(t, "changes", got.Changes, changes)
}

// aRestartClosesEveryScanADeadProcessLeftOpen (qits-4321): RUNNING and REQUESTED
// scans started before the boot become FAILED "interrupted by restart" with a
// finish time; a finished one keeps its status and message; one this process
// started after the boot stays open.
func TestJavaMaintenanceStore_ARestartClosesEveryScanADeadProcessLeftOpen(t *testing.T) {
	ctx, _, q := open(t)
	boot := t0.Add(time.Hour)
	running, requested, succeeded, mine := uid(), uid(), uid(), uid()
	ok(t, q.InsertScan(ctx, store.InsertScanParams{ID: running, Scope: "ALL", Trigger: "MANUAL", Status: "RUNNING", StartedAt: t0}))
	ok(t, q.InsertScan(ctx, store.InsertScanParams{ID: requested, Scope: "ALL", Trigger: "MANUAL", Status: "REQUESTED", StartedAt: t0}))
	ok(t, q.InsertScan(ctx, store.InsertScanParams{ID: succeeded, Scope: "ALL", Trigger: "MANUAL", Status: "SUCCEEDED", StartedAt: t0, FinishedAt: tp(t0.Add(time.Minute)), Message: sp("done")}))
	ok(t, q.InsertScan(ctx, store.InsertScanParams{ID: mine, Scope: "INTERNAL", Trigger: "BOOT", Status: "RUNNING", StartedAt: boot.Add(time.Second)}))

	n, err := q.FailInterruptedScans(ctx, store.FailInterruptedScansParams{FinishedAt: tp(boot), Message: sp("interrupted by restart"), StartedBefore: boot})
	ok(t, err)
	eq(t, "closed", n, int64(2))
	for _, id := range []string{running, requested} {
		s, err := q.GetScan(ctx, id)
		ok(t, err)
		eq(t, "status", s.Status, "FAILED")
		eqp(t, "message", s.Message, "interrupted by restart")
		if s.FinishedAt == nil {
			t.Fatal("finished_at is not set")
		}
	}
	s, _ := q.GetScan(ctx, succeeded)
	eq(t, "status", s.Status, "SUCCEEDED")
	eqp(t, "message", s.Message, "done")
	s, _ = q.GetScan(ctx, mine)
	eq(t, "status", s.Status, "RUNNING")

	// FailScanIfOpen closes an open scan once and never an ended one.
	n, err = q.FailScanIfOpen(ctx, store.FailScanIfOpenParams{ID: mine, FinishedAt: tp(boot), Message: sp("interrupted by shutdown")})
	ok(t, err)
	eq(t, "closed own", n, int64(1))
	n, err = q.FailScanIfOpen(ctx, store.FailScanIfOpenParams{ID: succeeded, FinishedAt: tp(boot), Message: sp("interrupted by shutdown")})
	ok(t, err)
	eq(t, "closed ended", n, int64(0))
	s, _ = q.GetScan(ctx, mine)
	eqp(t, "message", s.Message, "interrupted by shutdown")
}
