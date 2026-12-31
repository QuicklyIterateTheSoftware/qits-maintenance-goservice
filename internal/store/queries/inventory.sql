-- PostgreSQL-native inventory, pin keep-set, bump, and pact queries (qits-4039).
-- Never loads mt_pin wholesale; filtering and version comparisons happen in PostgreSQL.

-- name: ListAllGroups :many
SELECT id, repository, name, ordinal, patterns, source, kind
FROM mt_group
ORDER BY repository ASC, ordinal ASC, name ASC;

-- name: ListAllBranches :many
SELECT id, repository, group_name, branch, head_sha, state, updated_at
FROM mt_branch
ORDER BY repository ASC, group_name ASC;

-- name: ListBranchesByRepository :many
SELECT id, repository, group_name, branch, head_sha, state, updated_at
FROM mt_branch
WHERE repository = $1
ORDER BY group_name ASC;

-- name: ListAllPactEdges :many
SELECT consumer_repository, provider_repository
FROM mt_pact_edge
ORDER BY provider_repository ASC, consumer_repository ASC;

-- name: ListPactConsumersByProvider :many
SELECT consumer_repository
FROM mt_pact_edge
WHERE provider_repository = $1
ORDER BY consumer_repository ASC;

-- name: ListPactProvidersByConsumer :many
SELECT provider_repository
FROM mt_pact_edge
WHERE consumer_repository = $1
ORDER BY provider_repository ASC;

-- name: ListPactEdges :many
-- Strictly Pact-only consumer -> provider repository edges resolved through live
-- mt_provider_claim rows (falling back to a direct live mt_repository match),
-- excluding retired repositories and self-edges (qits-6077).
WITH live_repos AS (
    SELECT
        r.name,
        COALESCE(r.project, '')::text AS project_key,
        btrim(COALESCE(p.slug, r.project, ''))::text AS project_slug
    FROM mt_repository r
    LEFT JOIN mt_project p ON p.id = r.project
    WHERE UPPER(r.status) NOT IN ('ABSENT', 'UNDECLARED', 'ARCHIVED')
),
live_claims AS (
    SELECT DISTINCT
        pc.provider_name,
        pr.name AS repository,
        pr.project_key,
        pr.project_slug
    FROM mt_provider_claim pc
    JOIN live_repos pr ON pr.name = pc.repository
),
filter_project AS (
    SELECT
        sqlc.arg(project)::text AS key,
        COALESCE(
            (SELECT p.slug FROM mt_project p WHERE p.id = sqlc.arg(project)::text),
            sqlc.arg(project)::text
        )::text AS slug
),
resolved_edges AS (
    SELECT
        cr.name AS consumer_repository,
        cr.project_key AS consumer_project_key,
        cr.project_slug AS consumer_project,
        COALESCE(lc.repository, direct_pr.name) AS provider_repository,
        CASE WHEN lc.repository IS NOT NULL THEN lc.project_key ELSE direct_pr.project_key END AS provider_project_key,
        CASE WHEN lc.repository IS NOT NULL THEN lc.project_slug ELSE direct_pr.project_slug END AS provider_project,
        pe.provider_repository AS provider_name
    FROM mt_pact_edge pe
    JOIN live_repos cr ON cr.name = pe.consumer_repository
    LEFT JOIN live_claims lc ON lc.provider_name = pe.provider_repository
    LEFT JOIN live_repos direct_pr
      ON lc.repository IS NULL
     AND direct_pr.name = pe.provider_repository
    WHERE COALESCE(lc.repository, direct_pr.name) IS NOT NULL
)
SELECT
    re.consumer_repository::text AS consumer_repository,
    re.consumer_project::text AS consumer_project,
    re.provider_repository::text AS provider_repository,
    re.provider_project::text AS provider_project,
    MIN(re.provider_name)::text AS provider_name
