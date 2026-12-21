package graph_test

// Scenario parity with the retired Java DownstreamResolverTest and
// ArtifactGraphNamesTest (qits-4301).

import (
	"context"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/ids"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

type aJGraph struct {
	t   *testing.T
	db  store.DBTX
	svc graph.Service
	now time.Time
}

func aJNewGraph(t *testing.T) *aJGraph {
	t.Helper()
	pool := testkit.OpenDB(t)
	return &aJGraph{t: t, db: pool, svc: graph.Service{Q: store.New(pool)}, now: time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)}
}

func (g *aJGraph) exec(sql string, args ...any) {
	g.t.Helper()
	if _, err := g.db.Exec(context.Background(), sql, args...); err != nil {
		g.t.Fatalf("%v\n%s", err, sql)
	}
}

// repo records a repository with an explicit catalog id, status and scan age (hours).
func (g *aJGraph) repo(name, catalogID, archetype, status string, scannedHoursAgo int) {
	g.t.Helper()
	g.exec(`INSERT INTO mt_repository (name, catalog_id, archetype, status, last_scan_at, dependency_bumps)
		VALUES ($1, $2, $3, $4, $5, true)`, name, catalogID, archetype, status, g.now.Add(-time.Duration(scannedHoursAgo)*time.Hour))
}

func (g *aJGraph) artifact(repo, eco, name, ver string) string {
	g.t.Helper()
	id := ids.New()
	g.exec(`INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status)
		VALUES ($1, $2, $3, $4, $5, $6, 'INGESTED')`, id, eco, name, ver, repo, g.now)
	return id.String()
}

func (g *aJGraph) pin(repo, eco, name string) {
	g.t.Helper()
	g.exec(`INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, kind, location)
		VALUES ($1, $2, 'manifest', $3, $4, '1', 'INTERNAL', 'dep')`, ids.New(), repo, eco, name)
}

// closure refreshes the edges and answers the downstream of spelling as "repo@depth<via,...>".
func (g *aJGraph) closure(spelling string) (graph.DownstreamClosure, []string) {
	g.t.Helper()
	ctx := context.Background()
	if err := g.svc.RefreshEdges(ctx); err != nil {
		g.t.Fatal(err)
	}
	c, err := g.svc.Downstream(ctx, spelling)
	if err != nil {
		g.t.Fatal(err)
	}
	var out []string
	for _, e := range c.Downstream {
		out = append(out, e.Repository+"@"+string(rune('0'+e.Depth))+"<"+strings.Join(e.Via, ",")+">")
	}
	return c, out
}

func aJWant(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("downstream = %v\nwant         %v", got, want)
	}
}

