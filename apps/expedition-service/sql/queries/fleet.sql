-- name: InsertFleet :one
INSERT INTO fleets (
    name, owner_user_id, max_members, created_at
) VALUES (
    $1, $2, $3, $4
)
RETURNING *;

-- name: GetFleetByIDForUpdate :one
SELECT * FROM fleets
WHERE id = $1
FOR UPDATE;

-- name: GetActiveFleetByID :one
SELECT * FROM fleets
WHERE id = $1 AND status = 'ACTIVE';

-- name: UpdateFleetOwner :one
UPDATE fleets
SET owner_user_id = $2
WHERE id = $1
RETURNING *;

-- name: DisbandFleet :one
UPDATE fleets
SET status = 'DISBANDED', disbanded_at = $2
WHERE id = $1
RETURNING *;

-- name: InsertFleetMember :one
INSERT INTO fleet_members (
    fleet_id, user_id, role, joined_at
) VALUES (
    $1, $2, $3, $4
)
RETURNING *;

-- name: GetFleetMemberByUser :one
SELECT * FROM fleet_members
WHERE user_id = $1;

-- name: GetFleetMemberByFleetAndUser :one
SELECT * FROM fleet_members
WHERE fleet_id = $1 AND user_id = $2;

-- name: ListFleetMembers :many
SELECT * FROM fleet_members
WHERE fleet_id = $1
ORDER BY joined_at ASC, user_id ASC;

-- name: CountFleetMembers :one
SELECT COUNT(*) FROM fleet_members
WHERE fleet_id = $1;

-- name: DeleteFleetMember :exec
DELETE FROM fleet_members
WHERE fleet_id = $1 AND user_id = $2;

-- name: UpdateFleetMemberRole :exec
UPDATE fleet_members
SET role = $3
WHERE fleet_id = $1 AND user_id = $2;

-- name: GetNextOwnerCandidate :one
SELECT * FROM fleet_members
WHERE fleet_id = $1 AND user_id <> $2
ORDER BY joined_at ASC, user_id ASC
LIMIT 1;

-- name: InsertFleetInvitation :one
INSERT INTO fleet_invitations (
    fleet_id, invite_code, created_by, expires_at, created_at
) VALUES (
    $1, $2, $3, $4, $5
)
RETURNING *;

-- name: GetFleetInvitationByCode :one
SELECT * FROM fleet_invitations
WHERE invite_code = $1;

-- name: GetFleetInvitationByCodeForUpdate :one
SELECT * FROM fleet_invitations
WHERE invite_code = $1
FOR UPDATE;

-- name: ListOpenFleetInvitations :many
SELECT * FROM fleet_invitations
WHERE fleet_id = $1
  AND used_at IS NULL
  AND revoked_at IS NULL
  AND expires_at > $2
ORDER BY created_at DESC;

-- name: RevokeFleetInvitation :one
UPDATE fleet_invitations
SET revoked_at = $3
WHERE id = $1
  AND fleet_id = $2
  AND used_at IS NULL
  AND revoked_at IS NULL
  AND expires_at > $3
RETURNING *;

-- name: RevokeAllOpenFleetInvitations :exec
UPDATE fleet_invitations
SET revoked_at = $2
WHERE fleet_id = $1
  AND used_at IS NULL
  AND revoked_at IS NULL;

-- name: MarkFleetInvitationUsed :one
UPDATE fleet_invitations
SET used_at = $2, used_by = $3
WHERE id = $1
  AND used_at IS NULL
  AND revoked_at IS NULL
  AND expires_at > $2
RETURNING *;

-- name: InsertFleetGoal :one
INSERT INTO fleet_goals (
    fleet_id, target_progress, reward_materials, status, starts_at, ends_at
) VALUES (
    $1, $2, $3, 'ACTIVE', $4, $5
)
RETURNING *;

-- name: GetActiveFleetGoal :one
SELECT * FROM fleet_goals
WHERE fleet_id = $1 AND status = 'ACTIVE';

-- name: GetActiveFleetGoalForUpdate :one
SELECT * FROM fleet_goals
WHERE fleet_id = $1 AND status = 'ACTIVE'
FOR UPDATE;

-- name: FailActiveFleetGoal :one
UPDATE fleet_goals
SET status = 'FAILED', resolved_at = $2
WHERE fleet_id = $1 AND status = 'ACTIVE'
RETURNING *;

-- name: InsertFleetGoalContribution :execrows
INSERT INTO fleet_goal_contributions (
    fleet_goal_id, user_id, event_id, contributed_at
) VALUES (
    $1, $2, $3, $4
)
ON CONFLICT (fleet_goal_id, event_id) DO NOTHING;

-- name: IncrementFleetGoalProgress :one
UPDATE fleet_goals
SET current_progress = current_progress + 1
WHERE id = $1 AND status = 'ACTIVE'
RETURNING *;

-- name: ListContributionCountsByGoal :many
SELECT user_id, COUNT(*)::integer AS contribution_count
FROM fleet_goal_contributions
WHERE fleet_goal_id = $1
GROUP BY user_id;