FROM resolved_edges re
CROSS JOIN filter_project fp
WHERE re.consumer_repository <> re.provider_repository
  AND (
      fp.key = ''
      OR re.consumer_project_key = fp.key
      OR re.provider_project_key = fp.key
      OR re.consumer_project = fp.slug
      OR re.provider_project = fp.slug
  )
GROUP BY
    re.consumer_repository,
    re.consumer_project,
    re.provider_repository,
    re.provider_project
ORDER BY
    re.consumer_repository ASC,
    re.provider_repository ASC;

-- name: ListPinsWithLatestByRepository :many
SELECT
    p.id,
    p.repository,
    p.manifest_path,
    p.ecosystem,
    p.name,
    p.version,
    p.range,
    p.kind,
    p.location,
    l.latest,
    l.checked_at,
    l.source_url,
    l.error AS latest_error
FROM mt_pin p
LEFT JOIN mt_latest l
  ON LOWER(l.ecosystem) = LOWER(p.ecosystem)
 AND l.name = p.name
WHERE p.repository = $1
ORDER BY p.manifest_path ASC, p.ecosystem ASC, p.name ASC, p.location ASC;

-- name: ListActionableBehindPins :many
-- Only pins that are actually behind their mt_latest row (computed in PostgreSQL),
-- so listRepositories never loads all of mt_pin into memory.
SELECT
    p.repository,
    p.manifest_path,
    p.ecosystem,
    p.name,
    p.version,
    p.kind,
    p.location,
    l.latest,
    l.source_url
FROM mt_pin p
JOIN mt_latest l
  ON LOWER(l.ecosystem) = LOWER(p.ecosystem)
 AND l.name = p.name
WHERE UPPER(p.kind) IN ('INTERNAL', 'EXTERNAL')
  AND l.latest IS NOT NULL
  AND btrim(l.latest) <> ''
  AND (
      (LOWER(p.ecosystem) = 'gitlink'
       AND l.source_url IS NOT NULL
       AND btrim(l.source_url) LIKE 'sha:%')
      OR
      (LOWER(p.ecosystem) <> 'gitlink'
       AND mt_version_newer(p.ecosystem, p.version, l.latest))
  )
ORDER BY p.repository ASC, p.manifest_path ASC, p.name ASC;

-- name: ListActionablePropertyPins :many
-- Every actionable Maven pin versioned by a declared property, behind or not:
-- a shared property moves only to a version every reader of it has
-- published, so resolving one needs its up-to-date readers beside the behind
-- ones ListActionableBehindPins returns (qits-4318).
SELECT
    p.repository,
    p.manifest_path,
    p.ecosystem,
    p.name,
    p.version,
    p.kind,
    p.location
FROM mt_pin p
WHERE UPPER(p.kind) IN ('INTERNAL', 'EXTERNAL')
  AND LOWER(p.ecosystem) = 'maven'
  AND p.location LIKE 'property:%'
ORDER BY p.repository ASC, p.manifest_path ASC, p.name ASC;

-- name: ListExistingPactSiblingRepos :many
-- Repositories that already pin at least one eu.wohlben.qits:*-pacts-<repo> jar (for PactAdoptions rule 4).
SELECT
    p.repository,
    p.name,
    p.manifest_path
FROM mt_pin p
WHERE LOWER(p.ecosystem) = 'maven'
  AND p.name LIKE 'eu.wohlben.qits:%-pacts-%'
ORDER BY p.repository ASC, p.manifest_path ASC, p.name ASC;

-- name: ListLatestByKeys :many
SELECT id, ecosystem, name, latest, checked_at, source_url, error
FROM mt_latest
WHERE (LOWER(ecosystem) || ' ' || name) = ANY(sqlc.arg(keys)::text[]);

-- name: ListDependenciesFiltered :many
-- Filtered directly in PostgreSQL by regex (converted from glob) and optional PinKind.
SELECT
    p.repository,
    p.manifest_path,
    p.ecosystem,
    p.name,
    p.version,
    p.kind,
    p.location,
    l.latest,
    l.checked_at,
    l.source_url,
    l.error AS latest_error
