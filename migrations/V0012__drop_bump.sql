-- qits-4336 (V0012): nothing has written mt_bump since the Go cutover: qits-release
-- runs bump requests, and maintenance only opens them and memoises each in
-- mt_release_request. Its readers, GET /maintenance/api/bumps, /bumps/pending
-- and /bumps/{id}, are retired with it; its indexes go with the table.
drop table mt_bump;
