package store_test

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

func TestRepositoriesPinsGroups(t *testing.T) {
	ctx, _, q := open(t)

	if _, err := q.GetRepository(ctx, "nope"); err != pgx.ErrNoRows {
		t.Fatalf("missing repo: %v", err)
	}
	ok(t, q.UpsertRepository(ctx, store.UpsertRepositoryParams{
		Name: "svc-b", Project: sp("p1"), CatalogID: sp("cat-b"), Archetype: sp("SERVICE"), MainBranch: sp("main"),
		LastScanAt: tp(t0), HeadSha: sp("abc"), Status: "OK", Message: sp("fine"),
		DependencyBumps: true, DependencyBumpsReason: sp("why"),
	}))
	ok(t, q.UpsertRepository(ctx, store.UpsertRepositoryParams{Name: "svc-a", Status: "OK", DependencyBumps: false}))
	// Conflict: an empty catalog id keeps the stored one.
	ok(t, q.UpsertRepository(ctx, store.UpsertRepositoryParams{
		Name: "svc-b", Project: sp("p2"), CatalogID: sp(""), Archetype: sp("LIBRARY"), Status: "DEGRADED", DependencyBumps: true,
	}))

	r, err := q.GetRepository(ctx, "svc-b")
	ok(t, err)
	eqp(t, "project", r.Project, "p2")
	eqp(t, "catalog kept", r.CatalogID, "cat-b")
	eqp(t, "archetype", r.Archetype, "LIBRARY")
	eq(t, "status", r.Status, "DEGRADED")
	if r.MainBranch != nil || r.Message != nil || r.LastScanAt != nil {
		t.Fatalf("columns not overwritten: %+v", r)
	}
	repos, err := q.ListRepositories(ctx)
	ok(t, err)
	if len(repos) != 2 || repos[0].Name != "svc-a" || repos[0].DependencyBumps {
		t.Fatalf("repos = %+v", repos)
	}

	ok(t, q.SetRepositoryStatus(ctx, store.SetRepositoryStatusParams{Name: "svc-b", Status: "OK", Message: sp("back")}))
	ok(t, q.SetRepositoryOwedSince(ctx, store.SetRepositoryOwedSinceParams{Name: "svc-b", OwedSince: tp(t0)}))
	ok(t, q.SetRepositoryReofferOwedAt(ctx, store.SetRepositoryReofferOwedAtParams{Name: "svc-b", ReofferOwedAt: tp(t0.Add(time.Hour))}))
	r, _ = q.GetRepository(ctx, "svc-b")
	eq(t, "status", r.Status, "OK")
	eqp(t, "message", r.Message, "back")
	eqTime(t, "owed", *r.OwedSince, t0)
	eqTime(t, "reoffer", *r.ReofferOwedAt, t0.Add(time.Hour))

	// Pins.
	for _, p := range []store.InsertPinParams{
		{ID: uid(), Repository: "svc-b", ManifestPath: "pom.xml", Ecosystem: "maven", Name: "g:b", Version: "1", Range: sp("[1,2)"), Kind: "EXTERNAL", Location: "dep"},
		{ID: uid(), Repository: "svc-b", ManifestPath: "go.mod", Ecosystem: "go", Name: "a/b", Version: "v1.0.0", Kind: "INTERNAL", Location: "require"},
	} {
		ok(t, q.InsertPin(ctx, p))
	}
	pins, err := q.ListPinsByRepository(ctx, "svc-b")
	ok(t, err)
	if len(pins) != 2 || pins[0].ManifestPath != "go.mod" || pins[1].Name != "g:b" {
		t.Fatalf("pins = %+v", pins)
	}
	eqp(t, "range", pins[1].Range, "[1,2)")
	ok(t, q.DeletePinsByRepository(ctx, "svc-b"))
	pins, _ = q.ListPinsByRepository(ctx, "svc-b")
	eq(t, "pins after delete", len(pins), 0)

	// Groups.
	ok(t, q.InsertGroup(ctx, store.InsertGroupParams{ID: uid(), Repository: "svc-b", Name: "z", Ordinal: 1, Patterns: `["a*"]`, Source: "CONFIG"}))
	ok(t, q.InsertGroup(ctx, store.InsertGroupParams{ID: uid(), Repository: "svc-b", Name: "y", Ordinal: 0, Patterns: `["b*"]`, Source: "DEFAULT", Kind: sp("INTERNAL")}))
	groups, err := q.ListGroupsByRepository(ctx, "svc-b")
	ok(t, err)
	if len(groups) != 2 || groups[0].Name != "y" || groups[1].Name != "z" {
		t.Fatalf("groups = %+v", groups)
	}
	eqp(t, "kind", groups[0].Kind, "INTERNAL")
	ok(t, q.DeleteGroupsByRepository(ctx, "svc-b"))
	groups, _ = q.ListGroupsByRepository(ctx, "svc-b")
	eq(t, "groups after delete", len(groups), 0)
}