FROM mt_pin p
LEFT JOIN mt_latest l
  ON LOWER(l.ecosystem) = LOWER(p.ecosystem)
 AND l.name = p.name
WHERE p.name ~ sqlc.arg(name_regex)::text
  AND (sqlc.arg(kind_filter)::text = '' OR UPPER(p.kind) = UPPER(sqlc.arg(kind_filter)::text))
ORDER BY p.repository ASC, p.manifest_path ASC, p.name ASC;

-- name: ListInternalRegistryPins :many
-- INTERNAL non-gitlink pins for GET /maintenance/api/pins (filtered in PostgreSQL).
SELECT ecosystem, name, version, repository, manifest_path
FROM mt_pin
WHERE UPPER(kind) = 'INTERNAL'
  AND LOWER(ecosystem) IN ('maven', 'npm', 'docker', 'go')
ORDER BY ecosystem ASC, name ASC, version ASC, repository ASC, manifest_path ASC;

-- name: ListAllGitlinkPins :many
SELECT id, repository, gitlink_path, sha, ecosystem, name, version, manifest_path
FROM mt_gitlink_pin
ORDER BY repository ASC, name ASC;

-- name: ListGitlinkPinsByRepository :many
SELECT * FROM mt_gitlink_pin
WHERE repository = $1
ORDER BY gitlink_path ASC, name ASC;

-- name: ListMainPinsByKind :many
SELECT id, repository, ecosystem, name, version, manifest_path, via, sha, kind
FROM mt_main_pin
WHERE UPPER(kind) = UPPER($1)
ORDER BY repository ASC, ecosystem ASC, name ASC;

-- name: ListExternalDockerImages :many
-- Union of EXTERNAL docker pins from mt_pin and mt_main_pin, deduplicated and ordered in PostgreSQL.
SELECT DISTINCT name, version
FROM (
    SELECT name, version
    FROM mt_pin
    WHERE UPPER(kind) = 'EXTERNAL' AND LOWER(ecosystem) = 'docker'
    UNION
    SELECT name, version
    FROM mt_main_pin
    WHERE UPPER(kind) = 'EXTERNAL' AND LOWER(ecosystem) = 'docker'
) images
WHERE name IS NOT NULL AND btrim(name) <> ''
  AND version IS NOT NULL AND btrim(version) <> ''
ORDER BY name ASC, version ASC;

-- name: ListKeptReleases :many
SELECT id, repository, version, sha, occurred_at, on_main
FROM mt_release
WHERE on_main = FALSE
   OR version = ANY(sqlc.arg(versions)::text[])
ORDER BY repository ASC, version ASC;

-- name: ListReleasePinsByReleaseIDs :many
SELECT id, release_id, ecosystem, name, version
FROM mt_release_pin
WHERE release_id = ANY(sqlc.arg(release_ids)::uuid[])
ORDER BY release_id ASC, ecosystem ASC, name ASC;

-- name: GetGitlinkTree :one
SELECT id, submodule, sha, pins, read_at
FROM mt_gitlink_tree
WHERE submodule = $1 AND sha = $2;

-- name: ListCarrierProducers :many
-- Newest non-contract mt_artifact per (ecosystem, name) -> canonical producing repository.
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
        repository,
        section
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
WHERE LOWER(COALESCE(n.section, '')) <> 'contracts'
  AND n.name NOT LIKE '%-golden-masters'
  AND NOT (LOWER(n.ecosystem) = 'maven' AND n.name LIKE 'eu.wohlben.qits:%-pacts-%')
ORDER BY n.ecosystem ASC, n.name ASC;

