-- PostgreSQL-native dependency graph, recursive downstream walk, dependents,
-- transitives via/behind, and derived dependent-summary queries (qits-4039).

-- name: RefreshDependencyEdges :exec
WITH repo_ranked AS (
    SELECT
        name,
        catalog_id,
        status,
        archetype,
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
    -- Map catalog_id -> winner name
    SELECT catalog_id AS spelling, live_name AS canonical
    FROM catalog_winners
    UNION ALL
    -- Map retired name -> live winner name when a live replacement exists
    SELECT r.name AS spelling, w.live_name AS canonical
    FROM mt_repository r
    JOIN catalog_winners w ON w.catalog_id = r.catalog_id
    WHERE UPPER(r.status) IN ('ABSENT', 'UNDECLARED', 'ARCHIVED')
      AND w.live_name <> r.name
      AND UPPER(w.winner_status) NOT IN ('ABSENT', 'UNDECLARED', 'ARCHIVED')
),
-- Every (upstream, ecosystem, name) coordinate published by any repository,
-- including the synthetic (gitlink, repo) coordinate for every known repo.
upstream_coords AS (
    SELECT DISTINCT
        COALESCE(sm.canonical, a.repository) AS upstream,
        LOWER(a.ecosystem) AS ecosystem,
        a.name AS coord_name
    FROM mt_artifact a
    LEFT JOIN spelling_map sm ON sm.spelling = a.repository
    WHERE a.repository IS NOT NULL
      AND btrim(a.repository) <> ''
      AND LOWER(a.ecosystem) <> 'gitlink'
    UNION
    SELECT DISTINCT
        COALESCE(sm.canonical, r.name) AS upstream,
        'gitlink' AS ecosystem,
        COALESCE(sm.canonical, r.name) AS coord_name
    FROM mt_repository r
    LEFT JOIN spelling_map sm ON sm.spelling = r.name
    WHERE btrim(r.name) <> ''
    UNION
    SELECT DISTINCT
        COALESCE(sm.canonical, p.name) AS upstream,
        'gitlink' AS ecosystem,
        COALESCE(sm.canonical, p.name) AS coord_name
    FROM mt_pin p
    LEFT JOIN spelling_map sm ON sm.spelling = p.name
    WHERE UPPER(p.kind) = 'INTERNAL'
      AND LOWER(p.ecosystem) = 'gitlink'
      AND btrim(p.name) <> ''
),
-- Declared edges: INTERNAL pins matching any upstream coordinate.
pin_edges AS (
    SELECT DISTINCT
        uc.upstream AS upstream_repository,
        COALESCE(sm.canonical, p.repository) AS downstream_repository,
        'pin'::varchar(16) AS source
    FROM upstream_coords uc
    JOIN mt_pin p
      ON LOWER(p.ecosystem) = uc.ecosystem
     AND p.name = uc.coord_name
    LEFT JOIN spelling_map sm ON sm.spelling = p.repository
    WHERE UPPER(p.kind) = 'INTERNAL'
      AND btrim(p.repository) <> ''
),
-- Evidence edges: what the newest version of each artifact contains, as far as SBOMs were
-- read. A library only an older version contained is no longer a dependency.
newest_artifacts AS (
    SELECT DISTINCT ON (a.ecosystem, a.name)
        a.id,
        a.repository
    FROM mt_artifact a
    WHERE UPPER(a.sbom_status) = 'INGESTED'
    ORDER BY a.ecosystem, a.name, a.occurred_at DESC NULLS LAST, a.version ASC
),
newest_dependents AS (
    SELECT DISTINCT
        LOWER(c.ecosystem) AS dep_ecosystem,
        c.name AS dep_name,
        COALESCE(sm.canonical, a.repository) AS consumer_repo
    FROM newest_artifacts a
    JOIN mt_artifact_component c ON c.artifact_id = a.id
    LEFT JOIN spelling_map sm ON sm.spelling = a.repository
    WHERE c.ecosystem IS NOT NULL
      AND c.name IS NOT NULL
      AND a.repository IS NOT NULL
      AND btrim(a.repository) <> ''
),
sbom_edges AS (
    SELECT DISTINCT
        uc.upstream AS upstream_repository,
        nd.consumer_repo AS downstream_repository,
        'sbom'::varchar(16) AS source
    FROM upstream_coords uc
    JOIN newest_dependents nd
      ON nd.dep_ecosystem = uc.ecosystem
     AND nd.dep_name = uc.coord_name
    WHERE uc.ecosystem <> 'gitlink'
),
all_edges AS (
    SELECT upstream_repository, downstream_repository, source FROM pin_edges
    UNION
    SELECT upstream_repository, downstream_repository, source FROM sbom_edges
),
filtered_edges AS (
    SELECT e.upstream_repository, e.downstream_repository, e.source
    FROM all_edges e
    -- A consumer the inventory does not hold was removed from the catalog.
    JOIN mt_repository r ON r.name = e.downstream_repository
    WHERE e.upstream_repository <> e.downstream_repository
      AND btrim(e.upstream_repository) <> ''
      AND btrim(e.downstream_repository) <> ''
      AND UPPER(r.status) NOT IN ('ABSENT', 'UNDECLARED', 'ARCHIVED')
      AND UPPER(COALESCE(r.archetype, '')) <> 'PROJECT'
),
deleted AS (
    DELETE FROM mt_dependency_edge d
    WHERE NOT EXISTS (
        SELECT 1 FROM filtered_edges f
        WHERE f.upstream_repository = d.upstream_repository
          AND f.downstream_repository = d.downstream_repository
          AND f.source = d.source
    )
)
INSERT INTO mt_dependency_edge (upstream_repository, downstream_repository, source)
SELECT upstream_repository, downstream_repository, source
FROM filtered_edges
ON CONFLICT (upstream_repository, downstream_repository, source) DO NOTHING;

