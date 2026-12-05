-- Explicit migration from can_impersonate_users to first-class superadmin and
-- time-boxed operator_mode sessions.
--
-- Security policy: existing holders of can_impersonate_users are NOT
-- automatically promoted to superadmin, and active impersonation sessions are
-- revoked so operators re-grant explicitly via `scenery auth superadmin grant`.

BEGIN;

ALTER TABLE scenery.scenery_auth_users
  ADD COLUMN IF NOT EXISTS is_superadmin boolean NOT NULL DEFAULT false;

ALTER TABLE scenery.scenery_auth_users
  DROP COLUMN IF EXISTS can_impersonate_users;

ALTER TABLE scenery.scenery_auth_refresh_sessions
  ADD COLUMN IF NOT EXISTS operator_mode_until timestamptz,
  ADD COLUMN IF NOT EXISTS operator_mode_reason text NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS source_session_id uuid REFERENCES scenery.scenery_auth_refresh_sessions (id) ON DELETE SET NULL;

CREATE INDEX IF NOT EXISTS refresh_sessions_source_session_id_idx
  ON scenery.scenery_auth_refresh_sessions (source_session_id)
  WHERE source_session_id IS NOT NULL;

UPDATE scenery.scenery_auth_refresh_sessions
SET revoked_at = COALESCE(revoked_at, now()),
    revoked_reason = 'superadmin_migration',
    updated_at = now()
WHERE actor_user_id IS NOT NULL
  AND revoked_at IS NULL;

ALTER TABLE scenery.scenery_auth_oauth_states
  ADD COLUMN IF NOT EXISTS session_id uuid,
  ADD COLUMN IF NOT EXISTS reason text NOT NULL DEFAULT '';

COMMIT;