func TestJavaDownstreamResolver(t *testing.T) {
	t.Run("aRepositoryThatOnlySHIPSTheCoordinateIsDownstreamOfIt", func(t *testing.T) {
		g := aJNewGraph(t)
		g.repo("lib", "c-lib", "LIBRARY", "OK", 0)
		g.repo("img", "c-img", "OCI", "OK", 0)
		g.artifact("lib", "npm", "@qits/x", "2026.905.1")
		// img declares nothing on main, but the image it shipped embeds the coordinate.
		art := g.artifact("img", "docker", "qits/img", "2026.906.1")
		g.exec(`INSERT INTO mt_artifact_component (id, artifact_id, ecosystem, name, version, direct)
			VALUES ($1, $2, 'npm', '@qits/x', '2026.905.1', false)`, ids.New(), art)
		_, got := g.closure("lib")
		aJWant(t, got, "img@1<lib>")
	})

	t.Run("aThreeWayCycleNamesEachOtherRepositoryExactlyOnce", func(t *testing.T) {
		g := aJNewGraph(t)
		for _, n := range []string{"a", "b", "c"} {
			g.repo(n, "c-"+n, "SERVICE", "OK", 0)
		}
		g.pin("b", "gitlink", "a")
		g.pin("c", "gitlink", "b")
		g.pin("a", "gitlink", "c")
		_, got := g.closure("a")
		aJWant(t, got, "b@1<a>", "c@2<b>")
		_, got = g.closure("b")
		aJWant(t, got, "c@1<b>", "a@2<c>")
	})

	t.Run("theWrapperIsNeitherAnAnswerNorAWayThrough", func(t *testing.T) {
		g := aJNewGraph(t)
		g.repo("lib", "c-lib", "LIBRARY", "OK", 0)
		g.repo("qits-qits", "c-wrapper", "PROJECT", "OK", 0)
		g.repo("behind-wrapper", "c-behind", "SERVICE", "OK", 0)
		g.repo("fe", "c-fe", "FRONTEND", "OK", 0)
		g.pin("qits-qits", "gitlink", "lib")
		g.pin("behind-wrapper", "gitlink", "qits-qits")
		g.pin("fe", "gitlink", "lib")
		_, got := g.closure("lib")
		aJWant(t, got, "fe@1<lib>")
	})

	t.Run("viaNamesEveryUpstreamAtTheLevelAboveInNameOrder", func(t *testing.T) {
		g := aJNewGraph(t)
		g.repo("lib", "c-lib", "LIBRARY", "OK", 0)
		for _, n := range []string{"fe-z", "fe-a", "fe-m"} {
			g.repo(n, "c-"+n, "FRONTEND", "OK", 0)
			g.pin(n, "gitlink", "lib")
		}
		g.repo("svc", "c-svc", "SERVICE", "OK", 0)
		g.pin("svc", "gitlink", "fe-z")
		g.pin("svc", "gitlink", "fe-a")
		g.pin("svc", "gitlink", "fe-m")
		_, got := g.closure("lib")
		aJWant(t, got, "fe-a@1<lib>", "fe-m@1<lib>", "fe-z@1<lib>", "svc@2<fe-a,fe-m,fe-z>")
	})

	t.Run("aRenamedConsumerIsReportedOnceUnderItsLiveNameAndNeverTheOldOne", func(t *testing.T) {
		g := aJNewGraph(t)
		g.repo("lib", "c-lib", "LIBRARY", "OK", 0)
		g.repo("old-svc", "c-svc", "SERVICE", "ABSENT", 5)
		g.repo("new-svc", "c-svc", "SERVICE", "OK", 0)
		g.artifact("lib", "npm", "@qits/x", "2026.905.1")
		g.pin("old-svc", "npm", "@qits/x") // left behind by the old name
		g.pin("new-svc", "npm", "@qits/x")
		// and an image the old name shipped, embedding the coordinate
		art := g.artifact("old-svc", "docker", "qits/svc", "2026.901.1")
		g.exec(`INSERT INTO mt_artifact_component (id, artifact_id, ecosystem, name, version, direct)
			VALUES ($1, $2, 'npm', '@qits/x', '2026.905.1', true)`, ids.New(), art)
		_, got := g.closure("lib")
		aJWant(t, got, "new-svc@1<lib>")
	})

	t.Run("anUndeclaredConsumerWithNoLiveSuccessorIsOmitted", func(t *testing.T) {
		g := aJNewGraph(t)
		g.repo("lib", "c-lib", "LIBRARY", "OK", 0)
		g.repo("gone", "c-gone", "SERVICE", "UNDECLARED", 0)
		g.repo("kept", "c-kept", "SERVICE", "OK", 0)
		g.pin("gone", "gitlink", "lib")
		g.pin("kept", "gitlink", "lib")
		_, got := g.closure("lib")
		aJWant(t, got, "kept@1<lib>")
	})

	t.Run("aRetiredConsumerIsNotExpanded", func(t *testing.T) {
		g := aJNewGraph(t)
		g.repo("lib", "c-lib", "LIBRARY", "OK", 0)
		g.repo("archived-fe", "c-afe", "FRONTEND", "ARCHIVED", 0)
		g.repo("svc", "c-svc", "SERVICE", "OK", 0)
		g.pin("archived-fe", "gitlink", "lib")
		g.pin("svc", "gitlink", "archived-fe")
		c, got := g.closure("lib")
		if len(got) != 0 || c.Downstream == nil {
			t.Fatalf("downstream = %v, want an empty answer", got)
		}
	})

	t.Run("anArtifactFiledUnderARetiredOldNameCountsAsTheLiveRepositorysCoordinate", func(t *testing.T) {
		g := aJNewGraph(t)
		g.repo("old-lib", "c-lib", "LIBRARY", "ABSENT", 5)
		g.repo("new-lib", "c-lib", "LIBRARY", "OK", 0)
		g.repo("fe", "c-fe", "FRONTEND", "OK", 0)
		g.artifact("old-lib", "npm", "@qits/x", "2026.901.1")
		g.pin("fe", "npm", "@qits/x")
		for _, spelling := range []string{"new-lib", "old-lib", "c-lib"} {
			c, got := g.closure(spelling)
			if c.Repository != "new-lib" {
				t.Fatalf("%s resolved to %q", spelling, c.Repository)
			}
			aJWant(t, got, "fe@1<new-lib>")
		}
	})

	t.Run("aSharedCatalogIdResolvesToTheLiveRowEvenWhenTheRetiredNameSortsAfterIt", func(t *testing.T) {
		g := aJNewGraph(t)
		// retired names on both sides of the live one, the later-sorting one scanned most recently
		g.repo("a-old-lib", "c-lib", "LIBRARY", "ABSENT", 9)
		g.repo("m-lib", "c-lib", "LIBRARY", "OK", 5)
		g.repo("z-old-lib", "c-lib", "LIBRARY", "ARCHIVED", 0)
		g.repo("fe", "c-fe", "FRONTEND", "OK", 0)
		g.pin("fe", "gitlink", "m-lib")
		c, got := g.closure("c-lib")
		if c.Repository != "m-lib" || c.CatalogID == nil || *c.CatalogID != "c-lib" {
			t.Fatalf("closure root = %q %v", c.Repository, c.CatalogID)
		}
		aJWant(t, got, "fe@1<m-lib>")
	})
}