-- name: ResolveCanonicalRepository :one
WITH repo_ranked AS (
    SELECT
        name,
        catalog_id,
        status,
        archetype,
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
resolved AS (
    SELECT COALESCE(
        (SELECT canonical FROM spelling_map WHERE spelling = sqlc.arg(spelling)::text LIMIT 1),
        sqlc.arg(spelling)::text
    ) AS canonical_name
)
SELECT
    res.canonical_name::text AS repository,
    r.catalog_id,
    r.archetype,
    r.status
FROM resolved res
LEFT JOIN mt_repository r ON r.name = res.canonical_name;

-- name: DownstreamClosure :many
-- A breadth-first walk, one row per level: the repositories reached for the first
-- time at that depth, and all seen so far. A repository is entered once, so a cycle
-- ends the walk and no depth bound is needed. max_rows bounds the work: once that
-- many are found, the level is finished (so the first max_rows are right) and the
-- walk stops.
WITH RECURSIVE walk(depth, level, seen) AS (
    SELECT 0, ARRAY[sqlc.arg(root)::text], ARRAY[sqlc.arg(root)::text]
    UNION ALL
    SELECT w.depth + 1, n.level, w.seen || n.level
    FROM walk w
    CROSS JOIN LATERAL (
        SELECT ARRAY_AGG(DISTINCT e.downstream_repository::text) AS level
        FROM mt_dependency_edge e
        WHERE e.upstream_repository = ANY(w.level)
          AND e.downstream_repository <> ALL(w.seen)
    ) n
    WHERE n.level IS NOT NULL
      AND cardinality(w.seen) - 1 < sqlc.arg(max_rows)::integer
),
aggregated AS (
    SELECT
        e.downstream_repository AS repository,
        w.depth,
        ARRAY_AGG(DISTINCT e.upstream_repository::text ORDER BY e.upstream_repository::text)::text[] AS via
    FROM walk w
    JOIN walk p ON p.depth = w.depth - 1
    JOIN mt_dependency_edge e
      ON e.downstream_repository = ANY(w.level)
     AND e.upstream_repository = ANY(p.level)
    GROUP BY e.downstream_repository, w.depth
)
SELECT
    a.repository::text AS repository,
    r.status AS repository_status,
    r.archetype,
    a.depth::integer AS depth,
    a.via
FROM aggregated a
LEFT JOIN mt_repository r ON r.name = a.repository
ORDER BY a.depth ASC, a.repository::text ASC
LIMIT sqlc.arg(max_rows)::integer;

-- name: ArtifactDependentsNewest :many
-- Who contains the coordinate now: live repositories only, each artifact by its newest version
-- whose SBOM was read. ArtifactDependentsAll keeps the history.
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
    SELECT DISTINCT ON (a.ecosystem, a.name)
        a.id,
        a.ecosystem,
        a.name,
        a.version,
        a.repository,
        a.occurred_at,
        a.sbom_status
    FROM mt_artifact a
    WHERE UPPER(a.sbom_status) = 'INGESTED'
    ORDER BY a.ecosystem, a.name, a.occurred_at DESC NULLS LAST, a.version ASC
)
SELECT DISTINCT ON (n.ecosystem || ' ' || n.name)
    n.ecosystem,
    n.name,
    n.version,
    r.name AS repository,
    c.version AS embedded_version,
    c.direct,
    n.occurred_at,
    n.sbom_status
