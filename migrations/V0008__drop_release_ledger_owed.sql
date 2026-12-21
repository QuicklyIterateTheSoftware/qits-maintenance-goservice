-- qits-4326: the one-off release-ledger backfill (qits-4316) has reached the
-- head of the log and owes nothing, so its consumer is removed and the table
-- it kept the owed releases in goes with it. The live ledger consumer,
-- maintenance-release-ledger, records into mt_release as before. The removed
-- consumer's watermark row in the eventstream database is left in place: it
-- is harmless and no listener reads it.
drop table if exists mt_release_ledger_owed;
