-- 0005-b2b-auth.sql
-- Adds per-tenant OIDC SSO provider configuration, durable auth token delivery
-- outbox, OIDC OAuth state columns, and named API key profiles.

ALTER TABLE scenery.scenery_auth_oauth_states ADD COLUMN IF NOT EXISTS provider_id uuid;
ALTER TABLE scenery.scenery_auth_oauth_states ADD COLUMN IF NOT EXISTS tenant_id uuid;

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
  email_domains text[] NOT NULL DEFAULT '{}'::text[],
  scopes text NOT NULL DEFAULT 'openid email profile',
  jit_provisioning boolean NOT NULL DEFAULT true,
  enabled boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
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
  last_error text NOT NULL DEFAULT '',
  delivered_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS auth_delivery_outbox_pending_idx
  ON scenery.scenery_auth_delivery_outbox (next_attempt_at)
  WHERE status = 'pending';
