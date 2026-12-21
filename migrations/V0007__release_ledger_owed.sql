-- qits-4316: the releases the one-off ledger backfill still owes. The backfill
-- consumer replays SCMRelease from the start of the log and, for a release
-- with no mt_release row, writes one row here instead of reading the released
-- tree during the catch-up sweep; the scan work queue reads them one at a
-- time and drops each row once its release is recorded, or once the git host
-- answers that it does not hold the commit. A row left behind by a restart is
-- read again at the next boot. Drop it with the backfill (qits-4316's
-- follow-up) once the backfill consumer has reached the head of the log.
create table mt_release_ledger_owed (
    repository varchar(255) not null,
    version varchar(255) not null,
    project varchar(255) not null,
    sha varchar(64) not null,
    occurred_at timestamptz not null,
    attempts integer not null default 0,
    last_error text,
    owed_at timestamptz not null,
    primary key (repository, version)
);
