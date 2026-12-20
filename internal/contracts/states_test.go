package contracts_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

const (
	statePendingBumps                        = "pending bumps"
	stateNoPendingBumps                      = "no pending bumps"
	stateManifestsThatPinArtifacts           = "manifests that pin artifacts"
	stateRepoPinningGoldenMasters            = "a repository whose manifests pin golden masters"
	stateRepoWithDownstreamComponents        = "a repository with downstream components"
	stateReleaseSomeConsumersAdopted         = "a release some consumers adopted"
	stateReleaseNobodyConsumes               = "a release nobody consumes"
	stateReleasedLibrariesSomeAdopted        = "released libraries, some adopted"
	stateProviderDeployedConsumersPacts      = "a provider whose deployed consumers publish pacts"
	stateProviderDeployedConsumersCallIt     = "a provider whose deployed consumers call it"
	stateConsumerUIInteractionReachesTwo     = "a consumer whose ui interaction reaches two providers and an event"
	stateBumpsOwedToARepository              = "bumps owed to a repository"
	stateNothingOwedABump                    = "nothing owed a bump"
	stateBumpsHeldAndBlocked                 = "bumps held and blocked"
	stateStoredSbomCheckReport               = "a stored SBOM check report"
	stateFinishedScan                        = "a finished scan"
	stateCatalogueWideScan                   = "a catalogue-wide scan"
	stateDepsOfProjectSomeBehind             = "dependencies of a project, some behind"
	stateExternalDepsOfProjectSomeBehind     = "external dependencies of a project, some behind"
	stateNoDependencies                      = "no dependencies"
	stateNoExternalDependencies              = "no external dependencies"
	stateDepsMatchingGlobSomeBehind          = "dependencies matching a glob, some behind"
	stateExternalDepsMatchingGlobSomeBehind  = "external dependencies matching a glob, some behind"
	stateNoDepsMatchingGlob                  = "no dependencies matching a glob"
	stateNoExternalDepsMatchingGlob          = "no external dependencies matching a glob"
	stateBumpThatChangedNothing              = "a bump that changed nothing"
	stateFailedBump                          = "a failed bump"
	stateBumpRecordedDependencyChanges       = "a bump that recorded its dependency changes"
	stateNoSuchBump                          = "no such bump"
	stateRepoWithPinsAndBumps                = "a repository with pins and bumps"
	stateRepoWithNothingPinned               = "a repository with nothing pinned"
	stateNoSuchRepository                    = "no such repository"
	stateRepoWithArchiveBlockers             = "a repository with archive blockers"
	stateReleasedArtifactsSomeBehind         = "released artifacts, some behind"
	stateNoReleasedArtifacts                 = "no released artifacts"
	stateArtifactReleasedInSeveralVersions   = "an artifact released in several versions"
	stateExternalPackageOurReleasesEmbed     = "an external package our releases embed"
)

const (
	constAdoptionVersion      = "2026.905.1"
	constDependencyBumpSHA    = "d1e2b3a4c5d6e7f8091a2b3c4d5e6f708192a3b4"
	constUnknownBumpID        = "0b0b0b0b-0000-4000-8000-00000000dead"
	constBumpFoldSHA          = "0123456789abcdef0123456789abcdef01234567"
	constPinnedRepository     = "contract-javalib"
	constPinnedRepositoryID   = "0c0a1d1e-0000-4000-8000-00000000a1b0"
	constUnknownRepository    = "contract-unknown-service"
	constVersionedArtifact    = "eu.wohlben.qits:contract-core"
	constEmbeddedPackage      = "left-pad"
	constRepository           = "contract-service"
	constRepositoryID         = "0c0a1d1e-0000-4000-8000-00000000c0de"
	constRequestID            = "5e1f0c3a-2b4d-4e6f-8a9b-0c1d2e3f4a5b"
	constHeadSHA              = "3f1a9c0b7d2e4f5a6b8c9d0e1f2a3b4c5d6e7f80"
	constProjectID            = "00000000-0000-4000-8000-000000000001"
	constOtherProjectID       = "00000000-0000-4000-8000-000000000002"
	constAutomationBranchPref = "maintenance/automations/"
)

var (
	timeScanned = mustTime("2026-01-01T00:00:00Z")
	timeFuture  = mustTime("2100-01-01T00:00:00Z")
)

func mustTime(s string) time.Time {
	ts, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return ts
}

type seedPin struct {
	eco      string
	manifest string
	name     string
	version  string
	rng      *string
	location string
	kind     string // if empty, caller supplies default
}

type seedGroup struct {
	name string
	kind string
}

type seedComp struct {
	eco     string
	name    string
	version string
	direct  bool
}

type seedEdge struct {
	parent int // -1 for root
	child  int
}

type providerStates struct {
	t   testing.TB
	env *testkit.Env
}

func (s *providerStates) handlers() map[string]func() map[string]any {
	return map[string]func() map[string]any{
		statePendingBumps:                       s.pendingBumps,
		stateNoPendingBumps:                     s.noPendingBumps,
		stateManifestsThatPinArtifacts:          s.manifestsThatPinArtifacts,
		stateRepoPinningGoldenMasters:           s.repoPinningGoldenMasters,
		stateRepoWithDownstreamComponents:       s.downstreamComponents,
		stateReleaseSomeConsumersAdopted:        s.releaseSomeConsumersAdopted,
		stateReleaseNobodyConsumes:              s.releaseNobodyConsumes,
		stateReleasedLibrariesSomeAdopted:       s.releasedLibrariesSomeAdopted,
		stateProviderDeployedConsumersPacts:     s.deployedConsumersPublishingPacts,
		stateProviderDeployedConsumersCallIt:    s.deployedConsumersCallingIt,
		stateConsumerUIInteractionReachesTwo:    s.consumerWhoseUIInteractionReachesTwo,
		stateBumpsOwedToARepository:             s.bumpsOwedToARepository,
		stateNothingOwedABump:                   s.nothingOwedABump,
		stateBumpsHeldAndBlocked:                s.bumpsHeldAndBlocked,
		stateStoredSbomCheckReport:              s.storedSbomCheckReport,
		stateFinishedScan:                       s.finishedScan,
		stateCatalogueWideScan:                  s.catalogueWideScan,
		stateDepsOfProjectSomeBehind:            s.depsOfProjectSomeBehind,
		stateExternalDepsOfProjectSomeBehind:    s.depsOfProjectSomeBehind,
		stateNoDependencies:                     s.noDependencies,
		stateNoExternalDependencies:             s.noDependencies,
		stateDepsMatchingGlobSomeBehind:         s.depsMatchingAGlob,
		stateExternalDepsMatchingGlobSomeBehind: s.depsMatchingAGlob,
		stateNoDepsMatchingGlob:                 s.depsMatchingAGlob,
		stateNoExternalDepsMatchingGlob:         s.depsMatchingAGlob,
		stateBumpThatChangedNothing:             s.bumpThatChangedNothing,
		stateFailedBump:                         s.failedBump,
		stateBumpRecordedDependencyChanges:      s.bumpThatRecordedItsDependencyChanges,
		stateNoSuchBump:                         s.noSuchBump,
		stateRepoWithPinsAndBumps:               s.repoWithPinsAndBumps,
		stateRepoWithNothingPinned:              s.repoWithNothingPinned,
		stateNoSuchRepository:                   s.noSuchRepository,
		stateRepoWithArchiveBlockers:            s.repoWithArchiveBlockers,
		stateReleasedArtifactsSomeBehind:        s.releasedArtifactsSomeBehind,
		stateNoReleasedArtifacts:                s.noReleasedArtifacts,
		stateArtifactReleasedInSeveralVersions:  s.anArtifactReleasedInSeveralVersions,
		stateExternalPackageOurReleasesEmbed:    s.anExternalPackageOurReleasesEmbed,
		stateMemoryLimitDecisions:               s.memoryLimitDecisions,
		stateMemoryLimitOfOneRepository:         s.memoryLimitOfOneRepository,
	}
}

// --- DB seeding helpers ------------------------------------------------------

