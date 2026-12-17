-- Consolidated initial schema for qits-maintenance-goservice (qits-4039).
-- Carries the 25 operational tables from qits-maintenance-service (V1..V40),
-- plus PostgreSQL-native dependency graph tables and version comparison functions
-- so downstream, dependents, behind, via, and derived summaries are answered
-- in PostgreSQL rather than in process memory.

create table mt_repository (
    name varchar(255) not null,
    project varchar(255),
    catalog_id varchar(64),
    archetype text,
    main_branch varchar(255),
    last_scan_at timestamptz,
    head_sha varchar(64),
    status varchar(32) not null,
    message text,
    reoffer_owed_at timestamptz,
    dependency_bumps boolean not null default true,
    dependency_bumps_reason varchar(16),
    owed_since timestamptz,
    primary key (name)
);

create index idx_mt_repository_catalog_id on mt_repository (catalog_id);
create index idx_mt_repository_project on mt_repository (project);

create table mt_pin (
    id uuid not null,
    repository varchar(255) not null,
    manifest_path varchar(1024) not null,
    ecosystem varchar(32) not null,
    name varchar(512) not null,
    version varchar(255) not null,
    range varchar(255),
    kind varchar(32) not null,
    location varchar(512) not null,
    primary key (id)
);

create index idx_mt_pin_repository on mt_pin (repository);
create index idx_mt_pin_name on mt_pin (ecosystem, name);
create index idx_mt_pin_kind_coord on mt_pin (kind, ecosystem, name);

create table mt_latest (
    id uuid not null,
    ecosystem varchar(32) not null,
    name varchar(512) not null,
    latest varchar(255),
    checked_at timestamptz not null,
    source_url text,
    error text,
    primary key (id)
);

create unique index uq_mt_latest_name on mt_latest (ecosystem, name);

create table mt_group (
    id uuid not null,
    repository varchar(255) not null,
    name varchar(255) not null,
    ordinal integer not null,
    patterns text not null,
    source varchar(32) not null,
    kind varchar(32),
    primary key (id)
);

create unique index uq_mt_group_repository_name on mt_group (repository, name);

create table mt_scan (
    id uuid not null,
    scope varchar(32) not null,
    repository varchar(255),
    trigger varchar(32) not null,
    status varchar(32) not null,
    started_at timestamptz not null,
    finished_at timestamptz,
    message text,
    primary key (id)
);

create index idx_mt_scan_started_at on mt_scan (started_at desc);

create table mt_branch (
    id uuid not null,
    repository varchar(255) not null,
    group_name varchar(255) not null,
    branch varchar(512) not null,
    state varchar(32) not null,
    head_sha varchar(64),
    updated_at timestamptz not null,
    primary key (id)
);

create unique index uq_mt_branch_repository_group on mt_branch (repository, group_name);

create table mt_bump (
    id uuid not null,
    repository varchar(255) not null,
    group_name varchar(255) not null,
    branch varchar(512) not null,
    environment varchar(64) not null,
    trigger varchar(32) not null,
    mode varchar(16) not null default 'GROUP',
    ci_event_id varchar(255),
    ci_run_id text,
    ci_run_status varchar(32),
    status varchar(32) not null,
    changes text,
    started_at timestamptz not null,
    finished_at timestamptz,
    message text,
    release_request_id varchar(255),
    release_request_qualified_id varchar(255),
    release_state varchar(32),
    release_detail text,
    release_state_at timestamptz,
    result_sha varchar(64),
    work_item varchar(64),
    automation_kind varchar(64),
    fold_sha varchar(64),
    previous_fold_sha varchar(64),
    fold_ref varchar(255),
    automation_only boolean,
    automation_extras text,
    base_ref varchar(255),
    replace_head varchar(64),
    failed_step_index integer,
    failed_step_image text,
    failed_step_exit integer,
    failure_excerpt text,
    dispatch_attempts integer,
    dispatch_retry_at timestamptz,
    changelog_pending_since timestamptz,
    primary key (id)
);

