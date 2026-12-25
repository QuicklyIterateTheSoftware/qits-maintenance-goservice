package store_test

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

func TestArtifactLifecycle(t *testing.T) {
	ctx, _, q := open(t)

	run := uid()
	id, err := q.UpsertArtifact(ctx, store.UpsertArtifactParams{
		ID: uid(), Ecosystem: "maven", Name: "g:a", Version: "1.0", OccurredAt: t0,
	})
	ok(t, err)
	// A second upsert of the identity returns the same row and fills only the NULL columns.
	again, err := q.UpsertArtifact(ctx, store.UpsertArtifactParams{
		ID: uid(), Ecosystem: "maven", Name: "g:a", Version: "1.0", Repository: sp("lib"), ProjectID: sp("p1"),
		Section: sp("artifacts"), RunID: sp(run), OccurredAt: t0.Add(time.Hour),
	})
	ok(t, err)
	eq(t, "same row", again, id)
	third, err := q.UpsertArtifact(ctx, store.UpsertArtifactParams{
		ID: uid(), Ecosystem: "maven", Name: "g:a", Version: "1.0", Repository: sp("other"), OccurredAt: t0,
	})
	ok(t, err)
	eq(t, "same row", third, id)

	a, err := q.GetArtifact(ctx, id)
	ok(t, err)
	eqp(t, "repository", a.Repository, "lib")
	eqp(t, "project", a.ProjectID, "p1")
	eqp(t, "section", a.Section, "artifacts")
	eqp(t, "run", a.RunID, run)
	eq(t, "status", a.SbomStatus, "PENDING")
	eqTime(t, "occurred", a.OccurredAt, t0)
	if _, err := q.GetArtifact(ctx, uid()); err != pgx.ErrNoRows {
		t.Fatalf("unknown artifact: %v", err)
	}

	pending, err := q.ListPendingArtifacts(ctx, 10)
	ok(t, err)
	if len(pending) != 1 || pending[0].ID != id || pending[0].Version != "1.0" {
		t.Fatalf("pending = %+v", pending)
	}

	ok(t, q.MarkArtifactFailed(ctx, store.MarkArtifactFailedParams{ID: id, SbomError: sp("bad bom")}))
	a, _ = q.GetArtifact(ctx, id)
	eq(t, "status", a.SbomStatus, "FAILED")
	eqp(t, "error", a.SbomError, "bad bom")
	ok(t, q.MarkArtifactMissing(ctx, id))
	a, _ = q.GetArtifact(ctx, id)
	eq(t, "status", a.SbomStatus, "MISSING")
	if a.SbomError != nil {
		t.Fatal("error not cleared")
	}

	cands, err := q.ListSbomCheckCandidates(ctx, []string{"maven"})
	ok(t, err)
	if len(cands) != 1 || cands[0].ID != id {
		t.Fatalf("candidates = %+v", cands)
	}
	none, err := q.ListSbomCheckCandidates(ctx, []string{"npm"})
	ok(t, err)
	eq(t, "npm candidates", len(none), 0)

	ok(t, q.SetArtifactProject(ctx, store.SetArtifactProjectParams{ID: id, ProjectID: sp("p9")}))
	ok(t, q.MarkArtifactIngested(ctx, store.MarkArtifactIngestedParams{ID: id, IngestedAt: tp(t0)}))
	a, _ = q.GetArtifact(ctx, id)
	eq(t, "status", a.SbomStatus, "INGESTED")
	eqp(t, "project", a.ProjectID, "p9")

	// Requeue resets an ingested artifact; an unseen identity is inserted.
	rq, err := q.RequeueArtifact(ctx, store.RequeueArtifactParams{ID: uid(), Ecosystem: "maven", Name: "g:a", Version: "1.0", OccurredAt: t0})
	ok(t, err)
	eq(t, "requeue row", rq, id)
	a, _ = q.GetArtifact(ctx, id)
	eq(t, "status", a.SbomStatus, "PENDING")
	if a.IngestedAt != nil {
		t.Fatal("ingested_at not cleared")
	}
	fresh, err := q.RequeueArtifact(ctx, store.RequeueArtifactParams{ID: uid(), Ecosystem: "npm", Name: "x", Version: "2", Repository: sp("r"), OccurredAt: t0})
	ok(t, err)
	if fresh == id {
		t.Fatal("expected a new row")
	}

	// Component graph.
	c1, c2 := uid(), uid()
	ok(t, q.InsertArtifactComponent(ctx, store.InsertArtifactComponentParams{ID: c1, ArtifactID: id, BomRef: sp("r1"), Purl: sp("pkg:maven/g/a"), Ecosystem: sp("maven"), Name: sp("g:a"), Version: sp("1"), Direct: true}))
	ok(t, q.InsertArtifactComponent(ctx, store.InsertArtifactComponentParams{ID: c2, ArtifactID: id}))
	ok(t, q.InsertArtifactEdge(ctx, store.InsertArtifactEdgeParams{ID: uid(), ArtifactID: id, ChildComponentID: c1}))
	ok(t, q.InsertArtifactEdge(ctx, store.InsertArtifactEdgeParams{ID: uid(), ArtifactID: id, ParentComponentID: sp(c1), ChildComponentID: c2}))
	ok(t, q.DeleteArtifactEdges(ctx, id))
	ok(t, q.DeleteArtifactGraph(ctx, id))
}

