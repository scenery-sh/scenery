CREATE SCHEMA IF NOT EXISTS scenery;

CREATE TABLE IF NOT EXISTS scenery.scenery_auth_auth_attempts (
  id uuid PRIMARY KEY NOT NULL,
  purpose text NOT NULL,
  normalized_email text NOT NULL DEFAULT '',
  ip_hash text NOT NULL DEFAULT '',
  window_started_at timestamptz NOT NULL DEFAULT now(),
  attempt_count integer NOT NULL DEFAULT 0,
  last_attempt_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS auth_attempts_scope_key ON scenery.scenery_auth_auth_attempts (purpose, normalized_email, ip_hash);

CREATE TABLE IF NOT EXISTS scenery.scenery_auth_oauth_states (
  id uuid PRIMARY KEY NOT NULL,
  state_hash text NOT NULL,
  pkce_verifier text NOT NULL,
  nonce_hash text NOT NULL DEFAULT '',
  browser_hash text NOT NULL DEFAULT '',
  user_id uuid,
  session_id uuid,
  purpose text NOT NULL DEFAULT 'login',
  reason text NOT NULL DEFAULT '',
  client_challenge text NOT NULL DEFAULT '',
  redirect_path text NOT NULL DEFAULT '',
  expires_at timestamptz NOT NULL,
  consumed_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS oauth_states_state_hash_key ON scenery.scenery_auth_oauth_states (state_hash);
ALTER TABLE scenery.scenery_auth_oauth_states ADD COLUMN IF NOT EXISTS user_id uuid;
ALTER TABLE scenery.scenery_auth_oauth_states ADD COLUMN IF NOT EXISTS session_id uuid;
ALTER TABLE scenery.scenery_auth_oauth_states ADD COLUMN IF NOT EXISTS purpose text NOT NULL DEFAULT 'login';
ALTER TABLE scenery.scenery_auth_oauth_states ADD COLUMN IF NOT EXISTS reason text NOT NULL DEFAULT '';
ALTER TABLE scenery.scenery_auth_oauth_states ADD COLUMN IF NOT EXISTS client_challenge text NOT NULL DEFAULT '';
ALTER TABLE scenery.scenery_auth_oauth_states ADD COLUMN IF NOT EXISTS browser_hash text NOT NULL DEFAULT '';
ALTER TABLE scenery.scenery_auth_oauth_states ADD COLUMN IF NOT EXISTS provider_id uuid;
ALTER TABLE scenery.scenery_auth_oauth_states ADD COLUMN IF NOT EXISTS tenant_id uuid;
ALTER TABLE scenery.scenery_auth_oauth_states ADD COLUMN IF NOT EXISTS provider_issuer text NOT NULL DEFAULT '';
ALTER TABLE scenery.scenery_auth_oauth_states ADD COLUMN IF NOT EXISTS provider_config_version bigint NOT NULL DEFAULT 0;
ALTER TABLE scenery.scenery_auth_oauth_states ADD COLUMN IF NOT EXISTS link_user_id uuid;
ALTER TABLE scenery.scenery_auth_oauth_states ADD COLUMN IF NOT EXISTS link_session_id uuid;

CREATE TABLE IF NOT EXISTS scenery.scenery_auth_users (
  id uuid PRIMARY KEY NOT NULL,
  display_name text NOT NULL DEFAULT '',
  avatar_url text NOT NULL DEFAULT '',
  primary_email text NOT NULL DEFAULT '',
  normalized_primary_email text NOT NULL DEFAULT '',
  email_verified_at timestamptz,
  disabled_at timestamptz,
  is_superadmin boolean NOT NULL DEFAULT false,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
ALTER TABLE scenery.scenery_auth_users ADD COLUMN IF NOT EXISTS is_superadmin boolean NOT NULL DEFAULT false;
ALTER TABLE scenery.scenery_auth_users DROP COLUMN IF EXISTS can_impersonate_users;
CREATE INDEX IF NOT EXISTS users_disabled_at_idx ON scenery.scenery_auth_users (disabled_at);
CREATE UNIQUE INDEX IF NOT EXISTS users_normalized_primary_email_key ON scenery.scenery_auth_users (normalized_primary_email) WHERE normalized_primary_email <> '';

CREATE TABLE IF NOT EXISTS scenery.scenery_auth_tenants (
  id uuid PRIMARY KEY NOT NULL,
  name text NOT NULL,
  deleted_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS tenants_deleted_at_idx ON scenery.scenery_auth_tenants (deleted_at);
CREATE INDEX IF NOT EXISTS tenants_name_idx ON scenery.scenery_auth_tenants (name);

CREATE TABLE IF NOT EXISTS scenery.scenery_auth_auth_events (
  id uuid PRIMARY KEY NOT NULL,
  event_type text NOT NULL,
  user_id uuid,
  actor_user_id uuid,
  tenant_id uuid,
  session_id uuid,
  ip_hash text NOT NULL DEFAULT '',
  user_agent text NOT NULL DEFAULT '',
  metadata bytea NOT NULL DEFAULT '{}'::bytea,
  created_at timestamptz NOT NULL DEFAULT now(),
  FOREIGN KEY (actor_user_id) REFERENCES scenery.scenery_auth_users (id) ON DELETE SET NULL,
  FOREIGN KEY (tenant_id) REFERENCES scenery.scenery_auth_tenants (id) ON DELETE SET NULL,
  FOREIGN KEY (user_id) REFERENCES scenery.scenery_auth_users (id) ON DELETE SET NULL
);
CREATE INDEX IF NOT EXISTS auth_events_actor_user_id_idx ON scenery.scenery_auth_auth_events (actor_user_id);
CREATE INDEX IF NOT EXISTS auth_events_created_at_idx ON scenery.scenery_auth_auth_events (created_at);
CREATE INDEX IF NOT EXISTS auth_events_user_id_idx ON scenery.scenery_auth_auth_events (user_id);

CREATE TABLE IF NOT EXISTS scenery.scenery_auth_auth_identities (
  id uuid PRIMARY KEY NOT NULL,
  user_id uuid NOT NULL,
  provider text NOT NULL CHECK (provider IN ('email', 'google', 'oidc')),
  provider_subject text NOT NULL,
  email text NOT NULL DEFAULT '',
  normalized_email text NOT NULL DEFAULT '',
  password_hash text NOT NULL DEFAULT '',
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  FOREIGN KEY (user_id) REFERENCES scenery.scenery_auth_users (id) ON DELETE CASCADE
);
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
CREATE INDEX IF NOT EXISTS auth_identities_normalized_email_idx ON scenery.scenery_auth_auth_identities (normalized_email);
CREATE UNIQUE INDEX IF NOT EXISTS auth_identities_provider_subject_key ON scenery.scenery_auth_auth_identities (provider, provider_subject);
CREATE INDEX IF NOT EXISTS auth_identities_user_id_idx ON scenery.scenery_auth_auth_identities (user_id);

CREATE TABLE IF NOT EXISTS scenery.scenery_auth_connections (
  id uuid PRIMARY KEY NOT NULL,
  user_id uuid NOT NULL REFERENCES scenery.scenery_auth_users (id) ON DELETE CASCADE,
  provider_id text NOT NULL,
  issuer text NOT NULL,
  provider_subject text NOT NULL,
  resource text NOT NULL DEFAULT '',
  token_type text NOT NULL DEFAULT 'Bearer',
  email text NOT NULL DEFAULT '',
  scopes text NOT NULL DEFAULT '',
  refresh_token_ciphertext bytea,
  access_token_ciphertext bytea,
  access_token_expires_at timestamptz,
  status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'reauth_required', 'disconnected', 'refresh_pending')),
  last_refresh_at timestamptz,
  last_refresh_error text NOT NULL DEFAULT '',
  revocation_status text NOT NULL DEFAULT '',
  connected_at timestamptz NOT NULL DEFAULT now(),
  disconnected_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS connections_user_provider_key ON scenery.scenery_auth_connections (user_id, provider_id);
CREATE INDEX IF NOT EXISTS connections_status_idx ON scenery.scenery_auth_connections (status);

CREATE TABLE IF NOT EXISTS scenery.scenery_auth_connection_schema (
  singleton boolean PRIMARY KEY NOT NULL DEFAULT true CHECK (singleton),
  version integer NOT NULL CHECK (version = 1)
);
INSERT INTO scenery.scenery_auth_connection_schema (singleton, version) VALUES (true, 1) ON CONFLICT (singleton) DO NOTHING;

CREATE TABLE IF NOT EXISTS scenery.scenery_auth_one_time_tokens (
  id uuid PRIMARY KEY NOT NULL,
  purpose text NOT NULL,
  token_hash text NOT NULL,
  user_id uuid,
  tenant_id uuid,
  email text NOT NULL DEFAULT '',
  normalized_email text NOT NULL DEFAULT '',
  metadata bytea NOT NULL DEFAULT '{}'::bytea,
  expires_at timestamptz NOT NULL,
  consumed_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  FOREIGN KEY (tenant_id) REFERENCES scenery.scenery_auth_tenants (id) ON DELETE CASCADE,
  FOREIGN KEY (user_id) REFERENCES scenery.scenery_auth_users (id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS one_time_tokens_purpose_email_idx ON scenery.scenery_auth_one_time_tokens (purpose, normalized_email);
CREATE UNIQUE INDEX IF NOT EXISTS one_time_tokens_token_hash_key ON scenery.scenery_auth_one_time_tokens (token_hash);

CREATE TABLE IF NOT EXISTS scenery.scenery_auth_organization_memberships (
  id uuid PRIMARY KEY NOT NULL,
  tenant_id uuid NOT NULL,
  user_id uuid NOT NULL,
  role text NOT NULL DEFAULT 'member' CHECK (role IN ('owner', 'member')),
  disabled_at timestamptz,
  invited_by_user_id uuid,
  invited_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  FOREIGN KEY (invited_by_user_id) REFERENCES scenery.scenery_auth_users (id) ON DELETE SET NULL,
  FOREIGN KEY (tenant_id) REFERENCES scenery.scenery_auth_tenants (id) ON DELETE CASCADE,
  FOREIGN KEY (user_id) REFERENCES scenery.scenery_auth_users (id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX IF NOT EXISTS organization_memberships_active_user_tenant_key ON scenery.scenery_auth_organization_memberships (user_id, tenant_id) WHERE disabled_at IS NULL;
CREATE INDEX IF NOT EXISTS organization_memberships_tenant_id_idx ON scenery.scenery_auth_organization_memberships (tenant_id);
CREATE INDEX IF NOT EXISTS organization_memberships_user_id_idx ON scenery.scenery_auth_organization_memberships (user_id);

CREATE TABLE IF NOT EXISTS scenery.scenery_auth_refresh_sessions (
  id uuid PRIMARY KEY NOT NULL,
  user_id uuid NOT NULL,
  token_hash text NOT NULL,
  previous_token_hash text NOT NULL DEFAULT '',
  previous_token_expires_at timestamptz,
  active_tenant_id uuid,
  expires_at timestamptz NOT NULL,
  rotated_at timestamptz,
  revoked_at timestamptz,
  revoked_reason text NOT NULL DEFAULT '',
  user_agent text NOT NULL DEFAULT '',
  ip_hash text NOT NULL DEFAULT '',
  actor_user_id uuid,
  impersonation_id uuid,
  impersonation_reason text NOT NULL DEFAULT '',
  operator_mode_until timestamptz,
  operator_mode_reason text NOT NULL DEFAULT '',
  source_session_id uuid,
  sso_tenant_id uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  FOREIGN KEY (active_tenant_id) REFERENCES scenery.scenery_auth_tenants (id) ON DELETE SET NULL,
  FOREIGN KEY (actor_user_id) REFERENCES scenery.scenery_auth_users (id) ON DELETE SET NULL,
  FOREIGN KEY (source_session_id) REFERENCES scenery.scenery_auth_refresh_sessions (id) ON DELETE SET NULL,
  FOREIGN KEY (sso_tenant_id) REFERENCES scenery.scenery_auth_tenants (id) ON DELETE CASCADE,
  FOREIGN KEY (user_id) REFERENCES scenery.scenery_auth_users (id) ON DELETE CASCADE
);
ALTER TABLE scenery.scenery_auth_refresh_sessions ADD COLUMN IF NOT EXISTS operator_mode_until timestamptz;
ALTER TABLE scenery.scenery_auth_refresh_sessions ADD COLUMN IF NOT EXISTS operator_mode_reason text NOT NULL DEFAULT '';
ALTER TABLE scenery.scenery_auth_refresh_sessions ADD COLUMN IF NOT EXISTS source_session_id uuid REFERENCES scenery.scenery_auth_refresh_sessions (id) ON DELETE SET NULL;
ALTER TABLE scenery.scenery_auth_refresh_sessions ADD COLUMN IF NOT EXISTS sso_tenant_id uuid REFERENCES scenery.scenery_auth_tenants (id) ON DELETE CASCADE;
CREATE INDEX IF NOT EXISTS refresh_sessions_source_session_id_idx ON scenery.scenery_auth_refresh_sessions (source_session_id) WHERE source_session_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS refresh_sessions_active_tenant_id_idx ON scenery.scenery_auth_refresh_sessions (active_tenant_id);
CREATE UNIQUE INDEX IF NOT EXISTS refresh_sessions_token_hash_key ON scenery.scenery_auth_refresh_sessions (token_hash);
CREATE INDEX IF NOT EXISTS refresh_sessions_user_id_idx ON scenery.scenery_auth_refresh_sessions (user_id);

CREATE TABLE IF NOT EXISTS scenery.scenery_auth_connection_states (
  id uuid PRIMARY KEY NOT NULL,
  state_hash text NOT NULL UNIQUE,
  purpose text NOT NULL DEFAULT 'connection' CHECK (purpose = 'connection'),
  user_id uuid NOT NULL REFERENCES scenery.scenery_auth_users (id) ON DELETE CASCADE,
  session_id uuid NOT NULL REFERENCES scenery.scenery_auth_refresh_sessions (id) ON DELETE CASCADE,
  provider_id text NOT NULL,
  issuer text NOT NULL,
  resource text NOT NULL DEFAULT '',
  client_id text NOT NULL,
  browser_hash text NOT NULL,
  callback_uri text NOT NULL,
  requested_scopes text NOT NULL,
  pkce_verifier text NOT NULL,
  nonce_hash text NOT NULL DEFAULT '',
  redirect_path text NOT NULL DEFAULT '',
  expires_at timestamptz NOT NULL,
  consumed_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS connection_states_expires_at_idx ON scenery.scenery_auth_connection_states (expires_at);
CREATE INDEX IF NOT EXISTS connection_states_pending_owner_provider_idx ON scenery.scenery_auth_connection_states (user_id, provider_id) WHERE consumed_at IS NULL;

CREATE TABLE IF NOT EXISTS scenery.scenery_auth_api_keys (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id uuid NOT NULL REFERENCES scenery.scenery_auth_tenants (id) ON DELETE CASCADE,
  created_by_user_id uuid NOT NULL REFERENCES scenery.scenery_auth_users (id) ON DELETE CASCADE,
  profile text NOT NULL DEFAULT 'default',
  sso_tenant_id uuid REFERENCES scenery.scenery_auth_tenants (id) ON DELETE CASCADE,
  name text NOT NULL,
  key_prefix text NOT NULL,
  key_hash text NOT NULL UNIQUE,
  scopes text[] NOT NULL DEFAULT '{}'::text[],
  last_used_at timestamptz,
  expires_at timestamptz,
  revoked_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now()
);
ALTER TABLE scenery.scenery_auth_api_keys ADD COLUMN IF NOT EXISTS profile text NOT NULL DEFAULT 'default';
ALTER TABLE scenery.scenery_auth_api_keys
  ADD COLUMN IF NOT EXISTS sso_tenant_id uuid REFERENCES scenery.scenery_auth_tenants (id) ON DELETE CASCADE;
CREATE INDEX IF NOT EXISTS api_keys_tenant_id_idx ON scenery.scenery_auth_api_keys (tenant_id, created_at DESC);
CREATE INDEX IF NOT EXISTS api_keys_created_by_user_id_idx ON scenery.scenery_auth_api_keys (created_by_user_id);
CREATE INDEX IF NOT EXISTS api_keys_tenant_profile_idx ON scenery.scenery_auth_api_keys (tenant_id, profile) WHERE revoked_at IS NULL;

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
ALTER TABLE scenery.scenery_auth_oidc_providers ADD COLUMN IF NOT EXISTS token_endpoint_auth_method text NOT NULL DEFAULT '' CHECK (token_endpoint_auth_method IN ('', 'client_secret_basic', 'client_secret_post'));
ALTER TABLE scenery.scenery_auth_oidc_providers ADD COLUMN IF NOT EXISTS config_version bigint NOT NULL DEFAULT 1;
CREATE UNIQUE INDEX IF NOT EXISTS oidc_providers_tenant_issuer_key ON scenery.scenery_auth_oidc_providers (tenant_id, issuer);
CREATE INDEX IF NOT EXISTS oidc_providers_tenant_id_idx ON scenery.scenery_auth_oidc_providers (tenant_id);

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
ALTER TABLE scenery.scenery_auth_delivery_outbox ADD COLUMN IF NOT EXISTS lease_token text NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS auth_delivery_outbox_pending_idx ON scenery.scenery_auth_delivery_outbox (next_attempt_at) WHERE status = 'pending';
