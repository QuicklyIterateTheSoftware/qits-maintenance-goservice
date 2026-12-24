-- Core repository, pin, latest, group, and operational CRUD queries.

-- name: ListRepositories :many
SELECT * FROM mt_repository
ORDER BY name ASC;

-- name: GetRepository :one
SELECT * FROM mt_repository
WHERE name = $1;

-- name: UpsertRepository :exec
INSERT INTO mt_repository (
    name, project, catalog_id, archetype, main_branch,
    last_scan_at, head_sha, status, message,
    reoffer_owed_at, dependency_bumps, dependency_bumps_reason, owed_since,
    holds
) VALUES (
    $1, $2, $3, $4, $5,
    $6, $7, $8, $9,
    $10, $11, $12, $13,
    COALESCE(sqlc.narg('holds')::text, '[]')
)
ON CONFLICT (name) DO UPDATE SET
    project = EXCLUDED.project,
    catalog_id = COALESCE(NULLIF(EXCLUDED.catalog_id, ''), mt_repository.catalog_id),
    archetype = EXCLUDED.archetype,
    main_branch = EXCLUDED.main_branch,
    last_scan_at = EXCLUDED.last_scan_at,
    head_sha = EXCLUDED.head_sha,
    status = EXCLUDED.status,
    message = EXCLUDED.message,
    dependency_bumps = EXCLUDED.dependency_bumps,
    dependency_bumps_reason = EXCLUDED.dependency_bumps_reason,
    -- nil keeps the holds of the last scan that read them (UNREACHABLE writes).
    holds = COALESCE(sqlc.narg('holds')::text, mt_repository.holds);

-- name: MarkRepositoryConfigError :exec
-- A scan whose maintenance.yml cannot be read: the row says so, and what the
-- file last said (dependency_bumps, its reason, holds) stays as it was.
INSERT INTO mt_repository (
    name, project, catalog_id, archetype, main_branch,
    last_scan_at, head_sha, status, message
) VALUES (
    $1, $2, $3, $4, $5,
    $6, $7, 'CONFIG_ERROR', $8
)
ON CONFLICT (name) DO UPDATE SET
    project = EXCLUDED.project,
    catalog_id = COALESCE(NULLIF(EXCLUDED.catalog_id, ''), mt_repository.catalog_id),
    archetype = EXCLUDED.archetype,
    main_branch = EXCLUDED.main_branch,
    last_scan_at = EXCLUDED.last_scan_at,
    head_sha = EXCLUDED.head_sha,
    status = EXCLUDED.status,
    message = EXCLUDED.message;

-- name: DeletePinsByRepository :exec
DELETE FROM mt_pin WHERE repository = $1;

-- name: InsertPin :exec
INSERT INTO mt_pin (
    id, repository, manifest_path, ecosystem, name, version, range, kind, location
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9
);

-- name: ListPinsByRepository :many
SELECT * FROM mt_pin
WHERE repository = $1
ORDER BY manifest_path ASC, ecosystem ASC, name ASC, location ASC;

-- name: DeleteGroupsByRepository :exec
DELETE FROM mt_group WHERE repository = $1;

-- name: InsertGroup :exec
INSERT INTO mt_group (
    id, repository, name, ordinal, patterns, source, kind
) VALUES (
    $1, $2, $3, $4, $5, $6, $7
);

-- name: ListGroupsByRepository :many
SELECT * FROM mt_group
WHERE repository = $1
ORDER BY ordinal ASC, name ASC;

-- name: GetLatest :one
SELECT * FROM mt_latest
WHERE LOWER(ecosystem) = LOWER($1) AND name = $2;

-- name: UpsertLatest :exec
INSERT INTO mt_latest (
    id, ecosystem, name, latest, checked_at, source_url, error
) VALUES (
    $1, $2, $3, $4, $5, $6, $7
)
ON CONFLICT (ecosystem, name) DO UPDATE SET
    latest = EXCLUDED.latest,
    checked_at = EXCLUDED.checked_at,
    source_url = EXCLUDED.source_url,
    error = EXCLUDED.error;

-- name: BumpAdoptionGeneration :one
UPDATE mt_adoption_generation
SET generation = generation + 1
WHERE id = 1
RETURNING generation;

-- name: GetAdoptionGeneration :one
SELECT generation FROM mt_adoption_generation WHERE id = 1;

-- name: GetLatestAdoption :one
SELECT * FROM mt_latest_adoption WHERE project = $1;

-- name: ListLatestAdoptions :many
SELECT * FROM mt_latest_adoption ORDER BY project ASC;

