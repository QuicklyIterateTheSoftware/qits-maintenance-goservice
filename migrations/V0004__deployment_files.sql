-- qits-3831: each repository's deployment files at main's head, as the scan
-- reads them: .config/qits/deployments.yml and every variant file
-- deployments.<variant>.yml, one row per file, with the application it deploys
-- and its declared memory limit. The memory-limit section of the repository's
-- .config/qits/maintenance.yml is resolved onto each row (the floor that
-- applies to the application, and the opt-out). Replaced wholesale by each scan
-- of the repository, like mt_provider_claim; GET /maintenance/api/memory-limits
-- reads it to decide each application's limit.
create table mt_deployment_file (
    id uuid not null,
    repository varchar(255) not null,
    path varchar(512) not null,
    application varchar(255) not null,
    memory varchar(64),
    head_sha varchar(64),
    floor varchar(64),
    memory_limit_enabled boolean not null default true,
    memory_limit_reason text,
    problem text,
    scanned_at timestamptz not null,
    primary key (id)
);

create unique index uq_mt_deployment_file on mt_deployment_file (repository, path);
create index idx_mt_deployment_file_application on mt_deployment_file (application);