func TestSbomTickets(t *testing.T) {
	ctx, _, q := open(t)
	if _, err := q.GetSbomTicketByCoordinate(ctx, store.GetSbomTicketByCoordinateParams{ProjectID: "p", Ecosystem: "maven", Name: "n"}); err != pgx.ErrNoRows {
		t.Fatalf("missing ticket: %v", err)
	}
	row, ticket := uid(), uid()
	ok(t, q.UpsertSbomTicket(ctx, store.UpsertSbomTicketParams{ID: row, ProjectID: "p", Ecosystem: "maven", Name: "n", TicketID: ticket, TicketSlug: sp("qits-1"), OpenedAt: t0}))
	ok(t, q.UpsertSbomTicket(ctx, store.UpsertSbomTicketParams{ID: uid(), ProjectID: "p", Ecosystem: "maven", Name: "m", TicketID: uid(), OpenedAt: t0}))

	open1, err := q.ListOpenSbomTickets(ctx)
	ok(t, err)
	if len(open1) != 2 || open1[0].Name != "m" || open1[1].Name != "n" {
		t.Fatalf("open = %+v", open1)
	}
	tk, err := q.GetSbomTicketByCoordinate(ctx, store.GetSbomTicketByCoordinateParams{ProjectID: "p", Ecosystem: "maven", Name: "n"})
	ok(t, err)
	eq(t, "ticket", tk.TicketID, ticket)
	eqp(t, "slug", tk.TicketSlug, "qits-1")

	ok(t, q.InsertSbomTicketVersion(ctx, store.InsertSbomTicketVersionParams{TicketRow: row, Version: "2", Reason: "MISSING", ReportedAt: t0.Add(time.Hour)}))
	ok(t, q.InsertSbomTicketVersion(ctx, store.InsertSbomTicketVersionParams{TicketRow: row, Version: "1", Reason: "FAILED", ReportedAt: t0}))
	ok(t, q.InsertSbomTicketVersion(ctx, store.InsertSbomTicketVersionParams{TicketRow: row, Version: "1", Reason: "IGNORED", ReportedAt: t0}))
	vs, err := q.ListSbomTicketVersions(ctx, row)
	ok(t, err)
	if len(vs) != 2 || vs[0].Version != "1" || vs[0].Reason != "FAILED" || vs[1].Version != "2" {
		t.Fatalf("versions = %+v", vs)
	}
	ok(t, q.DeleteSbomTicketVersions(ctx, row))
	vs, _ = q.ListSbomTicketVersions(ctx, row)
	eq(t, "versions after delete", len(vs), 0)

	ok(t, q.CloseSbomTicket(ctx, store.CloseSbomTicketParams{ID: row, ClosedAt: tp(t0)}))
	open1, _ = q.ListOpenSbomTickets(ctx)
	eq(t, "open after close", len(open1), 1)
	// Re-filing reopens the ticket.
	ok(t, q.UpsertSbomTicket(ctx, store.UpsertSbomTicketParams{ID: row, ProjectID: "p", Ecosystem: "maven", Name: "n", TicketID: ticket, OpenedAt: t0.Add(time.Hour)}))
	open1, _ = q.ListOpenSbomTickets(ctx)
	eq(t, "open after reopen", len(open1), 2)
}