-- name: UpsertLatestAdoption :exec
INSERT INTO mt_latest_adoption (project, answer, computed_at, inputs_generation)
VALUES ($1, $2, $3, $4)
ON CONFLICT (project) DO UPDATE SET
    answer = EXCLUDED.answer,
    computed_at = EXCLUDED.computed_at,
    inputs_generation = EXCLUDED.inputs_generation;

-- name: DeleteLatestAdoption :exec
DELETE FROM mt_latest_adoption WHERE project = $1;

-- name: ListArtifactVersions :many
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
)
SELECT
    a.version,
    COALESCE(sm.canonical, a.repository, '')::text AS repository,
    a.occurred_at,
    a.sbom_status,
    a.sbom_error,
    a.ingested_at
FROM mt_artifact a
LEFT JOIN spelling_map sm ON sm.spelling = a.repository
WHERE LOWER(a.ecosystem) = LOWER(sqlc.arg(ecosystem)::text)
  AND a.name = sqlc.arg(name)::text
ORDER BY a.occurred_at DESC NULLS LAST, a.version DESC;

-- name: GetScan :one
SELECT * FROM mt_scan WHERE id = $1;

-- name: InsertScan :exec
INSERT INTO mt_scan (
    id, scope, repository, trigger, status, started_at, finished_at, message
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8);

-- name: ScannedSince :one
-- Whether a scan that covers the repository, its own or one of every
-- repository, started at or after the given time and has not failed (qits-5105).
SELECT EXISTS (
    SELECT 1 FROM mt_scan
    WHERE started_at >= sqlc.arg(since)
      AND status <> 'FAILED'
      AND (repository = sqlc.arg(repository)::text OR repository IS NULL)
);

-- name: UpdateScan :exec
UPDATE mt_scan
SET status = $2, finished_at = $3, message = $4
WHERE id = $1;

-- name: FailInterruptedScans :execrows
-- Closes every scan a process that is gone left open: REQUESTED or RUNNING and
-- started before this process booted (qits-4321).
UPDATE mt_scan
SET status = 'FAILED', finished_at = sqlc.arg(finished_at), message = sqlc.arg(message)
WHERE status IN ('REQUESTED', 'RUNNING')
  AND started_at < sqlc.arg(started_before);

-- name: FailScanIfOpen :execrows
-- Closes one scan FAILED unless it has already ended (qits-4321).
UPDATE mt_scan
SET status = 'FAILED', finished_at = sqlc.arg(finished_at), message = sqlc.arg(message)
WHERE id = sqlc.arg(id)
  AND status IN ('REQUESTED', 'RUNNING');

-- name: GetLatestSbomCheckRun :one
SELECT * FROM mt_sbom_check_run
ORDER BY ran_at DESC
LIMIT 1;

-- name: InsertSbomCheckRun :exec
INSERT INTO mt_sbom_check_run (id, ran_at, filed, report)
VALUES ($1, $2, $3, $4);

-- name: ListRepositoryNamesByCatalogID :many
-- The rows of one catalog repository: its live name and any old spellings.
SELECT name FROM mt_repository
WHERE catalog_id = sqlc.arg(catalog_id)::text
ORDER BY name ASC;

-- name: MarkUnlistedRepositoriesAbsent :many
-- A full scan marks ABSENT every live row the catalog no longer lists.
UPDATE mt_repository
SET status = 'ABSENT', message = sqlc.narg(message)::text
WHERE NOT (name = ANY(sqlc.arg(listed)::text[]))
  AND UPPER(status) NOT IN ('ABSENT', 'UNDECLARED', 'ARCHIVED')
RETURNING name;

-- name: ListDeploymentFiles :many
-- The deployment files of every repository the scan holds as OK, for the
-- memory-limit decisions (qits-3831).
SELECT f.* FROM mt_deployment_file f
JOIN mt_repository r ON r.name = f.repository
WHERE r.status = 'OK'
ORDER BY f.repository ASC, f.path ASC;

-- name: UpsertProjects :exec
-- The projects the catalog names: ids[n] has slugs[n]. An id may stand once.
INSERT INTO mt_project (id, slug)
SELECT unnest(sqlc.arg(ids)::text[]), unnest(sqlc.arg(slugs)::text[])
ON CONFLICT (id) DO UPDATE SET slug = EXCLUDED.slug
WHERE mt_project.slug <> EXCLUDED.slug;

-- name: ListProjects :many
SELECT * FROM mt_project ORDER BY id ASC;
