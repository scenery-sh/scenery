-- 0005-b2b-auth.sql
-- Adds per-tenant OIDC SSO provider configuration, durable auth token delivery
-- outbox, OIDC OAuth state columns, and named API key profiles.

ALTER TABLE scenery.scenery_auth_oauth_states ADD COLUMN IF NOT EXISTS provider_id uuid;
ALTER TABLE scenery.scenery_auth_oauth_states ADD COLUMN IF NOT EXISTS tenant_id uuid;
ALTER TABLE scenery.scenery_auth_oauth_states ADD COLUMN IF NOT EXISTS provider_issuer text NOT NULL DEFAULT '';
ALTER TABLE scenery.scenery_auth_oauth_states ADD COLUMN IF NOT EXISTS provider_config_version bigint NOT NULL DEFAULT 0;
ALTER TABLE scenery.scenery_auth_oauth_states ADD COLUMN IF NOT EXISTS link_user_id uuid;
ALTER TABLE scenery.scenery_auth_oauth_states ADD COLUMN IF NOT EXISTS link_session_id uuid;

ALTER TABLE scenery.scenery_auth_refresh_sessions
  ADD COLUMN IF NOT EXISTS sso_tenant_id uuid REFERENCES scenery.scenery_auth_tenants (id) ON DELETE CASCADE;

DO $$
BEGIN
  IF EXISTS (
    SELECT 1 FROM pg_constraint
    WHERE conrelid = 'scenery.scenery_auth_auth_identities'::regclass
      AND conname = 'scenery_auth_auth_identities_provider_check'
  ) THEN
    ALTER TABLE scenery.scenery_auth_auth_identities
      DROP CONSTRAINT scenery_auth_auth_identities_provider_check;
  END IF;
  ALTER TABLE scenery.scenery_auth_auth_identities
    ADD CONSTRAINT scenery_auth_auth_identities_provider_check
    CHECK (provider IN ('email', 'google', 'oidc'));
END $$;

ALTER TABLE scenery.scenery_auth_api_keys ADD COLUMN IF NOT EXISTS profile text NOT NULL DEFAULT 'default';
ALTER TABLE scenery.scenery_auth_api_keys
  ADD COLUMN IF NOT EXISTS sso_tenant_id uuid REFERENCES scenery.scenery_auth_tenants (id) ON DELETE CASCADE;
CREATE INDEX IF NOT EXISTS api_keys_tenant_profile_idx
  ON scenery.scenery_auth_api_keys (tenant_id, profile)
  WHERE revoked_at IS NULL;

CREATE TABLE IF NOT EXISTS scenery.scenery_auth_oidc_providers (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id uuid NOT NULL REFERENCES scenery.scenery_auth_tenants (id) ON DELETE CASCADE,
  name text NOT NULL DEFAULT '',
  issuer text NOT NULL,
  discovery_url text NOT NULL DEFAULT '',
  client_id text NOT NULL,
  client_secret_ciphertext bytea,
  client_secret_ref text NOT NULL DEFAULT '',
  token_endpoint_auth_method text NOT NULL DEFAULT '' CHECK (token_endpoint_auth_method IN ('', 'client_secret_basic', 'client_secret_post')),
  email_domains text[] NOT NULL DEFAULT '{}'::text[],
  scopes text NOT NULL DEFAULT 'openid email profile',
  jit_provisioning boolean NOT NULL DEFAULT true,
  enabled boolean NOT NULL DEFAULT true,
  config_version bigint NOT NULL DEFAULT 1,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
ALTER TABLE scenery.scenery_auth_oidc_providers
  ADD COLUMN IF NOT EXISTS token_endpoint_auth_method text NOT NULL DEFAULT '' CHECK (token_endpoint_auth_method IN ('', 'client_secret_basic', 'client_secret_post'));
ALTER TABLE scenery.scenery_auth_oidc_providers
  ADD COLUMN IF NOT EXISTS config_version bigint NOT NULL DEFAULT 1;
CREATE UNIQUE INDEX IF NOT EXISTS oidc_providers_tenant_issuer_key
  ON scenery.scenery_auth_oidc_providers (tenant_id, issuer);
CREATE INDEX IF NOT EXISTS oidc_providers_tenant_id_idx
  ON scenery.scenery_auth_oidc_providers (tenant_id);

CREATE TABLE IF NOT EXISTS scenery.scenery_auth_delivery_outbox (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  event_kind text NOT NULL,
  recipient_email text NOT NULL,
  payload_ciphertext bytea NOT NULL,
  status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'delivered', 'failed')),
  attempts integer NOT NULL DEFAULT 0,
  max_attempts integer NOT NULL DEFAULT 6,
  next_attempt_at timestamptz NOT NULL DEFAULT now(),
  lease_token text NOT NULL DEFAULT '',
  last_error text NOT NULL DEFAULT '',
  delivered_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
ALTER TABLE scenery.scenery_auth_delivery_outbox
  ADD COLUMN IF NOT EXISTS lease_token text NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS auth_delivery_outbox_pending_idx
  ON scenery.scenery_auth_delivery_outbox (next_attempt_at)
  WHERE status = 'pending';