func (s *providerStates) exec(sql string, args ...any) {
	s.t.Helper()
	if _, err := s.env.Pool.Exec(context.Background(), sql, args...); err != nil {
		s.t.Fatalf("seed exec failed: %v\nSQL: %s", err, sql)
	}
}

func (s *providerStates) refreshDerived() {
	s.t.Helper()
	ctx := context.Background()
	if err := s.env.Graph.RefreshEdges(ctx); err != nil {
		s.t.Fatalf("refresh edges: %v", err)
	}
	if err := s.env.Graph.RefreshSummary(ctx); err != nil {
		s.t.Fatalf("refresh summary: %v", err)
	}
}

func (s *providerStates) replaceInventory(
	repo, project, catalogID, archetype string,
	pins []seedPin,
	groups []seedGroup,
	classify func(seedPin) string,
) {
	s.t.Helper()
	s.exec(`
		INSERT INTO mt_repository (name, project, catalog_id, archetype, main_branch, last_scan_at, head_sha, status, dependency_bumps)
		VALUES ($1, $2, $3, $4, 'main', $5, $6, 'OK', true)
		ON CONFLICT (name) DO UPDATE SET
			project = EXCLUDED.project,
			catalog_id = EXCLUDED.catalog_id,
			archetype = EXCLUDED.archetype,
			main_branch = EXCLUDED.main_branch,
			last_scan_at = EXCLUDED.last_scan_at,
			head_sha = EXCLUDED.head_sha,
			status = EXCLUDED.status
	`, repo, project, catalogID, archetype, timeScanned, constHeadSHA)

	s.exec(`DELETE FROM mt_pin WHERE repository = $1`, repo)
	for _, p := range pins {
		kind := p.kind
		if kind == "" && classify != nil {
			kind = classify(p)
		}
		if kind == "" {
			kind = "INTERNAL"
		}
		s.exec(`
			INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, range, kind, location)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		`, uuid.NewString(), repo, p.manifest, p.eco, p.name, p.version, p.rng, kind, p.location)
	}

	s.exec(`DELETE FROM mt_group WHERE repository = $1`, repo)
	for i, g := range groups {
		s.exec(`
			INSERT INTO mt_group (id, repository, name, ordinal, patterns, source, kind)
			VALUES ($1, $2, $3, $4, '[]', 'DEFAULT', $5)
		`, uuid.NewString(), repo, g.name, i, g.kind)
	}
}

func (s *providerStates) scanned(repo, catalogID, archetype string, pins ...seedPin) {
	s.replaceInventory(repo, "qits", catalogID, archetype, pins, nil, func(seedPin) string { return "INTERNAL" })
}

func (s *providerStates) scannedIn(project, repo, catalogID, archetype string, pins ...seedPin) {
	s.replaceInventory(repo, project, catalogID, archetype, pins,
		[]seedGroup{{name: "dependencies", kind: "INTERNAL"}, {name: "external", kind: "EXTERNAL"}},
		func(p seedPin) string {
			if strings.HasPrefix(p.name, "eu.wohlben.qits:") || strings.HasPrefix(p.name, "@qits/") || p.eco == "gitlink" {
				return "INTERNAL"
			}
			return "EXTERNAL"
		},
	)
}

func (s *providerStates) upsertArtifact(eco, name, ver string, repo *string, occurred time.Time, projectID, section *string) string {
	s.t.Helper()
	id := uuid.NewString()
	s.exec(`
		INSERT INTO mt_artifact (id, ecosystem, name, version, repository, project_id, section, occurred_at, sbom_status)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'PENDING')
		ON CONFLICT (ecosystem, name, version) DO UPDATE SET
			repository = COALESCE(EXCLUDED.repository, mt_artifact.repository),
			project_id = COALESCE(EXCLUDED.project_id, mt_artifact.project_id),
			section = COALESCE(EXCLUDED.section, mt_artifact.section),
			occurred_at = EXCLUDED.occurred_at
	`, id, eco, name, ver, repo, projectID, section, occurred)
	var actual string
	if err := s.env.Pool.QueryRow(context.Background(),
		`SELECT id::text FROM mt_artifact WHERE ecosystem = $1 AND name = $2 AND version = $3`, eco, name, ver,
	).Scan(&actual); err != nil {
		s.t.Fatalf("read upserted artifact id: %v", err)
	}
	return actual
}

func (s *providerStates) replaceGraph(artID string, comps []seedComp, edges []seedEdge, ingestedAt time.Time) {
	s.t.Helper()
	s.exec(`DELETE FROM mt_artifact_edge WHERE artifact_id = $1`, artID)
	s.exec(`DELETE FROM mt_artifact_component WHERE artifact_id = $1`, artID)
	ids := make([]string, len(comps))
	for i, c := range comps {
		cid := uuid.NewString()
		ids[i] = cid
		purl := "pkg:" + c.eco + "/" + strings.ReplaceAll(c.name, ":", "/") + "@" + c.version
		s.exec(`
			INSERT INTO mt_artifact_component (id, artifact_id, bom_ref, purl, ecosystem, name, version, direct)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		`, cid, artID, purl, purl, c.eco, c.name, c.version, c.direct)
	}
	for _, e := range edges {
		var parent *string
		if e.parent >= 0 {
			p := ids[e.parent]
			parent = &p
		}
		s.exec(`
			INSERT INTO mt_artifact_edge (id, artifact_id, parent_component_id, child_component_id)
			VALUES ($1, $2, $3, $4)
		`, uuid.NewString(), artID, parent, ids[e.child])
	}
	s.exec(`
		UPDATE mt_artifact SET sbom_status = 'INGESTED', sbom_error = NULL, ingested_at = $2 WHERE id = $1
	`, artID, ingestedAt)
}

func (s *providerStates) markArtifactMissing(artID string) {
	s.exec(`UPDATE mt_artifact SET sbom_status = 'MISSING', sbom_error = NULL, ingested_at = NULL WHERE id = $1`, artID)
}

func (s *providerStates) markArtifactFailed(artID, reason string) {
	s.exec(`UPDATE mt_artifact SET sbom_status = 'FAILED', sbom_error = $2, ingested_at = NULL WHERE id = $1`, artID, reason)
}

func (s *providerStates) recordLatest(eco, name string, latest *string, errMsg *string) {
	s.exec(`
		INSERT INTO mt_latest (id, ecosystem, name, latest, checked_at, source_url, error)
		VALUES ($1, $2, $3, $4, $5, NULL, $6)
		ON CONFLICT (ecosystem, name) DO UPDATE SET
			latest = EXCLUDED.latest,
			checked_at = EXCLUDED.checked_at,
			error = EXCLUDED.error
	`, uuid.NewString(), eco, name, latest, timeScanned, errMsg)
}

