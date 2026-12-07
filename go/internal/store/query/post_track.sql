-- name: ClaimPostTrack :one
WITH candidate AS (
    SELECT t.id FROM tracks t
    WHERE t.camera_id = sqlc.arg(camera_id)
      AND t.next_attempt_at <= statement_timestamp()
      AND (t.locked_until IS NULL OR t.locked_until <= statement_timestamp())
      AND ((t.status = 'ended' AND sqlc.arg(claim_ended)::boolean)
        OR (t.status = 'classified' AND t.category = 'indoor' AND sqlc.arg(claim_indoor)::boolean)
        OR (t.status = 'pending_reid' AND sqlc.arg(claim_reid)::boolean))
    ORDER BY t.next_attempt_at, t.id
    LIMIT 1
    FOR UPDATE SKIP LOCKED
)
UPDATE tracks t
SET locked_by = sqlc.arg(lease_id)::text,
    locked_until = clock_timestamp() + sqlc.arg(lease_for)::interval,
    updated_at = clock_timestamp()
FROM candidate
WHERE t.id = candidate.id
RETURNING t.id, t.status, t.attempts;

-- name: LockPostTrackResult :one
SELECT id FROM tracks
WHERE id = sqlc.arg(track_id) AND status = sqlc.arg(expected_status)::text
  AND locked_by = sqlc.arg(lease_id)::text AND locked_until > clock_timestamp()
FOR UPDATE;

-- name: CompletePostTrack :execrows
UPDATE tracks
SET status = sqlc.arg(new_status)::text,
    category = COALESCE(sqlc.narg(category)::text, category),
    category_confidence = COALESCE(sqlc.narg(category_confidence)::real, category_confidence),
    category_probs = COALESCE(sqlc.narg(category_probs)::jsonb, category_probs),
    attempts = 0, last_error = NULL, next_attempt_at = clock_timestamp(),
    locked_by = NULL, locked_until = NULL, updated_at = clock_timestamp()
WHERE id = sqlc.arg(track_id) AND status = sqlc.arg(expected_status)::text
  AND locked_by = sqlc.arg(lease_id)::text AND locked_until > clock_timestamp();

-- name: FailPostTrack :execrows
UPDATE tracks
SET status = CASE WHEN attempts + 1 >= sqlc.arg(max_attempts)::integer THEN 'failed' ELSE status END,
    attempts = attempts + 1, last_error = sqlc.arg(last_error)::text,
    next_attempt_at = clock_timestamp() + sqlc.arg(retry_delay)::interval,
    locked_by = NULL, locked_until = NULL, updated_at = clock_timestamp()
WHERE id = sqlc.arg(track_id) AND status = sqlc.arg(expected_status)::text
  AND locked_by = sqlc.arg(lease_id)::text AND locked_until > clock_timestamp();
