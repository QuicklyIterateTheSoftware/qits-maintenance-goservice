-- Write, SBOM ingest, SBOM check, scan, eventstream, and dispatcher queries (qits-4039).

-- name: GetArtifact :one
SELECT * FROM mt_artifact WHERE id = $1;

-- name: UpsertArtifact :one
INSERT INTO mt_artifact (
    id, ecosystem, name, version, repository, project_id, section, run_id, occurred_at, sbom_status
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, 'PENDING'
)
ON CONFLICT (ecosystem, name, version) DO UPDATE SET
    repository = COALESCE(mt_artifact.repository, EXCLUDED.repository),
    project_id = COALESCE(mt_artifact.project_id, EXCLUDED.project_id),
    section = COALESCE(mt_artifact.section, EXCLUDED.section),
    run_id = COALESCE(mt_artifact.run_id, EXCLUDED.run_id)
RETURNING id;

-- name: RequeueArtifact :one
INSERT INTO mt_artifact (
    id, ecosystem, name, version, repository, occurred_at, sbom_status, sbom_error, ingested_at
) VALUES (
    $1, $2, $3, $4, $5, $6, 'PENDING', NULL, NULL
)
ON CONFLICT (ecosystem, name, version) DO UPDATE SET
    sbom_status = 'PENDING',
    sbom_error = NULL,
    ingested_at = NULL
RETURNING id;

-- name: MarkArtifactMissing :exec
UPDATE mt_artifact
SET sbom_status = 'MISSING', sbom_error = NULL, ingested_at = NULL
WHERE id = $1;

-- name: MarkArtifactFailed :exec
UPDATE mt_artifact
SET sbom_status = 'FAILED', sbom_error = $2, ingested_at = NULL
WHERE id = $1;

-- name: MarkArtifactIngested :exec
UPDATE mt_artifact
SET sbom_status = 'INGESTED', sbom_error = NULL, ingested_at = $2
WHERE id = $1;

-- name: SetArtifactProject :exec
UPDATE mt_artifact
SET project_id = $2
WHERE id = $1;

-- name: DeleteArtifactGraph :exec
DELETE FROM mt_artifact_component WHERE artifact_id = $1;

-- name: DeleteArtifactEdges :exec
DELETE FROM mt_artifact_edge WHERE artifact_id = $1;

-- name: InsertArtifactComponent :exec
INSERT INTO mt_artifact_component (
    id, artifact_id, bom_ref, purl, ecosystem, name, version, direct
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8);

-- name: InsertArtifactEdge :exec
INSERT INTO mt_artifact_edge (
    id, artifact_id, parent_component_id, child_component_id
) VALUES ($1, $2, $3, $4);

-- name: ListPendingArtifacts :many
SELECT id, ecosystem, name, version
FROM mt_artifact
WHERE UPPER(sbom_status) = 'PENDING'
ORDER BY occurred_at ASC
LIMIT $1;

-- name: ListSbomCheckCandidates :many
SELECT *
FROM mt_artifact
WHERE LOWER(ecosystem) = ANY(sqlc.arg(types)::text[])
  AND LOWER(COALESCE(section, 'artifacts')) <> 'contracts'
  AND UPPER(sbom_status) IN ('MISSING', 'FAILED', 'PENDING')
ORDER BY occurred_at ASC, ecosystem ASC, name ASC, version ASC;

-- name: ListOpenSbomTickets :many
SELECT *
FROM mt_sbom_ticket
WHERE closed_at IS NULL
ORDER BY project_id ASC, ecosystem ASC, name ASC;

-- name: GetSbomTicketByCoordinate :one
SELECT *
FROM mt_sbom_ticket
WHERE project_id = $1 AND ecosystem = $2 AND name = $3;

-- name: UpsertSbomTicket :exec
INSERT INTO mt_sbom_ticket (
    id, project_id, ecosystem, name, ticket_id, ticket_slug, opened_at, closed_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, NULL)
ON CONFLICT (project_id, ecosystem, name) DO UPDATE SET
    id = EXCLUDED.id,
    ticket_id = EXCLUDED.ticket_id,
    ticket_slug = EXCLUDED.ticket_slug,
    opened_at = EXCLUDED.opened_at,
    closed_at = NULL;

-- name: CloseSbomTicket :exec
UPDATE mt_sbom_ticket
SET closed_at = $2
WHERE id = $1;

-- name: ListSbomTicketVersions :many
SELECT ticket_row, version, reason, reported_at
FROM mt_sbom_ticket_version
WHERE ticket_row = $1
ORDER BY reported_at ASC, version ASC;