func TestPinsEdgesAndClaims(t *testing.T) {
	ctx, _, q := open(t)

	ok(t, q.InsertMainPin(ctx, store.InsertMainPinParams{ID: uid(), Repository: "r", Sha: "s", Ecosystem: "docker", Name: "nginx", Version: "1", ManifestPath: "Dockerfile", Via: sp("FROM"), Kind: "EXTERNAL"}))
	pins, err := q.ListMainPinsByKind(ctx, "external")
	ok(t, err)
	if len(pins) != 1 || pins[0].Name != "nginx" {
		t.Fatalf("main pins = %+v", pins)
	}
	ok(t, q.DeleteMainPinsByRepository(ctx, "r"))
	pins, _ = q.ListMainPinsByKind(ctx, "EXTERNAL")
	eq(t, "main pins after delete", len(pins), 0)

	ok(t, q.InsertGitlinkPin(ctx, store.InsertGitlinkPinParams{ID: uid(), Repository: "r", GitlinkPath: "components/x", Submodule: "x", Sha: "abc", Ecosystem: "maven", Name: "g:x", Version: "1", ManifestPath: "pom.xml"}))
	gl, err := q.ListAllGitlinkPins(ctx)
	ok(t, err)
	if len(gl) != 1 || gl[0].GitlinkPath != "components/x" {
		t.Fatalf("gitlink pins = %+v", gl)
	}
	ok(t, q.DeleteGitlinkPinsByRepository(ctx, "r"))
	gl, _ = q.ListAllGitlinkPins(ctx)
	eq(t, "gitlink pins after delete", len(gl), 0)

	tree := store.UpsertGitlinkTreeParams{ID: uid(), Submodule: "x", Sha: "abc", Pins: `[1]`, ReadAt: t0}
	ok(t, q.UpsertGitlinkTree(ctx, tree))
	tree.ID, tree.Pins, tree.ReadAt = uid(), `[2]`, t0.Add(time.Hour)
	ok(t, q.UpsertGitlinkTree(ctx, tree))
	got, err := q.GetGitlinkTree(ctx, store.GetGitlinkTreeParams{Submodule: "x", Sha: "abc"})
	ok(t, err)
	eq(t, "pins", got.Pins, `[2]`)
	eqTime(t, "read", got.ReadAt, t0.Add(time.Hour))
	if _, err := q.GetGitlinkTree(ctx, store.GetGitlinkTreeParams{Submodule: "x", Sha: "zzz"}); err != pgx.ErrNoRows {
		t.Fatalf("missing tree: %v", err)
	}

	ok(t, q.InsertPactEdge(ctx, store.InsertPactEdgeParams{ID: uid(), ConsumerRepository: "c", ProviderRepository: "p"}))
	ok(t, q.InsertPactEdge(ctx, store.InsertPactEdgeParams{ID: uid(), ConsumerRepository: "c", ProviderRepository: "p"}))
	edges, err := q.ListAllPactEdges(ctx)
	ok(t, err)
	eq(t, "pact edges", len(edges), 1)
	ok(t, q.DeletePactEdgesByConsumer(ctx, "c"))
	edges, _ = q.ListAllPactEdges(ctx)
	eq(t, "pact edges after delete", len(edges), 0)

	ok(t, q.InsertProviderClaim(ctx, store.InsertProviderClaimParams{ID: uid(), Repository: "c", ProviderName: "p"}))
	ok(t, q.InsertProviderClaim(ctx, store.InsertProviderClaimParams{ID: uid(), Repository: "c", ProviderName: "p"}))
	ok(t, q.DeleteProviderClaimsByRepository(ctx, "c"))

	ok(t, q.InsertDeploymentFile(ctx, store.InsertDeploymentFileParams{ID: uid(), Repository: "c", Path: "d.yml", Application: "a", ScannedAt: t0}))
	ok(t, q.DeleteDeploymentFilesByRepository(ctx, "c"))
}