func TestJavaArtifactGraphNames(t *testing.T) {
	producer := func(t *testing.T, g *aJGraph, name string) string {
		t.Helper()
		arts, err := g.svc.Artifacts(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range arts {
			if a.Name == name {
				if a.Repository == nil {
					return ""
				}
				return *a.Repository
			}
		}
		t.Fatalf("%s not listed", name)
		return ""
	}

	t.Run("anImageReleasedUnderASharedCatalogIdIsProducedByTheLiveRow", func(t *testing.T) {
		g := aJNewGraph(t)
		g.repo("img-old", "c-img", "OCI", "ABSENT", 0)
		g.repo("img-new", "c-img", "OCI", "OK", 5)
		g.artifact("c-img", "docker", "qits/img", "2026.905.1")
		if got := producer(t, g, "qits/img"); got != "img-new" {
			t.Fatalf("produced by %q, want img-new", got)
		}
	})

	t.Run("anArtifactStoredUnderARetiredNameIsProducedByTheLiveRowOnItsCatalogId", func(t *testing.T) {
		g := aJNewGraph(t)
		g.repo("lib-old", "c-lib", "LIBRARY", "ABSENT", 5)
		g.repo("lib-new", "c-lib", "LIBRARY", "OK", 0)
		g.artifact("lib-old", "maven", "eu.wohlben.qits:lib", "2026.905.1")
		if got := producer(t, g, "eu.wohlben.qits:lib"); got != "lib-new" {
			t.Fatalf("produced by %q, want lib-new", got)
		}
	})

	t.Run("anArtifactUnderACatalogIdTwoLiveRowsShareIsProducedByTheNewerScannedOne", func(t *testing.T) {
		g := aJNewGraph(t)
		g.repo("x-a", "c-x", "SERVICE", "OK", 5)
		g.repo("x-z", "c-x", "SERVICE", "OK", 0)
		g.artifact("c-x", "docker", "qits/x", "2026.905.1")
		if got := producer(t, g, "qits/x"); got != "x-z" {
			t.Fatalf("produced by %q, want the newer scanned x-z", got)
		}
	})
}
