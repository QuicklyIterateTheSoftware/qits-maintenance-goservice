-- qits-4888: the slug of each project, by the UUID that mt_repository.project,
-- mt_artifact.project_id and mt_sbom_ticket.project_id hold. qits-githost's
-- catalog names both, and every scan writes them here. The table starts
-- empty: the scan each process runs at its boot fills it.
create table mt_project (
    id varchar(255) not null,
    slug varchar(255) not null,
    primary key (id)
);
