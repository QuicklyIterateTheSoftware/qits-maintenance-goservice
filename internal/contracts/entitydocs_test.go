package contracts_test

import (
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/entitydocs"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
)

var entityDocs = entitydocs.Options{
	Units: []entitydocs.Unit{{Name: "maintenance", Schema: "migrations"}},
	Tables: map[string]entitydocs.Marking{
		"mt_artifact": entitydocs.Domain(
			"getAdoptionByRelease", "getRepository", "getSbomCheckReport",
			"listArtifactVersions", "listArtifacts", "listDependencyDependents",
			"listLatestAdoption", "listRepositoryDependents", "listUserflowTraces",
			"runSbomCheck",
		),
		"mt_artifact_component": entitydocs.Domain(
			"getRepository", "listArtifacts", "listDependencyDependents", "listRepositoryDependents",
		),
		"mt_artifact_edge": entitydocs.Domain("getRepository"),
		"mt_branch":        entitydocs.Domain("getRepository", "listRepositories"),
		"mt_bump": entitydocs.Domain(
			"getBump", "getBumpStanding", "listBumps", "listDependencyChanges", "listPendingBumps",
		),
		"mt_bump_dependency":   entitydocs.Domain("listDependencyChanges"),
		"mt_finalized_release": entitydocs.Projection("qits-projects:ReleaseRequest"),
		"mt_gitlink_pin":       entitydocs.Domain("listDependencyPins"),
		"mt_gitlink_tree":      entitydocs.Domain("listDependencyPins"),
		"mt_group": entitydocs.Domain(
			"getBump", "getBumpStanding", "getRepository", "listBumps", "listPendingBumps", "listRepositories",
		),
		"mt_latest": entitydocs.Domain(
			"getBump", "getBumpStanding", "getRepository", "listArtifacts", "listBumps",
			"listDependencies", "listDependencyDependents", "listPendingBumps",
			"listRepositories", "listRepositoryDependents",
		),
		"mt_latest_adoption": entitydocs.Domain("listLatestAdoption"),
		"mt_main_pin":        entitydocs.Domain("listDependencyPins", "listImagePins"),
		"mt_memory_limit_ask": entitydocs.Technical(
			"The memory-limit triggers' memo (qits-3831): the one release request per repository that carries its pending memory-limit change and whether qits-release took the ask, so nothing is asked again while it is open.",
		),
		"mt_memory_limit_recheck": entitydocs.Technical(
			"The memory-limit triggers' booked checks (qits-3831): one per repository, the second check 24 h after a deploy, when the new version's history gate opens.",
		),
		"mt_pact_edge": entitydocs.Technical(
			"A scan-derived index of the contracts.pacts keys consumers' release.yml declare, " +
				"replaced wholesale by each consumer scan and read by PactAdoptions and UserflowTraces.",
		),
		"mt_pin": entitydocs.Domain(
			"getAdoptionByRelease", "getBump", "getBumpStanding", "getRepository",
			"getRepositoryArchiveBlockers", "listBumps", "listDependencies",
			"listDependencyPins", "listImagePins", "listPendingBumps", "listRepositories",
		),
		"mt_provider_claim": entitydocs.Technical(
			"A scan-derived index of the provider names each repository's release.yml serves " +
				"(contracts.provider, defaulting to itself, and contracts.former-providers), replaced " +
				"wholesale by each scan and read by ArchiveBlockersForRepository.",
		),
		"mt_published_artifact": entitydocs.Projection("qits-ci:CiReleaseAnnouncement"),
		"mt_release":            entitydocs.Domain("listDependencyPins", "listLatestAdoption"),
		"mt_release_ledger_owed": entitydocs.Technical(
			"The releases the one-off ledger backfill still owes a tree read (qits-4316); dropped with the backfill (qits-4326).",
		),
		"mt_release_pact_providers": entitydocs.Technical(
			"A cache of the contracts.pacts keys each released tag's release.yml declares, " +
				"written once per (repository, version) and read only by DeployedPacts.",
		),
		"mt_release_pin": entitydocs.Domain("listDependencyPins"),
		"mt_release_request": entitydocs.Technical(
			"Internal dispatcher deduplication memo recording which main-only release requests " +
				"BumpDispatcher opened and for which pending change set.",
		),
		"mt_repository": entitydocs.Domain(
			"getAdoptionByRelease", "getBump", "getBumpStanding", "getRepository",
			"getRepositoryArchiveBlockers", "getRepositoryDownstream", "getSbomCheckReport",
			"getScan", "listArtifactVersions", "listArtifacts", "listBumps", "listDependencies",
			"listDependencyChanges", "listDependencyDependents", "listDependencyPins",
			"listDeployedPactInteractions", "listImagePins", "listLatestAdoption",
			"listPendingBumps", "listRepositories", "listRepositoryDependents",
			"listUserflowTraces", "runSbomCheck",
		),
		"mt_sbom_check_run":      entitydocs.Domain("getSbomCheckReport", "runSbomCheck"),
		"mt_sbom_ticket":         entitydocs.Domain("getSbomCheckReport", "runSbomCheck"),
		"mt_sbom_ticket_version": entitydocs.Domain("getSbomCheckReport", "runSbomCheck"),
		"mt_scan":                entitydocs.Domain("getScan"),
		// New PostgreSQL-native graph & derived tables (qits-4039)
		"mt_deployment_file": entitydocs.Domain("getMemoryLimits"),
		"mt_dependency_edge": entitydocs.Domain("getRepositoryDownstream", "getAdoptionByRelease", "listLatestAdoption"),
		"mt_artifact_dependent_summary": entitydocs.Domain("listArtifacts"),
		"mt_adoption_generation": entitydocs.Technical(
			"Monotonic counter of adoption-input writes so mt_latest_adoption staleness survives restarts without an in-process map.",
		),
	},
}

// TestEntityDiagram keeps docs/database/maintenance.md current.
func TestEntityDiagram(t *testing.T) {
	o := entityDocs
	o.DSN = pgtest.DSN(t)
	entitydocs.CheckDiagrams(t, o)
}

// TestEntityExposure keeps docs/entities.json current and every table marked.
func TestEntityExposure(t *testing.T) {
	o := entityDocs
	o.DSN = pgtest.DSN(t)
	entitydocs.CheckExposure(t, o)
}
