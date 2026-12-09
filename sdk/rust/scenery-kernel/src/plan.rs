use std::collections::{BTreeMap, BTreeSet};
use std::path::{Component, Path, PathBuf};

use anyhow::{Context, Result, ensure};
use serde::Deserialize;
use serde_json::{Value, json, value::to_raw_value};

use crate::config::Role;
use crate::process::{BuildIdentity, Program};
use crate::values::Types;

#[derive(Deserialize)]
pub(crate) struct Bundle {
    pub version: u32,
    pub contract_revision: String,
    pub host: HostPlan,
    pub types: Types,
    pub programs: Vec<Artifact>,
    pub frontend: Option<Frontend>,
    #[serde(default)]
    pub assets: Vec<BundleAsset>,
    pub auth: Option<Auth>,
    #[serde(default)]
    pub host_config_keys: Vec<String>,
    pub reports: ReportIdentity,
}

/// The identity the CLI expects on the failure reports the Host records.
#[derive(Clone, Deserialize)]
pub(crate) struct ReportIdentity {
    pub schema_revision: String,
    pub producer_version: String,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct HostPlan {
    pub name: String,
    pub workers: Vec<Service>,
    #[serde(default)]
    pub events: Vec<crate::events::Event>,
    #[serde(default)]
    pub observability: Observability,
    #[serde(default)]
    pub security_headers: BTreeMap<String, String>,
    #[serde(default)]
    pub database_max_connections: usize,
    #[serde(default)]
    pub storage_quotas: BTreeMap<String, StorageQuota>,
    #[serde(default)]
    pub authz_checks: BTreeMap<String, AuthzCheck>,
    #[serde(rename = "MCPServers", default)]
    pub mcp_servers: BTreeMap<String, crate::mcp::Manifest>,
    #[serde(default)]
    pub assistants: Vec<crate::assistant::Plan>,
}

/// Declarative per-tenant storage quotas projected from application configuration.
#[derive(Clone, Copy, Debug, Default, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct StorageQuota {
    #[serde(default)]
    pub max_tenant_bytes: u64,
    #[serde(default)]
    pub max_tenant_objects: u64,
}

impl StorageQuota {
    pub(crate) fn is_enabled(self) -> bool {
        self.max_tenant_bytes > 0 || self.max_tenant_objects > 0
    }
}

#[derive(Default, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct Observability {
    pub logs: EndpointFilter,
    pub tracing: EndpointFilter,
}

#[derive(Default, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct EndpointFilter {
    #[serde(default, deserialize_with = "nullable")]
    pub include_endpoints: Vec<String>,
    #[serde(default, deserialize_with = "nullable")]
    pub exclude_endpoints: Vec<String>,
}

#[derive(Deserialize)]
pub(crate) struct BundleAsset {
    pub name: String,
    pub target: PathBuf,
}

#[derive(Deserialize)]
pub(crate) struct Frontend {
    pub root: PathBuf,
    pub reserved: Vec<String>,
    pub upstream: Option<String>,
    #[serde(default)]
    pub csp: Option<crate::csp::FrontendCsp>,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct Auth {
    #[serde(rename = "bootstrap_sql", default)]
    pub bootstrap_sql: String,
    pub enabled: bool,
    #[serde(default)]
    pub error_redirect_path: String,
    #[serde(rename = "GoogleOAuth")]
    pub google_o_auth: GoogleOAuth,
    #[serde(rename = "OIDC", default)]
    pub oidc: Oidc,
    #[serde(rename = "EmailPassword", default)]
    pub email_password: EmailPassword,
    #[serde(rename = "APIKeys", default)]
    pub api_keys: ApiKeys,
    #[serde(default)]
    pub delivery: AuthDelivery,
    pub dev_bootstrap: Bootstrap,
    #[serde(deserialize_with = "nullable")]
    pub connections: Vec<crate::connections::Provider>,
}

#[derive(Deserialize)]
pub(crate) struct GoogleOAuth {
    #[serde(rename = "Enabled")]
    pub enabled: bool,
}

#[derive(Deserialize, Default)]
pub(crate) struct Oidc {
    #[serde(rename = "Enabled", default)]
    pub enabled: bool,
}

#[derive(Deserialize, Default)]
pub(crate) struct EmailPassword {
    #[serde(rename = "Enabled", default)]
    pub enabled: bool,
}

#[derive(Clone, Debug, Deserialize, Default)]
pub(crate) struct ApiKeyProfile {
    #[serde(rename = "KeyPrefix", default)]
    pub key_prefix: String,
    #[serde(rename = "AllowedScopes", default)]
    pub allowed_scopes: BTreeMap<String, Vec<String>>,
    #[serde(rename = "MaxActivePerTenant", default)]
    pub max_active_per_tenant: i32,
    #[serde(rename = "RevokeRoles", default)]
    pub revoke_roles: Vec<String>,
    #[serde(rename = "RateLimit", default)]
    pub rate_limit: Option<RateLimit>,
}

#[derive(Clone, Debug, Deserialize, Default)]
pub(crate) struct ApiKeys {
    #[serde(rename = "Enabled", default)]
    pub enabled: bool,
    #[serde(rename = "KeyPrefix", default)]
    pub key_prefix: String,
    #[serde(rename = "AllowedScopes", default)]
    pub allowed_scopes: BTreeMap<String, Vec<String>>,
    #[serde(rename = "MaxActivePerTenant", default)]
    pub max_active_per_tenant: i32,
    #[serde(rename = "RevokeRoles", default)]
    pub revoke_roles: Vec<String>,
    #[serde(rename = "RateLimit", default)]
    pub rate_limit: Option<RateLimit>,
    #[serde(rename = "Profiles", default)]
    pub profiles: BTreeMap<String, ApiKeyProfile>,
}

#[derive(Clone, Copy)]
pub(crate) struct ResolvedApiKeyProfile<'a> {
    pub name: &'a str,
    pub key_prefix: &'a str,
    pub allowed_scopes: &'a BTreeMap<String, Vec<String>>,
    pub max_active_per_tenant: i32,
    pub revoke_roles: &'a [String],
    pub rate_limit: Option<&'a RateLimit>,
}

impl ApiKeys {
    fn fallback_prefix(&self) -> &str {
        let trimmed = self.key_prefix.trim();
        if trimmed.is_empty() { "ak_" } else { trimmed }
    }

    fn flat_default_profile(&self) -> ResolvedApiKeyProfile<'_> {
        ResolvedApiKeyProfile {
            name: "default",
            key_prefix: self.fallback_prefix(),
            allowed_scopes: &self.allowed_scopes,
            max_active_per_tenant: self.max_active_per_tenant,
            revoke_roles: self.revoke_roles.as_slice(),
            rate_limit: self.rate_limit.as_ref(),
        }
    }

    pub(crate) fn has_flat_config(&self) -> bool {
        !self.allowed_scopes.is_empty()
            || self.max_active_per_tenant > 0
            || !self.revoke_roles.is_empty()
            || self.rate_limit.is_some()
            || !self.key_prefix.trim().is_empty()
    }

    pub(crate) fn verify(&self) -> Result<()> {
        ensure!(
            !(self.profiles.contains_key("default") && self.has_flat_config()),
            "auth.api_keys cannot set both flat policy fields and profiles.default"
        );
        Ok(())
    }

    pub(crate) fn resolve_profile(&self, requested: &str) -> Option<ResolvedApiKeyProfile<'_>> {
        if self.profiles.contains_key("default") && self.has_flat_config() {
            return None;
        }
        let name = requested.trim();
        if self.profiles.is_empty() {
            return if name.is_empty() || name == "default" {
                Some(self.flat_default_profile())
            } else {
                None
            };
        }
        let target = if name.is_empty() {
            if self.profiles.contains_key("default") {
                "default"
            } else if self.profiles.len() == 1 && !self.has_flat_config() {
                self.profiles.keys().next()?.as_str()
            } else if self.has_flat_config() {
                return Some(self.flat_default_profile());
            } else {
                return None;
            }
        } else {
            name
        };
        if let Some((profile_name, profile)) = self.profiles.get_key_value(target) {
            let prefix = profile.key_prefix.trim();
            let key_prefix = if prefix.is_empty() {
                self.fallback_prefix()
            } else {
                prefix
            };
            let revoke_roles = if profile.revoke_roles.is_empty() {
                self.revoke_roles.as_slice()
            } else {
                profile.revoke_roles.as_slice()
            };
            return Some(ResolvedApiKeyProfile {
                name: profile_name.as_str(),
                key_prefix,
                allowed_scopes: &profile.allowed_scopes,
                max_active_per_tenant: profile.max_active_per_tenant,
                revoke_roles,
                rate_limit: profile.rate_limit.as_ref(),
            });
        }
        if target == "default" && self.has_flat_config() {
            return Some(self.flat_default_profile());
        }
        None
    }

    pub(crate) fn all_key_prefixes(&self) -> Vec<&str> {
        let mut out = Vec::new();
        if self.profiles.is_empty() || self.has_flat_config() {
            out.push(self.fallback_prefix());
        }
        for profile in self.profiles.values() {
            let prefix = profile.key_prefix.trim();
            let effective = if prefix.is_empty() {
                self.fallback_prefix()
            } else {
                prefix
            };
            if !out.contains(&effective) {
                out.push(effective);
            }
        }
        if out.is_empty() {
            out.push("ak_");
        }
        out
    }
}

#[derive(Clone, Debug, Deserialize, Default)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct AuthDelivery {
    #[serde(default)]
    pub mode: String,
    #[serde(rename = "WebhookURL", default)]
    pub webhook_url: String,
    #[serde(default)]
    pub webhook_secret_env: String,
    #[serde(default)]
    pub from: String,
    #[serde(rename = "ResendAPIKeyEnv", default)]
    pub resend_api_key_env: String,
    #[serde(rename = "ResendAPIURL", default)]
    pub resend_api_url: String,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct Bootstrap {
    pub enabled: bool,
    #[serde(default)]
    pub default_user_email: String,
    #[serde(rename = "DefaultTenantID")]
    pub default_tenant_id: String,
}

#[derive(Deserialize)]
pub(crate) struct Artifact {
    pub service: String,
    #[serde(default)]
    pub services: Vec<String>,
    pub process: String,
    pub binary: PathBuf,
    pub digest: String,
    pub runtime: String,
    pub identity: BuildIdentity,
    #[serde(default)]
    pub databases: BTreeMap<String, String>,
    #[serde(default)]
    pub config_keys: Vec<String>,
}

impl Artifact {
    pub(crate) fn covers_service(&self, address: &str) -> bool {
        if !self.services.is_empty() {
            self.services.iter().any(|s| s == address)
        } else {
            self.service == address
        }
    }
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct Service {
    pub address: String,
    pub module: String,
    pub name: String,
    pub process: String,
    pub runtime: String,
    pub operations: BTreeMap<String, Operation>,
    pub clients: BTreeMap<String, Client>,
    #[serde(default)]
    pub publishers: BTreeMap<String, String>,
    #[serde(deserialize_with = "nullable")]
    pub bindings: Vec<Binding>,
    pub durable: BTreeMap<String, Durable>,
    #[serde(deserialize_with = "nullable")]
    pub schedules: Vec<Schedule>,
    pub stores: BTreeMap<String, String>,
    #[serde(default)]
    pub egress: Option<EgressPolicy>,
}

#[derive(Clone, Debug, Default, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct EgressPolicy {
    #[serde(default, deserialize_with = "nullable")]
    pub allowed_hosts: Vec<String>,
    #[serde(rename = "AllowHTTP", default)]
    pub allow_http: bool,
    #[serde(default)]
    pub max_response_bytes: u64,
    #[serde(default)]
    pub max_redirects: Option<u8>,
    #[serde(default)]
    pub timeout_nanos: u64,
}

