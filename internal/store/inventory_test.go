package store_test

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

func TestInventoryReads(t *testing.T) {
	w := seed(t)
	ctx, q := w.ctx, w.q

	// Groups, branches.
	ok(t, q.InsertGroup(ctx, store.InsertGroupParams{ID: uid(), Repository: "svc-b", Name: "all", Ordinal: 0, Patterns: `["*"]`, Source: "DEFAULT"}))
	ok(t, q.InsertGroup(ctx, store.InsertGroupParams{ID: uid(), Repository: "lib", Name: "all", Ordinal: 0, Patterns: `["*"]`, Source: "DEFAULT"}))
	groups, err := q.ListAllGroups(ctx)
	ok(t, err)
	if len(groups) != 2 || groups[0].Repository != "lib" {
		t.Fatalf("groups = %+v", groups)
	}
	for _, b := range []struct{ repo, group string }{{"svc-b", "all"}, {"svc-b", "core"}, {"lib", "all"}} {
		_, err := w.pool.Exec(ctx, `INSERT INTO mt_branch (id, repository, group_name, branch, state, head_sha, updated_at)
			VALUES ($1,$2,$3,'maintenance/x','OPEN','abc',$4)`, uid(), b.repo, b.group, t0)
		ok(t, err)
	}
	branches, err := q.ListAllBranches(ctx)
	ok(t, err)
	if len(branches) != 3 || branches[0].Repository != "lib" {
		t.Fatalf("branches = %+v", branches)
	}
	eqp(t, "head", branches[0].HeadSha, "abc")
	eqTime(t, "updated", branches[0].UpdatedAt, t0)
	byRepo, err := q.ListBranchesByRepository(ctx, "svc-b")
	ok(t, err)
	if len(byRepo) != 2 || byRepo[0].GroupName != "all" || byRepo[1].GroupName != "core" {
		t.Fatalf("branches by repo = %+v", byRepo)
	}

	// Pact edges.
	edges, err := q.ListAllPactEdges(ctx)
	ok(t, err)
	if len(edges) != 1 || edges[0].ConsumerRepository != "svc-b" || edges[0].ProviderRepository != "lib" {
		t.Fatalf("edges = %+v", edges)
	}
	cons, err := q.ListPactConsumersByProvider(ctx, "lib")
	ok(t, err)
	eqStrs(t, "consumers", cons, []string{"svc-b"})
	provs, err := q.ListPactProvidersByConsumer(ctx, "svc-b")
	ok(t, err)
	eqStrs(t, "providers", provs, []string{"lib"})

	// Pins with latest.
	pl, err := q.ListPinsWithLatestByRepository(ctx, "svc-b")
	ok(t, err)
	if len(pl) != 4 {
		t.Fatalf("pins with latest = %+v", pl)
	}
	var sawLib bool
	for _, p := range pl {
		if p.Name == "g:lib" {
			sawLib = true
			eqp(t, "latest", p.Latest, "2.0.0")
			eqTime(t, "checked", *p.CheckedAt, t0)
			eqp(t, "source", p.SourceUrl, "http://m")
		}
		if p.Name == "nginx" && p.Latest != nil {
			t.Fatalf("nginx has latest %v", *p.Latest)
		}
	}
	if !sawLib {
		t.Fatal("g:lib pin missing")
	}

	behind, err := q.ListActionableBehindPins(ctx)
	ok(t, err)
	if len(behind) != 2 || behind[0].Name != "g:lib" || behind[1].Name != "lib" {
		t.Fatalf("behind = %+v", behind)
	}
	eqp(t, "behind latest", behind[0].Latest, "2.0.0")

	siblings, err := q.ListExistingPactSiblingRepos(ctx)
	ok(t, err)
	if len(siblings) != 1 || siblings[0].Repository != "svc-b" || siblings[0].Name != "eu.wohlben.qits:svc-b-pacts-lib" {
		t.Fatalf("siblings = %+v", siblings)
	}

	latest, err := q.ListLatestByKeys(ctx, []string{"maven g:lib", "npm lodash", "go nothing"})
	ok(t, err)
	eq(t, "latest by keys", len(latest), 2)

	deps, err := q.ListDependenciesFiltered(ctx, store.ListDependenciesFilteredParams{NameRegex: `^g:`, KindFilter: ""})
	ok(t, err)
	if len(deps) != 1 || deps[0].Name != "g:lib" {
		t.Fatalf("deps = %+v", deps)
	}
	eq(t, "dep repo", deps[0].Repository, "svc-b")
	eqp(t, "dep latest", deps[0].Latest, "2.0.0")
	deps, err = q.ListDependenciesFiltered(ctx, store.ListDependenciesFilteredParams{NameRegex: `.`, KindFilter: "external"})
	ok(t, err)
	if len(deps) != 1 || deps[0].Name != "nginx" || deps[0].Latest != nil {
		t.Fatalf("external deps = %+v", deps)
	}

	internal, err := q.ListInternalRegistryPins(ctx)
	ok(t, err)
	if len(internal) != 2 || internal[0].Name != "eu.wohlben.qits:svc-b-pacts-lib" || internal[1].Name != "g:lib" {
		t.Fatalf("internal pins = %+v", internal)
	}

	ok(t, q.InsertGitlinkPin(ctx, store.InsertGitlinkPinParams{ID: uid(), Repository: "svc-b", GitlinkPath: "components/x", Submodule: "x", Sha: "abc", Ecosystem: "maven", Name: "g:x", Version: "1", ManifestPath: "pom.xml"}))
	gl, err := q.ListAllGitlinkPins(ctx)
	ok(t, err)
	if len(gl) != 1 || gl[0].Sha != "abc" {
		t.Fatalf("gitlink pins = %+v", gl)
	}

	mains, err := q.ListMainPinsByKind(ctx, "EXTERNAL")
	ok(t, err)
	if len(mains) != 1 || mains[0].Name != "redis" || mains[0].Sha != "s" {
		t.Fatalf("main pins = %+v", mains)
	}
	images, err := q.ListExternalDockerImages(ctx)
	ok(t, err)
	if len(images) != 2 || images[0].Name != "nginx" || images[1].Name != "redis" {
		t.Fatalf("images = %+v", images)
	}

	kept, err := q.ListKeptReleases(ctx, []string{"2.0.0"})
	ok(t, err)
	if len(kept) != 2 {
		t.Fatalf("kept = %+v", kept)
	}
	kept, err = q.ListKeptReleases(ctx, nil)
	ok(t, err)
	if len(kept) != 1 || kept[0].Repository != "svc-b" || kept[0].OnMain {
		t.Fatalf("kept (not on main) = %+v", kept)
	}

	carriers, err := q.ListCarrierProducers(ctx)
	ok(t, err)
	for _, c := range carriers {
		if c.Name == "g:lib-golden-masters" {
			t.Fatalf("contract carrier listed: %+v", carriers)
		}
	}
	if len(carriers) != 3 || carriers[0].Name != "svc-b-image" || carriers[1].Name != "g:lib" || carriers[1].Repository != "lib" {
		t.Fatalf("carriers = %+v", carriers)
	}
	apps, err := q.ListApplicationProducers(ctx)
	ok(t, err)
	if len(apps) != 1 || apps[0].PackageName != "svc-b-image" || apps[0].Repository != "svc-b" {
		t.Fatalf("apps = %+v", apps)
	}

	named, err := q.ListArtifactsOfReleasesByEcosystem(ctx, store.ListArtifactsOfReleasesByEcosystemParams{
		Spellings: []string{"lib", "lib-old"}, Versions: []string{"1.0.0", "2.0.0"}, Ecosystem: "MAVEN"})
	ok(t, err)
	if len(named) != 3 || named[0].Version != "1.0.0" || named[0].Name != "g:lib" {
		t.Fatalf("release artifacts = %+v", named)
	}
	suffixed, err := q.ListArtifactsNamedWithSuffix(ctx, store.ListArtifactsNamedWithSuffixParams{Ecosystem: "maven", Suffix: "-golden-masters"})
	ok(t, err)
	if len(suffixed) != 1 || suffixed[0].ID != w.carrier {
		t.Fatalf("suffixed = %+v", suffixed)
	}
	eqp(t, "section", suffixed[0].Section, "contracts")
	contain, err := q.ListArtifactNamesContaining(ctx, store.ListArtifactNamesContainingParams{Ecosystem: "maven", Substring: "lib"})
	ok(t, err)
	eqStrs(t, "names containing", contain, []string{"g:lib", "g:lib-golden-masters"})

	// Release pact providers and gitlink tree.
	ok(t, q.UpsertReleasePactProviders(ctx, store.UpsertReleasePactProvidersParams{ID: uid(), Repository: "lib", Version: "2", Providers: `["a"]`, ReadAt: t0}))
	ok(t, q.UpsertReleasePactProviders(ctx, store.UpsertReleasePactProvidersParams{ID: uid(), Repository: "lib", Version: "1", Providers: `["b"]`, ReadAt: t0}))
	ok(t, q.UpsertReleasePactProviders(ctx, store.UpsertReleasePactProvidersParams{ID: uid(), Repository: "lib", Version: "1", Providers: `["c"]`, ReadAt: t0.Add(time.Hour)}))
	rpp, err := q.ListReleasePactProviders(ctx, "lib")
	ok(t, err)
	if len(rpp) != 2 || rpp[0].Version != "1" || rpp[0].Providers != `["c"]` {
		t.Fatalf("release pact providers = %+v", rpp)
	}
	if _, err := q.GetGitlinkTree(ctx, store.GetGitlinkTreeParams{Submodule: "n", Sha: "n"}); err != pgx.ErrNoRows {
		t.Fatalf("gitlink tree: %v", err)
	}
}