func TestReleasesAndPublishedArtifacts(t *testing.T) {
	ctx, _, q := open(t)

	rid, err := q.UpsertRelease(ctx, store.UpsertReleaseParams{ID: uid(), Repository: "lib", Version: "1.0", Sha: "aaa", OccurredAt: t0, OnMain: false})
	ok(t, err)
	again, err := q.UpsertRelease(ctx, store.UpsertReleaseParams{ID: uid(), Repository: "lib", Version: "1.0", Sha: "bbb", OccurredAt: t0.Add(time.Hour), OnMain: false})
	ok(t, err)
	eq(t, "same release", again, rid)
	ok(t, q.MarkReleaseOnMain(ctx, store.MarkReleaseOnMainParams{Repository: "lib", Version: "1.0"}))
	// on_main is sticky across a later upsert that says false.
	_, err = q.UpsertRelease(ctx, store.UpsertReleaseParams{ID: uid(), Repository: "lib", Version: "1.0", Sha: "ccc", OccurredAt: t0, OnMain: false})
	ok(t, err)
	rels, err := q.ListReleasesByRepository(ctx, "lib")
	ok(t, err)
	if len(rels) != 1 || rels[0].Sha != "ccc" || !rels[0].OnMain {
		t.Fatalf("releases = %+v", rels)
	}

	ok(t, q.InsertReleasePin(ctx, store.InsertReleasePinParams{ID: uid(), ReleaseID: rid, Ecosystem: "maven", Name: "g:a", Version: sp("1")}))
	ok(t, q.InsertReleasePin(ctx, store.InsertReleasePinParams{ID: uid(), ReleaseID: rid, Ecosystem: "maven", Name: "g:b"}))
	rp, err := q.ListReleasePinsByReleaseIDs(ctx, []string{rid})
	ok(t, err)
	if len(rp) != 2 || rp[0].Name != "g:a" || rp[1].Version != nil {
		t.Fatalf("release pins = %+v", rp)
	}
	ok(t, q.DeleteReleasePins(ctx, rid))
	rp, _ = q.ListReleasePinsByReleaseIDs(ctx, []string{rid})
	eq(t, "pins after delete", len(rp), 0)

	fins, err := q.ListFinalizedVersions(ctx, []string{"lib", "one/lib"})
	ok(t, err)
	eq(t, "finalized before", len(fins), 0)
	fr := store.UpsertFinalizedReleaseParams{ID: uid(), Repository: "lib", Version: "1.0", FinalizedAt: t0}
	ok(t, q.UpsertFinalizedRelease(ctx, fr))
	ok(t, q.UpsertFinalizedRelease(ctx, fr))
	ok(t, q.UpsertFinalizedRelease(ctx, store.UpsertFinalizedReleaseParams{ID: uid(), Repository: "other", Version: "2.0", FinalizedAt: t0}))
	fins, _ = q.ListFinalizedVersions(ctx, []string{"lib", "one/lib"})
	eq(t, "finalized after", len(fins) == 1 && fins[0] == "1.0", true)

	pa := store.UpsertPublishedArtifactParams{ID: uid(), Repository: "lib", Ecosystem: "maven", Name: "g:a", Version: "1.0", PublishedAt: t0}
	ok(t, q.UpsertPublishedArtifact(ctx, pa))
	pa2 := pa
	pa2.ID, pa2.Name = uid(), "g:b"
	ok(t, q.UpsertPublishedArtifact(ctx, pa2))
	un, err := q.ListUnadoptedPublishedByRepository(ctx, []string{"lib", "one/lib"})
	ok(t, err)
	if len(un) != 2 || un[0].Name != "g:a" {
		t.Fatalf("unadopted = %+v", un)
	}
	ok(t, q.MarkPublishedArtifactAdopted(ctx, store.MarkPublishedArtifactAdoptedParams{ID: un[0].ID, AdoptedAt: tp(t0)}))
	// Re-upsert with a different adopted_at keeps the first.
	pa.AdoptedAt = tp(t0.Add(time.Hour))
	ok(t, q.UpsertPublishedArtifact(ctx, pa))
	un, _ = q.ListUnadoptedPublishedByRepository(ctx, []string{"lib", "one/lib"})
	if len(un) != 1 || un[0].Name != "g:b" {
		t.Fatalf("unadopted after = %+v", un)
	}
}