create index idx_mt_bump_repository_started_at on mt_bump (repository, started_at desc);
create index idx_mt_bump_status on mt_bump (status);
create index idx_mt_bump_release_owed on mt_bump (status) where release_request_id is null;
create index idx_mt_bump_automation_request on mt_bump (release_request_id, automation_kind, started_at)
    where automation_kind is not null;
create index idx_mt_bump_result_sha on mt_bump (result_sha);

create table mt_bump_dependency (
    id uuid primary key,
    bump_id uuid not null references mt_bump (id) on delete cascade,
    position integer not null,
    ecosystem varchar(32) not null,
    manifest_path varchar(512) not null,
    name varchar(512) not null,
    from_version varchar(255),
    to_version varchar(255) not null,
    upstream_repository varchar(255),
    versions text not null default '[]',
    unique (bump_id, position)
);

create index idx_mt_bump_dependency_bump on mt_bump_dependency (bump_id);

create table mt_artifact (
    id uuid not null,
    ecosystem varchar(32) not null,
    name varchar(512) not null,
    version varchar(255) not null,
    repository varchar(255),
    project_id varchar(64),
    section varchar(16),
    run_id uuid,
    occurred_at timestamptz not null,
    sbom_status varchar(32) not null,
    sbom_error text,
    ingested_at timestamptz,
    primary key (id)
);

create unique index uq_mt_artifact_identity on mt_artifact (ecosystem, name, version);
create index idx_mt_artifact_name on mt_artifact (ecosystem, name, occurred_at desc);
create index idx_mt_artifact_status on mt_artifact (sbom_status);
create index idx_mt_artifact_repository on mt_artifact (repository, ecosystem, name, occurred_at desc);

create table mt_artifact_component (
    id uuid not null,
    artifact_id uuid not null references mt_artifact (id) on delete cascade,
    bom_ref varchar(1024),
    purl varchar(1024),
    ecosystem varchar(32),
    name varchar(512),
    version varchar(255),
    direct boolean not null,
    primary key (id)
);

create index idx_mt_artifact_component_name on mt_artifact_component (ecosystem, name);
create index idx_mt_artifact_component_artifact on mt_artifact_component (artifact_id);

create table mt_artifact_edge (
    id uuid not null,
    artifact_id uuid not null references mt_artifact (id) on delete cascade,
    parent_component_id uuid,
    child_component_id uuid not null,
    primary key (id)
);

create index idx_mt_artifact_edge_artifact on mt_artifact_edge (artifact_id);
create index idx_mt_artifact_edge_parent on mt_artifact_edge (artifact_id, parent_component_id);

create table mt_release (
    id uuid not null,
    repository varchar(255) not null,
    version varchar(255) not null,
    sha varchar(64) not null,
    occurred_at timestamptz not null,
    on_main boolean not null default false,
    primary key (id)
);

create unique index uq_mt_release_identity on mt_release (repository, version);
create index idx_mt_release_repository on mt_release (repository);

create table mt_release_pin (
    id uuid not null,
    release_id uuid not null,
    ecosystem varchar(32) not null,
    name varchar(512) not null,
    version varchar(255),
    primary key (id)
);

create index idx_mt_release_pin_name on mt_release_pin (ecosystem, name);
create index idx_mt_release_pin_release on mt_release_pin (release_id);

create table mt_sbom_check_run (
    id uuid primary key,
    ran_at timestamptz not null,
    filed boolean not null,
    report text not null
);

create index idx_mt_sbom_check_run_ran_at on mt_sbom_check_run (ran_at desc);

create table mt_sbom_ticket (
    id uuid primary key,
    project_id varchar(64) not null,
    ecosystem varchar(32) not null,
    name varchar(512) not null,
    ticket_id uuid not null,
    ticket_slug varchar(64),
    opened_at timestamptz not null,
    closed_at timestamptz,
    unique (project_id, ecosystem, name)
);

