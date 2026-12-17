-- PostgreSQL-native adoption queries (qits-4039).
-- Computes release coordinates, SBOM/ledger/gitlink adoption evidence, and library
-- newest releases directly in PostgreSQL without loading whole tables into memory.

-- name: ListArtifactsByRepositorySpellings :many
SELECT id, ecosystem, name, version, repository, occurred_at, sbom_status, sbom_error, ingested_at, section
FROM mt_artifact
WHERE repository = ANY(sqlc.arg(spellings)::text[])
ORDER BY ecosystem ASC, name ASC, occurred_at DESC NULLS LAST;

-- name: ListReleasesByRepository :many
SELECT id, repository, version, sha, occurred_at, on_main
FROM mt_release
WHERE repository = $1
ORDER BY occurred_at DESC NULLS LAST, version DESC;

-- name: HasReleaseVersion :one
SELECT EXISTS (
    SELECT 1 FROM mt_release
    WHERE repository = $1 AND version = $2
)::boolean AS exists;

-- name: EarliestSbomAdoption :one
-- Earliest ingested mt_artifact of canonical repository whose SBOM carries (ecosystem, name)
-- at a version >= required_version, ranked in that ecosystem's own version order.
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
    a.occurred_at
FROM mt_artifact_component c
JOIN mt_artifact a ON a.id = c.artifact_id
LEFT JOIN spelling_map sm ON sm.spelling = a.repository
WHERE LOWER(c.ecosystem) = LOWER(sqlc.arg(ecosystem)::text)
  AND c.name = sqlc.arg(name)::text
  AND a.occurred_at IS NOT NULL
  AND UPPER(a.sbom_status) = 'INGESTED'
  AND COALESCE(sm.canonical, a.repository) = sqlc.arg(repository)::text
  AND c.version IS NOT NULL
  AND btrim(c.version) <> ''
  AND mt_version_compare(sqlc.arg(ecosystem)::text, c.version, sqlc.arg(required_version)::text) >= 0
ORDER BY a.occurred_at ASC, a.version ASC
LIMIT 1;

-- name: EarliestReleasePinAdoption :one
-- Earliest mt_release of repository whose tree declared (ecosystem, name) >= required_version.
SELECT
    r.version,
    r.occurred_at
FROM mt_release_pin rp
JOIN mt_release r ON r.id = rp.release_id
WHERE r.repository = sqlc.arg(repository)::text
  AND r.occurred_at IS NOT NULL
  AND LOWER(rp.ecosystem) = LOWER(sqlc.arg(ecosystem)::text)
  AND rp.name = sqlc.arg(name)::text
  AND rp.version IS NOT NULL
  AND btrim(rp.version) <> ''
  AND mt_version_compare(sqlc.arg(ecosystem)::text, rp.version, sqlc.arg(required_version)::text) >= 0
ORDER BY r.occurred_at ASC, r.version ASC
LIMIT 1;

-- name: EarliestGitlinkAdoption :one
-- Earliest mt_release of repository whose GITLINK pin for parent_repository resolves via
-- abbreviation-tolerant SHA match to a release of parent_repository >= required_version.
SELECT
    r.version,
    r.occurred_at
FROM mt_release_pin rp
JOIN mt_release r ON r.id = rp.release_id
JOIN mt_release pr ON pr.repository = sqlc.arg(parent_repository)::text
WHERE r.repository = sqlc.arg(repository)::text
  AND r.occurred_at IS NOT NULL
  AND LOWER(rp.ecosystem) = 'gitlink'
  AND rp.name = sqlc.arg(parent_repository)::text
  AND rp.version IS NOT NULL
  AND btrim(rp.version) <> ''
  AND pr.sha IS NOT NULL
  AND btrim(pr.sha) <> ''
  AND (
      (length(btrim(rp.version)) <= length(btrim(pr.sha))
       AND left(lower(btrim(pr.sha)), length(btrim(rp.version))) = lower(btrim(rp.version)))
      OR
      (length(btrim(pr.sha)) < length(btrim(rp.version))
       AND left(lower(btrim(rp.version)), length(btrim(pr.sha))) = lower(btrim(pr.sha)))
  )
  AND mt_version_compare('gitlink', pr.version, sqlc.arg(required_version)::text) >= 0
ORDER BY r.occurred_at ASC, r.version ASC
LIMIT 1;

-- name: ListLibraryNewestReleases :many
-- Every LIBRARY repository that has published at least one artifact, with its newest release
-- across mt_artifact and mt_release (matching Adoption.latestNow tie-break: ledger wins ties).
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
newest_artifact_per_name AS (
    SELECT DISTINCT ON (LOWER(ecosystem), name)
        repository,
        version,
        occurred_at
    FROM mt_artifact
    WHERE repository IS NOT NULL AND version IS NOT NULL
    ORDER BY LOWER(ecosystem), name, occurred_at DESC NULLS LAST, version DESC
),
artifact_candidates AS (
    SELECT DISTINCT ON (COALESCE(sm.canonical, a.repository))
        COALESCE(sm.canonical, a.repository) AS repo_name,
        a.version AS artifact_version,
        a.occurred_at AS artifact_occurred_at
    FROM newest_artifact_per_name a
    LEFT JOIN spelling_map sm ON sm.spelling = a.repository
    ORDER BY COALESCE(sm.canonical, a.repository), a.occurred_at DESC NULLS LAST, a.version DESC
),
release_newest AS (
    SELECT DISTINCT ON (repository)
        repository AS repo_name,
        version AS release_version,
        occurred_at AS release_occurred_at
    FROM mt_release
    ORDER BY repository, occurred_at DESC NULLS LAST, version DESC
)
SELECT
    r.name AS repository,
    COALESCE(r.catalog_id, '')::text AS catalog_id,
    COALESCE(r.project, '')::text AS project,
    CASE
        WHEN rn.release_occurred_at IS NOT NULL
         AND (ac.artifact_occurred_at IS NULL OR rn.release_occurred_at >= ac.artifact_occurred_at)
        THEN rn.release_version
        ELSE ac.artifact_version
    END::text AS version
FROM artifact_candidates ac
JOIN mt_repository r ON r.name = ac.repo_name
LEFT JOIN release_newest rn ON rn.repo_name = r.name
WHERE UPPER(COALESCE(r.archetype, '')) = 'LIBRARY'
  AND (sqlc.arg(project)::text = '' OR r.project = sqlc.arg(project)::text)
ORDER BY r.name ASC;

-- name: ListRepositorySpellings :many
-- Every spelling for a canonical repository: its name, its catalog_id, and retired names sharing catalog_id.
SELECT DISTINCT spelling::text AS spelling
FROM (
    SELECT sqlc.arg(repository)::text AS spelling
    UNION ALL
    SELECT r.catalog_id AS spelling
    FROM mt_repository r
    WHERE r.name = sqlc.arg(repository)::text
      AND r.catalog_id IS NOT NULL AND btrim(r.catalog_id) <> ''
    UNION ALL
    SELECT r2.name AS spelling
    FROM mt_repository r1
    JOIN mt_repository r2 ON r2.catalog_id = r1.catalog_id
    WHERE r1.name = sqlc.arg(repository)::text
      AND r1.catalog_id IS NOT NULL AND btrim(r1.catalog_id) <> ''
      AND UPPER(r2.status) IN ('ABSENT', 'UNDECLARED', 'ARCHIVED')
) s
WHERE spelling IS NOT NULL AND btrim(spelling) <> ''
ORDER BY spelling ASC;