func TestReleaseRequestMemo(t *testing.T) {
	ctx, _, q := open(t)
	if _, err := q.GetReleaseRequestMemo(ctx, "rr-1"); err != pgx.ErrNoRows {
		t.Fatalf("missing memo: %v", err)
	}
	memo := store.UpsertReleaseRequestMemoParams{
		RequestID: "rr-1", Repository: "lib", Opened: true, Purpose: sp("BUMP"), Branch: sp("maintenance/x"), Changes: sp("[]"),
		OpenedAt: tp(t0), UpstreamRestarts: 1, UpdatedAt: t0,
	}
	ok(t, q.UpsertReleaseRequestMemo(ctx, memo))
	memo.OpenedAt = tp(t0.Add(time.Hour)) // COALESCE keeps the first
	memo.UpstreamRestarts = 2
	memo.UpstreamRestartedAt = tp(t0)
	memo.WithdrawnAt = tp(t0)
	memo.WithdrawnReason = sp("superseded")
	memo.UpdatedAt = t0.Add(time.Minute)
	ok(t, q.UpsertReleaseRequestMemo(ctx, memo))

	got, err := q.GetReleaseRequestMemo(ctx, "rr-1")
	ok(t, err)
	eqTime(t, "opened_at", *got.OpenedAt, t0)
	eq(t, "restarts", got.UpstreamRestarts, int32(2))
	eqp(t, "withdrawn", got.WithdrawnReason, "superseded")

	// A memo written without the withdrawal keeps the recorded one (qits-4317).
	memo.WithdrawnAt, memo.WithdrawnReason = nil, nil
	memo.UpdatedAt = t0.Add(2 * time.Minute)
	ok(t, q.UpsertReleaseRequestMemo(ctx, memo))
	got, err = q.GetReleaseRequestMemo(ctx, "rr-1")
	ok(t, err)
	eqp(t, "withdrawn kept", got.WithdrawnReason, "superseded")
	if got.WithdrawnAt == nil {
		t.Fatal("withdrawn_at erased by a memo upsert")
	}
	eqTime(t, "withdrawn_at kept", *got.WithdrawnAt, t0)

	// MarkReleaseRequestWithdrawn: first write wins, and a request with no memo is not ours.
	n, err := q.MarkReleaseRequestWithdrawn(ctx, store.MarkReleaseRequestWithdrawnParams{
		RequestID: "rr-1", WithdrawnAt: tp(t0.Add(time.Hour)), WithdrawnReason: sp("later"), UpdatedAt: t0})
	ok(t, err)
	eq(t, "already withdrawn", n, int64(0))
	n, err = q.MarkReleaseRequestWithdrawn(ctx, store.MarkReleaseRequestWithdrawnParams{
		RequestID: "unknown", WithdrawnAt: tp(t0), WithdrawnReason: sp("x"), UpdatedAt: t0})
	ok(t, err)
	eq(t, "no memo", n, int64(0))

	ok(t, q.UpsertReleaseRequestMemo(ctx, store.UpsertReleaseRequestMemoParams{RequestID: "rr-2", Repository: "lib", Opened: true, Purpose: sp("BUMP"), OpenedAt: tp(t0.Add(2 * time.Hour)), UpdatedAt: t0}))
	newest, err := q.GetNewestOpenedReleaseRequest(ctx, store.GetNewestOpenedReleaseRequestParams{Repository: "lib", Purpose: sp("BUMP")})
	ok(t, err)
	eq(t, "newest", newest.RequestID, "rr-2")
	if _, err := q.GetNewestOpenedReleaseRequest(ctx, store.GetNewestOpenedReleaseRequestParams{Repository: "lib", Purpose: sp("OTHER")}); err != pgx.ErrNoRows {
		t.Fatalf("other purpose: %v", err)
	}
}