create table mt_sbom_ticket_version (
    ticket_row uuid not null references mt_sbom_ticket (id),
    version varchar(255) not null,
    reason varchar(16) not null,
    reported_at timestamptz not null,
    primary key (ticket_row, version)
);

create table mt_gitlink_tree (
    id uuid not null,
    submodule varchar(255) not null,
    sha varchar(64) not null,
    pins text not null,
    read_at timestamptz not null,
    primary key (id)
);

create unique index uq_mt_gitlink_tree on mt_gitlink_tree (submodule, sha);

create table mt_gitlink_pin (
    id uuid not null,
    repository varchar(255) not null,
    gitlink_path varchar(1024) not null,
    submodule varchar(255) not null,
    sha varchar(64) not null,
    ecosystem varchar(32) not null,
    name varchar(512) not null,
    version varchar(255) not null,
    manifest_path varchar(1024) not null,
    primary key (id)
);

create index idx_mt_gitlink_pin_repository on mt_gitlink_pin (repository);

create table mt_release_request (
    request_id varchar(64) primary key,
    repository varchar(255) not null,
    opened boolean not null default false,
    purpose varchar(32),
    branch varchar(255),
    changes text,
    opened_at timestamptz,
    upstream_restarts integer not null default 0,
    upstream_restarted_at timestamptz,
    withdrawn_at timestamptz,
    withdrawn_reason text,
    updated_at timestamptz not null
);

create index idx_mt_release_request_repository on mt_release_request (repository, opened_at);

create table mt_main_pin (
    id uuid not null,
    repository varchar(255) not null,
    sha varchar(64) not null,
    ecosystem varchar(32) not null,
    name varchar(512) not null,
    version varchar(255) not null,
    manifest_path varchar(1024) not null,
    via varchar(1024),
    kind varchar(32) not null,
    primary key (id)
);

create index idx_mt_main_pin_repository on mt_main_pin (repository);

create table mt_finalized_release (
    id uuid not null,
    repository varchar(255) not null,
    version varchar(255) not null,
    finalized_at timestamptz not null,
    primary key (id)
);

create unique index uq_mt_finalized_release on mt_finalized_release (repository, version);

create table mt_published_artifact (
    id uuid not null,
    repository varchar(255) not null,
    ecosystem varchar(32) not null,
    name varchar(512) not null,
    version varchar(255) not null,
    published_at timestamptz not null,
    adopted_at timestamptz,
    primary key (id)
);

create unique index uq_mt_published_artifact on mt_published_artifact (repository, ecosystem, name, version);
create index idx_mt_published_artifact_name on mt_published_artifact (ecosystem, name);

create table mt_pact_edge (
    id uuid not null,
    consumer_repository varchar(255) not null,
    provider_repository varchar(255) not null,
    primary key (id)
);

create unique index uq_mt_pact_edge on mt_pact_edge (consumer_repository, provider_repository);
create index idx_mt_pact_edge_provider on mt_pact_edge (provider_repository);

create table mt_release_pact_providers (
    id uuid not null,
    repository varchar(255) not null,
    version varchar(255) not null,
    providers text not null,
    read_at timestamptz not null,
    primary key (id)
);

create unique index uq_mt_release_pact_providers on mt_release_pact_providers (repository, version);

-- Derived answers kept in PostgreSQL rather than in-process maps (qits-4039).

create table mt_latest_adoption (
    project varchar(255) not null,
    answer text not null,
    computed_at timestamptz not null,
    inputs_generation bigint not null default 0,
    primary key (project)
);

-- Monotonic write counter for adoption inputs, stored in PostgreSQL so staleness survives restarts.
create table mt_adoption_generation (
    id smallint primary key check (id = 1),
    generation bigint not null default 0
);

insert into mt_adoption_generation (id, generation) values (1, 0);