-- name: ListApplicationProducers :many
-- Newest docker mt_artifact per name -> canonical producing repository.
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
newest_docker AS (
    SELECT DISTINCT ON (name)
        name,
        repository
    FROM mt_artifact
    WHERE LOWER(ecosystem) = 'docker'
      AND name IS NOT NULL AND repository IS NOT NULL
    ORDER BY name, occurred_at DESC NULLS LAST, version DESC
)
SELECT
    n.name AS package_name,
    COALESCE(sm.canonical, n.repository)::text AS repository
FROM newest_docker n
LEFT JOIN spelling_map sm ON sm.spelling = n.repository
ORDER BY n.name ASC;

-- name: ListUndeployedReleases :many
-- The newest release of every command line tool or app whose releases carry nothing
-- but contracts and APKs: a person runs the tool from a clone of its main (qits-4840)
-- or installs the app from the APK store, which offers its newest release (qits-5010).
-- No deployment, pin or image names the version in use.
SELECT DISTINCT ON (r.name)
    r.name AS repository,
    rel.version
FROM mt_repository r
JOIN mt_release rel ON rel.repository = r.name
WHERE UPPER(COALESCE(r.archetype, '')) IN ('CLI', 'APP')
  AND NOT EXISTS (
      SELECT 1
      FROM mt_repository s
      JOIN mt_artifact a ON a.repository IN (s.name, s.catalog_id)
      WHERE (s.name = r.name OR (btrim(r.catalog_id) <> '' AND s.catalog_id = r.catalog_id))
        AND LOWER(COALESCE(a.section, '')) <> 'contracts'
        AND LOWER(a.ecosystem) <> 'apk'
        AND a.name NOT LIKE '%-golden-masters'
        AND NOT (LOWER(a.ecosystem) = 'maven' AND a.name LIKE 'eu.wohlben.qits:%-pacts-%')
  )
ORDER BY r.name ASC, rel.occurred_at DESC, rel.version DESC;

-- name: ListArtifactsOfReleasesByEcosystem :many
SELECT version, name
FROM mt_artifact
WHERE repository = ANY(sqlc.arg(spellings)::text[])
  AND version = ANY(sqlc.arg(versions)::text[])
  AND LOWER(ecosystem) = LOWER(sqlc.arg(ecosystem)::text)
  AND name IS NOT NULL
ORDER BY version ASC, name ASC;

-- name: ListArtifactsNamedWithSuffix :many
SELECT id, ecosystem, name, version, repository, occurred_at, sbom_status, sbom_error, ingested_at, section
FROM mt_artifact
WHERE LOWER(ecosystem) = LOWER(sqlc.arg(ecosystem)::text)
  AND name LIKE ('%' || sqlc.arg(suffix)::text)
ORDER BY name ASC, version ASC;

-- name: ListArtifactNamesContaining :many
SELECT DISTINCT name
FROM mt_artifact
WHERE LOWER(ecosystem) = LOWER(sqlc.arg(ecosystem)::text)
  AND position(sqlc.arg(substring)::text in name) > 0
ORDER BY name ASC;

-- name: ListReleasePactProviders :many
SELECT version, providers
FROM mt_release_pact_providers
WHERE repository = $1
ORDER BY version ASC;

-- name: UpsertReleasePactProviders :exec
INSERT INTO mt_release_pact_providers (id, repository, version, providers, read_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (repository, version) DO UPDATE SET
    providers = EXCLUDED.providers,
    read_at = EXCLUDED.read_at;

-- name: GetReportedVersions :one
SELECT image, versions, read_at
FROM mt_reported_versions
WHERE image = $1;

-- name: UpsertReportedVersions :exec
-- An answer read earlier never replaces a later one.
INSERT INTO mt_reported_versions (image, versions, read_at)
VALUES ($1, $2, $3)
ON CONFLICT (image) DO UPDATE SET
    versions = EXCLUDED.versions,
    read_at = EXCLUDED.read_at
WHERE mt_reported_versions.read_at <= EXCLUDED.read_at;
