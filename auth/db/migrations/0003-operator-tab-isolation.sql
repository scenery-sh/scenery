-- 0003-operator-tab-isolation.sql
-- Binds Google step-up operator elevation to the initiating browser tab via a
-- per-tab PKCE challenge and isolates operator/impersonation sessions from the
-- shared app_refresh cookie.

ALTER TABLE scenery.scenery_auth_oauth_states
  ADD COLUMN IF NOT EXISTS client_challenge text NOT NULL DEFAULT '';

-- Revoke any legacy cookie-backed operator or impersonation sessions that lack
-- a normal source session link so active sessions re-elevate under tab isolation.
UPDATE scenery.scenery_auth_refresh_sessions
SET revoked_at = now(),
    revoked_reason = 'operator_tab_isolation_migration',
    updated_at = now()
WHERE revoked_at IS NULL
  AND (
    (operator_mode_until IS NOT NULL AND source_session_id IS NULL)
    OR actor_user_id IS NOT NULL
  );