func TestLatestAndAdoption(t *testing.T) {
	ctx, _, q := open(t)

	ok(t, q.UpsertLatest(ctx, store.UpsertLatestParams{ID: uid(), Ecosystem: "maven", Name: "g:a", Latest: sp("1.0"), CheckedAt: t0, SourceUrl: sp("http://x")}))
	ok(t, q.UpsertLatest(ctx, store.UpsertLatestParams{ID: uid(), Ecosystem: "maven", Name: "g:a", Latest: sp("2.0"), CheckedAt: t0.Add(time.Hour), Error: sp("e")}))
	l, err := q.GetLatest(ctx, store.GetLatestParams{Lower: "MAVEN", Name: "g:a"})
	ok(t, err)
	eqp(t, "latest", l.Latest, "2.0")
	eqp(t, "error", l.Error, "e")
	if l.SourceUrl != nil {
		t.Fatalf("source url kept: %v", *l.SourceUrl)
	}
	eqTime(t, "checked", l.CheckedAt, t0.Add(time.Hour))

	g0, err := q.GetAdoptionGeneration(ctx)
	ok(t, err)
	eq(t, "initial generation", g0, int64(0))
	g1, err := q.BumpAdoptionGeneration(ctx)
	ok(t, err)
	eq(t, "bumped generation", g1, int64(1))
	g, _ := q.GetAdoptionGeneration(ctx)
	eq(t, "read generation", g, int64(1))

	if _, err := q.GetLatestAdoption(ctx, "p1"); err != pgx.ErrNoRows {
		t.Fatalf("missing adoption: %v", err)
	}
	ok(t, q.UpsertLatestAdoption(ctx, store.UpsertLatestAdoptionParams{Project: "p2", Answer: `{"x":1}`, ComputedAt: t0, InputsGeneration: 1}))
	ok(t, q.UpsertLatestAdoption(ctx, store.UpsertLatestAdoptionParams{Project: "p1", Answer: `{}`, ComputedAt: t0, InputsGeneration: 1}))
	ok(t, q.UpsertLatestAdoption(ctx, store.UpsertLatestAdoptionParams{Project: "p1", Answer: `{"y":2}`, ComputedAt: t0.Add(time.Minute), InputsGeneration: 2}))
	a, err := q.GetLatestAdoption(ctx, "p1")
	ok(t, err)
	eq(t, "answer", a.Answer, `{"y":2}`)
	eq(t, "generation", a.InputsGeneration, int64(2))
	all, err := q.ListLatestAdoptions(ctx)
	ok(t, err)
	if len(all) != 2 || all[0].Project != "p1" || all[1].Project != "p2" {
		t.Fatalf("adoptions = %+v", all)
	}
	ok(t, q.DeleteLatestAdoption(ctx, "p1"))
	all, _ = q.ListLatestAdoptions(ctx)
	eq(t, "adoptions left", len(all), 1)
}