FROM newest n
JOIN mt_artifact_component c ON c.artifact_id = n.id
LEFT JOIN spelling_map sm ON sm.spelling = n.repository
JOIN mt_repository r ON r.name = COALESCE(sm.canonical, n.repository)
WHERE LOWER(c.ecosystem) = LOWER(sqlc.arg(ecosystem)::text)
  AND c.name = sqlc.arg(name)::text
  AND UPPER(r.status) NOT IN ('ABSENT', 'UNDECLARED', 'ARCHIVED')
-- One row per artifact, also when its SBOM lists the coordinate more than once.
ORDER BY (n.ecosystem || ' ' || n.name) ASC, c.direct DESC, c.version ASC;

-- name: ArtifactDependentsAll :many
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
    a.ecosystem,
    a.name,
    a.version,
    COALESCE(sm.canonical, a.repository, '')::text AS repository,
    c.version AS embedded_version,
    c.direct,
    a.occurred_at,
    a.sbom_status
FROM mt_artifact_component c
JOIN mt_artifact a ON a.id = c.artifact_id
LEFT JOIN spelling_map sm ON sm.spelling = a.repository
WHERE LOWER(c.ecosystem) = LOWER(sqlc.arg(ecosystem)::text)
  AND c.name = sqlc.arg(name)::text
ORDER BY (a.ecosystem || ' ' || a.name) ASC, a.occurred_at DESC NULLS LAST, a.version ASC;

