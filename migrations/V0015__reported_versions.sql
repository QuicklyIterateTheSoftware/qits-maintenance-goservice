-- qits-5155: the versions of an image that a service outside qits-deployments
-- last reported as running (the nodes' agents, from the nodes control service).
-- They keep counting as deployed while that service does not answer.
create table mt_reported_versions (
    image varchar(255) not null,
    versions text not null,
    read_at timestamptz not null,
    primary key (image)
);