-- name: InsertSbomTicketVersion :exec
INSERT INTO mt_sbom_ticket_version (ticket_row, version, reason, reported_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (ticket_row, version) DO NOTHING;

-- name: DeleteSbomTicketVersions :exec
DELETE FROM mt_sbom_ticket_version WHERE ticket_row = $1;

-- name: DeleteMainPinsByRepository :exec
DELETE FROM mt_main_pin WHERE repository = $1;

-- name: InsertMainPin :exec
INSERT INTO mt_main_pin (
    id, repository, sha, ecosystem, name, version, manifest_path, via, kind
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9);

-- name: DeleteGitlinkPinsByRepository :exec
DELETE FROM mt_gitlink_pin WHERE repository = $1;

-- name: InsertGitlinkPin :exec
INSERT INTO mt_gitlink_pin (
    id, repository, gitlink_path, submodule, sha, ecosystem, name, version, manifest_path
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9);

-- name: UpsertGitlinkTree :exec
INSERT INTO mt_gitlink_tree (id, submodule, sha, pins, read_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (submodule, sha) DO UPDATE SET
    pins = EXCLUDED.pins,
    read_at = EXCLUDED.read_at;

-- name: DeletePactEdgesByConsumer :exec
DELETE FROM mt_pact_edge WHERE consumer_repository = $1;

-- name: InsertPactEdge :exec
INSERT INTO mt_pact_edge (id, consumer_repository, provider_repository)
VALUES ($1, $2, $3)
ON CONFLICT (consumer_repository, provider_repository) DO NOTHING;

-- name: DeleteProviderClaimsByRepository :exec
DELETE FROM mt_provider_claim WHERE repository = $1;

-- name: InsertProviderClaim :exec
INSERT INTO mt_provider_claim (id, repository, provider_name)
VALUES ($1, $2, $3)
ON CONFLICT (repository, provider_name) DO NOTHING;

-- name: UpsertRelease :one
INSERT INTO mt_release (id, repository, version, sha, occurred_at, on_main)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (repository, version) DO UPDATE SET
    sha = EXCLUDED.sha,
    -- A release happened once: the earliest moment any writer saw is its
    -- time, so a replayed event corrects a row the heal stamped later.
    occurred_at = LEAST(mt_release.occurred_at, EXCLUDED.occurred_at),
    on_main = mt_release.on_main OR EXCLUDED.on_main
RETURNING id;

-- name: MarkReleaseOnMain :exec
UPDATE mt_release
SET on_main = TRUE
WHERE repository = $1 AND version = $2;

-- name: DeleteReleasePins :exec
DELETE FROM mt_release_pin WHERE release_id = $1;

-- name: InsertReleasePin :exec
INSERT INTO mt_release_pin (id, release_id, ecosystem, name, version)
VALUES ($1, $2, $3, $4, $5);

-- name: UpsertFinalizedRelease :exec
INSERT INTO mt_finalized_release (id, repository, version, finalized_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (repository, version) DO NOTHING;

-- name: ListFinalizedVersions :many
-- Every version the repository finalized, under any key a row may hold it by.
-- The caller orders them in the package's ecosystem, which SQL cannot.
SELECT DISTINCT version FROM mt_finalized_release
WHERE repository = ANY(sqlc.arg(repositories)::text[])
ORDER BY version ASC;

-- name: UpsertPublishedArtifact :exec
INSERT INTO mt_published_artifact (id, repository, ecosystem, name, version, published_at, adopted_at)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (repository, ecosystem, name, version) DO UPDATE SET
    adopted_at = COALESCE(mt_published_artifact.adopted_at, EXCLUDED.adopted_at);

-- name: ListUnadoptedPublishedByRepository :many
-- Every artifact the repository published that no finalization adopted yet,
-- under any key a row may hold it by.
-- The caller keeps those at or below the finalized version, in each package's
-- ecosystem order.
SELECT *
FROM mt_published_artifact
WHERE repository = ANY(sqlc.arg(repositories)::text[]) AND adopted_at IS NULL
ORDER BY ecosystem ASC, name ASC, version ASC;

-- name: IsUnfinalizedPublishedVersion :one
-- A version a release published whose request has not finalized: published
-- and not adopted under any repository spelling. The registry already holds
-- it, but nothing may adopt it yet.
SELECT (
    EXISTS (
        SELECT 1 FROM mt_published_artifact
        WHERE ecosystem = sqlc.arg(ecosystem)::text AND name = sqlc.arg(name)::text AND version = ANY(sqlc.arg(versions)::text[]) AND adopted_at IS NULL
    ) AND NOT EXISTS (
        SELECT 1 FROM mt_published_artifact
        WHERE ecosystem = sqlc.arg(ecosystem)::text AND name = sqlc.arg(name)::text AND version = ANY(sqlc.arg(versions)::text[]) AND adopted_at IS NOT NULL
    )
)::boolean AS unfinalized;

-- name: MarkPublishedArtifactAdopted :exec
UPDATE mt_published_artifact
SET adopted_at = $2
WHERE id = $1;

-- name: SetRepositoryStatus :exec
UPDATE mt_repository
SET status = $2, message = $3
WHERE name = $1;

-- name: SetRepositoryOwedSince :exec
UPDATE mt_repository
SET owed_since = $2
WHERE name = $1;

-- name: SetRepositoryReofferOwedAt :exec
UPDATE mt_repository
SET reoffer_owed_at = $2
WHERE name = $1;

-- name: SetRepositoryBumpStuckSince :exec
UPDATE mt_repository
SET bump_stuck_since = $2
WHERE name = $1;

-- name: UpsertReleaseRequestMemo :exec
INSERT INTO mt_release_request (
    request_id, repository, opened, purpose, branch, changes, opened_at,
    upstream_restarts, upstream_restarted_at, withdrawn_at, withdrawn_reason, updated_at
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12
)
ON CONFLICT (request_id) DO UPDATE SET
    opened = EXCLUDED.opened,
    purpose = EXCLUDED.purpose,
    branch = EXCLUDED.branch,
    changes = EXCLUDED.changes,
    opened_at = COALESCE(mt_release_request.opened_at, EXCLUDED.opened_at),
    upstream_restarts = EXCLUDED.upstream_restarts,
    upstream_restarted_at = EXCLUDED.upstream_restarted_at,
    -- A request is never un-withdrawn: a memo written without the withdrawal
    -- keeps the one the bus recorded (qits-4317).
    withdrawn_at = COALESCE(EXCLUDED.withdrawn_at, mt_release_request.withdrawn_at),
    withdrawn_reason = COALESCE(EXCLUDED.withdrawn_reason, mt_release_request.withdrawn_reason),
    updated_at = EXCLUDED.updated_at;

-- name: MarkReleaseRequestWithdrawn :execrows
-- Records qits-release's WITHDRAWN on a request this service remembers
-- (qits-4317). Update-only, as a request with no memo is not ours, and the
-- first withdrawal recorded wins, so a redelivery changes nothing. A row from
-- before qits-4926 has the request's UUID as its key: those requests ended.
UPDATE mt_release_request
SET withdrawn_at = sqlc.arg(withdrawn_at), withdrawn_reason = sqlc.arg(withdrawn_reason), updated_at = sqlc.arg(updated_at)
WHERE request_id = sqlc.arg(request_id) AND withdrawn_at IS NULL;

-- name: ListDistinctPinsForLatestRefresh :many
-- Distinct (ecosystem, name, kind) to refresh against registries (bounded to requested kinds),
-- with the version of every pin on it: a Docker latest is ranked only among the tags in the
-- variant most of its pins carry (qits-4344).
SELECT ecosystem, name, kind, array_agg(version ORDER BY version)::text[] AS pinned_versions
FROM mt_pin
WHERE UPPER(kind) = ANY(sqlc.arg(kinds)::text[])
  AND LOWER(ecosystem) IN ('maven', 'npm', 'docker', 'go')
  AND (sqlc.arg(repository)::text = '' OR repository = sqlc.arg(repository)::text)
GROUP BY ecosystem, name, kind
ORDER BY ecosystem ASC, name ASC;

-- name: ListFloatingDockerNamesForLatestRefresh :many
-- Docker names every pin of which, in any repository, is UNRESOLVED, with the version of
-- every such pin: the caller keeps those whose tags all float (no version to rank), and the
-- latest refresh notes them as checked rather than leaving them looking never visited
-- (qits-4345). The repository filter decides only whether the name is in scope; whether it
-- floats is judged over the whole table, so a name readable in another repository is not one.
SELECT ecosystem, name, array_agg(version ORDER BY version)::text[] AS pinned_versions
FROM mt_pin
WHERE LOWER(ecosystem) = 'docker'
GROUP BY ecosystem, name
HAVING bool_and(UPPER(kind) = 'UNRESOLVED')
  AND (sqlc.arg(repository)::text = '' OR bool_or(repository = sqlc.arg(repository)::text))
ORDER BY ecosystem ASC, name ASC;

-- name: ListAllProducers :many
-- Newest mt_artifact per (ecosystem, name) -> canonical producing repository (including contracts, for BumpOrder).
WITH repo_ranked AS (
    SELECT
        name,
        catalog_id,
        status,
        ROW_NUMBER() OVER (
            PARTITION BY catalog_id
            ORDER BY
                CASE WHEN UPPER(status) IN ('ABSENT', 'UNDECLARED', 'ARCHIVED') THEN 1 ELSE 0 END ASC,
                last_scan_at DESC NULLS LAST,
                name ASC
        ) AS rn
    FROM mt_repository
    WHERE catalog_id IS NOT NULL AND btrim(catalog_id) <> ''
),
catalog_winners AS (
    SELECT catalog_id, name AS live_name, status AS winner_status
    FROM repo_ranked
    WHERE rn = 1
),
spelling_map AS (
    SELECT catalog_id AS spelling, live_name AS canonical
    FROM catalog_winners
    UNION ALL
    SELECT r.name AS spelling, w.live_name AS canonical
    FROM mt_repository r
    JOIN catalog_winners w ON w.catalog_id = r.catalog_id
    WHERE UPPER(r.status) IN ('ABSENT', 'UNDECLARED', 'ARCHIVED')
      AND w.live_name <> r.name
      AND UPPER(w.winner_status) NOT IN ('ABSENT', 'UNDECLARED', 'ARCHIVED')
),
newest AS (
    SELECT DISTINCT ON (LOWER(ecosystem), name)
        ecosystem,
        name,
        repository
    FROM mt_artifact
    WHERE name IS NOT NULL AND repository IS NOT NULL
    ORDER BY LOWER(ecosystem), name, occurred_at DESC NULLS LAST, version DESC
)
SELECT
    n.ecosystem,
    n.name,
    COALESCE(sm.canonical, n.repository)::text AS repository
FROM newest n
LEFT JOIN spelling_map sm ON sm.spelling = n.repository
ORDER BY n.ecosystem ASC, n.name ASC;

-- name: GetNewestOpenedReleaseRequest :one
SELECT *
FROM mt_release_request
WHERE repository = $1 AND opened = TRUE AND purpose = $2
ORDER BY opened_at DESC NULLS LAST, updated_at DESC
LIMIT 1;

-- name: GetReleaseRequestMemo :one
SELECT *
FROM mt_release_request
WHERE request_id = $1;

-- name: ListLastDispatchedByRepository :many
-- When the dispatch last reached each repository: the main-only release
-- requests it opened (mt_release_request). An ask onto an open request is not
-- a reach. The scheduled bumps of before qits-release ran them went with
-- their table (qits-4336).
SELECT repository, MAX(opened_at)::timestamptz AS last_started_at
FROM mt_release_request
WHERE opened = TRUE AND purpose = 'MAIN_ONLY' AND opened_at IS NOT NULL
GROUP BY repository;

-- name: ListBumpProgress :many
-- What last happened to the releases of the repositories (qits-5844): when one was finalized, when a
-- request that carried a bump was withdrawn, when a bump was last asked for whose request was not
-- withdrawn, and since when the repository has been stuck on its own (qits-5886). The year 1970 stands for never.
SELECT r.name AS repository,
    COALESCE((SELECT MAX(f.finalized_at) FROM mt_finalized_release f WHERE f.repository = r.name), 'epoch')::timestamptz AS finalized_at,
    COALESCE((SELECT MAX(q.withdrawn_at) FROM mt_release_request q WHERE q.repository = r.name), 'epoch')::timestamptz AS withdrawn_at,
    COALESCE((SELECT MAX(q.updated_at) FROM mt_release_request q WHERE q.repository = r.name AND q.withdrawn_at IS NULL), 'epoch')::timestamptz AS asked_at,
    r.bump_stuck_since
FROM mt_repository r
WHERE r.name = ANY(sqlc.arg(repositories)::text[]);

-- name: TryLockBumpIssue :one
-- Taken until the transaction ends, so that of two processes one looks for the issue and files it (qits-5844).
SELECT pg_try_advisory_xact_lock(5844)::boolean AS locked;


-- name: DeleteDeploymentFilesByRepository :exec
DELETE FROM mt_deployment_file WHERE repository = $1;

-- name: InsertDeploymentFile :exec
INSERT INTO mt_deployment_file (
    id, repository, path, application, memory, head_sha, floor,
    memory_limit_enabled, memory_limit_reason, problem, scanned_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
ON CONFLICT (repository, path) DO UPDATE SET
    application = EXCLUDED.application,
    memory = EXCLUDED.memory,
    head_sha = EXCLUDED.head_sha,
    floor = EXCLUDED.floor,
    memory_limit_enabled = EXCLUDED.memory_limit_enabled,
    memory_limit_reason = EXCLUDED.memory_limit_reason,
    problem = EXCLUDED.problem,
    scanned_at = EXCLUDED.scanned_at;