func TestArtifactVersionsAndRepositoryNames(t *testing.T) {
	ctx, _, q := open(t)
	for _, r := range []store.UpsertRepositoryParams{
		{Name: "lib", CatalogID: sp("cat"), Archetype: sp("LIBRARY"), Status: "OK", LastScanAt: tp(t0)},
		{Name: "lib-old", CatalogID: sp("cat"), Status: "ARCHIVED"},
		{Name: "other", CatalogID: sp("cat-o"), Status: "OK"},
	} {
		ok(t, q.UpsertRepository(ctx, r))
	}
	names, err := q.ListRepositoryNamesByCatalogID(ctx, "cat")
	ok(t, err)
	eqStrs(t, "names", names, []string{"lib", "lib-old"})

	for i, v := range []string{"1.0.0", "2.0.0"} {
		id, err := q.UpsertArtifact(ctx, store.UpsertArtifactParams{
			ID: uid(), Ecosystem: "maven", Name: "g:lib", Version: v, Repository: sp([]string{"lib-old", "lib"}[i]),
			OccurredAt: t0.Add(time.Duration(i) * time.Hour),
		})
		ok(t, err)
		ok(t, q.MarkArtifactIngested(ctx, store.MarkArtifactIngestedParams{ID: id, IngestedAt: tp(t0)}))
	}
	vs, err := q.ListArtifactVersions(ctx, store.ListArtifactVersionsParams{Ecosystem: "MAVEN", Name: "g:lib"})
	ok(t, err)
	if len(vs) != 2 || vs[0].Version != "2.0.0" || vs[1].Version != "1.0.0" {
		t.Fatalf("versions = %+v", vs)
	}
	// The old spelling resolves to the live repository.
	eq(t, "repository", vs[1].Repository, "lib")
	eq(t, "status", vs[0].SbomStatus, "INGESTED")
	eqTime(t, "ingested", *vs[0].IngestedAt, t0)

	// MarkUnlistedRepositoriesAbsent: live rows not listed go ABSENT.
	gone, err := q.MarkUnlistedRepositoriesAbsent(ctx, store.MarkUnlistedRepositoriesAbsentParams{Message: sp("not in catalog"), Listed: []string{"lib"}})
	ok(t, err)
	eqStrs(t, "marked", gone, []string{"other"})
	o, _ := q.GetRepository(ctx, "other")
	eq(t, "status", o.Status, "ABSENT")
	eqp(t, "message", o.Message, "not in catalog")
}