func TestDispatcherQueries(t *testing.T) {
	ctx, _, q := open(t)

	for _, p := range []store.InsertPinParams{
		{ID: uid(), Repository: "r1", ManifestPath: "pom.xml", Ecosystem: "maven", Name: "g:a", Version: "1", Kind: "EXTERNAL", Location: "l"},
		{ID: uid(), Repository: "r2", ManifestPath: "pom.xml", Ecosystem: "maven", Name: "g:a", Version: "0.9", Kind: "EXTERNAL", Location: "l"},
		{ID: uid(), Repository: "r2", ManifestPath: "package.json", Ecosystem: "npm", Name: "left", Version: "1", Kind: "INTERNAL", Location: "l"},
		{ID: uid(), Repository: "r2", ManifestPath: "x", Ecosystem: "gitlink", Name: "sub", Version: "1", Kind: "INTERNAL", Location: "l"},
	} {
		ok(t, q.InsertPin(ctx, p))
	}
	all, err := q.ListDistinctPinsForLatestRefresh(ctx, store.ListDistinctPinsForLatestRefreshParams{Kinds: []string{"EXTERNAL", "INTERNAL"}})
	ok(t, err)
	if len(all) != 2 || all[0].Name != "g:a" || all[1].Name != "left" {
		t.Fatalf("distinct pins = %+v", all)
	}
	// Every pin's version comes along, so the scan can pick a Docker image's
	// variant from its pins (qits-4344).
	if !reflect.DeepEqual(all[0].PinnedVersions, []string{"0.9", "1"}) || !reflect.DeepEqual(all[1].PinnedVersions, []string{"1"}) {
		t.Fatalf("pinned versions = %v, %v", all[0].PinnedVersions, all[1].PinnedVersions)
	}
	one, err := q.ListDistinctPinsForLatestRefresh(ctx, store.ListDistinctPinsForLatestRefreshParams{Kinds: []string{"EXTERNAL"}, Repository: "r1"})
	ok(t, err)
	if len(one) != 1 || one[0].Kind != "EXTERNAL" || !reflect.DeepEqual(one[0].PinnedVersions, []string{"1"}) {
		t.Fatalf("scoped pins = %+v", one)
	}

	// The dispatch reaches a repository by opening a main-only release request;
	// an unopened ask and another purpose are not a reach (qits-4336).
	for _, m := range []store.UpsertReleaseRequestMemoParams{
		{RequestID: "rr-r1", Repository: "r1", Opened: true, Purpose: sp("MAIN_ONLY"), OpenedAt: tp(t0), UpdatedAt: t0},
		{RequestID: "rr-r2-old", Repository: "r2", Opened: true, Purpose: sp("MAIN_ONLY"), OpenedAt: tp(t0), UpdatedAt: t0},
		{RequestID: "rr-r2", Repository: "r2", Opened: true, Purpose: sp("MAIN_ONLY"), OpenedAt: tp(t0.Add(time.Hour)), UpdatedAt: t0},
		{RequestID: "rr-r2-ask", Repository: "r2", Opened: false, Purpose: sp("MAIN_ONLY"), OpenedAt: tp(t0.Add(2 * time.Hour)), UpdatedAt: t0},
		{RequestID: "rr-r3-bump", Repository: "r3", Opened: true, Purpose: sp("BUMP"), OpenedAt: tp(t0), UpdatedAt: t0},
	} {
		ok(t, q.UpsertReleaseRequestMemo(ctx, m))
	}
	last, err := q.ListLastDispatchedByRepository(ctx)
	ok(t, err)
	if len(last) != 2 {
		t.Fatalf("last = %+v", last)
	}
	for _, l := range last {
		if l.Repository == "r2" {
			eqTime(t, "r2 last", l.LastStartedAt, t0.Add(time.Hour))
		}
	}
}