func (s *providerStates) replacePactEdges(consumer string, providers []string) {
	s.exec(`DELETE FROM mt_pact_edge WHERE consumer_repository = $1`, consumer)
	for _, p := range providers {
		s.exec(`INSERT INTO mt_pact_edge (id, consumer_repository, provider_repository) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, uuid.NewString(), consumer, p)
	}
}

func (s *providerStates) bump(
	repo, mode, branch, status string,
	startedAt time.Time,
	ch map[string]any,
	rrID, relState *string,
) string {
	id := uuid.NewString()
	chJSON, _ := json.Marshal([]map[string]any{ch})
	groupName := "dependencies"
	if mode == "TARGETED" {
		groupName = "targeted"
	}
	ended := status != "REQUESTED" && status != "RUNNING"
	var finishedAt *time.Time
	if ended {
		f := startedAt.Add(60 * time.Second)
		finishedAt = &f
	}
	var relStateAt *time.Time
	if relState != nil {
		rs := startedAt.Add(120 * time.Second)
		relStateAt = &rs
	}
	var resultSha *string
	if status == "SUCCEEDED" && (rrID == nil || *rrID != "converged") {
		sha := "0123456789abcdef0123456789abcdef01234567"
		resultSha = &sha
	}
	s.exec(`
		INSERT INTO mt_bump (
			id, repository, group_name, mode, branch, environment, trigger, status, changes,
			started_at, finished_at, release_request_id, release_state, release_state_at, result_sha
		) VALUES ($1,$2,$3,$4,$5,'dev','SCHEDULED',$6,$7,$8,$9,$10,$11,$12,$13)
	`, id, repo, groupName, mode, branch, status, string(chJSON), startedAt, finishedAt, rrID, relState, relStateAt, resultSha)
	return id
}

func (s *providerStates) automationBump(
	repo, kind, branch, status, runIDs, ciRunStatus, message string,
	startedAt time.Time,
	resultSha *string,
	failedStep bool,
) string {
	id := uuid.NewString()
	finishedAt := startedAt.Add(60 * time.Second)
	var stepIdx *int
	var stepImg *string
	var stepExit *int
	var excerpt *string
	if failedStep {
		z := 0
		one := 1
		img := "qits/build-images/ci-slot:latest"
		exc := "[ERROR] Tests run: 42, Failures: 1, Errors: 0, Skipped: 0\n" +
			"[ERROR] GoldenMasterRecordingTest.goldenMastersMatchTheProvider:118 golden-masters/pending-bumps/getBump.json differs\n" +
			"[ERROR] BUILD FAILURE"
		stepIdx = &z
		stepImg = &img
		stepExit = &one
		excerpt = &exc
	}
	s.exec(`
		INSERT INTO mt_bump (
			id, repository, group_name, mode, automation_kind, branch, environment, trigger, status, changes,
			release_request_id, fold_sha, ci_run_id, ci_run_status, message, result_sha,
			started_at, finished_at, failed_step_index, failed_step_image, failed_step_exit, failure_excerpt
		) VALUES ($1,$2,$3,'AUTOMATION',$4,$5,'dev','FOLD',$6,'[]',$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)
	`, id, repo, kind, kind, branch, status, constRequestID, constBumpFoldSHA, runIDs, ciRunStatus, message, resultSha,
		startedAt, finishedAt, stepIdx, stepImg, stepExit, excerpt)
	return id
}

func strPtr(s string) *string { return &s }

func bumpChange(eco, manifest, name, from, to string) map[string]any {
	return map[string]any{
		"ecosystem":    eco,
		"manifestPath": manifest,
		"name":         name,
		"from":         from,
		"to":           to,
		"location":     nil,
	}
}

func gitlinkPin(repo string) seedPin {
	return seedPin{
		eco:      "gitlink",
		manifest: ".gitmodules",
		name:     repo,
		version:  "c0ffee11d00d2233445566778899aabbccddeeff",
		location: "gitlink:service/src/main/webui",
	}
}

func eventstreamPin() seedPin {
	return seedPin{
		eco:      "maven",
		manifest: "pom.xml",
		name:     "eu.wohlben.qits:qits-eventstream",
		version:  "2026.811.1",
		location: "dependency:eu.wohlben.qits:qits-eventstream",
	}
}

func quarkusBomPin(ver string) seedPin {
	return seedPin{
		eco:      "maven",
		manifest: "pom.xml",
		name:     "io.quarkus.platform:quarkus-bom",
		version:  ver,
		location: "dependency:io.quarkus.platform:quarkus-bom",
	}
}

func scriptCIQueueEmpty(fp *testkit.FakePeers) {
	// Fixture.scriptCiQueueEmpty: 1 target "workstation", connected=true, quarantined=false,
	// requestsAtOnce = 5 (POOL_SLOTS 4 + RESERVE 1), provisioned = 0, requestsFree = 5.
	id := uuid.NewMD5(uuid.Nil, []byte("workstation")).String()
	body := `[{"id":"` + id + `","name":"workstation","connected":true,"quarantined":false,"releaseMemory":{"total":20000,"used":0,"free":20000,"requestsAtOnce":5,"provisioned":0,"requestsFree":5},"registered":true}]`
	fp.Answer("/system/api/targets", body)
}

func pactJarPath(artifactID, ver string) string {
	return "/eu/wohlben/qits/" + artifactID + "/" + ver + "/" + artifactID + "-" + ver + ".jar"
}

func buildJar(t testing.TB, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	mf, err := zw.Create("META-INF/MANIFEST.MF")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = mf.Write([]byte("Manifest-Version: 1.0\n"))
	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		f, err := zw.Create(k)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.Write([]byte(entries[k]))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// --- The 37 Provider States --------------------------------------------------

func (s *providerStates) pendingBumps() map[string]any {
	requested := s.bump("contract-service", "TARGETED", "maintenance/targeted", "REQUESTED",
		timeFuture.Add(6*time.Second),
		bumpChange("DOCKER", "docker/Dockerfile", "qits/build-images/ci-base", "2026.1.1", "2026.2.1"),
		nil, nil)
	running := s.bump("contract-service", "GROUP", "maintenance/dependencies", "RUNNING",
		timeFuture.Add(5*time.Second),
		bumpChange("MAVEN", "pom.xml", "eu.wohlben.qits:qits-arch-rules", "2026.1.1", "2026.2.1"),
		nil, nil)
	releaseOwed := s.bump("contract-javalib", "GROUP", "maintenance/dependencies", "SUCCEEDED",
		timeFuture.Add(4*time.Second),
		bumpChange("MAVEN", "pom.xml", "io.quarkus.platform:quarkus-bom", "3.30.1", "3.31.0"),
		nil, nil)
	awaitingRelease := s.bump("contract-frontend", "GROUP", "maintenance/dependencies", "SUCCEEDED",
		timeFuture.Add(3*time.Second),
		bumpChange("NPM", "package.json", "@qits/angular", "2026.1.1", "2026.2.1"),
		strPtr(uuid.NewString()), strPtr("PENDING"))
	converged := s.bump("contract-javalib", "GROUP", "maintenance/dependencies", "SUCCEEDED",
		timeFuture.Add(2*time.Second),
		bumpChange("MAVEN", "pom.xml", "org.junit:junit-bom", "6.0.0", "6.0.1"),
		strPtr("converged"), nil)
	released := s.bump("contract-frontend", "GROUP", "maintenance/dependencies", "SUCCEEDED",
		timeFuture.Add(1*time.Second),
		bumpChange("NPM", "package.json", "@qits/ui-components", "2026.1.1", "2026.2.1"),
		strPtr(uuid.NewString()), strPtr("RELEASED"))
	failed := s.bump("contract-service", "GROUP", "maintenance/dependencies", "FAILED",
		timeFuture,
		bumpChange("MAVEN", "pom.xml", "eu.wohlben.qits:qits-db-core", "2026.1.1", "2026.2.1"),
		nil, nil)
	return map[string]any{
		"awaitingReleaseBumpId": awaitingRelease,
		"convergedBumpId":       converged,
		"failedBumpId":          failed,
		"releaseOwedBumpId":     releaseOwed,
		"releasedBumpId":        released,
		"requestedBumpId":       requested,
		"runningBumpId":         running,
	}
}

func (s *providerStates) noPendingBumps() map[string]any {
	return map[string]any{}
}

func (s *providerStates) bumpThatChangedNothing() map[string]any {
	kind := "entity-diagram"
	branch := constAutomationBranchPref + kind + "/" + constRequestID
	id := s.automationBump(
		constRepository, kind, branch, "NOTHING_TO_DO",
		"run-contract-1", "SUCCESS",
		"unchanged: the run passed and "+branch+" did not move, so entity diagram are fresh at "+constBumpFoldSHA[:12],
		timeFuture, nil, false,
	)
	return map[string]any{"bumpId": id}
}

func (s *providerStates) failedBump() map[string]any {
	kind := "golden-recordings-maven"
	id := s.automationBump(
		constRepository, kind, constAutomationBranchPref+kind+"/"+constRequestID, "FAILED",
		"run-contract-1,run-contract-2", "FAILED",
		"the golden recordings (maven) run ended FAILED at step 0 (exit 1): [ERROR] Tests run: 42, Failures: 1, Errors: 0, Skipped: 0",
		timeFuture, nil, true,
	)
	return map[string]any{"bumpId": id}
}

func (s *providerStates) bumpThatRecordedItsDependencyChanges() map[string]any {
	kind := "dependency-bump"
	id := s.automationBump(
		constRepository, kind, constAutomationBranchPref+kind+"/"+constRequestID, "SUCCEEDED",
		"run-contract-1", "SUCCESS",
		"pushed "+constDependencyBumpSHA[:12],
		timeFuture, strPtr(constDependencyBumpSHA), false,
	)
	versJSON := `[{"version":"2026.1128.82456","releaseRequestQualifiedId":"qits-platform-access-monorepo-rr-269","tickets":["qits-2743"],"ticketsRead":true},{"version":"2026.1130.173024","releaseRequestQualifiedId":"qits-platform-access-monorepo-rr-275","tickets":[],"ticketsRead":false}]`
	s.exec(`
		INSERT INTO mt_bump_dependency (id, bump_id, position, ecosystem, manifest_path, name, from_version, to_version, upstream_repository, versions)
		VALUES
			($1, $2, 0, 'maven', 'service/pom.xml', 'eu.wohlben.qits:qits-platform-access-monorepo-pacts-qits-projects-service', '2026.1127.205740', '2026.1130.173024', 'qits-platform-access-monorepo', $3),
			($4, $2, 1, 'maven', 'pom.xml', 'io.quarkus.platform:quarkus-bom', '3.40.0', '3.40.1', NULL, '[]')
	`, uuid.NewString(), id, versJSON, uuid.NewString())
	return map[string]any{"sha": constDependencyBumpSHA}
}

func (s *providerStates) noSuchBump() map[string]any {
	return map[string]any{"bumpId": constUnknownBumpID}
}

func (s *providerStates) manifestsThatPinArtifacts() map[string]any {
	s.scanned(constRepository, constRepositoryID, "SERVICE",
		seedPin{eco: "maven", manifest: "pom.xml", name: "eu.wohlben.qits:qits-eventstream", version: "2026.811.1", location: "property:qits.eventstream.version"},
		seedPin{eco: "npm", manifest: "package.json", name: "@qits/ui-components", version: "2026.8.1", location: "dependency:@qits/ui-components"},
		seedPin{eco: "docker", manifest: "docker/Dockerfile", name: "qits/build-images/maven-base", version: "2026.813.1", location: "from:1"},
	)
	s.exec(`
		INSERT INTO mt_main_pin (id, repository, sha, ecosystem, name, version, manifest_path, via, kind)
		VALUES
			($1, $2, $3, 'docker', 'hub/library/postgres', '18.4', 'docker/Dockerfile', NULL, 'EXTERNAL'),
			($4, $2, $3, 'docker', 'node', '24-alpine', 'frontend/Dockerfile', NULL, 'EXTERNAL')
	`, uuid.NewString(), constRepository, constHeadSHA, uuid.NewString())
	released := mustTime("2026-08-11T10:00:00Z")
	prod := strPtr("qits-eventstream-javalib")
	s.upsertArtifact("maven", "eu.wohlben.qits:qits-eventstream", "2026.811.1", prod, released, nil, nil)
	s.upsertArtifact("docker", "qits/eventstream-daemon", "2026.811.1", prod, released, nil, nil)
	s.upsertArtifact("daemon", "qits-eventstream-daemon", "2026.811.1", prod, released, nil, nil)
	s.refreshDerived()
	return map[string]any{"repoName": constRepository}
}

func (s *providerStates) repoPinningGoldenMasters() map[string]any {
	s.scanned(constRepository, constRepositoryID, "SERVICE",
		seedPin{eco: "maven", manifest: "pom.xml", name: "eu.wohlben.qits:contract-service-golden-masters", version: "2026.1.1", location: "dependency:eu.wohlben.qits:contract-service-golden-masters"},
		seedPin{eco: "npm", manifest: "package.json", name: "@qits/contract-service-golden-masters", version: "2026.1.1", location: "dependency:@qits/contract-service-golden-masters"},
	)
	s.refreshDerived()
	return map[string]any{"repoName": constRepository}
}

func (s *providerStates) downstreamComponents() map[string]any {
	library := "contract-ui-jslib"
	libraryID := "0c0a1d1e-0000-4000-8000-00000000a001"
	frontend := "contract-frontend"
	s.scanned(library, libraryID, "LIBRARY")
	s.upsertArtifact("npm", "@qits/contract-ui", "2026.905.1", strPtr(library), timeScanned, nil, nil)
	s.scanned(frontend, "0c0a1d1e-0000-4000-8000-00000000a002", "FRONTEND",
		seedPin{eco: "npm", manifest: "package.json", name: "@qits/contract-ui", version: "2026.905.1", location: "dependency:@qits/contract-ui"},
	)
	s.scanned(constRepository, constRepositoryID, "SERVICE", gitlinkPin(frontend))
	s.scanned("qits-qits", "0c0a1d1e-0000-4000-8000-00000000a003", "PROJECT",
		gitlinkPin(library), gitlinkPin(frontend), gitlinkPin(constRepository),
	)
	s.refreshDerived()
	return map[string]any{"repoName": library, "repositoryId": libraryID}
}

func (s *providerStates) releaseSomeConsumersAdopted() map[string]any {
	library := "contract-ui-jslib"
	frontend := "contract-frontend"
	adminFrontend := "contract-admin-frontend"
	libPin := seedPin{eco: "npm", manifest: "package.json", name: "@qits/contract-ui", version: constAdoptionVersion, location: "dependency:@qits/contract-ui"}
	s.scanned(library, "0c0a1d1e-0000-4000-8000-00000000b001", "LIBRARY")
	s.upsertArtifact("npm", "@qits/contract-ui", constAdoptionVersion, strPtr(library), mustTime("2026-09-05T09:00:00Z"), nil, nil)
	s.scanned(frontend, "0c0a1d1e-0000-4000-8000-00000000b002", "FRONTEND", libPin)
	artID := s.upsertArtifact("npm", "@qits/contract-frontend", "2026.905.2", strPtr(frontend), mustTime("2026-09-06T09:00:00Z"), nil, nil)
	s.replaceGraph(artID,
		[]seedComp{{eco: "npm", name: "@qits/contract-ui", version: constAdoptionVersion, direct: true}},
		[]seedEdge{{parent: -1, child: 0}},
		timeScanned,
	)
	s.scanned(adminFrontend, "0c0a1d1e-0000-4000-8000-00000000b003", "FRONTEND", libPin)
	s.scanned(constRepository, constRepositoryID, "SERVICE", gitlinkPin(frontend), gitlinkPin(adminFrontend))
	s.scanned("qits-qits", "0c0a1d1e-0000-4000-8000-00000000b004", "PROJECT",
		gitlinkPin(library), gitlinkPin(frontend), gitlinkPin(adminFrontend), gitlinkPin(constRepository),
	)
	s.refreshDerived()
	return map[string]any{"repoName": library, "version": constAdoptionVersion}
}

func (s *providerStates) releaseNobodyConsumes() map[string]any {
	library := "contract-ui-jslib"
	s.scanned(library, "0c0a1d1e-0000-4000-8000-00000000b001", "LIBRARY")
	s.upsertArtifact("npm", "@qits/contract-ui", constAdoptionVersion, strPtr(library), mustTime("2026-09-05T09:00:00Z"), nil, nil)
	s.refreshDerived()
	return map[string]any{"repoName": library, "version": constAdoptionVersion}
}

func (s *providerStates) releasedLibrariesSomeAdopted() map[string]any {
	uiLib := "contract-ui-jslib"
	eventsLib := "contract-events-javalib"
	frontend := "contract-frontend"
	uiPin := seedPin{eco: "npm", manifest: "package.json", name: "@qits/contract-ui", version: constAdoptionVersion, location: "dependency:@qits/contract-ui"}
	s.scannedIn(constProjectID, uiLib, "0c0a1d1e-0000-4000-8000-00000000e001", "LIBRARY")
	s.upsertArtifact("npm", "@qits/contract-ui", "2026.904.1", strPtr(uiLib), mustTime("2026-09-04T09:00:00Z"), nil, nil)
	s.upsertArtifact("npm", "@qits/contract-ui", constAdoptionVersion, strPtr(uiLib), mustTime("2026-09-05T09:00:00Z"), nil, nil)
	s.scannedIn(constProjectID, frontend, "0c0a1d1e-0000-4000-8000-00000000e002", "FRONTEND", uiPin)
	artID := s.upsertArtifact("npm", "@qits/contract-frontend", "2026.905.2", strPtr(frontend), mustTime("2026-09-06T09:00:00Z"), nil, nil)
	s.replaceGraph(artID,
		[]seedComp{{eco: "npm", name: "@qits/contract-ui", version: constAdoptionVersion, direct: true}},
		[]seedEdge{{parent: -1, child: 0}},
		timeScanned,
	)
	s.scannedIn(constProjectID, "contract-admin-frontend", "0c0a1d1e-0000-4000-8000-00000000e003", "FRONTEND", uiPin)
	s.scannedIn(constProjectID, eventsLib, "0c0a1d1e-0000-4000-8000-00000000e004", "LIBRARY")
	s.upsertArtifact("maven", "eu.wohlben.qits:contract-events", "2026.905.3", strPtr(eventsLib), mustTime("2026-09-05T10:00:00Z"), nil, nil)
	s.scannedIn(constProjectID, constRepository, constRepositoryID, "SERVICE",
		seedPin{eco: "maven", manifest: "pom.xml", name: "eu.wohlben.qits:contract-events", version: "2026.905.3", location: "dependency:eu.wohlben.qits:contract-events"},
	)
	s.scannedIn(constProjectID, "contract-lonely-jslib", "0c0a1d1e-0000-4000-8000-00000000e005", "LIBRARY")
	s.upsertArtifact("npm", "@qits/contract-lonely", "2026.905.4", strPtr("contract-lonely-jslib"), mustTime("2026-09-05T11:00:00Z"), nil, nil)
	s.scannedIn(constOtherProjectID, "other-project-jslib", "0c0a1d1e-0000-4000-8000-00000000e006", "LIBRARY")
	s.upsertArtifact("npm", "@qits/other-ui", "2026.905.5", strPtr("other-project-jslib"), mustTime("2026-09-05T12:00:00Z"), nil, nil)
	s.scannedIn(constOtherProjectID, "other-project-frontend", "0c0a1d1e-0000-4000-8000-00000000e007", "FRONTEND",
		seedPin{eco: "npm", manifest: "package.json", name: "@qits/other-ui", version: "2026.905.5", location: "dependency:@qits/other-ui"},
	)
	s.refreshDerived()
	return map[string]any{"projectId": constProjectID}
}

func (s *providerStates) deployedConsumersPublishingPacts() map[string]any {
	provider := "contract-provider-service"
	s.upsertArtifact("docker", "qits/contract-service", "2026.1030.204903", strPtr(constRepository), timeScanned, nil, nil)
	for _, ver := range []string{"2026.1028.235307", "2026.1030.200000"} {
		s.upsertArtifact("maven", "eu.wohlben.qits:"+constRepository+"-pacts-"+provider, ver, strPtr(constRepository), timeScanned, nil, nil)
	}
	s.env.Peers.Answer("/deployments/api/pins",
		`{"pins":[{"applicationName":"contract-service","shas":["2026.1030.204903","2026.1030.192107","2026.1029.90000"]}]}`)
	return map[string]any{"provider": provider}
}

func (s *providerStates) deployedConsumersCallingIt() map[string]any {
	provider := "contract-provider-service"
	pactVer := "2026.1030.200000"
	for _, consumer := range []string{constRepository, constPinnedRepository} {
		s.upsertArtifact("docker", "qits/"+consumer, "2026.1030.204903", strPtr(consumer), timeScanned, nil, nil)
		s.upsertArtifact("maven", "eu.wohlben.qits:"+consumer+"-pacts-"+provider, pactVer, strPtr(consumer), timeScanned, nil, nil)
	}
	s.replacePactEdges(constRepository, []string{provider})
	s.replacePactEdges(constPinnedRepository, []string{"contract-other-service"})
	artID := constRepository + "-pacts-" + provider
	pactJSON := `{"consumer":{"name":"` + constRepository + `"},"provider":{"name":"` + provider + `"},"interactions":[{"type":"Synchronous/HTTP","description":"getThing","comments":{"references":{"qits-call":{"app":"` + provider + `","operationId":"getThing"}}},"providerStates":[{"name":"a thing","params":{"thingId":"thing-1"}}],"request":{"method":"GET","path":"/contract/api/things/thing-1"},"response":{"status":200}}],"metadata":{"pactSpecification":{"version":"4.0"}}}`
	s.env.Peers.AnswerBytes(
		pactJarPath(artID, pactVer),
		buildJar(s.t, map[string]string{"pacts/" + constRepository + "_" + provider + ".json": pactJSON}),
	)
	s.env.Peers.Answer("/deployments/api/pins",
		`{"pins":[{"applicationName":"`+constRepository+`","shas":["2026.1030.204903"]},{"applicationName":"`+constPinnedRepository+`","shas":["2026.1030.204903"]}]}`)
	return map[string]any{"provider": provider}
}

func (s *providerStates) consumerWhoseUIInteractionReachesTwo() map[string]any {
	const (
		consumer   = "qits-landing-app"
		projects   = "qits-projects-service"
		ci         = "qits-ci-service"
		githost    = "qits-githost-service"
		workspaces = "qits-workspaces-service"
		docs       = "qits-docs-service"

		interaction      = "transition-work-status"
		otherInteraction = "show-run"
		route            = "projects/:slug/work/:id"
		pactVer          = "2026.1201.1"
		deployed         = "2026.1201.100"
		gmVer            = "2026.1201.2"
	)
	released := mustTime("2026-12-01T00:00:00Z")
	apps := []struct{ repo, app string }{
		{consumer, "qits-landing-app"},
		{projects, "qits-projects"},
		{ci, "qits-ci"},
		{githost, "qits-githost"},
		{workspaces, "qits-workspaces"},
	}
	var pins []string
	for _, a := range apps {
		s.upsertArtifact("docker", "qits/"+a.app, deployed, strPtr(a.repo), released, nil, nil)
		pins = append(pins, `{"applicationName":"`+a.app+`","shas":["`+deployed+`"]}`)
	}
	s.env.Peers.Answer("/deployments/api/pins", `{"pins":[`+strings.Join(pins, ",")+`]}`)

	s.replacePactEdges(consumer, []string{projects, ci, docs})
	s.replacePactEdges(projects, []string{ci, githost})
	s.replacePactEdges(ci, []string{projects})
	s.replacePactEdges(workspaces, []string{ci})

	type row struct{ trigger, method, path, op, state string }
	ui := func(inter, rt, method, path, op, st string) row {
		trig := `{"kind":"ui","app":"` + consumer + `","interaction":"` + inter + `"`
		if rt != "" {
			trig += `,"route":"` + rt + `"`
		}
		trig += `}`
		return row{trig, method, path, op, st}
	}
	opRow := func(trigOp, method, path, op, st string) row {
		return row{`{"kind":"operation","operationId":"` + trigOp + `"}`, method, path, op, st}
	}
	evRow := func(ev, method, path, op, st string) row {
		return row{`{"kind":"event","event":"` + ev + `"}`, method, path, op, st}
	}
	seedPact := func(cons, prov string, rows []row) {
		artID := cons + "-pacts-" + prov
		s.upsertArtifact("maven", "eu.wohlben.qits:"+artID, pactVer, strPtr(cons), released, nil, nil)
		var ints []string
		for _, r := range rows {
			ints = append(ints,
				`{"type":"Synchronous/HTTP","description":"`+r.op+` in `+r.state+`",`+
					`"comments":{"references":{"qits-call":{"app":"`+prov+`","operationId":"`+r.op+`"},"qits-trigger":`+r.trigger+`}},`+
					`"providerStates":[{"name":"`+r.state+`"}],`+
					`"request":{"method":"`+r.method+`","path":"`+r.path+`"},"response":{"status":200}}`)
		}
		pj := `{"consumer":{"name":"` + cons + `"},"provider":{"name":"` + prov + `"},"interactions":[` + strings.Join(ints, ",") + `],"metadata":{"pactSpecification":{"version":"4.0"}}}`
		s.env.Peers.AnswerBytes(pactJarPath(artID, pactVer), buildJar(s.t, map[string]string{"pacts/" + cons + "_" + prov + ".json": pj}))
	}
	seedGM := func(repo, artID, idxJSON string) {
		s.upsertArtifact("maven", "eu.wohlben.qits:"+artID, gmVer, strPtr(repo), released, nil, nil)
		s.env.Peers.AnswerBytes(pactJarPath(artID, gmVer), buildJar(s.t, map[string]string{"golden-masters/index.json": idxJSON}))
	}

	seedPact(consumer, projects, []row{
		ui(interaction, route, "POST", "/projects/api/work/qits-1/status", "moveWorkStatus", "a refined ticket"),
		ui(interaction, route, "POST", "/projects/api/work/qits-1/status", "moveWorkStatus", "a ticket in review"),
		ui("show-work", route, "GET", "/projects/api/work/qits-1", "getWork", "a refined ticket"),
	})
	seedPact(consumer, ci, []row{
		ui(interaction, "", "GET", "/ci/api/runs", "listRuns", "some runs"),
		ui(otherInteraction, "projects/:slug/ci/runs/:id", "GET", "/ci/api/runs/run-1", "getRun", "a run"),
	})
	s.upsertArtifact("maven", "eu.wohlben.qits:"+consumer+"-pacts-"+docs, pactVer, strPtr(consumer), released, nil, nil)
	seedPact(projects, ci, []row{opRow("moveWorkStatus", "GET", "/ci/api/runs/run-1", "getRun", "a run")})
	seedPact(projects, githost, []row{opRow("moveWorkStatus", "GET", "/githost/api/branches/main", "getBranch", "a branch")})
	seedPact(ci, projects, []row{opRow("getRun", "POST", "/projects/api/work/qits-1/status", "moveWorkStatus", "a refined ticket")})
	seedPact(workspaces, ci, []row{evRow("WorkStatusChanged", "GET", "/ci/api/runs/run-1", "getRun", "a run")})

	seedGM(projects, "qits-projects-golden-masters",
		`{"formatVersion":1,"provider":"qits-projects","publishesRecorded":true,"states":[`+
			`{"name":"a refined ticket","operations":[{"operationId":"moveWorkStatus","method":"POST","status":200,"publishes":["WorkStatusChanged"]},{"operationId":"getWork","method":"GET","status":200}]},`+
			`{"name":"a ticket in review","operations":[{"operationId":"moveWorkStatus","method":"POST","status":200,"publishes":["WorkStatusChanged","EntityCommented"]}]}]}`)
	seedGM(ci, "qits-ci-golden-masters",
		`{"formatVersion":1,"provider":"qits-ci","states":[{"name":"a run","operations":[{"operationId":"getRun","method":"GET","status":200}]}]}`)
	s.upsertArtifact("maven", "eu.wohlben.qits:qits-githost-golden-masters", gmVer, strPtr(githost), released, nil, nil)
	s.env.Peers.AnswerBytes(pactJarPath("qits-githost-golden-masters", gmVer), []byte("not a jar"))

	return map[string]any{"consumer": consumer, "interaction": interaction}
}

func (s *providerStates) owedOne(repo, catalogID, archetype, dep, pinned, loc string) {
	s.replaceInventory(repo, "qits", catalogID, archetype,
		[]seedPin{{eco: "maven", manifest: "pom.xml", name: dep, version: pinned, location: loc}},
		[]seedGroup{{name: "dependencies", kind: "INTERNAL"}},
		func(seedPin) string { return "INTERNAL" },
	)
}

func (s *providerStates) bumpsOwedToARepository() map[string]any {
	s.owedOne(constRepository, constRepositoryID, "SERVICE",
		"eu.wohlben.qits:qits-eventstream", "2026.811.1", "property:qits.eventstream.version")
	s.recordLatest("maven", "eu.wohlben.qits:qits-eventstream", strPtr("2026.821.3"), nil)
	s.exec(`UPDATE mt_repository SET owed_since = $2 WHERE name = $1`, constRepository, timeScanned)
	s.env.Peers.Answer("/release/api/repositories/"+constRepositoryID+"/release-requests", `{"requests":[]}`)
	scriptCIQueueEmpty(s.env.Peers)
	s.refreshDerived()
	return map[string]any{"repoName": constRepository}
}

func (s *providerStates) nothingOwedABump() map[string]any {
	scriptCIQueueEmpty(s.env.Peers)
	return map[string]any{}
}

func (s *providerStates) bumpsHeldAndBlocked() map[string]any {
	s.owedOne(constPinnedRepository, constPinnedRepositoryID, "LIBRARY",
		"eu.wohlben.qits:qits-eventstream", "2026.811.1", "property:qits.eventstream.version")
	s.recordLatest("maven", "eu.wohlben.qits:qits-eventstream", strPtr("2026.821.3"), nil)
	s.owedOne(constRepository, constRepositoryID, "SERVICE",
		constVersionedArtifact, "2026.811.1", "dependency:"+constVersionedArtifact)
	s.upsertArtifact("maven", constVersionedArtifact, "2026.821.1", strPtr(constPinnedRepository), timeScanned, nil, nil)
	s.recordLatest("maven", constVersionedArtifact, strPtr("2026.821.1"), nil)
	s.exec(`UPDATE mt_repository SET owed_since = $2 WHERE name = $1`, constRepository, timeScanned)
	s.env.Peers.Answer("/release/api/repositories/"+constPinnedRepositoryID+"/release-requests",
		`{"requests":[{"id":"`+constRequestID+`","state":"FOLDED"}]}`)
	s.env.Peers.Answer("/release/api/repositories/"+constRepositoryID+"/release-requests",
		`{"requests":[]}`)
	scriptCIQueueEmpty(s.env.Peers)
	s.refreshDerived()
	return map[string]any{}
}

func (s *providerStates) storedSbomCheckReport() map[string]any {
	artID := s.upsertArtifact("maven", "eu.wohlben.qits:contract-no-sbom", "2026.1001.1",
		strPtr(constRepository), timeScanned, strPtr("qits"), strPtr("artifacts"))
	s.markArtifactMissing(artID)
	s.env.Peers.Answer("/eu/wohlben/qits/contract-no-sbom/maven-metadata.xml",
		"<metadata><groupId>eu.wohlben.qits</groupId><artifactId>contract-no-sbom</artifactId>"+
			"<versioning><versions><version>2026.1001.1</version></versions></versioning></metadata>")
	s.env.SbomCheck.Clock = func() time.Time { return timeScanned }
	if _, err := s.env.SbomCheck.Run(context.Background()); err != nil {
		s.t.Fatalf("seed sbom check run: %v", err)
	}
	s.env.SbomCheck.Clock = nil
	return map[string]any{"repoName": constRepository}
}

func (s *providerStates) finishedScan() map[string]any {
	s.scanned(constRepository, constRepositoryID, "SERVICE")
	scanID := uuid.NewString()
	s.exec(`
		INSERT INTO mt_scan (id, scope, repository, trigger, status, started_at, finished_at)
		VALUES ($1, 'INTERNAL', $2, 'MANUAL', 'SUCCEEDED', $3, $4)
	`, scanID, constRepository, timeScanned, timeScanned.Add(30*time.Second))
	return map[string]any{"repoName": constRepository, "scanId": scanID}
}

func (s *providerStates) catalogueWideScan() map[string]any {
	scanID := uuid.NewString()
	s.exec(`
		INSERT INTO mt_scan (id, scope, repository, trigger, status, started_at, finished_at)
		VALUES ($1, 'INTERNAL', NULL, 'MANUAL', 'SUCCEEDED', $2, $3)
	`, scanID, timeScanned, timeScanned.Add(30*time.Second))
	return map[string]any{"scanId": scanID}
}

func (s *providerStates) depsOfProjectSomeBehind() map[string]any {
	s.scannedIn(constProjectID, "contract-frontend", "0c0a1d1e-0000-4000-8000-00000000d001", "FRONTEND",
		seedPin{eco: "npm", manifest: "package.json", name: "@qits/ui-components", version: "2026.8.1", location: "dependency:@qits/ui-components"},
		seedPin{eco: "npm", manifest: "package.json", name: "rxjs", version: "7.8.1", location: "dependency:rxjs"},
		seedPin{eco: "npm", manifest: "package.json", name: "left-pad", version: "1.3.0", location: "dependency:left-pad"},
	)
	s.scannedIn(constProjectID, constRepository, constRepositoryID, "SERVICE", eventstreamPin(), quarkusBomPin("3.40.1"))
	s.scannedIn(constOtherProjectID, "other-project-service", "0c0a1d1e-0000-4000-8000-00000000d002", "SERVICE", eventstreamPin(), quarkusBomPin("3.30.1"))
	s.recordLatest("npm", "@qits/ui-components", strPtr("2026.9.1"), nil)
	s.recordLatest("npm", "rxjs", strPtr("7.8.2"), nil)
	s.recordLatest("npm", "left-pad", nil, strPtr("the packument lists no versions"))
	s.recordLatest("maven", "eu.wohlben.qits:qits-eventstream", strPtr("2026.811.1"), nil)
	s.recordLatest("maven", "io.quarkus.platform:quarkus-bom", strPtr("3.40.1"), nil)
	s.refreshDerived()
	return map[string]any{"projectId": constProjectID}
}

func (s *providerStates) depsMatchingAGlob() map[string]any {
	params := s.depsOfProjectSomeBehind()
	s.scannedIn(constProjectID, "contract-tooling", "0c0a1d1e-0000-4000-8000-00000000d003", "FRONTEND",
		seedPin{eco: "npm", manifest: "package.json", name: "typescript", version: "5.9.2", location: "dependency:typescript"},
	)
	s.recordLatest("npm", "typescript", strPtr("5.9.3"), nil)
	s.refreshDerived()
	return params
}

func (s *providerStates) noDependencies() map[string]any {
	return map[string]any{}
}

func (s *providerStates) releasedArtifactsSomeBehind() map[string]any {
	core := constVersionedArtifact
	s.scannedIn(constProjectID, "contract-javalib", "0c0a1d1e-0000-4000-8000-00000000e001", "LIBRARY")
	s.scannedIn(constProjectID, constRepository, constRepositoryID, "SERVICE",
		seedPin{eco: "maven", manifest: "pom.xml", name: core, version: "2026.1101.2", location: "dependency:" + core})
	s.scannedIn(constProjectID, "contract-daemon", "0c0a1d1e-0000-4000-8000-00000000e002", "DAEMON",
		seedPin{eco: "maven", manifest: "pom.xml", name: core, version: "2026.1101.1", location: "dependency:" + core})
	s.scannedIn(constProjectID, "contract-frontend", "0c0a1d1e-0000-4000-8000-00000000e003", "FRONTEND")

	id1 := s.upsertArtifact("maven", core, "2026.1101.2", strPtr("contract-javalib"), mustTime("2026-11-01T10:00:00Z"), nil, nil)
	s.replaceGraph(id1,
		[]seedComp{{eco: "maven", name: "com.fasterxml.jackson.core:jackson-databind", version: "2.18.2", direct: true}},
		[]seedEdge{{parent: -1, child: 0}}, timeScanned)

	id2 := s.upsertArtifact("docker", "qits/contract-service", "2026.1102.1", strPtr(constRepository), mustTime("2026-11-02T10:00:00Z"), nil, nil)
	s.replaceGraph(id2,
		[]seedComp{{eco: "maven", name: core, version: "2026.1101.2", direct: true}},
		[]seedEdge{{parent: -1, child: 0}}, timeScanned)

	id3 := s.upsertArtifact("maven", "eu.wohlben.qits:contract-service-client", "2026.1102.1", strPtr(constRepository), mustTime("2026-11-02T10:00:00Z"), nil, nil)
	s.replaceGraph(id3,
		[]seedComp{
			{eco: "maven", name: "eu.wohlben.qits:contract-api", version: "2026.1102.1", direct: true},
			{eco: "maven", name: core, version: "2026.1101.2", direct: false},
		},
		[]seedEdge{{parent: -1, child: 0}, {parent: 0, child: 1}}, timeScanned)

	id4 := s.upsertArtifact("daemon", "contract-daemon", "2026.1104.1", strPtr("contract-daemon"), mustTime("2026-11-04T10:00:00Z"), nil, nil)
	s.replaceGraph(id4,
		[]seedComp{{eco: "maven", name: core, version: "2026.1101.1", direct: true}},
		[]seedEdge{{parent: -1, child: 0}}, timeScanned)

	id5 := s.upsertArtifact("npm", "@qits/contract-ui", "2026.1103.1", strPtr("contract-frontend"), mustTime("2026-11-03T10:00:00Z"), nil, nil)
	s.markArtifactMissing(id5)

	s.recordLatest("maven", core, strPtr("2026.1101.2"), nil)
	s.refreshDerived()
	return map[string]any{"projectId": constProjectID}
}

func (s *providerStates) anExternalPackageOurReleasesEmbed() map[string]any {
	dep := "dependency:" + constEmbeddedPackage
	s.scannedIn(constProjectID, "contract-frontend", "0c0a1d1e-0000-4000-8000-00000000e003", "FRONTEND",
		seedPin{eco: "npm", manifest: "package.json", name: constEmbeddedPackage, version: "1.3.0", location: dep})
	s.scannedIn(constProjectID, constRepository, constRepositoryID, "SERVICE",
		seedPin{eco: "npm", manifest: "src/main/webui/package.json", name: constEmbeddedPackage, version: "1.2.0", location: dep})

	id1 := s.upsertArtifact("npm", "@qits/contract-ui", "2026.1103.1", strPtr("contract-frontend"), mustTime("2026-11-03T10:00:00Z"), nil, nil)
	s.replaceGraph(id1,
		[]seedComp{{eco: "npm", name: constEmbeddedPackage, version: "1.3.0", direct: true}},
		[]seedEdge{{parent: -1, child: 0}}, timeScanned)

	id2 := s.upsertArtifact("docker", "qits/contract-service", "2026.1102.1", strPtr(constRepository), mustTime("2026-11-02T10:00:00Z"), nil, nil)
	s.replaceGraph(id2,
		[]seedComp{
			{eco: "npm", name: "@qits/contract-ui", version: "2026.1101.1", direct: true},
			{eco: "npm", name: constEmbeddedPackage, version: "1.2.0", direct: false},
		},
		[]seedEdge{{parent: -1, child: 0}, {parent: 0, child: 1}}, timeScanned)

	s.recordLatest("npm", constEmbeddedPackage, strPtr("1.3.0"), nil)
	s.refreshDerived()
	return map[string]any{"projectId": constProjectID, "name": constEmbeddedPackage}
}

func (s *providerStates) repoWithPinsAndBumps() map[string]any {
	core := constVersionedArtifact
	client := "eu.wohlben.qits:contract-service-client"
	s.replaceInventory(constPinnedRepository, constProjectID, "0c0a1d1e-0000-4000-8000-00000000f001", "LIBRARY",
		[]seedPin{
			eventstreamPin(),
			{eco: "maven", manifest: "pom.xml", name: "eu.wohlben.qits:qits-arch-rules", version: "2026.1101.1", location: "dependency:eu.wohlben.qits:qits-arch-rules"},
			quarkusBomPin("3.30.1"),
			{eco: "maven", manifest: "pom.xml", name: "org.junit:junit-bom", version: "6.0.1", location: "dependency:org.junit:junit-bom"},
			{eco: "maven", manifest: "pom.xml", name: "eu.wohlben.qits:contract-api", version: "${project.version}", location: "dependency:eu.wohlben.qits:contract-api", kind: "REACTOR"},
			{eco: "maven", manifest: "pom.xml", name: "org.example:mystery", version: "${mystery.version}", location: "dependency:org.example:mystery", kind: "UNRESOLVED"},
		},
		[]seedGroup{{name: "dependencies", kind: "INTERNAL"}, {name: "external", kind: "EXTERNAL"}},
		func(p seedPin) string {
			if strings.HasPrefix(p.name, "eu.wohlben.qits:") {
				return "INTERNAL"
			}
			return "EXTERNAL"
		},
	)
	s.scannedIn(constProjectID, constRepository, constRepositoryID, "SERVICE",
		seedPin{eco: "maven", manifest: "pom.xml", name: core, version: "2026.1101.2", location: "dependency:" + core})
	s.scannedIn(constProjectID, "contract-daemon", "0c0a1d1e-0000-4000-8000-00000000f002", "DAEMON",
		seedPin{eco: "maven", manifest: "pom.xml", name: core, version: "2026.1101.1", location: "dependency:" + core})
	s.scannedIn(constProjectID, "contract-cli", "0c0a1d1e-0000-4000-8000-00000000f003", "CLI",
		seedPin{eco: "maven", manifest: "pom.xml", name: client, version: "2026.1102.1", location: "dependency:" + client})

	id1 := s.upsertArtifact("maven", core, "2026.1101.2", strPtr(constPinnedRepository), mustTime("2026-11-01T10:00:00Z"), nil, nil)
	s.replaceGraph(id1,
		[]seedComp{
			{eco: "maven", name: "eu.wohlben.qits:qits-eventstream", version: "2026.811.1", direct: true},
			{eco: "maven", name: "com.fasterxml.jackson.core:jackson-databind", version: "2.18.2", direct: false},
			{eco: "maven", name: "org.slf4j:slf4j-api", version: "2.0.16", direct: false},
		},
		[]seedEdge{{parent: -1, child: 0}, {parent: 0, child: 1}, {parent: 0, child: 2}}, timeScanned)

	id2 := s.upsertArtifact("docker", "qits/contract-service", "2026.1102.1", strPtr(constRepository), mustTime("2026-11-02T10:00:00Z"), nil, nil)
	s.replaceGraph(id2,
		[]seedComp{{eco: "maven", name: core, version: "2026.1101.2", direct: true}},
		[]seedEdge{{parent: -1, child: 0}}, timeScanned)

	s.upsertArtifact("maven", client, "2026.1102.1", strPtr(constRepository), mustTime("2026-11-02T10:00:00Z"), nil, nil)

	id3 := s.upsertArtifact("daemon", "contract-daemon", "2026.1104.1", strPtr("contract-daemon"), mustTime("2026-11-04T10:00:00Z"), nil, nil)
	s.replaceGraph(id3,
		[]seedComp{{eco: "maven", name: core, version: "2026.1101.1", direct: true}},
		[]seedEdge{{parent: -1, child: 0}}, timeScanned)

	s.recordLatest("maven", core, strPtr("2026.1101.2"), nil)
	s.recordLatest("maven", "eu.wohlben.qits:qits-eventstream", strPtr("2026.821.3"), nil)
	s.recordLatest("maven", "eu.wohlben.qits:qits-arch-rules", strPtr("2026.1101.1"), nil)
	s.recordLatest("maven", "io.quarkus.platform:quarkus-bom", strPtr("3.40.1"), nil)
	s.recordLatest("maven", "org.junit:junit-bom", strPtr("6.0.1"), nil)
	s.recordLatest("maven", "com.fasterxml.jackson.core:jackson-databind", strPtr("2.18.3"), nil)
	s.recordLatest("maven", "org.slf4j:slf4j-api", strPtr("2.0.16"), nil)

	s.bump(constPinnedRepository, "GROUP", "maintenance/dependencies", "RUNNING",
		timeFuture.Add(3*time.Second),
		bumpChange("MAVEN", "pom.xml", "io.quarkus.platform:quarkus-bom", "3.30.1", "3.40.1"),
		nil, nil)
	s.automationBump(constPinnedRepository, "dependency-bump",
		constAutomationBranchPref+"dependency-bump/"+constRequestID, "SUCCEEDED",
		"run-contract-2", "SUCCESS", "committed the dependency bump",
		timeFuture.Add(2*time.Second), strPtr("0123456789abcdef0123456789abcdef01234567"), false)
	diagramBranch := constAutomationBranchPref + "entity-diagram/" + constRequestID
	s.automationBump(constPinnedRepository, "entity-diagram", diagramBranch, "NOTHING_TO_DO",
		"run-contract-1", "SUCCESS",
		"unchanged: the run passed and "+diagramBranch+" did not move, so entity diagram are fresh at "+constBumpFoldSHA[:12],
		timeFuture.Add(1*time.Second), nil, false)

	s.refreshDerived()
	return map[string]any{"repoName": constPinnedRepository}
}

func (s *providerStates) repoWithNothingPinned() map[string]any {
	s.scannedIn(constProjectID, constRepository, constRepositoryID, "SERVICE")
	s.refreshDerived()
	return map[string]any{"repoName": constRepository}
}

func (s *providerStates) repoWithArchiveBlockers() map[string]any {
	target := "contract-provider-service"
	client := "eu.wohlben.qits:contract-provider-client"
	s.scannedIn(constProjectID, target, "0c0a1d1e-0000-4000-8000-00000000b10c", "SERVICE")
	s.upsertArtifact("maven", client, "2026.1201.1", strPtr(target), mustTime("2026-12-01T10:00:00Z"), nil, nil)
	s.scannedIn(constProjectID, "contract-consumer-service", "0c0a1d1e-0000-4000-8000-00000000b10d", "SERVICE",
		seedPin{eco: "maven", manifest: "pom.xml", name: client, version: "2026.1201.1", location: "dependency:" + client})
	s.replacePactEdges("contract-consumer-service", []string{target})
	s.scannedIn(constProjectID, "contract-pinner-service", "0c0a1d1e-0000-4000-8000-00000000b10e", "SERVICE",
		seedPin{eco: "maven", manifest: "pom.xml", name: client, version: "2026.1201.1", location: "dependency:" + client})
	s.scannedIn(constProjectID, "contract-wrapper", "0c0a1d1e-0000-4000-8000-00000000b10f", "PROJECT",
		seedPin{eco: "gitlink", manifest: "components/contract/" + target, name: target, version: constHeadSHA, location: "gitlink:components/contract/" + target})
	s.refreshDerived()
	return map[string]any{"repoName": target}
}

func (s *providerStates) noSuchRepository() map[string]any {
	return map[string]any{"repoName": constUnknownRepository}
}

func (s *providerStates) anArtifactReleasedInSeveralVersions() map[string]any {
	s.scannedIn(constProjectID, constPinnedRepository, "0c0a1d1e-0000-4000-8000-00000000e001", "LIBRARY")
	s.upsertArtifact("maven", constVersionedArtifact, "2026.1104.1", strPtr(constPinnedRepository), mustTime("2026-11-04T10:00:00Z"), nil, nil)
	id2 := s.upsertArtifact("maven", constVersionedArtifact, "2026.1101.2", strPtr(constPinnedRepository), mustTime("2026-11-01T10:00:00Z"), nil, nil)
	s.replaceGraph(id2,
		[]seedComp{{eco: "maven", name: "com.fasterxml.jackson.core:jackson-databind", version: "2.18.2", direct: true}},
		[]seedEdge{{parent: -1, child: 0}}, mustTime("2026-11-01T10:05:00Z"))
	id3 := s.upsertArtifact("maven", constVersionedArtifact, "2026.1020.1", strPtr(constPinnedRepository), mustTime("2026-10-20T10:00:00Z"), nil, nil)
	s.markArtifactFailed(id3, "the sbom answer is not a CycloneDX document")
	id4 := s.upsertArtifact("maven", constVersionedArtifact, "2026.1001.1", nil, mustTime("2026-10-01T10:00:00Z"), nil, nil)
	s.markArtifactMissing(id4)
	s.refreshDerived()
	return map[string]any{"ecosystem": "maven", "name": constVersionedArtifact}
}

func (s *providerStates) noReleasedArtifacts() map[string]any {
	return map[string]any{}
}
