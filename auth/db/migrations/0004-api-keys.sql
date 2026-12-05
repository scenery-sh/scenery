-- 0004-api-keys.sql
-- Adds first-class tenant-scoped API keys bound to their creator's live user
-- and organization membership status.

CREATE TABLE IF NOT EXISTS scenery.scenery_auth_api_keys (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id uuid NOT NULL REFERENCES scenery.scenery_auth_tenants (id) ON DELETE CASCADE,
  created_by_user_id uuid NOT NULL REFERENCES scenery.scenery_auth_users (id) ON DELETE CASCADE,
  name text NOT NULL,
  key_prefix text NOT NULL,
  key_hash text NOT NULL UNIQUE,
  scopes text[] NOT NULL DEFAULT '{}'::text[],
  last_used_at timestamptz,
  expires_at timestamptz,
  revoked_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS api_keys_tenant_id_idx ON scenery.scenery_auth_api_keys (tenant_id, created_at DESC);
CREATE INDEX IF NOT EXISTS api_keys_created_by_user_id_idx ON scenery.scenery_auth_api_keys (created_by_user_id);
