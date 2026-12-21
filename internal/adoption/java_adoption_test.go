package adoption_test

// Scenario parity with the retired Java AdoptionEvaluatorTest,
// LatestAdoptionCacheTest, AdoptionJourneyTest and AdoptionApiTest (qits-4301).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/adoption"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

// aJEstate is a small estate built row by row in its own database.
type aJEstate struct {
	t   *testing.T
	db  store.DBTX
	q   *store.Queries
	now time.Time
}

func aJNew(t *testing.T) *aJEstate {
	t.Helper()
	pool := testkit.OpenDB(t)
	return &aJEstate{t: t, db: pool, q: store.New(pool), now: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)}
}

func (e *aJEstate) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.db.Exec(context.Background(), sql, args...); err != nil {
		e.t.Fatalf("%v\n%s", err, sql)
	}
}

func (e *aJEstate) ago(h int) time.Time { return e.now.Add(-time.Duration(h) * time.Hour) }

// repo records a scanned repository; its catalog id is "cat-<name>".
func (e *aJEstate) repo(name, archetype, project string) {
	e.t.Helper()
	e.exec(`INSERT INTO mt_repository (name, project, catalog_id, archetype, status, last_scan_at, dependency_bumps)
		VALUES ($1, NULLIF($2, ''), $3, $4, 'OK', $5, true)`, name, project, "cat-"+name, archetype, e.now)
}

