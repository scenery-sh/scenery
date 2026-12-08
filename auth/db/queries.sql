-- name: CreateUser :one
INSERT INTO scenery.scenery_auth_users (
  id,
  display_name,
  avatar_url,
  primary_email,
  normalized_primary_email,
  email_verified_at
)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING id, display_name, avatar_url, primary_email, normalized_primary_email, email_verified_at, disabled_at, is_superadmin, created_at, updated_at;

-- name: GetUserByID :one
SELECT id, display_name, avatar_url, primary_email, normalized_primary_email, email_verified_at, disabled_at, is_superadmin, created_at, updated_at
FROM scenery.scenery_auth_users
WHERE id = sqlc.arg(id);

-- name: GetUserByNormalizedEmail :one
SELECT id, display_name, avatar_url, primary_email, normalized_primary_email, email_verified_at, disabled_at, is_superadmin, created_at, updated_at
FROM scenery.scenery_auth_users
WHERE normalized_primary_email = $1;

-- name: DisableUserByID :one
UPDATE scenery.scenery_auth_users
SET disabled_at = COALESCE(disabled_at, now()),
    updated_at = now()
WHERE id = sqlc.arg(id)
RETURNING id, display_name, avatar_url, primary_email, normalized_primary_email, email_verified_at, disabled_at, is_superadmin, created_at, updated_at;

-- name: EnableUserByID :one
UPDATE scenery.scenery_auth_users
SET disabled_at = NULL,
    updated_at = now()
WHERE id = sqlc.arg(id)
RETURNING id, display_name, avatar_url, primary_email, normalized_primary_email, email_verified_at, disabled_at, is_superadmin, created_at, updated_at;

-- name: CreateOrganizationMembership :one
INSERT INTO scenery.scenery_auth_organization_memberships (
  id,
  tenant_id,
  user_id,
  role,
  invited_by_user_id,
  invited_at
)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (user_id, tenant_id) WHERE disabled_at IS NULL
DO UPDATE SET role = EXCLUDED.role,
              updated_at = now()
RETURNING id, tenant_id, user_id, role, disabled_at, invited_by_user_id, invited_at, created_at, updated_at;

-- name: GetActiveMembership :one
SELECT id, tenant_id, user_id, role, disabled_at, invited_by_user_id, invited_at, created_at, updated_at
FROM scenery.scenery_auth_organization_memberships
WHERE user_id = $1
  AND tenant_id = $2
  AND disabled_at IS NULL;

-- name: RevokeUserRefreshSessions :exec
UPDATE scenery.scenery_auth_refresh_sessions
SET revoked_at = COALESCE(revoked_at, now()),
    revoked_reason = $1,
    updated_at = now()
WHERE (user_id = $2 OR actor_user_id = $2)
  AND revoked_at IS NULL;

-- name: CreateAuthEvent :exec
INSERT INTO scenery.scenery_auth_auth_events (
  id,
  event_type,
  user_id,
  actor_user_id,
  tenant_id,
  session_id,
  ip_hash,
  user_agent,
  metadata
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9);