func TestScansBumpsAndSbomRuns(t *testing.T) {
	ctx, pool, q := open(t)

	scan := uid()
	ok(t, q.InsertScan(ctx, store.InsertScanParams{ID: scan, Scope: "FULL", Repository: sp("r"), Trigger: "MANUAL", Status: "RUNNING", StartedAt: t0}))
	s, err := q.GetScan(ctx, scan)
	ok(t, err)
	eq(t, "status", s.Status, "RUNNING")
	ok(t, q.UpdateScan(ctx, store.UpdateScanParams{ID: scan, Status: "SUCCEEDED", FinishedAt: tp(t0.Add(time.Minute)), Message: sp("done")}))
	s, _ = q.GetScan(ctx, scan)
	eq(t, "status", s.Status, "SUCCEEDED")
	eqp(t, "message", s.Message, "done")
	eqTime(t, "finished", *s.FinishedAt, t0.Add(time.Minute))

	if _, err := q.GetLatestSbomCheckRun(ctx); err != pgx.ErrNoRows {
		t.Fatalf("no run yet: %v", err)
	}
	ok(t, q.InsertSbomCheckRun(ctx, store.InsertSbomCheckRunParams{ID: uid(), RanAt: t0, Report: "old"}))
	ok(t, q.InsertSbomCheckRun(ctx, store.InsertSbomCheckRunParams{ID: uid(), RanAt: t0.Add(time.Hour), Filed: true, Report: "new"}))
	run, err := q.GetLatestSbomCheckRun(ctx)
	ok(t, err)
	eq(t, "report", run.Report, "new")
	eq(t, "filed", run.Filed, true)

	// There is no insert query for bumps; the rows are written by SQL here.
	b1, b2, b3 := uid(), uid(), uid()
	for i, b := range []struct {
		id, repo, status, sha string
	}{{b1, "svc", "SUCCEEDED", "sha-1"}, {b2, "svc", "RUNNING", "sha-2"}, {b3, "other", "FAILED", "sha-3"}} {
		_, err := pool.Exec(ctx, `INSERT INTO mt_bump (id, repository, group_name, branch, environment, trigger, status, started_at, result_sha)
			VALUES ($1,$2,'g','b','dev','SCHEDULED',$3,$4,$5)`, b.id, b.repo, b.status, t0.Add(time.Duration(i)*time.Hour), b.sha)
		ok(t, err)
	}
	for i, d := range []string{"g:b", "g:a"} {
		_, err := pool.Exec(ctx, `INSERT INTO mt_bump_dependency (id, bump_id, position, ecosystem, manifest_path, name, from_version, to_version)
			VALUES ($1,$2,$3,'maven','pom.xml',$4,'1','2')`, uid(), b1, 2-i, d)
		ok(t, err)
	}
	b, err := q.GetBump(ctx, b1)
	ok(t, err)
	eq(t, "bump repo", b.Repository, "svc")
	eq(t, "mode", b.Mode, "GROUP")
	deps, err := q.ListBumpDependenciesByBump(ctx, b1)
	ok(t, err)
	if len(deps) != 2 || deps[0].Name != "g:a" || deps[0].Position != 1 || deps[1].Name != "g:b" {
		t.Fatalf("deps = %+v", deps)
	}
	byRepo, err := q.ListBumpsByRepository(ctx, "svc")
	ok(t, err)
	if len(byRepo) != 2 || byRepo[0].ID != b2 {
		t.Fatalf("by repo = %+v", byRepo)
	}
	limited, err := q.ListBumps(ctx, 2)
	ok(t, err)
	if len(limited) != 2 || limited[0].ID != b3 {
		t.Fatalf("limited = %+v", limited)
	}
	byShas, err := q.ListBumpsByResultShas(ctx, []string{"sha-1", "sha-3"})
	ok(t, err)
	if len(byShas) != 2 || byShas[0].ID != b3 || byShas[1].ID != b1 {
		t.Fatalf("by shas = %+v", byShas)
	}
}

func TestListDeploymentFiles(t *testing.T) {
	ctx, _, q := open(t)
	ok(t, q.UpsertRepository(ctx, store.UpsertRepositoryParams{Name: "good", Status: "OK"}))
	ok(t, q.UpsertRepository(ctx, store.UpsertRepositoryParams{Name: "bad", Status: "ABSENT"}))
	for _, f := range []store.InsertDeploymentFileParams{
		{ID: uid(), Repository: "good", Path: "deployments.yml", Application: "app", Memory: sp("512M"), HeadSha: sp("abc"), Floor: sp("256M"), MemoryLimitEnabled: true, ScannedAt: t0},
		{ID: uid(), Repository: "bad", Path: "deployments.yml", Application: "gone", MemoryLimitEnabled: true, ScannedAt: t0},
	} {
		ok(t, q.InsertDeploymentFile(ctx, f))
	}
	files, err := q.ListDeploymentFiles(ctx)
	ok(t, err)
	if len(files) != 1 || files[0].Application != "app" {
		t.Fatalf("files = %+v", files)
	}
	eqp(t, "memory", files[0].Memory, "512M")
	eqp(t, "floor", files[0].Floor, "256M")
}
