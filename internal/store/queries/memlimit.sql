-- name: GetMemoryLimitAsk :one
select * from mt_memory_limit_ask where repository = $1;

-- name: ListMemoryLimitAsks :many
select * from mt_memory_limit_ask order by repository;

-- name: UpsertMemoryLimitAsk :exec
insert into mt_memory_limit_ask (repository, request_id, proposals, opened, asked_at, attempts, last_error, created_at, updated_at)
values ($1, $2, $3, $4, $5, $6, $7, $8, $8)
on conflict (repository) do update set
    request_id = excluded.request_id,
    proposals = excluded.proposals,
    opened = excluded.opened,
    asked_at = excluded.asked_at,
    attempts = excluded.attempts,
    last_error = excluded.last_error,
    updated_at = excluded.updated_at;

-- name: DeleteMemoryLimitAsk :exec
delete from mt_memory_limit_ask where repository = $1;

-- name: BookMemoryLimitRecheck :exec
insert into mt_memory_limit_recheck (repository, due_at, reason)
values ($1, $2, $3)
on conflict (repository) do update set due_at = excluded.due_at, reason = excluded.reason;

-- name: ListDueMemoryLimitRechecks :many
select * from mt_memory_limit_recheck where due_at <= $1 order by due_at, repository;

-- name: DeleteMemoryLimitRecheck :exec
delete from mt_memory_limit_recheck where repository = $1 and due_at = $2;

-- name: DeleteMemoryLimitStateByRepository :exec
with asks as (delete from mt_memory_limit_ask a where a.repository = $1)
delete from mt_memory_limit_recheck r where r.repository = $1;