impl Service {
    /// Returns true when a `--services` selector matches this service by
    /// address, short name, module name, or worker process name.
    pub(crate) fn matches_selector(&self, selector: &str) -> bool {
        self.address == selector
            || self.name == selector
            || self.module == selector
            || self.process == selector
    }
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct Operation {
    pub input: String,
    pub outcomes: BTreeMap<String, String>,
    #[serde(default)]
    pub audit: bool,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct Client {
    pub binding: String,
    pub enqueue: bool,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct Binding {
    pub address: String,
    pub operation: String,
    pub visibility: String,
    pub delivery: String,
    pub execution: String,
    #[serde(rename = "HTTP")]
    pub http: Option<Route>,
    #[serde(rename = "MCP", default)]
    pub mcp: bool,

    pub policy: Policy,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct Durable {
    pub operation: String,
    #[serde(default)]
    pub process: String,
    pub registration: Registration,
    #[serde(deserialize_with = "nullable")]
    pub dedupe: Vec<Key>,
    #[serde(deserialize_with = "nullable")]
    pub concurrency: Vec<Key>,
    #[serde(default)]
    pub on_failure: Option<String>,
}

impl Durable {
    pub(crate) fn on_failure_address(&self) -> Option<&str> {
        self.on_failure.as_deref().filter(|value| !value.is_empty())
    }

    pub(crate) fn target_process<'a>(&'a self, service: &'a Service) -> &'a str {
        if self.process.is_empty() {
            service.process.as_str()
        } else {
            self.process.as_str()
        }
    }
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct Registration {
    pub address: String,
    pub engine_address: String,
    pub external_name: String,
    pub service: String,
    pub revision: u32,
    pub default_timeout: u64,
    pub default_lease: u64,
    pub max_attempts: i32,
    pub retry_initial: i64,
    pub retry_max: i64,
    pub retry_backoff: f32,
    pub retry_jitter: f32,
    #[serde(default)]
    pub retry_on_timeout: bool,
    pub success_retention: i64,
    pub failure_retention: i64,
    pub max_concurrency: i32,
    #[serde(default)]
    pub per_key_concurrency: i32,
    #[serde(default)]
    pub fairness: String,
    pub deduplication_retention: i64,
    pub deduplication_conflict: String,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct Schedule {
    pub address: String,
    pub operation: String,
    pub execution: String,
    pub authorization: String,
    pub pipeline: String,
    pub policy: Policy,
    pub input: Value,
    pub timeout: u64,
    pub every: u64,
    pub overlap: String,
    pub catchup_maximum_age: u64,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct Key {
    pub name: String,
    #[serde(rename = "Type")]
    pub ty: String,
}

#[derive(Clone, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct Policy {
    pub binding_address: String,
    pub authorization_strategy: String,
    #[serde(deserialize_with = "nullable")]
    pub authorization_rules: Vec<Rule>,
    #[serde(default)]
    pub authz_check: Option<AuthzCheck>,
    #[serde(default)]
    pub auth_scheme: String,
    #[serde(default)]
    pub rate_limit: Option<RateLimit>,
    #[serde(default)]
    pub security_headers: BTreeMap<String, String>,
    pub total_invocation_timeout_nanos: u64,
    #[serde(default)]
    pub read_timeout_nanos: u64,
    #[serde(default)]
    pub write_timeout_nanos: u64,
    #[serde(default)]
    pub idle_timeout_nanos: u64,
    pub max_request_header_bytes: usize,
    #[serde(rename = "CORS")]
    pub cors: String,
    #[serde(deserialize_with = "nullable")]
    pub allowed_origins: Vec<String>,
    #[serde(default)]
    pub forwarded: String,
    #[serde(default, deserialize_with = "nullable")]
    pub trusted_proxy_prefixes: Vec<String>,
    #[serde(deserialize_with = "nullable")]
    pub transport_statuses: BTreeMap<String, u16>,
}

#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct RateLimit {
    #[serde(default)]
    pub bucket: String,
    #[serde(default)]
    pub per_minute: u32,
    #[serde(default)]
    pub limit: u32,
    #[serde(default)]
    pub window_seconds: u32,
    pub burst: u32,
    pub key: String,
}

impl RateLimit {
    pub(crate) fn effective_limit(&self) -> u32 {
        if self.limit > 0 {
            self.limit
        } else {
            self.per_minute
        }
    }

    pub(crate) fn effective_window_seconds(&self) -> u32 {
        if self.window_seconds > 0 {
            self.window_seconds
        } else {
            60
        }
    }

    pub(crate) fn table_key<'a>(&'a self, binding_address: &'a str) -> std::borrow::Cow<'a, str> {
        let bucket = self.bucket.trim();
        if bucket.is_empty() {
            std::borrow::Cow::Borrowed(binding_address)
        } else {
            std::borrow::Cow::Owned(format!("bucket:{bucket}"))
        }
    }
}

impl Policy {
    pub(crate) fn read_timeout(&self) -> std::time::Duration {
        if self.read_timeout_nanos > 0 {
            std::time::Duration::from_nanos(self.read_timeout_nanos)
        } else {
            crate::http_timeout::DEFAULT_HTTP_READ_TIMEOUT
        }
    }

    pub(crate) fn write_timeout(&self) -> std::time::Duration {
        if self.write_timeout_nanos > 0 {
            std::time::Duration::from_nanos(self.write_timeout_nanos)
        } else {
            crate::http_timeout::DEFAULT_HTTP_WRITE_TIMEOUT
        }
    }

    pub(crate) fn pre_response_write_timeout(&self) -> std::time::Duration {
        let base = self.write_timeout();
        if self.total_invocation_timeout_nanos > 0 {
            let invocation_window = self
                .read_timeout()
                .saturating_add(std::time::Duration::from_nanos(
                    self.total_invocation_timeout_nanos,
                ))
                .saturating_add(std::time::Duration::from_secs(5));
            base.max(invocation_window)
        } else {
            base
        }
    }
}

impl HostPlan {
    pub(crate) fn http_timeouts(&self) -> crate::http_timeout::HttpTimeouts {
        use std::time::Duration;
        let mut max_read = Duration::ZERO;
        let mut max_write = Duration::ZERO;
        let mut max_idle = Duration::ZERO;
        let policies = self
            .workers
            .iter()
            .flat_map(|service| service.bindings.iter())
            .filter(|binding| binding.http.is_some())
            .map(|binding| &binding.policy)
            .chain(self.assistants.iter().map(|assistant| &assistant.policy));
        for policy in policies {
            if policy.read_timeout_nanos > 0 {
                max_read = max_read.max(Duration::from_nanos(policy.read_timeout_nanos));
            }
            if policy.write_timeout_nanos > 0 {
                max_write = max_write.max(Duration::from_nanos(policy.write_timeout_nanos));
            }
            if policy.idle_timeout_nanos > 0 {
                max_idle = max_idle.max(Duration::from_nanos(policy.idle_timeout_nanos));
            }
        }
        let read = max_read.max(crate::http_timeout::DEFAULT_HTTP_READ_TIMEOUT);
        let write = max_write.max(crate::http_timeout::DEFAULT_HTTP_WRITE_TIMEOUT);
        let idle = if max_idle.is_zero() {
            crate::http_timeout::DEFAULT_HTTP_IDLE_TIMEOUT
        } else {
            max_idle
        };
        crate::http_timeout::HttpTimeouts {
            header_read: crate::http_timeout::MAX_HEADER_READ_TIMEOUT,
            read,
            write,
            idle,
        }
    }
}

#[derive(Clone, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct AuthzCheck {
    #[serde(default)]
    pub policy_address: String,
    pub service: String,
    pub operation: String,
    pub resource_key: String,
    pub action: String,
    #[serde(default)]
    pub cache_ttl_nanos: u64,
    #[serde(default, deserialize_with = "nullable")]
    pub invalidate_on: Vec<String>,
}

#[derive(Clone, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct Rule {
    pub effect: String,
    pub expression: String,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct Route {
    pub path: String,
    pub method: String,
    pub access: String,
    #[serde(default)]
    pub tenant_param: String,
    pub path_tail: Option<PathTail>,
    pub request: RequestPlan,
    pub responses: BTreeMap<String, ResponsePlan>,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct PathTail {
    pub minimum_segments: usize,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct RequestPlan {
    #[serde(deserialize_with = "nullable")]
    pub mappings: Vec<Mapping>,
    #[serde(deserialize_with = "nullable")]
    pub context_mappings: Vec<ContextMapping>,
    pub body: Option<BodyPlan>,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct Mapping {
    pub source: String,
    pub name: String,
    pub target: String,
    #[serde(rename = "Type")]
    pub ty: String,
    pub encoding: String,
    pub optional: bool,
    #[serde(deserialize_with = "nullable")]
    pub enum_values: Vec<String>,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct ContextMapping {
    pub source: String,
    pub target: String,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct BodyPlan {
    pub codec: String,
    pub target: String,
    #[serde(deserialize_with = "nullable")]
    pub include: Vec<String>,
    #[serde(deserialize_with = "nullable")]
    pub except: Vec<String>,
    #[serde(deserialize_with = "nullable")]
    pub accepted_media_types: Vec<String>,
    #[serde(deserialize_with = "nullable")]
    pub supported_content_encoding: Vec<String>,
    pub max_compressed_bytes: usize,
    pub max_decompressed_bytes: usize,
    #[serde(deserialize_with = "nullable")]
    pub fields: Vec<Mapping>,
    #[serde(deserialize_with = "nullable")]
    pub multipart_parts: Vec<MultipartPart>,
    pub max_multipart_parts: usize,
    #[serde(default)]
    pub staged: bool,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct MultipartPart {
    pub name: String,
    pub target: String,
    #[serde(rename = "Type")]
    pub ty: String,
    pub kind: String,
    #[serde(deserialize_with = "nullable")]
    pub media_types: Vec<String>,
    pub max_bytes: usize,
    pub multiple: bool,
    pub optional: bool,
    pub retain_filename: bool,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct ResponsePlan {
    pub status: u16,
    pub codec: String,
    #[serde(deserialize_with = "nullable")]
    pub media: Vec<String>,
    pub body: Selection,
    pub stream: bool,
    #[serde(default)]
    pub events: bool,
    pub options: ResponseOptions,
    #[serde(deserialize_with = "nullable")]
    pub headers: Vec<ResponseHeader>,
    #[serde(deserialize_with = "nullable")]
    pub cookies: Vec<ResponseCookie>,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct ResponseOptions {
    pub max_bytes: u64,
    #[serde(deserialize_with = "nullable")]
    pub compression_algorithms: Vec<String>,
    pub compression_threshold: usize,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct ResponseHeader {
    pub name: String,
    pub encoding: String,
    pub value: Selection,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct ResponseCookie {
    pub cookie: Cookie,
    pub value: Selection,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct Cookie {
    pub name: String,
    pub path: String,
    pub domain: String,
    pub max_age: i64,
    pub expires: String,
    pub secure: bool,
    #[serde(rename = "HTTPOnly")]
    pub http_only: bool,
    pub same_site: u8,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct Selection {
    #[serde(deserialize_with = "nullable")]
    pub path: Vec<String>,
    pub optional: bool,
    pub default_empty: bool,
}

pub(crate) fn nullable<'de, D, T>(d: D) -> Result<T, D::Error>
where
    D: serde::Deserializer<'de>,
    T: Deserialize<'de> + Default,
{
    Ok(Option::deserialize(d)?.unwrap_or_default())
}

impl Bundle {
    pub fn verify(&self) -> Result<()> {
        // An application without native services still serves framework
        // routes such as standard authentication.
        ensure!(
            self.version == 1 && !self.contract_revision.is_empty(),
            "invalid worker bundle"
        );
        if let Some(auth) = self.auth.as_ref() {
            auth.api_keys.verify()?;
        }
        for manifest in self.host.mcp_servers.values() {
            manifest.verify(&self.host.workers)?;
        }
        for assistant in &self.host.assistants {
            assistant.verify(&self.host.mcp_servers)?;
        }
        crate::events::verify_events(&self.host.events, &self.host.workers)?;
        crate::durable_lifecycle::verify_durable(&self.host.workers)?;
        if let Some(csp) = self.frontend.as_ref().and_then(|front| front.csp.as_ref()) {
            csp.verify()?;
        }
        for service in &self.host.workers {
            if let Some(policy) = &service.egress {
                crate::egress::verify_policy(&service.address, policy)?;
            }
        }

        let mut names = std::collections::BTreeSet::new();
        let mut covered = std::collections::BTreeSet::new();
        for program in &self.programs {
            ensure!(
                names.insert(&program.process),
                "duplicate worker process in bundle"
            );
            let mut matched_any = false;
            for service in &self.host.workers {
                if service.process == program.process {
                    ensure!(
                        service.runtime == program.runtime
                            && program.covers_service(&service.address),
                        "worker artifact does not match a service declaration"
                    );
                    ensure!(
                        covered.insert(service.address.as_str()),
                        "service is covered by multiple worker artifacts"
                    );
                    matched_any = true;
                } else if service
                    .durable
                    .values()
                    .any(|durable| durable.process == program.process)
                {
                    ensure!(
                        service.runtime == program.runtime
                            && program.covers_service(&service.address),
                        "dedicated compute worker artifact does not match a service declaration"
                    );
                    matched_any = true;
                }
            }
            ensure!(
                matched_any,
                "worker artifact does not match a service declaration"
            );
        }
        for asset in &self.assets {
            ensure!(
                !asset.name.trim().is_empty()
                    && asset
                        .target
                        .components()
                        .all(|c| matches!(c, Component::Normal(_) | Component::CurDir)),
                "bundle asset {} has invalid target path",
                asset.name
            );
        }
        ensure!(
            covered.len() == self.host.workers.len(),
            "bundle does not cover every service"
        );
        self.db_pool_budget()?;
        Ok(())
    }
}

pub(crate) fn project_snapshot(snapshot: &Value, consumer: &str, keys: &[String]) -> Value {
    if snapshot.is_null() {
        return Value::Null;
    }
    let mut scope = snapshot.clone();
    scope["consumer"] = json!(consumer);
    for section in ["secrets", "values"] {
        if let Some(fields) = scope[section].as_object_mut() {
            fields.retain(|key, _| keys.contains(key));
        }
    }
    if let Some(fields) = scope["public"].as_array_mut() {
        fields.retain(|key| {
            key.as_str()
                .is_some_and(|key| keys.iter().any(|entry| entry == key))
        });
    }
    scope
}

pub(crate) fn bundle_path(root: &Path, relative: &Path) -> Result<PathBuf> {
    ensure!(
        relative
            .components()
            .all(|c| matches!(c, Component::Normal(_) | Component::CurDir)),
        "artifact path is outside the bundle"
    );
    let path = root.join(relative).canonicalize()?;
    ensure!(
        path.starts_with(root),
        "artifact path is outside the bundle"
    );
    Ok(path)
}

/// Fixed host PostgreSQL connections beyond the session and event-tx pools:
/// durable shared client, LiveHub LISTEN, assistant command LISTEN, and
/// readiness/maintenance probe.
pub(crate) const HOST_CONTROL_CONNECTIONS: usize = 4;
const MIN_HOST_SESSIONS: usize = 1;
const MIN_HOST_TX_CONNECTIONS: usize = 1;
pub(crate) const MIN_HOST_CONNECTIONS: usize =
    HOST_CONTROL_CONNECTIONS + MIN_HOST_SESSIONS + MIN_HOST_TX_CONNECTIONS;

/// Per-replica PostgreSQL connection limits derived from `database.max_connections`
/// and `--replicas` so `replicas * (host_max_conns() + total_pools * worker_max_open)`
/// can never exceed `database.max_connections`.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) struct DbPoolBudget {
    pub worker_max_open: usize,
    pub worker_max_idle: usize,
    pub host_sessions_max: usize,
    pub host_tx_max: usize,
}

impl DbPoolBudget {
    /// Maximum PostgreSQL connections this host process itself may open:
    /// session pool + event transaction pool + fixed control/LISTEN/probe connections.
    #[cfg(test)]
    pub(crate) const fn host_max_conns(&self) -> usize {
        self.host_sessions_max + self.host_tx_max + HOST_CONTROL_CONNECTIONS
    }

    pub(crate) const fn worker_limits(&self) -> (usize, usize) {
        (self.worker_max_open, self.worker_max_idle)
    }
}

/// Computes per-replica worker and host PostgreSQL connection limits from a
/// deployment-wide connection budget so `replicas * (host_max_conns + sum(worker_pools))`
/// never exceeds PostgreSQL `max_connections`. Rejects budgets that cannot
/// satisfy the minimum required host + worker connections per replica.
#[cfg(test)]
pub(crate) fn compute_db_pool_budget(
    max_connections: usize,
    total_pools: usize,
) -> Result<DbPoolBudget> {
    compute_db_pool_budget_with_replicas(max_connections, total_pools, 1)
}

pub(crate) fn compute_db_pool_budget_with_replicas(
    max_connections: usize,
    total_pools: usize,
    replicas: usize,
) -> Result<DbPoolBudget> {
    compute_db_pool_budget_capped(max_connections, total_pools, replicas, 10)
}

fn compute_db_pool_budget_capped(
    max_connections: usize,
    total_pools: usize,
    replicas: usize,
    max_per_pool: usize,
) -> Result<DbPoolBudget> {
    let replicas = replicas.max(1);
    let max_per_pool = max_per_pool.max(1);
    let explicit = max_connections > 0;
    let total_budget = if explicit { max_connections } else { 80 };
    let replica_budget = total_budget / replicas;
    let default_host_pools = crate::database::SESSIONS + crate::events::MAX_TX_CONNECTIONS;
    let default_host_max = default_host_pools + HOST_CONTROL_CONNECTIONS;
    let min_required = MIN_HOST_CONNECTIONS + total_pools;

    if replica_budget < min_required {
        if explicit || replicas > 1 {
            anyhow::bail!(
                "database.max_connections ({total_budget}) across {replicas} replica(s) gives {replica_budget} connections per replica, below the minimum {min_required} ({MIN_HOST_CONNECTIONS} host + {total_pools} worker pools); increase database.max_connections, lower --replicas, or co-locate services with worker_group"
            );
        }
        return Ok(DbPoolBudget {
            worker_max_open: if total_pools == 0 { 10 } else { 1 },
            worker_max_idle: if total_pools == 0 { 2 } else { 0 },
            host_sessions_max: MIN_HOST_SESSIONS,
            host_tx_max: MIN_HOST_TX_CONNECTIONS,
        });
    }

    // Reserve full host pool ceilings when they fit alongside at least 1
    // connection per worker pool; otherwise scale host session and event-tx
    // pools proportionally so the actual host + worker ceiling fits strictly
    // inside `replica_budget`.
    let (host_sessions_max, host_tx_max) = if replica_budget >= default_host_max + total_pools {
        (crate::database::SESSIONS, crate::events::MAX_TX_CONNECTIONS)
    } else {
        let available_host_pools = replica_budget - HOST_CONTROL_CONNECTIONS - total_pools;
        let max_sessions = crate::database::SESSIONS.min(available_host_pools - MIN_HOST_TX_CONNECTIONS);
        let sessions = ((available_host_pools * crate::database::SESSIONS) / default_host_pools)
            .clamp(MIN_HOST_SESSIONS, max_sessions);
        let tx = (available_host_pools - sessions)
            .clamp(MIN_HOST_TX_CONNECTIONS, crate::events::MAX_TX_CONNECTIONS);
        (sessions, tx)
    };

    let host_reserved = HOST_CONTROL_CONNECTIONS + host_sessions_max + host_tx_max;
    let worker_budget = replica_budget.saturating_sub(host_reserved);
    let (worker_max_open, worker_max_idle) = match worker_budget.checked_div(total_pools) {
        None => (10, 2),
        Some(per_pool) => {
            let max_open = per_pool.clamp(1, max_per_pool);
            let idle_cap = if max_per_pool > 10 { 8 } else { 2 };
            let max_idle = (max_open / 2).min(idle_cap).clamp(0, max_open);
            (max_open, max_idle)
        }
    };
    Ok(DbPoolBudget {
        worker_max_open,
        worker_max_idle,
        host_sessions_max,
        host_tx_max,
    })
}

/// Service partition resolved for a replica from its `role` and optional `--services`.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct ResolvedServices {
    /// Services whose ingress routes (for `all`/`ingress`) or durable/schedule
    /// queues (for `all`/`worker`) are claimed by this replica.
    pub claimed_services: BTreeSet<String>,
    /// Services whose worker processes must run locally in this replica to
    /// execute claimed work, direct sync client calls, and `authz_check`s.
    pub local_process_services: BTreeSet<String>,
    /// Whether this replica runs durable consumers / schedules (`Role::All` or `Role::Worker`).
    pub runs_workers: bool,
}

fn is_durable_delivery(service: &Service, binding: &Binding) -> bool {
    binding.delivery == "enqueue"
        || binding.delivery == "wait"
        || (binding.mcp && service.durable.contains_key(&binding.execution))
}

impl Bundle {
    pub(crate) fn db_pool_budget(&self) -> Result<DbPoolBudget> {
        self.db_pool_budget_for_replicas(1)
    }

    /// Computes per-replica database limits against the full bundle's pool count
    /// (divided across `replicas`) so splitting roles or filtering `--services`
    /// never inflates per-service `max_open_conns` above the `all`-role value.
    pub(crate) fn db_pool_budget_for_replicas(&self, replicas: usize) -> Result<DbPoolBudget> {
        let configured = std::env::var("SCENERY_DB_MAX_CONNECTIONS")
            .ok()
            .and_then(|v| v.trim().parse::<usize>().ok())
            .filter(|&v| v > 0)
            .unwrap_or(self.host.database_max_connections);
        self.db_pool_budget_with(configured, replicas)
    }

    pub(crate) fn db_pool_budget_with(
        &self,
        max_connections: usize,
        replicas: usize,
    ) -> Result<DbPoolBudget> {
        self.db_pool_budget_with_env(max_connections, replicas, |key| std::env::var(key).ok())
    }

    pub(crate) fn db_pool_budget_with_env(
        &self,
        max_connections: usize,
        replicas: usize,
        lookup: impl Fn(&str) -> Option<String>,
    ) -> Result<DbPoolBudget> {
        let standard_auth_pool = usize::from(self.auth.is_some());
        let mut max_hosted_services = 1usize;
        let go_pools = self
            .programs
            .iter()
            .filter(|p| p.runtime == "go")
            .map(|p| {
                max_hosted_services = max_hosted_services.max(p.services.len().max(1));
                // Inside one Go process, db.OpenSQL / db.Get multiplex all
                // schemas sharing one base DSN (search_path stripped) onto one
                // physical pgxpool.Pool. Separate per-service DB URL overrides
                // still count as distinct physical pools, plus standard auth.
                let app_pools = count_go_program_physical_pools(p, &lookup);
                app_pools + standard_auth_pool
            })
            .sum::<usize>();
        let max_per_pool = if max_hosted_services > 1 {
            (10 * max_hosted_services).min(32)
        } else {
            10
        };
        compute_db_pool_budget_capped(max_connections, go_pools, replicas, max_per_pool)
    }

    /// Resolves both `claimed_services` (which ingress routes or durable/schedule
    /// queues this replica claims) and `local_process_services` (which worker
    /// processes must run locally for direct sync calls and `authz_check`s).
    /// Fails fast if any `--services` selector does not match a declared service.
    pub(crate) fn resolve_services(
        &self,
        role: Role,
        requested: Option<&BTreeSet<String>>,
    ) -> Result<ResolvedServices> {
        let claimed_services = if let Some(selectors) = requested {
            let mut matched_services = BTreeSet::new();
            for selector in selectors {
                let mut matched = false;
                for service in &self.host.workers {
                    if service.matches_selector(selector) {
                        matched_services.insert(service.address.clone());
                        matched = true;
                    }
                }
                ensure!(
                    matched,
                    "unknown service {selector:?} in --services; declared services: {}",
                    self.host
                        .workers
                        .iter()
                        .map(|s| s.name.as_str())
                        .collect::<Vec<_>>()
                        .join(", ")
                );
            }
            matched_services
        } else {
            match role {
                Role::All | Role::Ingress => self
                    .host
                    .workers
                    .iter()
                    .map(|service| service.address.clone())
                    .collect(),
                Role::Worker => self
                    .host
                    .workers
                    .iter()
                    .filter(|service| !service.durable.is_empty() || !service.schedules.is_empty())
                    .map(|service| service.address.clone())
                    .collect(),
            }
        };

        let mut local_process_services = BTreeSet::new();
        match role {
            Role::Ingress => {
                for service in &self.host.workers {
                    if !claimed_services.contains(&service.address) {
                        continue;
                    }
                    let has_direct_http = service
                        .bindings
                        .iter()
                        .any(|binding| binding.http.is_some() && !is_durable_delivery(service, binding));
                    let has_direct_mcp = service
                        .bindings
                        .iter()
                        .any(|binding| binding.mcp && !service.durable.contains_key(&binding.execution));
                    if has_direct_http || has_direct_mcp {
                        local_process_services.insert(service.address.clone());
                    }
                    // Ingress evaluates `authz_check` on exposed HTTP/MCP bindings
                    // before both direct calls and durable enqueues/waits, so
                    // check services for ingress-exposed bindings must run locally.
                    for binding in &service.bindings {
                        if (binding.http.is_some() || binding.mcp)
                            && let Some(check) = &binding.policy.authz_check
                        {
                            local_process_services.insert(check.service.clone());
                        }
                    }
                }
                self.expand_local_dependencies(&mut local_process_services);
            }
            Role::Worker | Role::All => {
                local_process_services.clone_from(&claimed_services);
                self.expand_local_dependencies(&mut local_process_services);
            }
        }

        Ok(ResolvedServices {
            claimed_services,
            local_process_services,
            runs_workers: role.runs_workers(),
        })
    }

    /// Selects the worker artifacts that must be spawned locally for this replica.
    pub(crate) fn select_programs(&self, resolved: &ResolvedServices) -> Vec<&Artifact> {
        self.programs
            .iter()
            .filter(|artifact| {
                let is_dedicated_compute = self.host.workers.iter().any(|service| {
                    service.process != artifact.process
                        && service
                            .durable
                            .values()
                            .any(|durable| durable.process == artifact.process)
                });
                if is_dedicated_compute {
                    if !resolved.runs_workers {
                        return false;
                    }
                    return self.host.workers.iter().any(|service| {
                        resolved.claimed_services.contains(&service.address)
                            && service
                                .durable
                                .values()
                                .any(|durable| durable.process == artifact.process)
                    });
                }
                resolved
                    .local_process_services
                    .iter()
                    .any(|service| artifact.covers_service(service))
            })
            .collect()
    }

    /// Transitively adds every service required to execute locally for the
    /// selected set: direct/sync internal clients (excluding `enqueue` and
    /// `delivery = wait` durable bindings, which execute via PostgreSQL) plus
    /// every `authz_check` target service.
    fn expand_local_dependencies(&self, selected: &mut BTreeSet<String>) {
        let mut binding_targets: BTreeMap<&str, (&Service, &Binding)> = BTreeMap::new();
        for service in &self.host.workers {
            for binding in &service.bindings {
                binding_targets.insert(binding.address.as_str(), (service, binding));
            }
        }
        let mut queue: Vec<String> = selected.iter().cloned().collect();
        while let Some(address) = queue.pop() {
            let Some(service) = self.host.workers.iter().find(|s| s.address == address) else {
                continue;
            };
            for binding in &service.bindings {
                if let Some(check) = &binding.policy.authz_check
                    && selected.insert(check.service.clone())
                {
                    queue.push(check.service.clone());
                }
            }
            for schedule in &service.schedules {
                if let Some(check) = &schedule.policy.authz_check
                    && selected.insert(check.service.clone())
                {
                    queue.push(check.service.clone());
                }
            }
            for client in service.clients.values() {
                let Some(&(target_service, target_binding)) =
                    binding_targets.get(client.binding.as_str())
                else {
                    continue;
                };
                // `authz_check` on a target binding runs locally on the caller's
                // replica even when the target binding itself enqueues or waits.
                if let Some(check) = &target_binding.policy.authz_check
                    && selected.insert(check.service.clone())
                {
                    queue.push(check.service.clone());
                }
                if client.enqueue || is_durable_delivery(target_service, target_binding) {
                    continue;
                }
                if selected.insert(target_service.address.clone()) {
                    queue.push(target_service.address.clone());
                }
            }
        }
    }
}

impl Artifact {
    pub fn program_with_db_budget(
        &self,
        root: &Path,
        snapshot: &Value,
        db_budget: Option<(usize, usize)>,
    ) -> Result<Program> {
        self.program_with_db_budget_env(root, snapshot, db_budget, std::env::vars())
    }

    fn program_with_db_budget_env(
        &self,
        root: &Path,
        snapshot: &Value,
        db_budget: Option<(usize, usize)>,
        host_env: impl IntoIterator<Item = (String, String)>,
    ) -> Result<Program> {
        let mut environment: Vec<_> = host_env
            .into_iter()
            .filter(|(key, _)| production_worker_env(key, &self.runtime))
            .map(|(key, value)| format!("{key}={value}"))
            .collect();
        if self.runtime == "go"
            && let Some((max_open, max_idle)) = db_budget
        {
            apply_go_db_budget_env(&mut environment, max_open, max_idle);
        }
        let assets_dir = root.join("assets");
        if assets_dir.is_dir()
            && !environment
                .iter()
                .any(|entry| entry.starts_with("SCENERY_ASSETS_DIR="))
        {
            environment.push(format!("SCENERY_ASSETS_DIR={}", assets_dir.display()));
        }
        // Production hosts authoritatively stamp runtime mode, environment name,
        // and non-local cloud so local-only worker gates fail closed in deployment.
        let runtime_env = snapshot["environment"]
            .as_str()
            .map(str::trim)
            .filter(|v| !v.is_empty())
            .map(str::to_owned)
            .or_else(|| {
                environment.iter().find_map(|entry| {
                    entry
                        .strip_prefix("SCENERY_RUNTIME_ENV=")
                        .or_else(|| entry.strip_prefix("SCENERY_ENV="))
                        .map(str::trim)
                        .filter(|v| !v.is_empty())
                        .map(str::to_owned)
                })
            })
            .unwrap_or_else(|| "production".to_owned());
        set_env_entry(&mut environment, "SCENERY_RUNTIME_MODE", "production");
        set_env_entry(&mut environment, "SCENERY_RUNTIME_ENV", &runtime_env);
        let cloud = environment
            .iter()
            .find_map(|entry| entry.strip_prefix("SCENERY_CLOUD="))
            .map(str::trim)
            .filter(|v| !v.is_empty() && !v.eq_ignore_ascii_case("local"))
            .unwrap_or("production")
            .to_owned();
        set_env_entry(&mut environment, "SCENERY_CLOUD", &cloud);
        environment.sort_unstable();
        let configuration = project_snapshot(snapshot, &self.service, &self.config_keys);
        let startup = match self.runtime.as_str() {
            "go" => (!configuration.is_null())
                .then(|| to_raw_value(&configuration))
                .transpose()?,
            "ts" | "js" | "python" | "rust" => {
                let databases = self
                    .databases
                    .iter()
                    .map(|(name, schema)| Ok((name, service_database(schema)?)))
                    .collect::<Result<BTreeMap<_, _>>>()?;
                Some(to_raw_value(
                    &json!({"config": configuration, "databases": databases}),
                )?)
            }
            _ => anyhow::bail!("unsupported worker runtime"),
        };
        Ok(Program {
            service: self.service.clone(),
            process: self.process.clone(),
            binary: bundle_path(root, &self.binary)?,
            digest: self.digest.clone(),
            runtime: self.runtime.clone(),
            identity: self.identity.clone(),
            environment,
            startup,
            artifact: None,
        })
    }
}

#[derive(Deserialize)]
struct DatabaseRegistry {
    #[serde(default)]
    url: String,
    #[serde(default)]
    schemas: Vec<DatabaseSchemaEntry>,
}

#[derive(Deserialize)]
struct DatabaseSchemaEntry {
    #[serde(default)]
    service: String,
    #[serde(default)]
    schema: String,
    #[serde(default)]
    url: String,
}

fn decode_database_registry(raw: &str) -> Result<Option<DatabaseRegistry>> {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return Ok(None);
    }
    let registry: DatabaseRegistry =
        serde_json::from_str(trimmed).context("invalid SCENERY_DATABASE_JSON")?;
    for entry in &registry.schemas {
        ensure!(
            !entry.service.trim().is_empty() && !entry.url.trim().is_empty(),
            "postgres registry contains an incomplete schema"
        );
    }
    Ok(Some(registry))
}

/// Resolves whether a host/durable PostgreSQL endpoint is configured using the
/// exact same lookup logic as `resolve_app_database_url()`.
/// Returns `Ok(true)` when a host database URL is present, `Ok(false)` when no
/// host database is configured (including service-only `SCENERY_DATABASE_JSON`),
/// and `Err(...)` when `SCENERY_DATABASE_JSON` is malformed.
pub(crate) fn host_database_configured() -> Result<bool> {
    host_database_configured_from(|key| std::env::var(key).ok())
}

pub(crate) fn host_database_configured_from(
    lookup: impl Fn(&str) -> Option<String>,
) -> Result<bool> {
    Ok(resolve_optional_app_database_url_from(lookup)?.is_some())
}

pub(crate) fn resolve_app_database_url() -> Result<String> {
    resolve_app_database_url_from(|key| std::env::var(key).ok())
}

pub(crate) fn resolve_optional_app_database_url_from(
    lookup: impl Fn(&str) -> Option<String>,
) -> Result<Option<String>> {
    if let Some(url) = lookup("DATABASE_URL")
        .map(|value| value.trim().to_owned())
        .filter(|value| !value.is_empty())
    {
        return Ok(Some(url));
    }
    if let Some(raw) = lookup("SCENERY_DATABASE_JSON")
        && let Some(registry) = decode_database_registry(&raw)?
    {
        let url = registry.url.trim();
        if !url.is_empty() {
            return Ok(Some(url.to_owned()));
        }
        if let Some(entry) = registry
            .schemas
            .iter()
            .find(|entry| entry.service.trim() == "scenery" || entry.schema.trim() == "scenery")
        {
            return Ok(Some(entry.url.trim().to_owned()));
        }
    }
    Ok(None)
}

fn resolve_app_database_url_from(lookup: impl Fn(&str) -> Option<String>) -> Result<String> {
    resolve_optional_app_database_url_from(lookup)?
        .ok_or_else(|| anyhow::anyhow!("database is unavailable"))
}

fn service_database(schema: &str) -> Result<String> {
    resolve_service_database_url_from(schema, |key| std::env::var(key).ok())
}

fn resolve_service_database_url_from(
    schema: &str,
    lookup: impl Fn(&str) -> Option<String>,
) -> Result<String> {
    let schema_key = schema.to_ascii_uppercase();
    let key = format!("{schema_key}_DATABASE_URL");
    if let Some(value) = lookup(&key)
        .map(|value| value.trim().to_owned())
        .filter(|value| !value.is_empty())
    {
        return Ok(value);
    }
    let registry = lookup("SCENERY_DATABASE_JSON")
        .map(|raw| decode_database_registry(&raw))
        .transpose()?
        .flatten();
    if let Some(registry) = &registry
        && let Some(entry) = registry
            .schemas
            .iter()
            .find(|entry| entry.schema.trim() == schema || entry.service.trim() == schema)
    {
        return Ok(entry.url.trim().to_owned());
    }
    let base = lookup("DATABASE_URL")
        .map(|value| value.trim().to_owned())
        .filter(|value| !value.is_empty())
        .or_else(|| {
            registry
                .map(|item| item.url.trim().to_owned())
                .filter(|value| !value.is_empty())
        })
        .context("worker database is unavailable")?;
    let mut url = url::Url::parse(&base).context("invalid worker database URL")?;
    let query: Vec<_> = url
        .query_pairs()
        .filter(|(key, _)| key != "search_path")
        .map(|(key, value)| (key.into_owned(), value.into_owned()))
        .collect();
    let path = if schema == "scenery" {
        schema.to_owned()
    } else {
        format!("{schema},scenery")
    };
    url.query_pairs_mut()
        .clear()
        .extend_pairs(query)
        .append_pair("search_path", &path);
    Ok(url.into())
}

fn count_go_program_physical_pools(
    program: &Artifact,
    lookup: &impl Fn(&str) -> Option<String>,
) -> usize {
    if program.databases.is_empty() {
        return 0;
    }
    let mut base_urls = BTreeSet::new();
    let mut uses_default_base = false;
    for schema in program.databases.values() {
        if let Ok(resolved) = resolve_service_database_url_from(schema, lookup) {
            base_urls.insert(canonical_base_database_url(&resolved));
        } else {
            // When DATABASE_URL is absent (for example in offline unit tests),
            // schemas without explicit overrides all share the app's base DSN.
            uses_default_base = true;
        }
    }
    base_urls.len() + usize::from(uses_default_base)
}

fn canonical_base_database_url(raw: &str) -> String {
    let trimmed = raw.trim();
    let Ok(mut url) = url::Url::parse(trimmed) else {
        return format!("raw:{trimmed}");
    };
    if !matches!(url.scheme(), "postgres" | "postgresql") {
        return format!("raw:{trimmed}");
    }
    if let Some(raw_query) = url.query()
        && raw_query.contains(';')
    {
        return format!("raw:{trimmed}");
    }
    if let Some((_, first_search_path)) = url.query_pairs().find(|(key, _)| key == "search_path") {
        let search_path = first_search_path.trim();
        if !search_path.is_empty() && !valid_multiplexed_search_path(search_path) {
            return format!("raw:{trimmed}");
        }
    }
    let mut query: Vec<(String, String)> = url
        .query_pairs()
        .filter(|(key, _)| key != "search_path")
        .map(|(key, value)| (key.into_owned(), value.into_owned()))
        .collect();
    query.sort();
    {
        let mut pairs = url.query_pairs_mut();
        pairs.clear();
        pairs.extend_pairs(query);
    }
    if url.query() == Some("") {
        url.set_query(None);
    }
    format!("shared:{url}")
}

/// Mirrors Go's `internal/postgresdb.validMultiplexedSearchPath` so physical
/// pool accounting matches Go's shared-pool multiplexing and fallback behavior.
fn valid_multiplexed_search_path(path: &str) -> bool {
    if path
        .bytes()
        .any(|b| matches!(b, b';' | b'\'' | b'"' | 0 | b'\r' | b'\n'))
    {
        return false;
    }
    let mut count = 0usize;
    for part in path.split(',') {
        let ident = part.trim();
        if ident.is_empty() {
            return false;
        }
        if !ident
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'_' || b == b'$')
        {
            return false;
        }
        count += 1;
    }
    count > 0
}

/// Applies the verified per-pool Go database limits to a child worker's
/// environment. Any inherited `SCENERY_DB_MAX_OPEN_CONNS` (validated `>= 1`) or
/// `SCENERY_DB_MAX_IDLE_CONNS` override can only tighten the budget, never
/// exceed it.
fn apply_go_db_budget_env(environment: &mut Vec<String>, max_open: usize, max_idle: usize) {
    let budget_open = max_open.max(1);
    let inherited_open = environment
        .iter()
        .find_map(|entry| entry.strip_prefix("SCENERY_DB_MAX_OPEN_CONNS="))
        .and_then(|raw| raw.trim().parse::<usize>().ok())
        .filter(|&value| value >= 1);
    let effective_open = inherited_open.map_or(budget_open, |value| value.min(budget_open));
    set_env_entry(
        environment,
        "SCENERY_DB_MAX_OPEN_CONNS",
        &effective_open.to_string(),
    );

    let budget_idle = max_idle.min(effective_open);
    let inherited_idle = environment
        .iter()
        .find_map(|entry| entry.strip_prefix("SCENERY_DB_MAX_IDLE_CONNS="))
        .and_then(|raw| raw.trim().parse::<usize>().ok());
    let effective_idle = inherited_idle.map_or(budget_idle, |value| value.min(budget_idle));
    set_env_entry(
        environment,
        "SCENERY_DB_MAX_IDLE_CONNS",
        &effective_idle.to_string(),
    );
}

fn set_env_entry(environment: &mut Vec<String>, key: &str, value: &str) {
    let prefix = format!("{key}=");
    environment.retain(|entry| !entry.starts_with(&prefix));
    environment.push(format!("{prefix}{value}"));
}

fn production_worker_env(key: &str, runtime: &str) -> bool {
    if matches!(
        key,
        "SCENERY_ROLE"
            | "SCENERY_SERVICES"
            | "SCENERY_REPLICA_COUNT"
            | "SCENERY_LISTEN_NETWORK"
            | "SCENERY_LISTEN_ADDR"
            | "SCENERY_PROCESS_LINK"
            | "SCENERY_CONFIG_SNAPSHOT_FD"
            | "SCENERY_CONFIG_FILE"
            | "SCENERY_STORAGE_CONFIG"
    ) || key.starts_with("SCENERY_ASSISTANT_")
        || key.starts_with("SCENERY_MCP_")
    {
        return false;
    }
    if runtime != "go"
        && (matches!(key, "DATABASE_URL" | "SCENERY_DATABASE_JSON")
            || key.ends_with("_DATABASE_URL")
            || key.starts_with("SCENERY_DEV_REPORT_"))
    {
        return false;
    }
    match key {
        "DATABASE_URL" | "SCENERY_DATABASE_JSON" => runtime == "go",
        "PATH"
        | "HOME"
        | "USER"
        | "LOGNAME"
        | "SHELL"
        | "TMPDIR"
        | "TMP"
        | "TEMP"
        | "TZ"
        | "LANG"
        | "LANGUAGE"
        | "TERM"
        | "COLORTERM"
        | "NO_COLOR"
        | "CLICOLOR"
        | "CLICOLOR_FORCE"
        | "SSL_CERT_FILE"
        | "SSL_CERT_DIR"
        | "HTTP_PROXY"
        | "HTTPS_PROXY"
        | "NO_PROXY"
        | "http_proxy"
        | "https_proxy"
        | "no_proxy"
        | "XDG_RUNTIME_DIR"
        | "XDG_CACHE_HOME"
        | "XDG_CONFIG_HOME"
        | "XDG_DATA_HOME"
        | "LD_LIBRARY_PATH"
        | "DYLD_LIBRARY_PATH"
        | "DYLD_FALLBACK_LIBRARY_PATH"
        | "GODEBUG"
        | "GOMAXPROCS"
        | "GOMEMLIMIT"
        | "GOGC"
        | "GOTRACEBACK"
        | "GOCOVERDIR" => true,
        _ => {
            key.starts_with("LC_")
                || key.starts_with("SCENERY_")
                || (runtime == "go" && key.ends_with("_DATABASE_URL"))
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::collections::HashMap;

    #[test]
    fn db_pool_budget_scales_down_for_many_workers_and_keeps_defaults_for_few() {
        assert_eq!(compute_db_pool_budget(80, 4).unwrap().worker_limits(), (10, 2));
        assert_eq!(compute_db_pool_budget(80, 28).unwrap().worker_limits(), (2, 1));
        // Host reserves 10 (sessions) + 8 (event tx) + 4 (control/LISTEN/probe) = 22.
        // Budget 120 leaves 98 worker connections across 10 pools -> (9, 2); 130 leaves 108 -> (10, 2).
        assert_eq!(compute_db_pool_budget(120, 10).unwrap().worker_limits(), (9, 2));
        assert_eq!(compute_db_pool_budget(130, 10).unwrap().worker_limits(), (10, 2));
        // Tight budget (40, 20 pools) scales down host session/tx pools proportionally so total <= 40.
        let tight = compute_db_pool_budget(40, 20).unwrap();
        assert_eq!(tight.worker_limits(), (1, 0));
        assert!(tight.host_max_conns() + 20 * tight.worker_max_open <= 40);
        // 40 connections cannot fit MIN_HOST_CONNECTIONS (6) + 35 worker pools -> startup error.
        assert!(compute_db_pool_budget(40, 35).is_err());
        // Zero worker pools still rejects budgets smaller than MIN_HOST_CONNECTIONS.
        assert!(compute_db_pool_budget_with_replicas(10, 0, 2).is_err());
        // Replica divisor scales down per-replica budget so multi-replica pools stay within max_connections.
        assert_eq!(
            compute_db_pool_budget_with_replicas(80, 8, 1)
                .unwrap()
                .worker_limits(),
            (7, 2)
        );
        assert_eq!(
            compute_db_pool_budget_with_replicas(80, 8, 2)
                .unwrap()
                .worker_limits(),
            (2, 1)
        );
        // 40 / 2 = 20 per replica, min required = 6 + 15 = 21 -> startup error.
        assert!(compute_db_pool_budget_with_replicas(40, 15, 2).is_err());
        // Exhaustive invariant check across replicas, pools, and connection ceilings:
        // replicas * (host_max_conns + total_pools * worker_max_open) <= max_connections ALWAYS.
        for max_conns in [12, 20, 30, 40, 60, 80, 100, 120, 200] {
            for replicas in [1, 2, 3, 4, 8] {
                for pools in [0, 1, 4, 8, 10, 16, 24] {
                    match compute_db_pool_budget_with_replicas(max_conns, pools, replicas) {
                        Ok(budget) => {
                            let worker_total = pools * budget.worker_max_open;
                            let per_replica = budget.host_max_conns() + worker_total;
                            assert!(
                                replicas * per_replica <= max_conns,
                                "exceeded max_connections={max_conns} for replicas={replicas} pools={pools}: {budget:?}"
                            );
                            assert!(budget.host_sessions_max >= MIN_HOST_SESSIONS);
                            assert!(budget.host_tx_max >= MIN_HOST_TX_CONNECTIONS);
                            if pools > 0 {
                                assert!(budget.worker_max_open >= 1);
                            }
                        }
                        Err(_) => {
                            assert!(
                                max_conns / replicas < MIN_HOST_CONNECTIONS + pools,
                                "unexpected rejection for max_conns={max_conns} replicas={replicas} pools={pools}"
                            );
                        }
                    }
                }
            }
        }
    }

    #[test]
    fn role_splitting_never_inflates_per_service_db_pool_budget() {
        let bundle: Bundle = serde_json::from_value(json!({
            "version": 1,
            "contract_revision": "c1",
            "types": {},
            "reports": {"schema_revision": "sha256:r", "producer_version": "test"},
            "programs": (0..10).map(|i| json!({
                "service": format!("app/service/s{i}"),
                "process": format!("s{i}"),
                "binary": format!("services/s{i}"),
                "digest": format!("sha256:s{i}"),
                "runtime": "go",
                "databases": {"db": format!("s{i}")},
                "identity": {"contract_revision": "c1", "implementation_revision": "i1", "build_input_digest": "b1", "go_target": "production"}
            })).collect::<Vec<_>>(),
            "host": {"Name": "app", "Workers": [], "DatabaseMaxConnections": 80}
        }))
        .unwrap();
        let all_budget = bundle.db_pool_budget_with(80, 1).unwrap();
        // 80 total - 22 host reserved = 58 worker connections across 10 pools -> max 5 per pool.
        assert_eq!(all_budget.worker_limits(), (5, 2));
        assert!(all_budget.host_max_conns() + 10 * all_budget.worker_max_open <= 80);
        // With 2 replicas: 40 per replica - 22 host reserved = 18 across 10 pools -> max 1 per pool,
        // so 2 * (22 + 10) = 64 <= 80 and per-service max_open never inflates above `all`.
        let split_budget = bundle.db_pool_budget_with(80, 2).unwrap();
        assert!(split_budget.worker_max_open <= all_budget.worker_max_open);
        assert_eq!(split_budget.worker_limits(), (1, 0));
        assert!(2 * (split_budget.host_max_conns() + 10 * split_budget.worker_max_open) <= 80);
    }

    #[test]
    fn packed_go_program_shares_one_physical_pool_across_schemas() {
        let mut databases = BTreeMap::new();
        let mut services = Vec::new();
        for i in 0..20 {
            databases.insert(format!("db_{i}"), format!("schema_{i}"));
            services.push(format!("app/service/s{i}"));
        }
        let bundle: Bundle = serde_json::from_value(json!({
            "version": 1,
            "contract_revision": "c1",
            "types": {},
            "reports": {"schema_revision": "sha256:r", "producer_version": "test"},
            "programs": [{
                "service": "group/packed",
                "services": services,
                "process": "group-packed",
                "binary": "services/group-packed",
                "digest": "sha256:packed",
                "runtime": "go",
                "databases": databases,
                "identity": {"contract_revision": "c1", "implementation_revision": "i1", "build_input_digest": "b1", "go_target": "production"}
            }],
            "host": {"Name": "app", "Workers": [], "DatabaseMaxConnections": 80}
        }))
        .unwrap();
        // 20 schemas sharing DATABASE_URL count as 1 physical shared pool, not 20!
        // With 80 total - 22 host = 58 worker connections -> capped at 32 for packed process.
        let shared_env = HashMap::from([(
            "DATABASE_URL",
            "postgres://user:pass@127.0.0.1:5432/app?sslmode=disable".to_owned(),
        )]);
        let budget = bundle
            .db_pool_budget_with_env(80, 1, |key| shared_env.get(key).cloned())
            .unwrap();
        assert_eq!(budget.worker_limits(), (32, 8));
        assert!(budget.host_max_conns() + budget.worker_max_open <= 80);

        // If one schema overrides to a distinct database host/name, that counts as a 2nd pool.
        let split_env = HashMap::from([
            (
                "DATABASE_URL",
                "postgres://user:pass@127.0.0.1:5432/app?sslmode=disable".to_owned(),
            ),
            (
                "SCHEMA_0_DATABASE_URL",
                "postgres://user:pass@127.0.0.1:5432/other_db?search_path=schema_0,scenery&sslmode=disable".to_owned(),
            ),
        ]);
        let split_budget = bundle
            .db_pool_budget_with_env(80, 1, |key| split_env.get(key).cloned())
            .unwrap();
        // 58 / 2 = 29 connections per physical pool, still <= 80 total.
        assert_eq!(split_budget.worker_limits(), (29, 8));
        assert!(split_budget.host_max_conns() + 2 * split_budget.worker_max_open <= 80);

        // Non-multiplexable search_path values (such as quoted identifiers where Go
        // SplitSearchPath falls back to opening a dedicated pool per URL) must each
        // count as a separate physical pool so max_connections is never exceeded.
        let unmultiplexable_env = HashMap::from([
            (
                "DATABASE_URL",
                "postgres://user:pass@127.0.0.1:5432/app?sslmode=disable".to_owned(),
            ),
            (
                "SCHEMA_0_DATABASE_URL",
                "postgres://user:pass@127.0.0.1:5432/app?search_path=%22schema_0%22,scenery&sslmode=disable".to_owned(),
            ),
            (
                "SCHEMA_1_DATABASE_URL",
                "postgres://user:pass@127.0.0.1:5432/app?search_path=%22schema_1%22,scenery&sslmode=disable".to_owned(),
            ),
            (
                "SCHEMA_2_DATABASE_URL",
                "postgres://user:pass@127.0.0.1:5432/app?search_path=%22schema_2%22,scenery&sslmode=disable".to_owned(),
            ),
        ]);
        let unmultiplexable_budget = bundle
            .db_pool_budget_with_env(80, 1, |key| unmultiplexable_env.get(key).cloned())
            .unwrap();
        // 1 shared pool (remaining schemas) + 3 unmultiplexable dedicated pools = 4 pools.
        // 58 / 4 = 14 connections per pool -> 22 + 4*14 = 78 <= 80.
        assert_eq!(unmultiplexable_budget.worker_limits(), (14, 7));
        assert!(
            unmultiplexable_budget.host_max_conns() + 4 * unmultiplexable_budget.worker_max_open
                <= 80
        );
    }

    #[test]
    fn resolves_database_urls_from_scenery_database_json_without_database_url() {
        let registry = json!({
            "database": "app",
            "url": "postgres://user:pass@127.0.0.1:5432/app?sslmode=disable",
            "schemas": [
                {"service": "orders", "schema": "orders", "url": "postgres://user:pass@127.0.0.1:5432/app?search_path=orders,scenery&sslmode=disable"}
            ]
        })
        .to_string();
        let env = HashMap::from([("SCENERY_DATABASE_JSON", registry)]);
        let lookup = |key: &str| env.get(key).cloned();
        assert_eq!(
            resolve_app_database_url_from(lookup).unwrap(),
            "postgres://user:pass@127.0.0.1:5432/app?sslmode=disable"
        );
        assert_eq!(
            resolve_service_database_url_from("orders", lookup).unwrap(),
            "postgres://user:pass@127.0.0.1:5432/app?search_path=orders,scenery&sslmode=disable"
        );
        assert_eq!(
            resolve_service_database_url_from("billing", lookup).unwrap(),
            "postgres://user:pass@127.0.0.1:5432/app?sslmode=disable&search_path=billing%2Cscenery"
        );

        let incomplete = HashMap::from([(
            "SCENERY_DATABASE_JSON",
            r#"{"url":"postgres://db/app","schemas":[{"service":"orders","schema":"orders","url":""}]}"#.to_owned(),
        )]);
        assert!(resolve_app_database_url_from(|key| incomplete.get(key).cloned()).is_err());
        assert!(host_database_configured_from(|key| incomplete.get(key).cloned()).is_err());

        // Service-only SCENERY_DATABASE_JSON (no top-level url and no `scenery` schema)
        // must report host database as absent (Ok(false)) while still resolving service DBs.
        let service_only = HashMap::from([(
            "SCENERY_DATABASE_JSON",
            json!({
                "schemas": [
                    {"service": "orders", "schema": "orders", "url": "postgres://user:pass@127.0.0.1:5432/orders?sslmode=disable"}
                ]
            })
            .to_string(),
        )]);
        let service_only_lookup = |key: &str| service_only.get(key).cloned();
        assert!(!host_database_configured_from(service_only_lookup).unwrap());
        assert!(resolve_app_database_url_from(service_only_lookup).is_err());
        assert_eq!(
            resolve_service_database_url_from("orders", service_only_lookup).unwrap(),
            "postgres://user:pass@127.0.0.1:5432/orders?sslmode=disable"
        );

        // Explicit `scenery` schema entry counts as a configured host DB.
        let host_schema_only = HashMap::from([(
            "SCENERY_DATABASE_JSON",
            json!({
                "schemas": [
                    {"service": "scenery", "schema": "scenery", "url": "postgres://user:pass@127.0.0.1:5432/scenery?sslmode=disable"}
                ]
            })
            .to_string(),
        )]);
        assert!(host_database_configured_from(|key| host_schema_only.get(key).cloned()).unwrap());

        // Malformed SCENERY_DATABASE_JSON returns Err instead of silently falling back.
        let malformed = HashMap::from([("SCENERY_DATABASE_JSON", "{not-json".to_owned())]);
        assert!(host_database_configured_from(|key| malformed.get(key).cloned()).is_err());

        // Empty env reports absent (Ok(false)).
        let empty: HashMap<&str, String> = HashMap::new();
        assert!(!host_database_configured_from(|key| empty.get(key).cloned()).unwrap());
    }

    #[test]
    fn production_worker_env_strips_host_only_and_non_go_secrets() {
        for forbidden in [
            "SCENERY_ROLE",
            "SCENERY_SERVICES",
            "SCENERY_REPLICA_COUNT",
            "SCENERY_LISTEN_NETWORK",
            "SCENERY_LISTEN_ADDR",
            "SCENERY_PROCESS_LINK",
            "SCENERY_CONFIG_SNAPSHOT_FD",
            "SCENERY_STORAGE_CONFIG",
            "SCENERY_ASSISTANT_RUNTIME_CONFIG",
            "SCENERY_ASSISTANT_TOKEN_KEY",
            "SCENERY_ASSISTANT_TOKEN_KEY_FILE",
            "SCENERY_MCP_BRIDGE_SECRET",
        ] {
            for runtime in ["go", "rust", "ts", "js", "python"] {
                assert!(
                    !production_worker_env(forbidden, runtime),
                    "{forbidden} leaked to {runtime}"
                );
            }
        }
        assert!(production_worker_env("DATABASE_URL", "go"));
        assert!(production_worker_env("SCENERY_DATABASE_JSON", "go"));
        assert!(production_worker_env("ORDERS_DATABASE_URL", "go"));
        assert!(production_worker_env("SCENERY_DEV_REPORT_URL", "go"));
        for secret in [
            "DATABASE_URL",
            "SCENERY_DATABASE_JSON",
            "ORDERS_DATABASE_URL",
            "SCENERY_DEV_REPORT_URL",
            "SCENERY_DEV_REPORT_TOKEN",
        ] {
            assert!(!production_worker_env(secret, "rust"), "{secret}");
            assert!(!production_worker_env(secret, "ts"), "{secret}");
            assert!(!production_worker_env(secret, "python"), "{secret}");
        }
        assert!(production_worker_env("SCENERY_APP_ID", "rust"));
        assert!(production_worker_env("LC_ALL", "ts"));
    }

    #[test]
    fn http_timeouts_keep_host_defaults_when_routes_declare_shorter_limits() {
        let mut short_plan: HostPlan = serde_json::from_value(json!({
            "Name": "test",
            "Workers": [{
                "Address": "app/service/api",
                "Module": "app",
                "Name": "api",
                "Process": "worker-api",
                "Runtime": "go",
                "Operations": {},
                "Clients": {},
                "Durable": {},
                "Schedules": [],
                "Stores": {},
                "Bindings": [{
                    "Address": "api/http/fast",
                    "Operation": "api/op/fast",
                    "Visibility": "",
                    "Delivery": "call",
                    "Execution": "",
                    "Policy": {
                        "BindingAddress": "api/http/fast",
                        "AuthorizationStrategy": "public",
                        "AuthorizationRules": [],
                        "TotalInvocationTimeoutNanos": 0,
                        "ReadTimeoutNanos": 200_000_000u64,
                        "WriteTimeoutNanos": 500_000_000u64,
                        "IdleTimeoutNanos": 0,
                        "MaxRequestHeaderBytes": 0,
                        "CORS": "none",
                        "AllowedOrigins": [],
                        "TransportStatuses": {}
                    },
                    "HTTP": {
                        "Path": "/fast",
                        "Method": "GET",
                        "Access": "public",
                        "Request": {"Mappings": [], "ContextMappings": []},
                        "Responses": {}
                    }
                }]
            }]
        }))
        .unwrap();
        let short = short_plan.http_timeouts();
        assert_eq!(
            short.header_read,
            crate::http_timeout::MAX_HEADER_READ_TIMEOUT
        );
        assert_eq!(short.read, crate::http_timeout::DEFAULT_HTTP_READ_TIMEOUT);
        assert_eq!(short.write, crate::http_timeout::DEFAULT_HTTP_WRITE_TIMEOUT);

        short_plan.workers[0].bindings[0].policy.read_timeout_nanos = 60_000_000_000;
        short_plan.workers[0].bindings[0].policy.write_timeout_nanos = 90_000_000_000;
        let long = short_plan.http_timeouts();
        assert_eq!(
            long.header_read,
            crate::http_timeout::MAX_HEADER_READ_TIMEOUT
        );
        assert_eq!(long.read, std::time::Duration::from_secs(60));
        assert_eq!(long.write, std::time::Duration::from_secs(90));
    }

    #[test]
    fn an_application_without_native_services_is_a_valid_bundle() {
        let mut plan = json!({
            "version":1,"contract_revision":"contract","programs":[],"types":{},
            "reports":{"schema_revision":"sha256:fixture","producer_version":"test"},
            "host":{"Name":"auth-only","Workers":[]},
        });
        let bundle: Bundle = serde_json::from_value(plan.clone()).unwrap();
        bundle.verify().unwrap();
        plan["contract_revision"] = json!("");
        let bundle: Bundle = serde_json::from_value(plan).unwrap();
        assert!(bundle.verify().is_err());
    }

    #[test]
    fn production_program_stamps_non_local_runtime_mode_and_environment() {
        let dir = tempfile::tempdir().unwrap();
        let root = dir.path().canonicalize().unwrap();
        let bin = root.join("worker");
        std::fs::write(&bin, b"fake-worker").unwrap();
        let artifact = Artifact {
            service: "app/service/api".into(),
            services: vec![],
            process: "worker-api".into(),
            binary: PathBuf::from("worker"),
            digest: "sha256:test".into(),
            runtime: "go".into(),
            identity: BuildIdentity {
                contract_revision: "c".into(),
                implementation_revision: "i".into(),
                build_input_digest: "b".into(),
                go_target: "production".into(),
            },
            databases: BTreeMap::new(),
            config_keys: vec![],
        };
        let snapshot = json!({"environment": "staging"});
        let program = artifact
            .program_with_db_budget(&root, &snapshot, None)
            .unwrap();
        assert!(
            program
                .environment
                .iter()
                .any(|e| e == "SCENERY_RUNTIME_MODE=production"),
            "env = {:?}",
            program.environment
        );
        assert!(
            program
                .environment
                .iter()
                .any(|e| e == "SCENERY_RUNTIME_ENV=staging"),
            "env = {:?}",
            program.environment
        );
        assert!(
            !program
                .environment
                .iter()
                .any(|e| e.eq_ignore_ascii_case("SCENERY_CLOUD=local")),
            "production must never report local cloud: {:?}",
            program.environment
        );
        assert!(
            program
                .environment
                .iter()
                .any(|e| e.starts_with("SCENERY_CLOUD=")),
            "production must stamp SCENERY_CLOUD: {:?}",
            program.environment
        );
    }

    #[test]
    fn inherited_db_max_open_conns_is_clamped_to_verified_budget() {
        let dir = tempfile::tempdir().unwrap();
        let root = dir.path().canonicalize().unwrap();
        let bin = root.join("worker");
        std::fs::write(&bin, b"fake-worker").unwrap();
        let artifact = Artifact {
            service: "app/service/api".into(),
            services: vec![],
            process: "worker-api".into(),
            binary: PathBuf::from("worker"),
            digest: "sha256:test".into(),
            runtime: "go".into(),
            identity: BuildIdentity {
                contract_revision: "c".into(),
                implementation_revision: "i".into(),
                build_input_digest: "b".into(),
                go_target: "production".into(),
            },
            databases: BTreeMap::new(),
            config_keys: vec![],
        };
        let snapshot = json!({"environment": "production"});
        let env_value = |env: &[String], key: &str| {
            let prefix = format!("{key}=");
            env.iter()
                .find_map(|entry| entry.strip_prefix(&prefix))
                .map(str::to_owned)
        };

        // Inherited SCENERY_DB_MAX_OPEN_CONNS=10 is clamped down to budget 4.
        let clamped = artifact
            .program_with_db_budget_env(
                &root,
                &snapshot,
                Some((4, 2)),
                [
                    ("SCENERY_DB_MAX_OPEN_CONNS".to_owned(), "10".to_owned()),
                    ("SCENERY_DB_MAX_IDLE_CONNS".to_owned(), "8".to_owned()),
                ],
            )
            .unwrap();
        assert_eq!(
            env_value(&clamped.environment, "SCENERY_DB_MAX_OPEN_CONNS").as_deref(),
            Some("4")
        );
        assert_eq!(
            env_value(&clamped.environment, "SCENERY_DB_MAX_IDLE_CONNS").as_deref(),
            Some("2")
        );

        // Tighter override SCENERY_DB_MAX_OPEN_CONNS=2 (< 4) is preserved.
        let tightened = artifact
            .program_with_db_budget_env(
                &root,
                &snapshot,
                Some((4, 2)),
                [
                    ("SCENERY_DB_MAX_OPEN_CONNS".to_owned(), "2".to_owned()),
                    ("SCENERY_DB_MAX_IDLE_CONNS".to_owned(), "1".to_owned()),
                ],
            )
            .unwrap();
        assert_eq!(
            env_value(&tightened.environment, "SCENERY_DB_MAX_OPEN_CONNS").as_deref(),
            Some("2")
        );
        assert_eq!(
            env_value(&tightened.environment, "SCENERY_DB_MAX_IDLE_CONNS").as_deref(),
            Some("1")
        );

        // Invalid or zero overrides cannot bypass the budget and fall back to budget ceiling.
        for bad in ["0", "-2", "not-a-number", ""] {
            let fallback = artifact
                .program_with_db_budget_env(
                    &root,
                    &snapshot,
                    Some((4, 2)),
                    [("SCENERY_DB_MAX_OPEN_CONNS".to_owned(), bad.to_owned())],
                )
                .unwrap();
            assert_eq!(
                env_value(&fallback.environment, "SCENERY_DB_MAX_OPEN_CONNS").as_deref(),
                Some("4"),
                "invalid override {bad:?} must fall back to verified budget"
            );
        }
    }

    #[test]
    fn role_and_services_filter_active_services_and_spawned_programs() {
        let bundle: Bundle = serde_json::from_value(json!({
            "version": 1,
            "contract_revision": "c1",
            "types": {},
            "reports": {"schema_revision": "sha256:r", "producer_version": "test"},
            "programs": [
                {
                    "service": "app/service/api",
                    "process": "api",
                    "binary": "services/api",
                    "digest": "sha256:api",
                    "runtime": "go",
                    "identity": {"contract_revision": "c1", "implementation_revision": "i1", "build_input_digest": "b1", "go_target": "production"}
                },
                {
                    "service": "app/service/helper",
                    "process": "helper",
                    "binary": "services/helper",
                    "digest": "sha256:helper",
                    "runtime": "go",
                    "identity": {"contract_revision": "c1", "implementation_revision": "i2", "build_input_digest": "b2", "go_target": "production"}
                },
                {
                    "service": "app/service/jobs",
                    "process": "jobs",
                    "binary": "services/jobs",
                    "digest": "sha256:jobs",
                    "runtime": "python",
                    "identity": {"contract_revision": "c1", "implementation_revision": "i3", "build_input_digest": "b3", "go_target": "python"}
                }
            ],
            "host": {
                "Name": "app",
                "Workers": [
                    {
                        "Address": "app/service/api",
                        "Module": "api",
                        "Name": "api",
                        "Process": "api",
                        "Runtime": "go",
                        "Operations": {},
                        "Clients": {
                            "helper": {"Binding": "helper/rpc/lookup", "Enqueue": false},
                            "jobs": {"Binding": "jobs/async/run", "Enqueue": true}
                        },
                        "Bindings": [{
                            "Address": "api/http/get",
                            "Operation": "api/op/get",
                            "Visibility": "public",
                            "Delivery": "call",
                            "Execution": "",
                            "Policy": {
                                "BindingAddress": "api/http/get",
                                "AuthorizationStrategy": "public",
                                "AuthorizationRules": [],
                                "TotalInvocationTimeoutNanos": 0,
                                "MaxRequestHeaderBytes": 0,
                                "CORS": "none",
                                "AllowedOrigins": [],
                                "TransportStatuses": {}
                            },
                            "HTTP": {
                                "Path": "/items",
                                "Method": "GET",
                                "Access": "public",
                                "Request": {"Mappings": [], "ContextMappings": []},
                                "Responses": {}
                            }
                        }],
                        "Durable": {},
                        "Schedules": [],
                        "Stores": {}
                    },
                    {
                        "Address": "app/service/helper",
                        "Module": "helper",
                        "Name": "helper",
                        "Process": "helper",
                        "Runtime": "go",
                        "Operations": {},
                        "Clients": {},
                        "Bindings": [{
                            "Address": "helper/rpc/lookup",
                            "Operation": "helper/op/lookup",
                            "Visibility": "internal",
                            "Delivery": "call",
                            "Execution": "",
                            "Policy": {
                                "BindingAddress": "helper/rpc/lookup",
                                "AuthorizationStrategy": "public",
                                "AuthorizationRules": [],
                                "TotalInvocationTimeoutNanos": 0,
                                "MaxRequestHeaderBytes": 0,
                                "CORS": "none",
                                "AllowedOrigins": [],
                                "TransportStatuses": {}
                            },
                            "HTTP": null
                        }],
                        "Durable": {},
                        "Schedules": [],
                        "Stores": {}
                    },
                    {
                        "Address": "app/service/jobs",
                        "Module": "jobs",
                        "Name": "jobs",
                        "Process": "jobs",
                        "Runtime": "python",
                        "Operations": {},
                        "Clients": {},
                        "Bindings": [{
                            "Address": "jobs/async/run",
                            "Operation": "jobs/op/run",
                            "Visibility": "public",
                            "Delivery": "enqueue",
                            "Execution": "jobs/exec/run",
                            "Policy": {
                                "BindingAddress": "jobs/async/run",
                                "AuthorizationStrategy": "public",
                                "AuthorizationRules": [],
                                "TotalInvocationTimeoutNanos": 0,
                                "MaxRequestHeaderBytes": 0,
                                "CORS": "none",
                                "AllowedOrigins": [],
                                "TransportStatuses": {}
                            },
                            "HTTP": {
                                "Path": "/jobs",
                                "Method": "POST",
                                "Access": "public",
                                "Request": {"Mappings": [], "ContextMappings": []},
                                "Responses": {}
                            }
                        }],
                        "Durable": {
                            "jobs/exec/run": {
                                "Operation": "jobs/op/run",
                                "Registration": {
                                    "Address": "jobs/exec/run",
                                    "EngineAddress": "jobs/engine",
                                    "ExternalName": "jobs.run",
                                    "Service": "jobs",
                                    "Revision": 1,
                                    "DefaultTimeout": 60000000000u64,
                                    "DefaultLease": 30000000000u64,
                                    "MaxAttempts": 3,
                                    "RetryInitial": 1000000000,
                                    "RetryMax": 60000000000i64,
                                    "RetryBackoff": 2.0,
                                    "RetryJitter": 0.1,
                                    "SuccessRetention": 0,
                                    "FailureRetention": 0,
                                    "MaxConcurrency": 2,
                                    "DeduplicationRetention": 0,
                                    "DeduplicationConflict": "return_existing"
                                },
                                "Dedupe": [],
                                "Concurrency": []
                            }
                        },
                        "Schedules": [],
                        "Stores": {}
                    }
                ]
            }
        }))
        .unwrap();

        // Ingress without --services routes all HTTP endpoints (including enqueue)
        // but only spawns api + its sync dependency helper, not the durable-only jobs worker.
        let ingress = bundle.resolve_services(Role::Ingress, None).unwrap();
        assert_eq!(ingress.claimed_services.len(), 3);
        let ingress_procs: Vec<&str> = bundle
            .select_programs(&ingress)
            .into_iter()
            .map(|p| p.process.as_str())
            .collect();
        assert_eq!(ingress_procs, vec!["api", "helper"]);

        // Worker without --services spawns only durable/background services.
        let worker = bundle.resolve_services(Role::Worker, None).unwrap();
        assert_eq!(
            worker.claimed_services,
            BTreeSet::from(["app/service/jobs".to_owned()])
        );
        let worker_procs: Vec<&str> = bundle
            .select_programs(&worker)
            .into_iter()
            .map(|p| p.process.as_str())
            .collect();
        assert_eq!(worker_procs, vec!["jobs"]);

        // Explicit --services keeps claimed_services strictly scoped while spawning
        // transitive sync dependencies locally.
        let explicit = BTreeSet::from(["api".to_owned()]);
        let filtered = bundle
            .resolve_services(Role::Ingress, Some(&explicit))
            .unwrap();
        assert_eq!(
            filtered.claimed_services,
            BTreeSet::from(["app/service/api".to_owned()])
        );
        assert_eq!(
            filtered.local_process_services,
            BTreeSet::from(["app/service/api".to_owned(), "app/service/helper".to_owned()])
        );
        let filtered_procs: Vec<&str> = bundle
            .select_programs(&filtered)
            .into_iter()
            .map(|p| p.process.as_str())
            .collect();
        assert_eq!(filtered_procs, vec!["api", "helper"]);

        let unknown = BTreeSet::from(["nonexistent".to_owned()]);
        assert!(bundle.resolve_services(Role::Worker, Some(&unknown)).is_err());
    }

    #[test]
    fn service_dependency_resolution_handles_sync_authz_check_and_wait_delivery() {
        let base_policy = |addr: &str, authz_service: Option<&str>| {
            let mut policy = json!({
                "BindingAddress": addr,
                "AuthorizationStrategy": "public",
                "AuthorizationRules": [],
                "TotalInvocationTimeoutNanos": 0,
                "MaxRequestHeaderBytes": 0,
                "CORS": "none",
                "AllowedOrigins": [],
                "TransportStatuses": {}
            });
            if let Some(svc) = authz_service {
                policy["AuthzCheck"] = json!({
                    "Service": svc,
                    "Operation": "authz/op/check",
                    "ResourceKey": "id",
                    "Action": "read"
                });
            }
            policy
        };
        let durable_reg = |name: &str| {
            json!({
                "Operation": format!("{name}/op/run"),
                "Registration": {
                    "Address": format!("{name}/exec/run"),
                    "EngineAddress": format!("{name}/engine"),
                    "ExternalName": format!("{name}.run"),
                    "Service": name,
                    "Revision": 1,
                    "DefaultTimeout": 60000000000u64,
                    "DefaultLease": 30000000000u64,
                    "MaxAttempts": 3,
                    "RetryInitial": 1000000000,
                    "RetryMax": 60000000000i64,
                    "RetryBackoff": 2.0,
                    "RetryJitter": 0.1,
                    "SuccessRetention": 0,
                    "FailureRetention": 0,
                    "MaxConcurrency": 1,
                    "DeduplicationRetention": 0,
                    "DeduplicationConflict": "return_existing"
                },
                "Dedupe": [],
                "Concurrency": []
            })
        };
        let artifact = |name: &str, runtime: &str| {
            json!({
                "service": format!("app/service/{name}"),
                "process": name,
                "binary": format!("services/{name}"),
                "digest": format!("sha256:{name}"),
                "runtime": runtime,
                "identity": {"contract_revision": "c1", "implementation_revision": "i1", "build_input_digest": "b1", "go_target": runtime}
            })
        };
        let bundle: Bundle = serde_json::from_value(json!({
            "version": 1,
            "contract_revision": "c1",
            "types": {},
            "reports": {"schema_revision": "sha256:r", "producer_version": "test"},
            "programs": [
                artifact("api", "go"),
                artifact("jobs", "python"),
                artifact("helper", "go"),
                artifact("authz", "go"),
                artifact("waiter", "python")
            ],
            "host": {
                "Name": "app",
                "Workers": [
                    {
                        "Address": "app/service/api",
                        "Module": "api",
                        "Name": "api",
                        "Process": "api",
                        "Runtime": "go",
                        "Operations": {},
                        "Clients": {
                            // Calls waiter with Enqueue=false, but waiter/rpc/wait has Delivery="wait"!
                            "waiter": {"Binding": "waiter/rpc/wait", "Enqueue": false}
                        },
                        "Bindings": [{
                            "Address": "api/http/get",
                            "Operation": "api/op/get",
                            "Visibility": "public",
                            "Delivery": "call",
                            "Execution": "",
                            "Policy": base_policy("api/http/get", None),
                            "HTTP": {
                                "Path": "/api/items",
                                "Method": "GET",
                                "Access": "public",
                                "Request": {"Mappings": [], "ContextMappings": []},
                                "Responses": {}
                            }
                        }],
                        "Durable": {},
                        "Schedules": [],
                        "Stores": {}
                    },
                    {
                        "Address": "app/service/jobs",
                        "Module": "jobs",
                        "Name": "jobs",
                        "Process": "jobs",
                        "Runtime": "python",
                        "Operations": {},
                        "Clients": {
                            "helper": {"Binding": "helper/rpc/lookup", "Enqueue": false}
                        },
                        "Bindings": [],
                        "Durable": {"jobs/exec/run": durable_reg("jobs")},
                        "Schedules": [],
                        "Stores": {}
                    },
                    {
                        // Helper also has its own durable task AND its binding has an authz_check!
                        "Address": "app/service/helper",
                        "Module": "helper",
                        "Name": "helper",
                        "Process": "helper",
                        "Runtime": "go",
                        "Operations": {},
                        "Clients": {},
                        "Bindings": [{
                            "Address": "helper/rpc/lookup",
                            "Operation": "helper/op/lookup",
                            "Visibility": "internal",
                            "Delivery": "call",
                            "Execution": "",
                            "Policy": base_policy("helper/rpc/lookup", Some("app/service/authz")),
                            "HTTP": null
                        }],
                        "Durable": {"helper/exec/run": durable_reg("helper")},
                        "Schedules": [],
                        "Stores": {}
                    },
                    {
                        "Address": "app/service/authz",
                        "Module": "authz",
                        "Name": "authz",
                        "Process": "authz",
                        "Runtime": "go",
                        "Operations": {},
                        "Clients": {},
                        "Bindings": [],
                        "Durable": {},
                        "Schedules": [],
                        "Stores": {}
                    },
                    {
                        // Durable-only service invoked via delivery="wait" from api.
                        "Address": "app/service/waiter",
                        "Module": "waiter",
                        "Name": "waiter",
                        "Process": "waiter",
                        "Runtime": "python",
                        "Operations": {},
                        "Clients": {},
                        "Bindings": [{
                            "Address": "waiter/rpc/wait",
                            "Operation": "waiter/op/run",
                            "Visibility": "internal",
                            "Delivery": "wait",
                            "Execution": "waiter/exec/run",
                            "Policy": base_policy("waiter/rpc/wait", None),
                            "HTTP": null
                        }],
                        "Durable": {"waiter/exec/run": durable_reg("waiter")},
                        "Schedules": [],
                        "Stores": {}
                    }
                ]
            }
        }))
        .unwrap();

        // Case 1: worker --services jobs claims ONLY jobs' durable queue,
        // while spawning jobs + sync dep helper + helper's authz_check service authz.
        let worker_filtered = bundle
            .resolve_services(Role::Worker, Some(&BTreeSet::from(["jobs".to_owned()])))
            .unwrap();
        assert_eq!(
            worker_filtered.claimed_services,
            BTreeSet::from(["app/service/jobs".to_owned()])
        );
        assert_eq!(
            worker_filtered.local_process_services,
            BTreeSet::from([
                "app/service/jobs".to_owned(),
                "app/service/helper".to_owned(),
                "app/service/authz".to_owned(),
            ])
        );
        let worker_filtered_procs: Vec<&str> = bundle
            .select_programs(&worker_filtered)
            .into_iter()
            .map(|p| p.process.as_str())
            .collect();
        assert_eq!(worker_filtered_procs, vec!["jobs", "helper", "authz"]);

        // Case 2: default worker (no --services) claims durable services and includes
        // authz_check targets in local_process_services without claiming authz as durable.
        let worker_default = bundle.resolve_services(Role::Worker, None).unwrap();
        assert_eq!(
            worker_default.claimed_services,
            BTreeSet::from([
                "app/service/jobs".to_owned(),
                "app/service/helper".to_owned(),
                "app/service/waiter".to_owned(),
            ])
        );
        assert!(
            worker_default
                .local_process_services
                .contains("app/service/authz")
        );
        assert!(!worker_default.claimed_services.contains("app/service/authz"));

        // Case 3: default ingress does NOT pull durable-only `waiter` into local_process_services
        // even though `api` has an internal client calling `waiter/rpc/wait` (`delivery = "wait"`).
        let ingress_default = bundle.resolve_services(Role::Ingress, None).unwrap();
        assert!(
            !ingress_default
                .local_process_services
                .contains("app/service/waiter")
        );
        let ingress_procs: Vec<&str> = bundle
            .select_programs(&ingress_default)
            .into_iter()
            .map(|p| p.process.as_str())
            .collect();
        assert_eq!(ingress_procs, vec!["api"]);
    }

    #[test]
    fn dedicated_compute_worker_artifact_verifies_and_spawns_only_for_worker_role() {
        let raw = r#"{
            "version": 1,
            "contract_revision": "rev-compute",
            "reports": { "schema_revision": "r1", "producer_version": "0.1" },
            "types": {},
            "programs": [
                {
                    "service": "designs/service/designs",
                    "services": ["designs/service/designs"],
                    "process": "worker-designs",
                    "binary": "services/worker-designs",
                    "digest": "sha256:aaa",
                    "runtime": "go",
                    "identity": {
                        "contract_revision": "rev-compute",
                        "implementation_revision": "imp-1",
                        "build_input_digest": "in-1",
                        "go_target": "dev"
                    }
                },
                {
                    "service": "designs/service/designs#compute",
                    "services": ["designs/service/designs"],
                    "process": "compute-designs",
                    "binary": "services/compute-designs",
                    "digest": "sha256:aaa",
                    "runtime": "go",
                    "identity": {
                        "contract_revision": "rev-compute",
                        "implementation_revision": "imp-1",
                        "build_input_digest": "in-1",
                        "go_target": "dev"
                    }
                }
            ],
            "host": {
                "Name": "app",
                "Workers": [
                    {
                        "Address": "designs/service/designs",
                        "Module": "designs",
                        "Name": "designs",
                        "Process": "worker-designs",
                        "Runtime": "go",
                        "Operations": {
                            "designs/operation/read": { "Input": "json", "Outcomes": {"result.ok": "json"} },
                            "designs/operation/simulate": { "Input": "json", "Outcomes": {"result.ok": "json"} }
                        },
                        "Clients": {},
                        "Bindings": [
                            {
                                "Address": "designs/binding/read",
                                "Operation": "designs/operation/read",
                                "Visibility": "public",
                                "Delivery": "call",
                                "Execution": "",
                                "HTTP": {
                                    "Path": "/designs",
                                    "Method": "GET",
                                    "Access": "public",
                                    "Request": { "Mappings": [], "ContextMappings": [], "TransportStatuses": {} },
                                    "Responses": {}
                                },
                                "Policy": {
                                    "BindingAddress": "designs/binding/read",
                                    "AuthorizationStrategy": "public",
                                    "AuthorizationRules": [],
                                    "TotalInvocationTimeoutNanos": 1000000000,
                                    "MaxRequestHeaderBytes": 0,
                                    "CORS": "none",
                                    "AllowedOrigins": [],
                                    "TransportStatuses": {}
                                }
                            }
                        ],
                        "Durable": {
                            "designs/execution/simulate_durable": {
                                "Operation": "designs/operation/simulate",
                                "Process": "compute-designs",
                                "Registration": {
                                    "Address": "designs/execution/simulate_durable",
                                    "EngineAddress": "app/execution_engine/jobs",
                                    "ExternalName": "designs.simulate",
                                    "Service": "designs",
                                    "Revision": 1,
                                    "DefaultTimeout": 60000000000,
                                    "DefaultLease": 30000000000,
                                    "MaxAttempts": 3,
                                    "RetryInitial": 1000000000,
                                    "RetryMax": 10000000000,
                                    "RetryBackoff": 2.0,
                                    "RetryJitter": 0.1,
                                    "SuccessRetention": 1000000000,
                                    "FailureRetention": 1000000000,
                                    "MaxConcurrency": 2,
                                    "PerKeyConcurrency": 1,
                                    "Fairness": "round_robin",
                                    "DeduplicationRetention": 1000000000,
                                    "DeduplicationConflict": "return_existing"
                                },
                                "Dedupe": [],
                                "Concurrency": []
                            }
                        },
                        "Schedules": [],
                        "Stores": {}
                    }
                ]
            }
        }"#;
        let bundle: Bundle = serde_json::from_str(raw).unwrap();
        bundle.verify().expect("dedicated compute artifact must verify");

        let ingress = bundle.resolve_services(Role::Ingress, None).unwrap();
        let ingress_procs: Vec<&str> = bundle
            .select_programs(&ingress)
            .into_iter()
            .map(|p| p.process.as_str())
            .collect();
        assert_eq!(ingress_procs, vec!["worker-designs"]);

        let worker = bundle.resolve_services(Role::Worker, None).unwrap();
        let worker_procs: Vec<&str> = bundle
            .select_programs(&worker)
            .into_iter()
            .map(|p| p.process.as_str())
            .collect();
        assert_eq!(worker_procs, vec!["worker-designs", "compute-designs"]);
    }
}