-- Stored repository-to-consumer edges (declared INTERNAL pins + newest SBOM evidence),
-- refreshed on scan, SBOM ingest, artifact release, and repository lifecycle changes.
-- Read by WITH RECURSIVE downstream queries without loading mt_pin or SBOM edges into Go memory.
create table mt_dependency_edge (
    upstream_repository varchar(255) not null,
    downstream_repository varchar(255) not null,
    source varchar(16) not null,
    primary key (upstream_repository, downstream_repository, source)
);

create index idx_mt_dependency_edge_downstream on mt_dependency_edge (downstream_repository);

-- Stored dependent_count and behind_count per released (ecosystem, name),
-- refreshed on SBOM ingest, artifact record, and mt_latest updates.
create table mt_artifact_dependent_summary (
    ecosystem varchar(32) not null,
    name varchar(512) not null,
    dependent_count integer not null default 0,
    behind_count integer not null default 0,
    refreshed_at timestamptz not null,
    primary key (ecosystem, name)
);

-- ---------------------------------------------------------------------------
-- PostgreSQL version ordering functions (matching VersionOrder / SemVer / Calver)
-- so behind verdicts and behind_count are computed in PostgreSQL.
-- ---------------------------------------------------------------------------

create or replace function mt_go_spelling(v text) returns text
language plpgsql immutable strict parallel safe as $$
declare
    trimmed text := btrim(v);
    m text[];
    md integer;
    mo integer;
    dy integer;
    tm text;
begin
    m := regexp_match(trimmed, '^([0-9]{4})\.([0-9]{1,4})\.([0-9]+)$');
    if m is null then
        return trimmed;
    end if;
    md := m[2]::integer;
    mo := md / 100;
    dy := md % 100;
    if mo < 1 or mo > 12 or dy < 1 or dy > 31 then
        return trimmed;
    end if;
    tm := ltrim(m[3], '0');
    if tm = '' then
        tm := '0';
    end if;
    return 'v0.' || m[1] || lpad(mo::text, 2, '0') || lpad(dy::text, 2, '0') || '.' || tm;
end;
$$;

create or replace function mt_semver_compare(a text, b text) returns integer
language plpgsql immutable strict parallel safe as $$
declare
    re constant text := '^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-((?:0|[1-9][0-9]*|[0-9]*[a-zA-Z-][0-9a-zA-Z-]*)(?:\.(?:0|[1-9][0-9]*|[0-9]*[a-zA-Z-][0-9a-zA-Z-]*))*))?(?:\+[0-9a-zA-Z-]+(?:\.[0-9a-zA-Z-]+)*)?$';
    ma text[] := regexp_match(btrim(a), re);
    mb text[] := regexp_match(btrim(b), re);
    pa text[];
    pb text[];
    i integer;
    la text;
    lb text;
    na boolean;
    nb boolean;
    cmp integer;
begin
    if ma is null and mb is null then
        if lower(btrim(a)) < lower(btrim(b)) then return -1;
        elsif lower(btrim(a)) > lower(btrim(b)) then return 1;
        else return 0;
        end if;
    end if;
    if ma is null then return -1; end if;
    if mb is null then return 1; end if;

    for i in 1..3 loop
        if ma[i]::numeric < mb[i]::numeric then return -1;
        elsif ma[i]::numeric > mb[i]::numeric then return 1;
        end if;
    end loop;

    if ma[4] is null and mb[4] is null then return 0; end if;
    if ma[4] is null then return 1; end if;
    if mb[4] is null then return -1; end if;

    pa := string_to_array(ma[4], '.');
    pb := string_to_array(mb[4], '.');
    for i in 1..least(array_length(pa, 1), array_length(pb, 1)) loop
        la := pa[i];
        lb := pb[i];
        na := la ~ '^[0-9]+$';
        nb := lb ~ '^[0-9]+$';
        if na and nb then
            if la::numeric < lb::numeric then return -1;
            elsif la::numeric > lb::numeric then return 1;
            end if;
        elsif na then
            return -1;
        elsif nb then
            return 1;
        else
            if la < lb then return -1;
            elsif la > lb then return 1;
            end if;
        end if;
    end loop;

    cmp := array_length(pa, 1) - array_length(pb, 1);
    if cmp < 0 then return -1;
    elsif cmp > 0 then return 1;
    else return 0;
    end if;
