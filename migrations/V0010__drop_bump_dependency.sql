-- qits-4320: nothing has written mt_bump_dependency since the Java automation
-- engine was removed (qits-3382), and its only reader, GET
-- /maintenance/api/dependency-changes, is retired with it. qits-release
-- records a bump's dependency changes itself.
drop table mt_bump_dependency;