func TestListAllProducers(t *testing.T) {
	ctx, _, q := open(t)
	ok(t, q.UpsertRepository(ctx, store.UpsertRepositoryParams{Name: "lib", CatalogID: sp("cat"), Status: "OK", LastScanAt: tp(t0)}))
	ok(t, q.UpsertRepository(ctx, store.UpsertRepositoryParams{Name: "lib-old", CatalogID: sp("cat"), Status: "ARCHIVED"}))
	_, err := q.UpsertArtifact(ctx, store.UpsertArtifactParams{ID: uid(), Ecosystem: "maven", Name: "g:a", Version: "1", Repository: sp("lib-old"), OccurredAt: t0})
	ok(t, err)
	_, err = q.UpsertArtifact(ctx, store.UpsertArtifactParams{ID: uid(), Ecosystem: "npm", Name: "x", Version: "1", Repository: sp("web"), OccurredAt: t0})
	ok(t, err)
	got, err := q.ListAllProducers(ctx)
	ok(t, err)
	if len(got) != 2 || got[0].Name != "g:a" || got[0].Repository != "lib" || got[1].Repository != "web" {
		t.Fatalf("producers = %+v", got)
	}
}

// A Docker name is floating only when every pin of it, in any repository, is
// UNRESOLVED; the repository filter only decides whether it is in scope
// (qits-4345).
func TestListFloatingDockerNamesForLatestRefresh(t *testing.T) {
	ctx, _, q := open(t)
	for _, p := range []store.InsertPinParams{
		{ID: uid(), Repository: "r1", ManifestPath: "Dockerfile", Ecosystem: "docker", Name: "debian", Version: "bookworm-slim", Kind: "UNRESOLVED", Location: "FROM:debian"},
		{ID: uid(), Repository: "r2", ManifestPath: "Dockerfile", Ecosystem: "docker", Name: "debian", Version: "trixie", Kind: "UNRESOLVED", Location: "FROM:debian"},
		{ID: uid(), Repository: "r1", ManifestPath: "Dockerfile", Ecosystem: "docker", Name: "docker", Version: "cli", Kind: "UNRESOLVED", Location: "FROM:docker"},
		{ID: uid(), Repository: "r2", ManifestPath: "Dockerfile", Ecosystem: "docker", Name: "docker", Version: "29.8.1-cli", Kind: "EXTERNAL", Location: "FROM:docker"},
		{ID: uid(), Repository: "r2", ManifestPath: "Dockerfile", Ecosystem: "docker", Name: "alpine", Version: "edge", Kind: "UNRESOLVED", Location: "FROM:alpine"},
		{ID: uid(), Repository: "r1", ManifestPath: "package.json", Ecosystem: "npm", Name: "left", Version: "latest", Kind: "UNRESOLVED", Location: "l"},
	} {
		ok(t, q.InsertPin(ctx, p))
	}
	names := func(rows []store.ListFloatingDockerNamesForLatestRefreshRow) []string {
		var out []string
		for _, r := range rows {
			out = append(out, r.Name+"="+strings.Join(r.PinnedVersions, ","))
		}
		return out
	}
	all, err := q.ListFloatingDockerNamesForLatestRefresh(ctx, "")
	ok(t, err)
	if got, want := names(all), []string{"alpine=edge", "debian=bookworm-slim,trixie"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("floating = %v, want %v", got, want)
	}
	r1, err := q.ListFloatingDockerNamesForLatestRefresh(ctx, "r1")
	ok(t, err)
	if got, want := names(r1), []string{"debian=bookworm-slim,trixie"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("floating in r1 = %v, want %v", got, want)
	}
}
