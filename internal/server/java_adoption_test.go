package server_test

// Scenario parity with the retired Java AdoptionApiTest (qits-4301): the
// by-release and latest doors as a caller sees them on the wire.

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/adoption"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func aJSeedJourney(t *testing.T, env *testkit.Env) {
	t.Helper()
	at := time.Date(2026, 9, 5, 9, 0, 0, 0, time.UTC)
	exec(t, env, `INSERT INTO mt_repository (name, project, catalog_id, archetype, status, last_scan_at, dependency_bumps) VALUES
		('aj-ui-jslib', 'qits', 'aj-cat-lib', 'LIBRARY', 'OK', $1, true),
		('aj-frontend', 'qits', 'aj-cat-fe', 'FRONTEND', 'OK', $1, true)`, at)
	exec(t, env, `INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status)
		VALUES ($1, 'npm', '@qits/aj-ui', '2026.905.1', 'aj-ui-jslib', $2, 'INGESTED')`, uuid.NewString(), at)
	exec(t, env, `INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, kind, location)
		VALUES ($1, 'aj-frontend', 'package.json', 'npm', '@qits/aj-ui', '2026.905.1', 'INTERNAL', 'dep')`, uuid.NewString())
	rel := uuid.NewString()
	exec(t, env, `INSERT INTO mt_release (id, repository, version, sha, occurred_at, on_main) VALUES ($1, 'aj-frontend', '2026.906.1', 'abc', $2, true)`,
		rel, at.Add(24*time.Hour))
	exec(t, env, `INSERT INTO mt_release_pin (id, release_id, ecosystem, name, version) VALUES ($1, $2, 'npm', '@qits/aj-ui', '2026.905.1')`,
		uuid.NewString(), rel)
	if err := env.Graph.RefreshEdges(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func aJJourney(t *testing.T, c client, query string) (int, adoption.JourneyDTO, string) {
	t.Helper()
	status, raw := c.get("/maintenance/api/adoption/by-release?" + query)
	var j adoption.JourneyDTO
	if status == 200 {
		if err := json.Unmarshal(raw, &j); err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
	}
	return status, j, strings.TrimSpace(string(raw))
}

func TestJavaAdoptionApi(t *testing.T) {
	env := testkit.Start(t)
	reader := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:agent")}
	env.Peers.Answer("/projects/api/projects", projectQits)

	t.Run("latestOfAnEmptyEstateIsAnEmptyList", func(t *testing.T) {
		for _, q := range []string{"", "?project=qits"} {
			status, raw := reader.get("/maintenance/api/adoption/latest" + q)
			if status != 200 || strings.TrimSpace(string(raw)) != `{"repositories":[]}` {
				t.Fatalf("latest%s = %d %s", q, status, raw)
			}
		}
	})

	aJSeedJourney(t, env)

	t.Run("theJourneyTakesTheCatalogIdSpellingTheReleaseRequestPageHolds", func(t *testing.T) {
		status, j, raw := aJJourney(t, reader, "repository=aj-cat-lib&version=2026.905.1")
		if status != 200 || j.Repository != "aj-ui-jslib" || j.CatalogID == nil || *j.CatalogID != "aj-cat-lib" {
			t.Fatalf("by catalog id = %d %s", status, raw)
		}
		if len(j.Adopters) != 1 || j.Adopters[0].Repository != "aj-frontend" || j.Adopters[0].State != adoption.StateAdopted ||
			*j.Adopters[0].AdoptedVersion != "2026.906.1" {
			t.Fatalf("adopters = %s", raw)
		}
	})

	t.Run("aReleaseThisServiceNeverHeardOfIsAnAnswerRatherThanA404", func(t *testing.T) {
		status, j, raw := aJJourney(t, reader, "repository=aj-ui-jslib&version=2099.1.1")
		if status != 200 || j.Repository != "aj-ui-jslib" || j.Version != "2099.1.1" || j.Packages == nil || len(j.Packages) != 0 {
			t.Fatalf("unknown release = %d %s", status, raw)
		}
		if len(j.Adopters) != 1 || j.Adopters[0].State != adoption.StatePending {
			t.Fatalf("closure of an unknown release = %s", raw)
		}
	})

	t.Run("anUnknownRepositoryIsAnAnswerToo", func(t *testing.T) {
		status, _, raw := aJJourney(t, reader, "repository=aj-nobody&version=1.0.0")
		want := `{"repository":"aj-nobody","catalogId":null,"version":"1.0.0","packages":[],"adopters":[]}`
		if status != 200 || raw != want {
			t.Fatalf("unknown repository = %d %s\nwant %s", status, raw, want)
		}
	})

	t.Run("aByReleaseLookupMissingHalfItsKeyIsRefusedRatherThanGuessed", func(t *testing.T) {
		for _, q := range []string{"", "repository=aj-ui-jslib", "version=2026.905.1", "repository=%20&version=2026.905.1", "repository=aj-ui-jslib&version=%20"} {
			status, raw := reader.get("/maintenance/api/adoption/by-release?" + q)
			if status != 400 || message(t, raw) != "a by-release lookup names both a repository and a version" {
				t.Errorf("%q = %d %s", q, status, raw)
			}
		}
	})
}
