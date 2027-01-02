-- name: CreateUserCache :exec
INSERT INTO users_cache (id) VALUES ($1) ON CONFLICT (id) DO NOTHING;

-- name: CreateDaily :one
INSERT INTO dailies (
    user_id, title, description, difficulty, due_date, time_zone
) VALUES (
    $1, $2, $3, $4, $5, $6
) RETURNING *;

-- name: GetDaily :one
SELECT * FROM dailies WHERE id = $1 AND user_id = $2;

-- name: ListDailies :many
SELECT * FROM dailies
WHERE user_id = $1
  AND (sqlc.narg('status')::text IS NULL OR status = sqlc.narg('status'))
  AND (sqlc.narg('from')::timestamptz IS NULL OR due_date >= sqlc.narg('from'))
  AND (sqlc.narg('to')::timestamptz IS NULL OR due_date < sqlc.narg('to'))
ORDER BY due_date ASC, created_at ASC;

-- name: UpdateDaily :one
UPDATE dailies SET
    title = COALESCE(sqlc.narg('title'), title),
    description = COALESCE(sqlc.narg('description'), description),
    difficulty = COALESCE(sqlc.narg('difficulty'), difficulty),
    due_date = COALESCE(sqlc.narg('due_date'), due_date),
    time_zone = COALESCE(sqlc.narg('time_zone'), time_zone),
    updated_at = now()
WHERE id = $1 AND user_id = $2
RETURNING *;

-- name: DeleteDaily :execrows
DELETE FROM dailies WHERE id = $1 AND user_id = $2;

-- name: MarkDailyComplete :one
UPDATE dailies SET
    status = 'COMPLETED',
    updated_at = now()
WHERE id = $1 AND user_id = $2 AND status = 'PENDING'
RETURNING *;

-- name: MarkDailyMissed :one
UPDATE dailies SET
    status = 'MISSED',
    updated_at = now()
WHERE id = $1 AND status = 'PENDING'
RETURNING *;

-- name: GetDifficultyReward :one
SELECT * FROM difficulty_rewards WHERE difficulty = $1;

-- name: ListDifficultyRewards :many
-- Canonical tier order (EASY, MEDIUM, HARD) so the metadata endpoint is stable.
SELECT * FROM difficulty_rewards
ORDER BY CASE difficulty
    WHEN 'EASY' THEN 1
    WHEN 'MEDIUM' THEN 2
    WHEN 'HARD' THEN 3
    ELSE 4
END;

-- name: CreateDailyHistory :exec
INSERT INTO daily_history (
    daily_id, user_id, title, description, difficulty, due_date, time_zone, status, completed_at, missed_at
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10
);

-- name: ListDailyHistory :many
-- Stable descending keyset page over the (due_date, archived_at, id) tuple.
-- `id` is the unique tie-breaker required by the continuation contract. The
-- cursor nargs are all-or-nothing: when they are NULL the first page is read.
SELECT * FROM daily_history
WHERE user_id = $1
  AND (sqlc.narg('status')::text IS NULL OR status = sqlc.narg('status'))
  AND (sqlc.narg('from')::timestamptz IS NULL OR due_date >= sqlc.narg('from'))
  AND (sqlc.narg('to')::timestamptz IS NULL OR due_date < sqlc.narg('to'))
  AND (sqlc.narg('daily_id')::uuid IS NULL OR daily_id = sqlc.narg('daily_id'))
  AND (
    sqlc.narg('cursor_due_date')::timestamptz IS NULL
    OR (due_date, archived_at, id) < (
        sqlc.narg('cursor_due_date')::timestamptz,
        sqlc.narg('cursor_archived_at')::timestamptz,
        sqlc.narg('cursor_id')::uuid
    )
  )
ORDER BY due_date DESC, archived_at DESC, id DESC
LIMIT sqlc.arg('page_size')::int;

-- name: GetDailyConsistencySeries :many
-- Aggregates resolved and paused Daily outcomes per local calendar day in the
-- caller's reporting IANA time zone over the half-open [from_ts, to_ts) window.
SELECT
    to_char((due_date AT TIME ZONE sqlc.arg('tz')::text)::date, 'YYYY-MM-DD')::text AS local_date,
    COUNT(*) FILTER (WHERE status = 'COMPLETED')::int AS completed_count,
    COUNT(*) FILTER (WHERE status = 'MISSED')::int AS missed_count,
    COUNT(*) FILTER (WHERE status = 'SKIPPED')::int AS skipped_count
FROM daily_history
WHERE user_id = sqlc.arg('user_id')
  AND due_date >= sqlc.arg('from_ts')
  AND due_date < sqlc.arg('to_ts')
  AND status IN ('COMPLETED', 'MISSED', 'SKIPPED')
GROUP BY (due_date AT TIME ZONE sqlc.arg('tz')::text)::date
ORDER BY (due_date AT TIME ZONE sqlc.arg('tz')::text)::date ASC;

-- name: GetPerDailyConsistency :many
-- Aggregates outcomes per Daily inside the [from_ts, to_ts) window, resolving
-- the current title from dailies when active or the latest archived title when
-- deleted. Results are deterministically ordered and bounded by max_items.
WITH window_rows AS (
    SELECT dh.daily_id, dh.title, dh.status, dh.due_date, dh.archived_at, dh.id
    FROM daily_history dh
    WHERE dh.user_id = sqlc.arg('user_id')
      AND dh.due_date >= sqlc.arg('from_ts')
      AND dh.due_date < sqlc.arg('to_ts')
      AND dh.status IN ('COMPLETED', 'MISSED', 'SKIPPED')
),
agg AS (
    SELECT
        wr.daily_id,
        COUNT(*) FILTER (WHERE wr.status = 'COMPLETED')::int AS completed_count,
        COUNT(*) FILTER (WHERE wr.status = 'MISSED')::int AS missed_count,
        COUNT(*) FILTER (WHERE wr.status = 'SKIPPED')::int AS skipped_count
    FROM window_rows wr
    GROUP BY wr.daily_id
),
latest_titles AS (
    SELECT DISTINCT ON (wr.daily_id)
        wr.daily_id,
        wr.title
    FROM window_rows wr
    ORDER BY wr.daily_id, wr.due_date DESC, wr.archived_at DESC, wr.id DESC
)
SELECT
    agg.daily_id,
    COALESCE(d.title, lt.title)::text AS title,
    (d.id IS NULL)::boolean AS is_deleted,
    agg.completed_count,
    agg.missed_count,
    agg.skipped_count
FROM agg
JOIN latest_titles lt ON lt.daily_id = agg.daily_id
LEFT JOIN dailies d ON d.id = agg.daily_id AND d.user_id = sqlc.arg('user_id')
ORDER BY
    (agg.completed_count + agg.missed_count) DESC,
    CASE
        WHEN (agg.completed_count + agg.missed_count) > 0
        THEN (agg.completed_count::double precision / (agg.completed_count + agg.missed_count)::double precision)
        ELSE NULL
    END ASC NULLS LAST,
    agg.daily_id ASC
LIMIT sqlc.arg('max_items')::int;
