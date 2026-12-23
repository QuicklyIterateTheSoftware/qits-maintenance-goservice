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

-- The three Earliest...Adoptions queries answer many asks (parallel arrays) at once
-- and name the ask by its 1-based position; an ask nobody meets has no row. Comparing
-- versions is by far the dearest part, so each pair of versions is compared once,
-- however many repositories carry it and are asked about (qits-4801).

-- name: EarliestSbomAdoptions :many
-- Per ask the earliest ingested mt_artifact of its canonical repository whose SBOM carries
-- (ecosystem, name) at a version >= required_version, in that ecosystem's own version order.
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
spelling_map AS MATERIALIZED (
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
asks AS (
    SELECT
        generate_series(1, cardinality(sqlc.arg(repositories)::text[]))::integer AS ask,
        unnest(sqlc.arg(repositories)::text[]) AS repository,
        LOWER(unnest(sqlc.arg(ecosystems)::text[])) AS ecosystem,
        unnest(sqlc.arg(names)::text[]) AS name,
        unnest(sqlc.arg(required_versions)::text[]) AS required_version
),
coordinates AS MATERIALIZED (
    SELECT DISTINCT ecosystem, name FROM asks
),
-- One row per publishing spelling, coordinate and carried version: the first artifact to
-- carry it. LATERAL ... OFFSET 0 keeps the lookup by name, on idx_mt_artifact_component_name:
-- the planner would rather read every component of every SBOM.
published AS MATERIALIZED (
    SELECT DISTINCT ON (a.repository, k.ecosystem, k.name, c.version)
        a.repository,
        k.ecosystem,
        k.name,
        c.version AS carried_version,
        a.version,
        a.occurred_at
    FROM coordinates k
    CROSS JOIN LATERAL (
        SELECT mc.artifact_id, mc.version
        FROM mt_artifact_component mc
        WHERE mc.name = k.name
          AND LOWER(mc.ecosystem) = k.ecosystem
          AND mc.version IS NOT NULL
          AND btrim(mc.version) <> ''
        OFFSET 0
    ) c
    JOIN mt_artifact a ON a.id = c.artifact_id
    WHERE a.occurred_at IS NOT NULL
      AND UPPER(a.sbom_status) = 'INGESTED'
    ORDER BY a.repository, k.ecosystem, k.name, c.version, a.occurred_at ASC, a.version ASC
),
carriers AS MATERIALIZED (
    SELECT
        COALESCE(sm.canonical, p.repository) AS repository,
        p.ecosystem,
        p.name,
        p.carried_version,
        p.version,
        p.occurred_at
    FROM published p
    LEFT JOIN spelling_map sm ON sm.spelling = p.repository
),
-- MATERIALIZED, or the comparison moves below the DISTINCT.
pairs AS MATERIALIZED (
    SELECT DISTINCT q.ecosystem, q.required_version, c.carried_version
    FROM asks q
    JOIN carriers c ON c.repository = q.repository AND c.ecosystem = q.ecosystem AND c.name = q.name
),
enough AS MATERIALIZED (
    SELECT p.ecosystem, p.required_version, p.carried_version
    FROM pairs p
    WHERE mt_version_compare(p.ecosystem, p.carried_version, p.required_version) >= 0
)
SELECT DISTINCT ON (q.ask)
    q.ask,
    c.version,
    c.occurred_at
FROM asks q
JOIN carriers c ON c.repository = q.repository AND c.ecosystem = q.ecosystem AND c.name = q.name
JOIN enough e
  ON e.ecosystem = q.ecosystem AND e.required_version = q.required_version AND e.carried_version = c.carried_version
ORDER BY q.ask, c.occurred_at ASC, c.version ASC;

-- name: EarliestReleasePinAdoptions :many
-- Per ask the earliest mt_release of its repository whose tree declared
-- (ecosystem, name) >= required_version.
WITH asks AS (
    SELECT
        generate_series(1, cardinality(sqlc.arg(repositories)::text[]))::integer AS ask,
        unnest(sqlc.arg(repositories)::text[]) AS repository,
        LOWER(unnest(sqlc.arg(ecosystems)::text[])) AS ecosystem,
        unnest(sqlc.arg(names)::text[]) AS name,
        unnest(sqlc.arg(required_versions)::text[]) AS required_version
),
coordinates AS MATERIALIZED (
    SELECT DISTINCT ecosystem, name FROM asks
),
-- One row per repository, coordinate and pinned version: the first release to pin it.
carriers AS MATERIALIZED (
    SELECT DISTINCT ON (r.repository, k.ecosystem, k.name, rp.version)
        r.repository,
        k.ecosystem,
        k.name,
        rp.version AS carried_version,
        r.version,
        r.occurred_at
    FROM coordinates k
    JOIN mt_release_pin rp ON rp.name = k.name AND LOWER(rp.ecosystem) = k.ecosystem
    JOIN mt_release r ON r.id = rp.release_id
    WHERE r.occurred_at IS NOT NULL
      AND rp.version IS NOT NULL
      AND btrim(rp.version) <> ''
    ORDER BY r.repository, k.ecosystem, k.name, rp.version, r.occurred_at ASC, r.version ASC
),
-- MATERIALIZED, or the comparison moves below the DISTINCT.
pairs AS MATERIALIZED (
    SELECT DISTINCT q.ecosystem, q.required_version, c.carried_version
    FROM asks q
    JOIN carriers c ON c.repository = q.repository AND c.ecosystem = q.ecosystem AND c.name = q.name
),
enough AS MATERIALIZED (
    SELECT p.ecosystem, p.required_version, p.carried_version
    FROM pairs p
    WHERE mt_version_compare(p.ecosystem, p.carried_version, p.required_version) >= 0
)
SELECT DISTINCT ON (q.ask)
    q.ask,
    c.version,
    c.occurred_at
FROM asks q
JOIN carriers c ON c.repository = q.repository AND c.ecosystem = q.ecosystem AND c.name = q.name
JOIN enough e
  ON e.ecosystem = q.ecosystem AND e.required_version = q.required_version AND e.carried_version = c.carried_version
ORDER BY q.ask, c.occurred_at ASC, c.version ASC;

-- name: EarliestGitlinkAdoptions :many
-- Per ask the earliest mt_release of its repository whose GITLINK pin for the parent
-- repository resolves via abbreviation-tolerant SHA match to a release of the parent
-- >= required_version.
WITH asks AS (
    SELECT
        generate_series(1, cardinality(sqlc.arg(repositories)::text[]))::integer AS ask,
        unnest(sqlc.arg(repositories)::text[]) AS repository,
        unnest(sqlc.arg(parent_repositories)::text[]) AS parent_repository,
        unnest(sqlc.arg(required_versions)::text[]) AS required_version
),
-- The parent releases that were pinned at all: few repositories have a submodule, so
-- few versions are left to compare. MATERIALIZED keeps the comparison after this join.
linked AS MATERIALIZED (
    SELECT
        q.ask,
        q.required_version,
        pr.version AS parent_version,
        r.version,
        r.occurred_at
    FROM asks q
    JOIN mt_release r ON r.repository = q.repository
    JOIN mt_release_pin rp ON rp.release_id = r.id AND rp.name = q.parent_repository
    JOIN mt_release pr ON pr.repository = q.parent_repository
    WHERE r.occurred_at IS NOT NULL
      AND LOWER(rp.ecosystem) = 'gitlink'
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
)
SELECT DISTINCT ON (l.ask)
    l.ask,
    l.version,
    l.occurred_at
FROM linked l
WHERE mt_version_compare('gitlink', l.parent_version, l.required_version) >= 0
ORDER BY l.ask, l.occurred_at ASC, l.version ASC;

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
