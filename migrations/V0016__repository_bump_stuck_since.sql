-- qits-5886: when a repository's bump first failed to open or its requests
-- could not be read, so a single stuck repository still files a standstill
-- issue across service restarts. Cleared when it opens, becomes readable,
-- is carried by a release, or is no longer owed.
alter table mt_repository add column bump_stuck_since timestamptz;