func (e *aJEstate) artifact(repo, eco, name, ver string, h int, sbomStatus string) string {
	e.t.Helper()
	id := uuid.NewString()
	e.exec(`INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, id, eco, name, ver, repo, e.ago(h), sbomStatus)
	return id
}

// component records one SBOM component of an artifact; a nil ecosystem is stored as NULL.
func (e *aJEstate) component(artifactID string, eco *string, name, ver string) {
	e.t.Helper()
	e.exec(`INSERT INTO mt_artifact_component (id, artifact_id, ecosystem, name, version, direct)
		VALUES ($1, $2, $3, $4, $5, true)`, uuid.NewString(), artifactID, eco, name, ver)
}

// release records a ledger row and returns its id and the sha it was given.
func (e *aJEstate) release(repo, ver string, h int) (string, string) {
	e.t.Helper()
	sha := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")[:40]
	id := uuid.NewString()
	e.exec(`INSERT INTO mt_release (id, repository, version, sha, occurred_at, on_main) VALUES ($1, $2, $3, $4, $5, true)`,
		id, repo, ver, sha, e.ago(h))
	return id, sha
}

func (e *aJEstate) releasePin(releaseID, eco, name, ver string) {
	e.t.Helper()
	e.exec(`INSERT INTO mt_release_pin (id, release_id, ecosystem, name, version) VALUES ($1, $2, $3, $4, $5)`,
		uuid.NewString(), releaseID, eco, name, ver)
}

// pin declares an INTERNAL dependency on main, which is what makes the graph edge.
func (e *aJEstate) pin(repo, eco, name string) {
	e.t.Helper()
	e.exec(`INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, kind, location)
		VALUES ($1, $2, 'manifest', $3, $4, '0', 'INTERNAL', 'dep')`, uuid.NewString(), repo, eco, name)
}

func (e *aJEstate) service(cache bool) adoption.Service {
	return adoption.Service{Q: e.q, Graph: graph.Service{Q: e.q}, CacheEnabled: cache, Clock: func() time.Time { return e.now }}
}

func (e *aJEstate) journey(spelling, ver string) adoption.JourneyDTO {
	e.t.Helper()
	if err := (graph.Service{Q: e.q}).RefreshEdges(context.Background()); err != nil {
		e.t.Fatal(err)
	}
	j, err := e.service(false).ByRelease(context.Background(), spelling, ver)
	if err != nil {
		e.t.Fatal(err)
	}
	return j
}

func aJAdopter(t *testing.T, j adoption.JourneyDTO, repo string) adoption.AdopterDTO {
	t.Helper()
	for _, a := range j.Adopters {
		if a.Repository == repo {
			return a
		}
	}
	t.Fatalf("%s is not in the closure: %+v", repo, j.Adopters)
	return adoption.AdopterDTO{}
}

func aJState(t *testing.T, j adoption.JourneyDTO, repo, want string, wantVersion string) {
	t.Helper()
	a := aJAdopter(t, j, repo)
	if a.State != want {
		t.Fatalf("%s state = %s, want %s (%+v)", repo, a.State, want, a)
	}
	switch {
	case want == adoption.StatePending && (a.AdoptedVersion != nil || a.AdoptedAt != nil):
		t.Fatalf("%s is pending but names an adoption: %+v", repo, a)
	case want == adoption.StateAdopted && (a.AdoptedVersion == nil || *a.AdoptedVersion != wantVersion || a.AdoptedAt == nil):
		t.Fatalf("%s adopted %v, want %s", repo, a.AdoptedVersion, wantVersion)
	}
}

// AdoptionEvaluatorTest.theComparisonIsInclusiveAndUsesTheEcosystemsOwnOrder,
// .anNpmPrereleaseIsBelowTheReleaseItIsACandidateFor and
// AdoptionJourneyTest.aConsumerThatSkippedPastTheVersionHasStillAdoptedIt.
func TestJavaAdoptionEvaluator_TheComparisonIsInclusiveAndUsesTheEcosystemsOwnOrder(t *testing.T) {
	cases := []struct {
		name      string
		eco       string
		required  string
		carried   string
		viaSbom   bool
		wantState string
	}{
		{"the very version is adopted (inclusive)", "maven", "2026.919.40352", "2026.919.40352", false, adoption.StateAdopted},
		{"a numerically newer version that sorts lower as text is adopted", "maven", "2026.919.40352", "2026.1006.10000", false, adoption.StateAdopted},
		{"a numerically older version that sorts higher as text is not", "maven", "2026.1006.10000", "2026.919.40352", false, adoption.StatePending},
		{"the same comparison holds for SBOM evidence", "maven", "2026.919.40352", "2026.1006.10000", true, adoption.StateAdopted},
		{"an npm prerelease is below the release it is a candidate for", "npm", "1.0.0", "1.0.0-rc.1", false, adoption.StatePending},
		{"an npm prerelease is below the release it is a candidate for (sbom)", "npm", "1.0.0", "1.0.0-rc.1", true, adoption.StatePending},
		{"the release is above its own prerelease", "npm", "1.0.0-rc.1", "1.0.0", false, adoption.StateAdopted},
		{"a consumer that skipped past the version has still adopted it", "npm", "2026.905.1", "2026.910.1", false, adoption.StateAdopted},
	}
	e := aJNew(t)
	for i, c := range cases {
		lib, svc := fmt.Sprintf("lib%d", i), fmt.Sprintf("svc%d", i)
		coord := fmt.Sprintf("@qits/lib%d", i)
		if c.eco == "maven" {
			coord = fmt.Sprintf("eu.wohlben.qits:lib%d", i)
		}
		e.repo(lib, "LIBRARY", "qits")
		e.repo(svc, "SERVICE", "qits")
		e.artifact(lib, c.eco, coord, c.required, 10, "INGESTED")
		e.pin(svc, c.eco, coord)
		if c.viaSbom {
			art := e.artifact(svc, "docker", "qits/"+svc, "2026.1.1", 5, "INGESTED")
			e.component(art, &c.eco, coord, c.carried)
		} else {
			rel, _ := e.release(svc, "2026.1.1", 5)
			e.releasePin(rel, c.eco, coord, c.carried)
		}
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			j := e.journey(fmt.Sprintf("lib%d", i), c.required)
			aJState(t, j, fmt.Sprintf("svc%d", i), c.wantState, "2026.1.1")
		})
	}
}

func TestJavaAdoptionEvaluator(t *testing.T) {
	npm := "npm"
	empty := ""

	t.Run("anUnchangedArtifactIsRequiredAtTheVersionItWasLastPublishedAt", func(t *testing.T) {
		e := aJNew(t)
		e.repo("lib", "LIBRARY", "qits")
		e.repo("carries-b", "SERVICE", "qits")
		e.repo("carries-old-a", "SERVICE", "qits")
		e.artifact("lib", "npm", "@qits/a", "2026.901.1", 30, "INGESTED")
		e.artifact("lib", "npm", "@qits/b", "2026.901.1", 30, "INGESTED")
		// 2026.905.1 republished only @qits/a: @qits/b is unchanged and stays at 2026.901.1.
		e.artifact("lib", "npm", "@qits/a", "2026.905.1", 20, "INGESTED")
		for _, r := range []string{"carries-b", "carries-old-a"} {
			e.pin(r, "npm", "@qits/a")
			e.pin(r, "npm", "@qits/b")
		}
		rel, _ := e.release("carries-b", "2026.906.1", 10)
		e.releasePin(rel, "npm", "@qits/b", "2026.901.1")
		rel, _ = e.release("carries-old-a", "2026.906.2", 10)
		e.releasePin(rel, "npm", "@qits/a", "2026.901.1")

		j := e.journey("lib", "2026.905.1")
		var pkgs []string
		for _, p := range j.Packages {
			pkgs = append(pkgs, p.Name)
		}
		if strings.Join(pkgs, ",") != "@qits/a,@qits/b" {
			t.Fatalf("packages = %v, want both coordinates", pkgs)
		}
		aJState(t, j, "carries-b", adoption.StateAdopted, "2026.906.1")
		aJState(t, j, "carries-old-a", adoption.StatePending, "")
	})

	sbomEvidence := func(t *testing.T, eco *string, status string) adoption.JourneyDTO {
		e := aJNew(t)
		e.repo("lib", "LIBRARY", "qits")
		e.repo("fe", "FRONTEND", "qits")
		e.repo("control", "FRONTEND", "qits")
		e.artifact("lib", "npm", "@qits/x", "2026.905.1", 30, "INGESTED")
		e.pin("fe", "npm", "@qits/x")
		e.pin("control", "npm", "@qits/x")
		art := e.artifact("fe", "npm", "@qits/fe", "2026.906.1", 10, status)
		e.component(art, eco, "@qits/x", "2026.905.1")
		ok := e.artifact("control", "npm", "@qits/control", "2026.906.2", 10, "INGESTED")
		e.component(ok, &npm, "@qits/x", "2026.905.1")
		j := e.journey("lib", "2026.905.1")
		aJState(t, j, "control", adoption.StateAdopted, "2026.906.2")
		return j
	}

	t.Run("aComponentWithNoEcosystemIsNeverEvidenceOfAnything", func(t *testing.T) {
		for _, eco := range []*string{nil, &empty} {
			aJState(t, sbomEvidence(t, eco, "INGESTED"), "fe", adoption.StatePending, "")
		}
	})

	t.Run("aReleaseWithNoIngestedDocumentLeavesTheAnswerPending", func(t *testing.T) {
		for _, status := range []string{"PENDING", "FAILED"} {
			aJState(t, sbomEvidence(t, &npm, status), "fe", adoption.StatePending, "")
		}
	})

	// lib -> fe-ok / fe-late (npm) -> svc-ok / svc-late (gitlink).
	chain := func(t *testing.T) (*aJEstate, adoption.JourneyDTO) {
		e := aJNew(t)
		e.repo("lib", "LIBRARY", "qits")
		for _, r := range []string{"fe-ok", "fe-late"} {
			e.repo(r, "FRONTEND", "qits")
			e.pin(r, "npm", "@qits/x")
		}
		e.repo("svc-ok", "SERVICE", "qits")
		e.repo("svc-late", "SERVICE", "qits")
		e.pin("svc-ok", "gitlink", "fe-ok")
		e.pin("svc-late", "gitlink", "fe-late")
		e.artifact("lib", "npm", "@qits/x", "2026.901.1", 40, "INGESTED")
		e.artifact("lib", "npm", "@qits/x", "2026.905.1", 30, "INGESTED")

		okRel, okSha := e.release("fe-ok", "2026.906.1", 20)
		e.releasePin(okRel, "npm", "@qits/x", "2026.905.1")
		lateRel, lateSha := e.release("fe-late", "2026.906.2", 20)
		e.releasePin(lateRel, "npm", "@qits/x", "2026.901.1") // still on the older version

		rel, _ := e.release("svc-ok", "2026.907.1", 10)
		e.releasePin(rel, "gitlink", "fe-ok", okSha)
		rel, _ = e.release("svc-late", "2026.907.2", 10)
		e.releasePin(rel, "gitlink", "fe-late", lateSha)
		return e, e.journey("lib", "2026.905.1")
	}

	t.Run("aPendingParentLeavesItsChildrenPendingAndAnAdoptedOneCarriesTheChainOn", func(t *testing.T) {
		_, j := chain(t)
		aJState(t, j, "fe-ok", adoption.StateAdopted, "2026.906.1")
		aJState(t, j, "svc-ok", adoption.StateAdopted, "2026.907.1")
		aJState(t, j, "fe-late", adoption.StatePending, "")
		aJState(t, j, "svc-late", adoption.StatePending, "")
	})

	t.Run("aPendingFrontendLeavesTheServicePendingAcrossTheGitlinkToo", func(t *testing.T) {
		_, j := chain(t)
		// svc-late's released tree pins exactly fe-late's released sha, and still it waits on fe-late.
		if a := aJAdopter(t, j, "svc-late"); a.State != adoption.StatePending || len(a.Via) != 1 || a.Via[0] != "fe-late" {
			t.Fatalf("svc-late = %+v", a)
		}
	})

	t.Run("aGitlinkShaResolvingToAnOlderReleaseOrToNothingIsNotAnAdoption", func(t *testing.T) {
		e := aJNew(t)
		e.repo("lib", "LIBRARY", "qits")
		e.repo("fe", "FRONTEND", "qits")
		e.pin("fe", "npm", "@qits/x")
		for _, s := range []string{"svc-older", "svc-nothing", "svc-newer"} {
			e.repo(s, "SERVICE", "qits")
			e.pin(s, "gitlink", "fe")
		}
		e.artifact("lib", "npm", "@qits/x", "2026.901.1", 40, "INGESTED")
		e.artifact("lib", "npm", "@qits/x", "2026.905.1", 30, "INGESTED")
		oldRel, oldSha := e.release("fe", "2026.902.1", 35)
		e.releasePin(oldRel, "npm", "@qits/x", "2026.901.1")
		newRel, newSha := e.release("fe", "2026.906.1", 20)
		e.releasePin(newRel, "npm", "@qits/x", "2026.905.1")

		rel, _ := e.release("svc-older", "2026.907.1", 10)
		e.releasePin(rel, "gitlink", "fe", oldSha)
		rel, _ = e.release("svc-nothing", "2026.907.2", 10)
		e.releasePin(rel, "gitlink", "fe", strings.Repeat("f", 40))
		rel, _ = e.release("svc-newer", "2026.907.3", 10)
		e.releasePin(rel, "gitlink", "fe", newSha[:12])

		j := e.journey("lib", "2026.905.1")
		aJState(t, j, "fe", adoption.StateAdopted, "2026.906.1")
		aJState(t, j, "svc-older", adoption.StatePending, "")
		aJState(t, j, "svc-nothing", adoption.StatePending, "")
		aJState(t, j, "svc-newer", adoption.StateAdopted, "2026.907.3")
	})

	t.Run("oneRepositorysReleasedTreeIsNeverEvidenceAboutAnother", func(t *testing.T) {
		e := aJNew(t)
		e.repo("lib", "LIBRARY", "qits")
		e.repo("fe-a", "FRONTEND", "qits")
		e.repo("fe-b", "FRONTEND", "qits")
		e.repo("outsider", "SERVICE", "qits")
		e.pin("fe-a", "npm", "@qits/x")
		e.pin("fe-b", "npm", "@qits/x")
		e.artifact("lib", "npm", "@qits/x", "2026.905.1", 30, "INGESTED")
		rel, _ := e.release("fe-a", "2026.906.1", 20)
		e.releasePin(rel, "npm", "@qits/x", "2026.905.1")
		rel, _ = e.release("outsider", "2026.906.2", 20)
		e.releasePin(rel, "npm", "@qits/x", "2026.905.1")

		j := e.journey("lib", "2026.905.1")
		aJState(t, j, "fe-a", adoption.StateAdopted, "2026.906.1")
		aJState(t, j, "fe-b", adoption.StatePending, "")
		for _, a := range j.Adopters {
			if a.Repository == "outsider" {
				t.Fatalf("a repository outside the closure was answered: %+v", a)
			}
		}
	})
}

// LatestAdoptionCacheTest scenarios over the persistent mt_latest_adoption row.
func TestJavaLatestAdoptionCache(t *testing.T) {
	ctx := context.Background()
	sentinel := `{"repositories":[{"repository":"held","catalogId":null,"version":"9","adopted":0,"adopters":0}]}`
	answer := func(t *testing.T, w world, project string) string {
		t.Helper()
		row, err := w.q.GetLatestAdoption(ctx, project)
		if err != nil {
			t.Fatalf("no held answer for %q: %v", project, err)
		}
		return row.Answer
	}

	t.Run("eachProjectAndTheWholeEstateAreHeldApart", func(t *testing.T) {
		w := seedWorld(t)
		svc := w.service(w.pool, true)
		for _, p := range []string{"", "qits", "other"} {
			if _, err := svc.Latest(ctx, p); err != nil {
				t.Fatal(err)
			}
		}
		exec(t, w.pool, `UPDATE mt_latest_adoption SET answer = $1 WHERE project = 'qits'`, sentinel)
		qits, _ := svc.Latest(ctx, "qits")
		all, _ := svc.Latest(ctx, "")
		other, _ := svc.Latest(ctx, "other")
		if len(qits.Repositories) != 1 || qits.Repositories[0].Repository != "held" {
			t.Fatalf("qits = %+v, want its own held answer", qits)
		}
		if len(all.Repositories) != 2 || len(other.Repositories) != 1 || other.Repositories[0].Repository != "mid-lib" {
			t.Fatalf("the estate %+v and other %+v must not share the qits row", all, other)
		}
	})

	t.Run("aWriteMakesTheNextRefreshWalkAndTheNewAnswerIsServed", func(t *testing.T) {
		w := seedWorld(t)
		svc := w.service(w.pool, true)
		if _, err := svc.Latest(ctx, "qits"); err != nil {
			t.Fatal(err)
		}
		exec(t, w.pool, `INSERT INTO mt_release (id, repository, version, sha, occurred_at, on_main) VALUES ($1, 'core-lib', '2026.940.1', 'eeee', $2, true)`,
			uuid.NewString(), w.now)
		if err := svc.MarkStale(ctx); err != nil {
			t.Fatal(err)
		}
		if err := svc.RefreshAll(ctx); err != nil {
			t.Fatal(err)
		}
		gen, _ := w.q.GetAdoptionGeneration(ctx)
		row, err := w.q.GetLatestAdoption(ctx, "qits")
		if err != nil || row.InputsGeneration != gen || !strings.Contains(row.Answer, "2026.940.1") {
			t.Fatalf("refreshed row = %+v (generation %d) err=%v", row, gen, err)
		}
		got, _ := svc.Latest(ctx, "qits")
		if len(got.Repositories) != 1 || got.Repositories[0].Version != "2026.940.1" {
			t.Fatalf("served = %+v", got)
		}
	})

	t.Run("aProjectTheInventoryDoesNotKnowIsNeverHeld", func(t *testing.T) {
		w := seedWorld(t)
		svc := w.service(w.pool, true)
		got, err := svc.Latest(ctx, "nobody-knows-this-project")
		if err != nil || got.Repositories == nil || len(got.Repositories) != 0 {
			t.Fatalf("unknown project: %+v err=%v", got, err)
		}
		if err := svc.RefreshAll(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := w.q.GetLatestAdoption(ctx, "nobody-knows-this-project"); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("an unknown project was held: %v", err)
		}
	})

	t.Run("anUnknownProjectIsNeverKept", func(t *testing.T) {
		w := seedWorld(t)
		svc := w.service(w.pool, true)
		for i := 0; i < 3; i++ {
			if _, err := svc.Latest(ctx, fmt.Sprintf("ghost-%d", i)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := svc.Latest(ctx, "qits"); err != nil {
			t.Fatal(err)
		}
		rows, err := w.q.ListLatestAdoptions(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].Project != "qits" {
			t.Fatalf("kept rows = %+v, want only the known project", rows)
		}
	})

	t.Run("afterARestartTheKeptAnswerIsServedAtOnceAndRecomputedByTheNextRefresh", func(t *testing.T) {
		w := seedWorld(t)
		if _, err := w.service(w.pool, true).Latest(ctx, ""); err != nil {
			t.Fatal(err)
		}
		exec(t, w.pool, `UPDATE mt_latest_adoption SET answer = $1 WHERE project = ''`, sentinel)
		// A fresh process whose walk would fail: the kept answer is served without walking.
		restarted := w.service(&faultDB{inner: w.pool, name: "ListLibraryNewestReleases", nth: 1}, true)
		got, err := restarted.Latest(ctx, "")
		if err != nil || len(got.Repositories) != 1 || got.Repositories[0].Repository != "held" {
			t.Fatalf("after restart: %+v err=%v", got, err)
		}
		if err := w.service(w.pool, true).RefreshAll(ctx); err != nil {
			t.Fatal(err)
		}
		if a := answer(t, w, ""); strings.Contains(a, `"held"`) {
			t.Fatalf("the refresh kept the old answer: %s", a)
		}
	})

	t.Run("offItWalksOnEveryRead", func(t *testing.T) {
		w := seedWorld(t)
		if _, err := w.service(w.pool, true).Latest(ctx, "qits"); err != nil {
			t.Fatal(err)
		}
		exec(t, w.pool, `UPDATE mt_latest_adoption SET answer = $1 WHERE project = 'qits'`, sentinel)
		off := w.service(w.pool, false)
		for i := 0; i < 2; i++ {
			got, err := off.Latest(ctx, "qits")
			if err != nil || len(got.Repositories) != 1 || got.Repositories[0].Repository != "core-lib" {
				t.Fatalf("read %d with the cache off: %+v err=%v", i, got, err)
			}
		}
		if a := answer(t, w, "qits"); !strings.Contains(a, `"held"`) {
			t.Fatalf("the cache-off reads wrote the row: %s", a)
		}
	})
}

// AdoptionApiTest latest* scenarios at the service the endpoint delegates to.
func TestJavaAdoptionApi_Latest(t *testing.T) {
	ctx := context.Background()

	t.Run("latestLeavesOutWhatNobodyConsumesAndWhatPublishedNothing", func(t *testing.T) {
		e := aJNew(t)
		e.repo("consumed-lib", "LIBRARY", "qits")
		e.repo("lonely-lib", "LIBRARY", "qits")
		e.repo("silent-lib", "LIBRARY", "qits")
		e.repo("fe", "FRONTEND", "qits")
		e.artifact("consumed-lib", "npm", "@qits/consumed", "2026.905.1", 10, "INGESTED")
		e.artifact("lonely-lib", "npm", "@qits/lonely", "2026.905.1", 10, "INGESTED")
		e.release("silent-lib", "2026.905.1", 10) // released, but published nothing
		e.pin("fe", "npm", "@qits/consumed")
		e.pin("fe", "gitlink", "silent-lib")
		e.journey("consumed-lib", "2026.905.1") // refreshes the edges
		got, err := e.service(false).Latest(ctx, "qits")
		if err != nil || len(got.Repositories) != 1 || got.Repositories[0].Repository != "consumed-lib" {
			t.Fatalf("latest = %+v err=%v", got, err)
		}
	})

	t.Run("latestReadsAnArtifactNamedByCatalogIdAsTheRepository", func(t *testing.T) {
		e := aJNew(t)
		e.repo("lib", "LIBRARY", "qits")
		e.repo("fe", "FRONTEND", "qits")
		e.artifact("cat-lib", "npm", "@qits/x", "2026.905.1", 10, "INGESTED")
		e.pin("fe", "npm", "@qits/x")
		rel, _ := e.release("fe", "2026.906.1", 5)
		e.releasePin(rel, "npm", "@qits/x", "2026.905.1")
		e.journey("lib", "2026.905.1")
		got, err := e.service(false).Latest(ctx, "")
		if err != nil || len(got.Repositories) != 1 {
			t.Fatalf("latest = %+v err=%v", got, err)
		}
		r := got.Repositories[0]
		if r.Repository != "lib" || r.CatalogID == nil || *r.CatalogID != "cat-lib" || r.Version != "2026.905.1" || r.Adopted != 1 || r.Adopters != 1 {
			t.Fatalf("entry = %+v", r)
		}
	})

	t.Run("latestLeavesOutAnUnscannedRepository", func(t *testing.T) {
		e := aJNew(t)
		e.repo("fe", "FRONTEND", "qits")
		e.artifact("ghost-lib", "npm", "@qits/ghost", "2026.905.1", 10, "INGESTED")
		e.pin("fe", "npm", "@qits/ghost")
		e.journey("ghost-lib", "2026.905.1")
		got, err := e.service(false).Latest(ctx, "")
		if err != nil || got.Repositories == nil || len(got.Repositories) != 0 {
			t.Fatalf("latest = %+v err=%v", got, err)
		}
	})
}

// A known project is kept only once the inventory has said it knows it: when
// the inventory cannot be read the answer is still served, and nothing is kept.
func TestJavaLatestAdoptionCache_AnUnreadableInventoryKeepsNothing(t *testing.T) {
	ctx := context.Background()
	e := aJNew(t)
	e.repo("svc", "SERVICE", "solo")
	broken := store.New(&faultDB{inner: e.db, name: "ListRepositories", nth: 1})
	svc := adoption.Service{Q: broken, Graph: graph.Service{Q: broken}, CacheEnabled: true}
	if got, err := svc.Latest(ctx, "solo"); err != nil || len(got.Repositories) != 0 {
		t.Fatalf("latest = %+v err=%v", got, err)
	}
	if _, err := e.q.GetLatestAdoption(ctx, "solo"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("kept without knowing the project: %v", err)
	}
	if _, err := e.service(true).Latest(ctx, "solo"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.q.GetLatestAdoption(ctx, "solo"); err != nil {
		t.Fatalf("a known project was not kept: %v", err)
	}
}