end;
$$;

create or replace function mt_maven_qualifier_rank(q text) returns integer
language sql immutable strict parallel safe as $$
    select case lower(q)
        when 'alpha' then 0
        when 'a' then 0
        when 'beta' then 1
        when 'b' then 1
        when 'milestone' then 2
        when 'm' then 2
        when 'rc' then 3
        when 'cr' then 3
        when 'snapshot' then 4
        when '' then 5
        when 'ga' then 5
        when 'final' then 5
        when 'release' then 5
        when 'sp' then 6
        else 7
    end;
$$;

-- Maven ComparableVersion order (handles leading v, dot/hyphen numeric segments, and qualifiers).
create or replace function mt_maven_compare(a text, b text) returns integer
language plpgsql immutable strict parallel safe as $$
declare
    na text := regexp_replace(btrim(a), '^[vV]([0-9])', '\1');
    nb text := regexp_replace(btrim(b), '^[vV]([0-9])', '\1');
    ta text[];
    tb text[];
    len integer;
    i integer;
    sa text;
    sb text;
    isa_num boolean;
    isb_num boolean;
    ra integer;
    rb integer;
begin
    if na = nb then
        return 0;
    end if;
    -- Split into numeric and non-numeric tokens on separators and digit/letter transitions.
    ta := array(
        select m[1]
        from regexp_matches(lower(na), '([0-9]+|[a-z]+)', 'g') as m
    );
    tb := array(
        select m[1]
        from regexp_matches(lower(nb), '([0-9]+|[a-z]+)', 'g') as m
    );
    len := greatest(coalesce(array_length(ta, 1), 0), coalesce(array_length(tb, 1), 0));
    for i in 1..len loop
        sa := coalesce(ta[i], '');
        sb := coalesce(tb[i], '');
        if sa = sb then
            continue;
        end if;
        isa_num := sa ~ '^[0-9]+$';
        isb_num := sb ~ '^[0-9]+$';
        if sa = '' then
            if isb_num then
                if sb::numeric = 0 then continue; else return -1; end if;
            else
                rb := mt_maven_qualifier_rank(sb);
                if rb < 5 then return 1;
                elsif rb = 5 then continue;
                else return -1;
                end if;
            end if;
        elsif sb = '' then
            if isa_num then
                if sa::numeric = 0 then continue; else return 1; end if;
            else
                ra := mt_maven_qualifier_rank(sa);
                if ra < 5 then return -1;
                elsif ra = 5 then continue;
                else return 1;
                end if;
            end if;
        elsif isa_num and isb_num then
            if sa::numeric < sb::numeric then return -1;
            elsif sa::numeric > sb::numeric then return 1;
            end if;
        elsif isa_num then
            -- Numbers rank above qualifiers in Maven ComparableVersion.
            return 1;
        elsif isb_num then
            return -1;
        else
            ra := mt_maven_qualifier_rank(sa);
            rb := mt_maven_qualifier_rank(sb);
            if ra <> rb then
                if ra < rb then return -1; else return 1; end if;
            elsif sa < sb then
                return -1;
            elsif sa > sb then
                return 1;
            end if;
        end if;
    end loop;
    return 0;
end;
$$;

create or replace function mt_version_compare(ecosystem text, a text, b text) returns integer
language sql immutable strict parallel safe as $$
    select case lower(ecosystem)
        when 'npm' then mt_semver_compare(a, b)
        when 'go' then mt_semver_compare(mt_go_spelling(a), mt_go_spelling(b))
        else mt_maven_compare(a, b)
    end;
$$;

create or replace function mt_version_newer(ecosystem text, current_v text, candidate_v text) returns boolean
language sql immutable parallel safe as $$
    select case
        when ecosystem is null or current_v is null or candidate_v is null then false
        else mt_version_compare(ecosystem, candidate_v, current_v) > 0
    end;
$$;
