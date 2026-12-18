-- qits-4195: the provider names each repository serves, read from its
-- .config/qits/release.yml `contracts.provider` (default: the repository's own
-- name) and `contracts.former-providers`. Replaced wholesale by each scan of the
-- repository, like mt_pact_edge. ArchiveBlockersForRepository reads it so a pact
-- edge whose provider name another live repository serves (qits-idp-goservice
-- keeping `provider: qits-idp-service`) no longer blocks archiving the retired
-- repository that name was taken from.
create table mt_provider_claim (
    id uuid not null,
    repository varchar(255) not null,
    provider_name varchar(255) not null,
    primary key (id)
);

create unique index uq_mt_provider_claim on mt_provider_claim (repository, provider_name);
create index idx_mt_provider_claim_provider on mt_provider_claim (provider_name);
