-- qits-3831: the memory-limit triggers. mt_memory_limit_ask is the one
-- memory-limit change a repository has pending: the release request that
-- carries it (opened by qits-maintenance, or the repository's open request it
-- joined), the proposals it was asked for, and when qits-release took the ask
-- (null while the request's fold is not decided yet, so the ask is retried).
-- While that request is open or in flight nothing is asked again; once it has
-- ended the row is dropped and the next check decides afresh.
create table mt_memory_limit_ask (
    repository varchar(255) not null,
    request_id varchar(64) not null,
    proposals text not null,
    opened boolean not null,
    asked_at timestamptz,
    attempts integer not null default 0,
    last_error text,
    created_at timestamptz not null,
    updated_at timestamptz not null,
    primary key (repository)
);

-- mt_memory_limit_recheck: a check booked for later, one per repository: the
-- second check 24 h after a deploy, when the new version's history gate opens.
-- A newer deploy moves it.
create table mt_memory_limit_recheck (
    repository varchar(255) not null,
    due_at timestamptz not null,
    reason text not null,
    primary key (repository)
);