-- name: ArtifactTransitivesForRepository :many
WITH RECURSIVE repo_ranked AS (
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
repo_spellings AS (
    SELECT sqlc.arg(repository)::text AS spelling
    UNION
    SELECT r.catalog_id AS spelling
    FROM mt_repository r
    WHERE r.name = sqlc.arg(repository)::text
      AND r.catalog_id IS NOT NULL AND btrim(r.catalog_id) <> ''
    UNION
    SELECT r2.name AS spelling
    FROM mt_repository r
    JOIN mt_repository r2 ON r2.catalog_id = r.catalog_id
    WHERE r.name = sqlc.arg(repository)::text
      AND r.catalog_id IS NOT NULL AND btrim(r.catalog_id) <> ''
      AND UPPER(r2.status) IN ('ABSENT', 'UNDECLARED', 'ARCHIVED')
),
newest_ingested_artifacts AS (
    SELECT DISTINCT ON (a.ecosystem, a.name)
        a.id,
        a.ecosystem,
        a.name
    FROM mt_artifact a
    JOIN repo_spellings rs ON rs.spelling = a.repository
    WHERE UPPER(a.sbom_status) = 'INGESTED'
    ORDER BY a.ecosystem, a.name, a.occurred_at DESC NULLS LAST, a.version ASC
),
-- Walk forward from every direct component in each ingested artifact, tracking cycles.
via_walk(artifact_id, component_id, direct_name, depth) AS (
    SELECT
        e.artifact_id,
        e.child_component_id,
        dc.name::text,
        1
    FROM newest_ingested_artifacts na
    JOIN mt_artifact_component dc ON dc.artifact_id = na.id AND dc.direct = true
    JOIN mt_artifact_edge e ON e.artifact_id = na.id AND e.parent_component_id = dc.id
    WHERE e.child_component_id <> dc.id
    UNION
    SELECT
        vw.artifact_id,
        e.child_component_id,
        vw.direct_name,
        vw.depth + 1
    FROM via_walk vw
    JOIN mt_artifact_edge e
      ON e.artifact_id = vw.artifact_id
     AND e.parent_component_id = vw.component_id
    WHERE vw.depth < 32
),
via_best AS (
    SELECT
        artifact_id,
        component_id,
        MIN(direct_name)::text AS via_name
    FROM via_walk
    GROUP BY artifact_id, component_id
),
root_children AS (
    SELECT DISTINCT e.artifact_id, e.child_component_id
    FROM newest_ingested_artifacts na
    JOIN mt_artifact_edge e ON e.artifact_id = na.id
    WHERE e.parent_component_id IS NULL
),
pinned_keys AS (
    SELECT DISTINCT LOWER(ecosystem) AS ecosystem, name
    FROM mt_pin
    WHERE repository = sqlc.arg(repository)::text
),
raw_transitives AS (
    SELECT DISTINCT ON (c.ecosystem, c.name, c.version)
        c.ecosystem,
        c.name,
        c.version,
        COALESCE(CASE WHEN rc.child_component_id IS NOT NULL THEN NULL ELSE vb.via_name END, '')::text AS via,
        COALESCE(mt_version_newer(c.ecosystem, c.version, l.latest), false)::boolean AS behind
    FROM newest_ingested_artifacts na
    JOIN mt_artifact_component c ON c.artifact_id = na.id AND c.direct = false
    LEFT JOIN root_children rc ON rc.artifact_id = na.id AND rc.child_component_id = c.id
    LEFT JOIN via_best vb ON vb.artifact_id = na.id AND vb.component_id = c.id
    LEFT JOIN mt_latest l ON LOWER(l.ecosystem) = LOWER(c.ecosystem) AND l.name = c.name
    LEFT JOIN pinned_keys pk ON pk.ecosystem = LOWER(c.ecosystem) AND pk.name = c.name
    WHERE pk.name IS NULL
    ORDER BY c.ecosystem, c.name, c.version, na.ecosystem, na.name
)
SELECT
    ecosystem,
    name,
    version,
    via,
    behind
FROM raw_transitives
ORDER BY name ASC NULLS LAST, version ASC NULLS LAST;

-- name: RefreshArtifactDependentSummary :exec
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
newest_artifacts AS (
    SELECT DISTINCT ON (a.ecosystem, a.name)
        a.ecosystem,
        a.name
    FROM mt_artifact a
    ORDER BY a.ecosystem, a.name, a.occurred_at DESC NULLS LAST, a.version ASC
),
newest_read AS (
    SELECT DISTINCT ON (a.ecosystem, a.name)
        a.id,
        a.repository
    FROM mt_artifact a
    WHERE UPPER(a.sbom_status) = 'INGESTED'
    ORDER BY a.ecosystem, a.name, a.occurred_at DESC NULLS LAST, a.version ASC
),
-- The same dependents as ArtifactDependentsNewest, for every coordinate.
newest_deps AS (
    SELECT DISTINCT ON (a.id, LOWER(c.ecosystem), c.name)
        LOWER(c.ecosystem) AS target_ecosystem,
        c.name AS target_name,
        c.version AS embedded_version
    FROM newest_read a
    JOIN mt_artifact_component c ON c.artifact_id = a.id
    LEFT JOIN spelling_map sm ON sm.spelling = a.repository
    JOIN mt_repository r ON r.name = COALESCE(sm.canonical, a.repository)
    WHERE c.ecosystem IS NOT NULL AND c.name IS NOT NULL
      AND UPPER(r.status) NOT IN ('ABSENT', 'UNDECLARED', 'ARCHIVED')
    ORDER BY a.id, LOWER(c.ecosystem), c.name, c.direct DESC, c.version ASC
),
computed AS (
    SELECT
        na.ecosystem,
        na.name,
        COUNT(nd.target_name)::integer AS dependent_count,
        COUNT(*) FILTER (
            WHERE nd.target_name IS NOT NULL
              AND mt_version_newer(na.ecosystem, nd.embedded_version, l.latest)
        )::integer AS behind_count
    FROM newest_artifacts na
    LEFT JOIN mt_latest l ON LOWER(l.ecosystem) = LOWER(na.ecosystem) AND l.name = na.name
    LEFT JOIN newest_deps nd
      ON nd.target_ecosystem = LOWER(na.ecosystem)
     AND nd.target_name = na.name
    GROUP BY na.ecosystem, na.name
),
pruned AS (
    DELETE FROM mt_artifact_dependent_summary s
    WHERE NOT EXISTS (
        SELECT 1 FROM computed c
        WHERE c.ecosystem = s.ecosystem AND c.name = s.name
    )
)
INSERT INTO mt_artifact_dependent_summary (ecosystem, name, dependent_count, behind_count, refreshed_at)
SELECT ecosystem, name, dependent_count, behind_count, now()
FROM computed
ON CONFLICT (ecosystem, name) DO UPDATE
SET dependent_count = EXCLUDED.dependent_count,
    behind_count = EXCLUDED.behind_count,
    refreshed_at = EXCLUDED.refreshed_at;

-- name: ListArtifactsWithSummary :many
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
newest_artifacts AS (
    SELECT DISTINCT ON (a.ecosystem, a.name)
        a.ecosystem,
        a.name,
        a.version,
        COALESCE(sm.canonical, a.repository, '')::text AS repository,
        a.occurred_at,
        a.sbom_status
    FROM mt_artifact a
    LEFT JOIN spelling_map sm ON sm.spelling = a.repository
    ORDER BY a.ecosystem, a.name, a.occurred_at DESC NULLS LAST, a.version ASC
)
SELECT
    na.ecosystem,
    na.name,
    na.repository,
    l.latest,
    na.version AS latest_released_version,
    na.occurred_at,
    na.sbom_status,
    COALESCE(s.dependent_count, 0)::integer AS dependent_count,
    COALESCE(s.behind_count, 0)::integer AS behind_count
FROM newest_artifacts na
LEFT JOIN mt_latest l ON LOWER(l.ecosystem) = LOWER(na.ecosystem) AND l.name = na.name
LEFT JOIN mt_artifact_dependent_summary s ON s.ecosystem = na.ecosystem AND s.name = na.name
ORDER BY na.name ASC, na.ecosystem ASC;

-- name: RepositoryNewestArtifacts :many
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
target AS (
    SELECT COALESCE(
        (SELECT canonical FROM spelling_map WHERE spelling = sqlc.arg(repository)::text LIMIT 1),
        sqlc.arg(repository)::text
    ) AS canonical_name
),
target_spellings AS (
    SELECT canonical_name AS spelling FROM target
    UNION
    SELECT r.catalog_id AS spelling
    FROM mt_repository r, target t
    WHERE r.name = t.canonical_name
      AND r.catalog_id IS NOT NULL AND btrim(r.catalog_id) <> ''
    UNION
    SELECT r2.name AS spelling
    FROM mt_repository r
    JOIN mt_repository r2 ON r2.catalog_id = r.catalog_id
    JOIN target t ON r.name = t.canonical_name
    WHERE r.catalog_id IS NOT NULL AND btrim(r.catalog_id) <> ''
      AND UPPER(r2.status) IN ('ABSENT', 'UNDECLARED', 'ARCHIVED')
),
newest AS (
    SELECT DISTINCT ON (a.ecosystem, a.name)
        a.ecosystem,
        a.name,
        a.occurred_at
    FROM mt_artifact a
    JOIN target_spellings ts ON ts.spelling = a.repository
    WHERE LOWER(a.ecosystem) IN ('maven', 'npm', 'docker', 'gitlink', 'go')
    ORDER BY a.ecosystem, a.name, a.occurred_at DESC NULLS LAST, a.version ASC
)
SELECT
    n.ecosystem,
    n.name,
    l.latest
FROM newest n
LEFT JOIN mt_latest l ON LOWER(l.ecosystem) = LOWER(n.ecosystem) AND l.name = n.name
ORDER BY n.ecosystem ASC, n.name ASC;

-- name: ArchiveBlockersForRepository :many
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
target AS (
    SELECT COALESCE(
        (SELECT canonical FROM spelling_map WHERE spelling = sqlc.arg(spelling)::text LIMIT 1),
        sqlc.arg(spelling)::text
    ) AS canonical_name
),
target_spellings AS (
    SELECT canonical_name AS spelling FROM target
    UNION
    SELECT r.catalog_id AS spelling
    FROM mt_repository r, target t
    WHERE r.name = t.canonical_name
      AND r.catalog_id IS NOT NULL AND btrim(r.catalog_id) <> ''
    UNION
    SELECT r2.name AS spelling
    FROM mt_repository r
    JOIN mt_repository r2 ON r2.catalog_id = r.catalog_id
    JOIN target t ON r.name = t.canonical_name
    WHERE r.catalog_id IS NOT NULL AND btrim(r.catalog_id) <> ''
      AND UPPER(r2.status) IN ('ABSENT', 'UNDECLARED', 'ARCHIVED')
),
latest_publisher AS (
    SELECT DISTINCT ON (LOWER(a.ecosystem), a.name)
        LOWER(a.ecosystem)::text AS ecosystem,
        a.name::text AS name,
        COALESCE(sm.canonical, a.repository)::text AS owner_repo
    FROM mt_artifact a
    LEFT JOIN spelling_map sm ON sm.spelling = a.repository
    WHERE a.repository IS NOT NULL
      AND btrim(a.repository) <> ''
      AND LOWER(a.ecosystem) IN ('maven', 'npm', 'docker', 'go')
    ORDER BY LOWER(a.ecosystem), a.name, a.occurred_at DESC NULLS LAST, a.id DESC
),
published_coords AS (
    SELECT 'gitlink'::text AS ecosystem, canonical_name::text AS name, true AS current_owner FROM target
    UNION
    SELECT DISTINCT
        LOWER(a.ecosystem)::text AS ecosystem,
        a.name::text AS name,
        COALESCE(lp.owner_repo = t.canonical_name, false) AS current_owner
    FROM mt_artifact a
    JOIN target_spellings ts ON ts.spelling = a.repository
    CROSS JOIN target t
    LEFT JOIN latest_publisher lp
      ON lp.ecosystem = LOWER(a.ecosystem)
     AND lp.name = a.name
    WHERE LOWER(a.ecosystem) IN ('maven', 'npm', 'docker', 'go')
),
pact_blockers AS (
    SELECT DISTINCT
        COALESCE(sm.canonical, pe.consumer_repository)::text AS repo
    FROM mt_pact_edge pe
    JOIN target t ON pe.provider_repository = t.canonical_name
    LEFT JOIN spelling_map sm ON sm.spelling = pe.consumer_repository
    -- qits-4195: a provider name another live repository serves
    -- (contracts.provider / contracts.former-providers) is not the target's to keep.
    WHERE NOT EXISTS (
        SELECT 1
        FROM mt_provider_claim pc
        JOIN mt_repository cr ON cr.name = pc.repository
        LEFT JOIN spelling_map csm ON csm.spelling = pc.repository
        WHERE pc.provider_name = pe.provider_repository
          AND COALESCE(csm.canonical, pc.repository) <> t.canonical_name
          AND UPPER(cr.status) NOT IN ('ABSENT', 'UNDECLARED', 'ARCHIVED')
    )
),
pin_blockers AS (
    SELECT DISTINCT
        COALESCE(sm.canonical, p.repository)::text AS repo,
        p.name::text AS pin_name
    FROM mt_pin p
    JOIN published_coords pc
      ON LOWER(p.ecosystem) = pc.ecosystem
     AND p.name = pc.name
    LEFT JOIN spelling_map sm ON sm.spelling = p.repository
    WHERE UPPER(p.kind) = 'INTERNAL'
      AND (
          pc.current_owner
          OR EXISTS (
              SELECT 1
              FROM mt_artifact a2
              JOIN target_spellings ts2 ON ts2.spelling = a2.repository
              WHERE LOWER(a2.ecosystem) = LOWER(p.ecosystem)
                AND a2.name = p.name
                AND (
                    a2.version = p.version
                    OR (LOWER(p.ecosystem) = 'go' AND mt_go_spelling(a2.version) = mt_go_spelling(p.version))
                )
          )
      )
),
combined AS (
    SELECT repo, true AS is_pact, NULL::text AS pin_name FROM pact_blockers
    UNION ALL
    SELECT repo, false AS is_pact, pin_name FROM pin_blockers
),
live_filtered AS (
    SELECT c.repo, c.is_pact, c.pin_name
    FROM combined c
    JOIN target t ON c.repo <> t.canonical_name
    LEFT JOIN mt_repository r ON r.name = c.repo
    WHERE btrim(c.repo) <> ''
      AND (r.name IS NULL OR (
            UPPER(r.status) NOT IN ('ABSENT', 'UNDECLARED', 'ARCHIVED')
        AND UPPER(COALESCE(r.archetype, '')) <> 'PROJECT'
      ))
)
SELECT
    repo::text AS repository,
    BOOL_OR(is_pact)::boolean AS pacts,
    COALESCE(ARRAY_AGG(DISTINCT pin_name ORDER BY pin_name) FILTER (WHERE pin_name IS NOT NULL), ARRAY[]::text[])::text[] AS pins
FROM live_filtered
GROUP BY repo
ORDER BY repo ASC;
