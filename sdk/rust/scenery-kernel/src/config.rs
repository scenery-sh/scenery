//! Production startup configuration: command-line arguments, the runtime
//! configuration snapshot, and the `{"$env": "NAME"}` references that let a
//! container or service manager inject secrets through its environment.

use std::collections::BTreeSet;
use std::ffi::{OsStr, OsString};
use std::fs::File;
use std::io::Read;
use std::os::fd::{FromRawFd, OwnedFd, RawFd};
use std::os::unix::ffi::OsStrExt;
use std::path::{Path, PathBuf};

use anyhow::{Context, Result, bail, ensure};
use base64::Engine;
use base64::engine::general_purpose::STANDARD;
use serde_json::Value;

use crate::process::CONFIG_SNAPSHOT_FD;
use crate::values;

/// Names a runtime configuration snapshot file when `--config` is absent.
pub(crate) const CONFIG_FILE: &str = "SCENERY_CONFIG_FILE";
/// The listener address when neither `--listen` nor `--port` is given.
pub(crate) const LISTEN_ADDR: &str = "SCENERY_LISTEN_ADDR";
/// `tcp` (the default) or `unix`.
pub(crate) const LISTEN_NETWORK: &str = "SCENERY_LISTEN_NETWORK";
/// Runtime role: `all` (default), `ingress`, or `worker`.
pub(crate) const ROLE: &str = "SCENERY_ROLE";
/// Optional comma-separated list of services to run in this process.
pub(crate) const SERVICES: &str = "SCENERY_SERVICES";
/// Optional replica count divisor for shared PostgreSQL connection budgeting.
pub(crate) const REPLICA_COUNT: &str = "SCENERY_REPLICA_COUNT";

/// Runtime role determining which subsystems a kernel instance runs.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub(crate) enum Role {
    #[default]
    All,
    Ingress,
    Worker,
}

impl Role {
    pub(crate) fn parse(raw: &str) -> Result<Self> {
        match raw.trim().to_ascii_lowercase().as_str() {
            "all" => Ok(Self::All),
            "ingress" => Ok(Self::Ingress),
            "worker" => Ok(Self::Worker),
            other => bail!("unsupported --role {other:?}; expected all, ingress, or worker"),
        }
    }

    pub(crate) fn as_str(self) -> &'static str {
        match self {
            Self::All => "all",
            Self::Ingress => "ingress",
            Self::Worker => "worker",
        }
    }

    /// Returns true when this role exposes public HTTP/frontend/auth/SSE ingress.
    pub(crate) fn serves_ingress(self) -> bool {
        matches!(self, Self::All | Self::Ingress)
    }

    /// Returns true when this role claims durable jobs and runs schedules.
    pub(crate) fn runs_workers(self) -> bool {
        matches!(self, Self::All | Self::Worker)
    }
}

fn parse_services_list(raw: &str) -> Result<BTreeSet<String>> {
    let mut services = BTreeSet::new();
    for entry in raw.split(',') {
        let name = entry.trim();
        ensure!(!name.is_empty(), "empty service name in --services");
        services.insert(name.to_owned());
    }
    ensure!(!services.is_empty(), "empty value for --services");
    Ok(services)
}

const SNAPSHOT_LIMIT: u64 = 4 << 20;
const SNAPSHOT_KIND: &str = "scenery.config.snapshot";
const DEFAULT_LISTEN: &str = "127.0.0.1:4000";

/// Reads one environment variable. Production passes `std::env::var_os`;
/// tests pass a fixed map, so they never mutate the process environment.
pub(crate) type Lookup<'a> = &'a dyn Fn(&str) -> Option<OsString>;

/// The arguments of a production host: `--listen <address>`,
/// `--port <port>` (loopback only), `--config <path>`, `--role <all|ingress|worker>`,
/// `--services <svc1,svc2>`, and `--replicas <count>`. Each also takes the
/// `--name=value` form and Go's single-dash spelling.
#[derive(Debug, Default, PartialEq)]
pub(crate) struct Arguments {
    pub listen: Option<String>,
    pub port: Option<u16>,
    pub config: Option<PathBuf>,
    pub role: Option<Role>,
    pub services: Option<BTreeSet<String>>,
    pub replicas: Option<usize>,
}

impl Arguments {
    pub(crate) fn parse(args: impl IntoIterator<Item = OsString>) -> Result<Self> {
        let mut parsed = Self::default();
        let mut args = args.into_iter();
        while let Some(arg) = args.next() {
            let arg = arg.into_string().ok().context("invalid host argument")?;
            let (name, assigned) = arg
                .split_once('=')
                .map_or((arg.as_str(), None), |(key, value)| (key, Some(value)));
            let name = name.strip_prefix("--").or_else(|| name.strip_prefix('-'));
            let Some(name @ ("listen" | "port" | "config" | "role" | "services" | "replicas")) =
                name
            else {
                bail!("unknown host argument {arg}");
            };
            let value = match assigned {
                Some(value) => value.to_owned(),
                None => args
                    .next()
                    .and_then(|value| value.into_string().ok())
                    .with_context(|| format!("missing value for --{name}"))?,
            };
            ensure!(!value.is_empty(), "empty value for --{name}");
            let duplicate = match name {
                "listen" => parsed.listen.replace(value).is_some(),
                "port" => parsed
                    .port
                    .replace(value.parse().context("invalid --port")?)
                    .is_some(),
                "role" => parsed.role.replace(Role::parse(&value)?).is_some(),
                "services" => parsed
                    .services
                    .replace(parse_services_list(&value)?)
                    .is_some(),
                "replicas" => {
                    let count: usize = value.parse().context("invalid --replicas")?;
                    ensure!(count > 0, "--replicas must be at least 1");
                    parsed.replicas.replace(count).is_some()
                }
                _ => parsed.config.replace(PathBuf::from(value)).is_some(),
            };
            ensure!(!duplicate, "--{name} is given more than once");
        }
        ensure!(
            parsed.listen.is_none() || parsed.port.is_none(),
            "--listen and --port are mutually exclusive"
        );
        Ok(parsed)
    }

    /// Resolves the replica count divisor from `--replicas`, then `SCENERY_REPLICA_COUNT`,
    /// defaulting to `1`.
    pub(crate) fn resolve_replicas(&self, lookup: Lookup) -> Result<usize> {
        if let Some(replicas) = self.replicas {
            return Ok(replicas);
        }
        if let Some(raw) = lookup(REPLICA_COUNT) {
            let text = raw
                .into_string()
                .map_err(|_| anyhow::anyhow!("invalid {REPLICA_COUNT} environment variable"))?;
            let trimmed = text.trim();
            if !trimmed.is_empty() {
                let count: usize = trimmed
                    .parse()
                    .with_context(|| format!("invalid {REPLICA_COUNT} value {trimmed:?}"))?;
                ensure!(count > 0, "{REPLICA_COUNT} must be at least 1");
                return Ok(count);
            }
        }
        Ok(1)
    }

    /// Resolves the runtime role from `--role`, then `SCENERY_ROLE`, defaulting to `Role::All`.
    pub(crate) fn resolve_role(&self, lookup: Lookup) -> Result<Role> {
        if let Some(role) = self.role {
            return Ok(role);
        }
        if let Some(raw) = lookup(ROLE) {
            let text = raw
                .into_string()
                .map_err(|_| anyhow::anyhow!("invalid {ROLE} environment variable"))?;
            if !text.trim().is_empty() {
                return Role::parse(&text);
            }
        }
        Ok(Role::All)
    }

    /// Resolves the optional service filter from `--services`, then `SCENERY_SERVICES`.
    pub(crate) fn resolve_services(&self, lookup: Lookup) -> Result<Option<BTreeSet<String>>> {
        if let Some(services) = &self.services {
            return Ok(Some(services.clone()));
        }
        if let Some(raw) = lookup(SERVICES) {
            let text = raw
                .into_string()
                .map_err(|_| anyhow::anyhow!("invalid {SERVICES} environment variable"))?;
            if !text.trim().is_empty() {
                return Ok(Some(parse_services_list(&text)?));
            }
        }
        Ok(None)
    }

    /// The public listener address: `--listen`, then `--port` on loopback,
    /// then `SCENERY_LISTEN_ADDR`, then `127.0.0.1:4000`. A TCP address
    /// must name a port; a container binds all interfaces with
    /// `--listen 0.0.0.0:4000`.
    pub(crate) fn listen_address(&self, lookup: Lookup) -> Result<String> {
        let address = self
            .listen
            .clone()
            .or_else(|| self.port.map(|port| format!("127.0.0.1:{port}")))
            .or_else(|| {
                lookup(LISTEN_ADDR)
                    .and_then(|value| value.into_string().ok())
                    .filter(|value| !value.trim().is_empty())
            })
            .unwrap_or_else(|| DEFAULT_LISTEN.into());
        let network = lookup(LISTEN_NETWORK)
            .and_then(|value| value.into_string().ok())
            .unwrap_or_default();
        if network.trim().eq_ignore_ascii_case("unix") {
            ensure!(
                Path::new(&address).is_absolute(),
                "Unix listener requires an absolute socket path"
            );
            return Ok(address);
        }
        let valid = address.rsplit_once(':').is_some_and(|(host, port)| {
            !host.is_empty() && !host.contains(char::is_whitespace) && port.parse::<u16>().is_ok()
        });
        ensure!(
            valid,
            "listener address {address:?} must have the form host:port"
        );
        Ok(address)
    }
}

/// Loads the runtime configuration snapshot of a production host from, in
/// order, `--config`, `SCENERY_CONFIG_FILE`, or the inherited descriptor
/// named by `SCENERY_CONFIG_SNAPSHOT_FD`. Without any of them the host runs
/// with an empty configuration. An explicitly named source that cannot be
/// read, parsed, or resolved stops the host before it starts any worker.
pub(crate) fn load_snapshot(explicit: Option<&Path>, lookup: Lookup) -> Result<Value> {
    let file = explicit.map(Path::to_owned).or_else(|| {
        lookup(CONFIG_FILE)
            .filter(|value| !value.is_empty())
            .map(PathBuf::from)
    });
    let descriptor = lookup(CONFIG_SNAPSHOT_FD).filter(|value| !value.is_empty());
    let (bytes, source) = match (file, descriptor) {
        (Some(_), Some(_)) => bail!(
            "the configuration snapshot is given both as a file and as descriptor {CONFIG_SNAPSHOT_FD}"
        ),
        (Some(path), None) => (
            read_file(&path)?,
            format!("configuration file {}", path.display()),
        ),
        (None, Some(fd)) => (read_descriptor(&fd)?, "configuration descriptor".into()),
        (None, None) => return Ok(Value::Null),
    };
    let mut snapshot = values::parse(&bytes).with_context(|| format!("parse {source}"))?;
    resolve_snapshot(&mut snapshot, lookup).with_context(|| format!("resolve {source}"))?;
    Ok(snapshot)
}

pub(crate) fn read_file_limited(path: &Path) -> Result<Vec<u8>> {
    let file =
        File::open(path).with_context(|| format!("read configuration file {}", path.display()))?;
    ensure!(
        file.metadata()?.is_file(),
        "configuration file {} is not a regular file",
        path.display()
    );
    read_limited(file).with_context(|| format!("read configuration file {}", path.display()))
}

fn read_file(path: &Path) -> Result<Vec<u8>> {
    read_file_limited(path)
}

fn read_descriptor(value: &OsStr) -> Result<Vec<u8>> {
    let fd: RawFd = value
        .to_str()
        .context("invalid configuration descriptor")?
        .trim()
        .parse()
        .context("invalid configuration descriptor")?;
    ensure!(
        fd >= 3 && unsafe { libc::fcntl(fd, libc::F_GETFD) } != -1,
        "configuration descriptor is unavailable"
    );
    let fd = unsafe { OwnedFd::from_raw_fd(fd) };
    read_limited(File::from(fd))
}

fn read_limited(file: File) -> Result<Vec<u8>> {
    let mut bytes = Vec::new();
    file.take(SNAPSHOT_LIMIT + 1).read_to_end(&mut bytes)?;
    ensure!(
        bytes.len() as u64 <= SNAPSHOT_LIMIT,
        "configuration snapshot exceeds 4 MiB"
    );
    Ok(bytes)
}

/// Checks the snapshot identity and resolves its environment references.
/// A secret resolves to the variable's bytes, which the snapshot carries in
/// base64 as every other secret; any other reference resolves to a string.
fn resolve_snapshot(snapshot: &mut Value, lookup: Lookup) -> Result<()> {
    ensure!(
        snapshot["kind"] == SNAPSHOT_KIND,
        "configuration snapshot kind must be {SNAPSHOT_KIND:?}"
    );
    for field in ["app_id", "environment", "revision"] {
        ensure!(
            snapshot[field]
                .as_str()
                .is_some_and(|value| !value.is_empty()),
            "configuration snapshot has no {field}"
        );
    }
    let mut budget = SNAPSHOT_LIMIT as usize;
    if let Some(secrets) = snapshot.get_mut("secrets") {
        let secrets = secrets
            .as_object_mut()
            .context("configuration snapshot secrets must be an object")?;
        for (key, secret) in secrets {
            if let Some(name) = reference(secret)? {
                let raw = variable(lookup, name)?;
                let encoded = STANDARD.encode(raw.as_bytes());
                spend_budget(&mut budget, encoded.len())?;
                *secret = Value::String(encoded);
            } else {
                ensure!(
                    secret
                        .as_str()
                        .is_some_and(|text| STANDARD.decode(text).is_ok()),
                    "configuration secret {key} must be base64 or an environment reference"
                );
            }
        }
    }
    resolve_env_budgeted(snapshot, lookup, &mut budget)
}

/// Replaces every `{"$env": "NAME"}` object in `value` with the named
/// variable's value as a JSON string. A referenced variable that is not set
/// is an error naming the variable, never its value.
pub(crate) fn resolve_env(value: &mut Value, lookup: Lookup) -> Result<()> {
    let mut budget = SNAPSHOT_LIMIT as usize;
    resolve_env_budgeted(value, lookup, &mut budget)
}

fn resolve_env_budgeted(value: &mut Value, lookup: Lookup, budget: &mut usize) -> Result<()> {
    if let Some(name) = reference(value)? {
        let raw = variable(lookup, name)?;
        let text = raw
            .into_string()
            .map_err(|_| anyhow::anyhow!("environment variable {name} is not valid UTF-8"))?;
        spend_budget(budget, text.len())?;
        *value = Value::String(text);
        return Ok(());
    }
    match value {
        Value::Array(items) => items
            .iter_mut()
            .try_for_each(|item| resolve_env_budgeted(item, lookup, budget)),
        Value::Object(fields) => fields
            .values_mut()
            .try_for_each(|field| resolve_env_budgeted(field, lookup, budget)),
        _ => Ok(()),
    }
}

fn spend_budget(budget: &mut usize, bytes: usize) -> Result<()> {
    *budget = budget
        .checked_sub(bytes)
        .ok_or_else(|| anyhow::anyhow!("resolved configuration exceeds 4 MiB"))?;
    Ok(())
}

/// The variable a `{"$env": "NAME"}` object references. Any other object
/// that uses the `$env` member is malformed rather than literal data.
fn reference(value: &Value) -> Result<Option<&str>> {
    let Some(fields) = value.as_object() else {
        return Ok(None);
    };
    let Some(name) = fields.get("$env") else {
        return Ok(None);
    };
    let name = name
        .as_str()
        .filter(|name| fields.len() == 1 && valid_name(name))
        .context(r#"an environment reference must be exactly {"$env": "NAME"}"#)?;
    Ok(Some(name))
}

fn valid_name(name: &str) -> bool {
    let mut bytes = name.bytes();
    bytes
        .next()
        .is_some_and(|first| first == b'_' || first.is_ascii_alphabetic())
        && bytes.all(|byte| byte == b'_' || byte.is_ascii_alphanumeric())
}

fn variable(lookup: Lookup, name: &str) -> Result<OsString> {
    lookup(name).with_context(|| {
        format!("configuration references environment variable {name}, which is not set")
    })
}

#[cfg(test)]
mod tests {
    use std::collections::BTreeMap;
    use std::io::Write;
    use std::os::fd::IntoRawFd;

    use serde_json::json;

    use super::*;

    fn environment(pairs: &[(&str, &str)]) -> impl Fn(&str) -> Option<OsString> + use<> {
        let map: BTreeMap<String, OsString> = pairs
            .iter()
            .map(|(key, value)| ((*key).to_owned(), OsString::from(value)))
            .collect();
        move |name| map.get(name).cloned()
    }

    fn snapshot_file(contents: &[u8]) -> tempfile::NamedTempFile {
        let mut file = tempfile::NamedTempFile::new().unwrap();
        file.write_all(contents).unwrap();
        file
    }

    const SNAPSHOT: &str = r#"{"kind":"scenery.config.snapshot","app_id":"shop","environment":"production",
        "revision":"r1","values":{"region":{"$env":"REGION"},"limits":{"burst":[{"$env":"BURST"}]}},
        "secrets":{"stripe":{"$env":"STRIPE_KEY"},"plain":"c2VjcmV0"},"public":["region"]}"#;

    #[test]
    fn arguments_accept_container_listeners_and_reject_ambiguity() {
        let parse = |args: &[&str]| Arguments::parse(args.iter().map(OsString::from));
        let parsed = parse(&["--listen", "0.0.0.0:4000", "--config=/etc/app/config.json"]).unwrap();
        assert_eq!(parsed.listen.as_deref(), Some("0.0.0.0:4000"));
        assert_eq!(parsed.config, Some(PathBuf::from("/etc/app/config.json")));
        let none = environment(&[]);
        assert_eq!(parsed.listen_address(&none).unwrap(), "0.0.0.0:4000");
        assert_eq!(
            parse(&["-port", "8080"])
                .unwrap()
                .listen_address(&none)
                .unwrap(),
            "127.0.0.1:8080"
        );
        assert_eq!(
            parse(&["--listen=[::]:4000"])
                .unwrap()
                .listen_address(&none)
                .unwrap(),
            "[::]:4000"
        );
        let from_env = environment(&[(LISTEN_ADDR, "0.0.0.0:9000")]);
        assert_eq!(
            parse(&[]).unwrap().listen_address(&from_env).unwrap(),
            "0.0.0.0:9000"
        );
        assert_eq!(
            parse(&[]).unwrap().listen_address(&none).unwrap(),
            DEFAULT_LISTEN
        );
        let unix = environment(&[(LISTEN_NETWORK, "unix"), (LISTEN_ADDR, "/run/app.sock")]);
        assert_eq!(
            parse(&[]).unwrap().listen_address(&unix).unwrap(),
            "/run/app.sock"
        );
        for invalid in [
            &["--listen", "0.0.0.0:4000", "--port", "4000"][..],
            &["--config", "a", "--config", "b"],
            &["--config"],
            &["--config="],
            &["--verbose"],
            &["--port", "70000"],
        ] {
            assert!(parse(invalid).is_err(), "accepted {invalid:?}");
        }
        assert!(
            parse(&["--listen", "4000"])
                .unwrap()
                .listen_address(&none)
                .is_err()
        );
    }

    #[test]
    fn role_and_services_parse_from_cli_and_env_with_cli_precedence() {
        let parse = |args: &[&str]| Arguments::parse(args.iter().map(OsString::from));
        let none = environment(&[]);

        // Defaults: role=all, services=None, replicas=1.
        let empty = parse(&[]).unwrap();
        assert_eq!(empty.resolve_role(&none).unwrap(), Role::All);
        assert_eq!(empty.resolve_services(&none).unwrap(), None);
        assert_eq!(empty.resolve_replicas(&none).unwrap(), 1);

        // Env fallbacks.
        let env = environment(&[
            (ROLE, "worker"),
            (SERVICES, "billing, emails"),
            (REPLICA_COUNT, "3"),
        ]);
        assert_eq!(empty.resolve_role(&env).unwrap(), Role::Worker);
        assert_eq!(
            empty.resolve_services(&env).unwrap(),
            Some(BTreeSet::from(["billing".into(), "emails".into()]))
        );
        assert_eq!(empty.resolve_replicas(&env).unwrap(), 3);

        // CLI flags override env fallbacks and accept both --flag=value and -flag value.
        let cli = parse(&["--role=ingress", "-services", "api", "--replicas=4"]).unwrap();
        assert_eq!(cli.resolve_replicas(&env).unwrap(), 4);
        assert!(parse(&["--replicas", "0"]).is_err());
        assert!(empty.resolve_replicas(&environment(&[(REPLICA_COUNT, "0")])).is_err());
        assert_eq!(cli.resolve_role(&env).unwrap(), Role::Ingress);
        assert_eq!(
            cli.resolve_services(&env).unwrap(),
            Some(BTreeSet::from(["api".into()]))
        );
        assert!(Role::All.serves_ingress() && Role::All.runs_workers());
        assert!(Role::Ingress.serves_ingress() && !Role::Ingress.runs_workers());
        assert!(!Role::Worker.serves_ingress() && Role::Worker.runs_workers());

        // Invalid values and duplicates fail fast.
        for invalid in [
            &["--role", "scheduler"][..],
            &["--role", "ingress", "--role", "worker"],
            &["--services", "api,,jobs"],
            &["--services", " "],
            &["--services", "a", "--services", "b"],
        ] {
            assert!(parse(invalid).is_err(), "accepted {invalid:?}");
        }
        let bad_env = environment(&[(ROLE, "unknown")]);
        assert!(empty.resolve_role(&bad_env).is_err());
    }

    #[test]
    fn config_file_resolves_environment_references() {
        let file = snapshot_file(SNAPSHOT.as_bytes());
        let lookup = environment(&[
            ("REGION", "eu-central-1"),
            ("BURST", "40"),
            ("STRIPE_KEY", "sk_live_123"),
        ]);
        let snapshot = load_snapshot(Some(file.path()), &lookup).unwrap();
        assert_eq!(snapshot["values"]["region"], json!("eu-central-1"));
        assert_eq!(snapshot["values"]["limits"]["burst"][0], json!("40"));
        assert_eq!(
            snapshot["secrets"]["stripe"],
            json!(STANDARD.encode("sk_live_123"))
        );
        assert_eq!(snapshot["secrets"]["plain"], json!("c2VjcmV0"));

        // The environment variable names the same file when --config is absent.
        let path = file.path().to_str().unwrap();
        let named = environment(&[
            (CONFIG_FILE, path),
            ("REGION", "us-east-1"),
            ("BURST", "1"),
            ("STRIPE_KEY", "k"),
        ]);
        assert_eq!(
            load_snapshot(None, &named).unwrap()["values"]["region"],
            json!("us-east-1")
        );
        assert_eq!(load_snapshot(None, &environment(&[])).unwrap(), Value::Null);
    }

    #[test]
    fn missing_variables_and_malformed_snapshots_fail_without_leaking_values() {
        let file = snapshot_file(SNAPSHOT.as_bytes());
        let lookup = environment(&[("REGION", "eu"), ("BURST", "1")]);
        let error = format!(
            "{:#}",
            load_snapshot(Some(file.path()), &lookup).unwrap_err()
        );
        assert!(error.contains("STRIPE_KEY, which is not set"), "{error}");

        let secret = environment(&[("REGION", "eu"), ("BURST", "1"), ("STRIPE_KEY", "hunter2")]);
        for (contents, expected) in [
            (r#"{"kind":"other"}"#.to_owned(), "kind must be"),
            (
                r#"{"kind":"scenery.config.snapshot","app_id":"a","environment":"e"}"#.into(),
                "no revision",
            ),
            (
                SNAPSHOT.replace(r#"{"$env":"REGION"}"#, r#"{"$env":"REGION","x":1}"#),
                "exactly",
            ),
            (
                SNAPSHOT.replace(r#"{"$env":"REGION"}"#, r#"{"$env":"1BAD"}"#),
                "exactly",
            ),
            (
                SNAPSHOT.replace(r#""c2VjcmV0""#, r#""not base64!""#),
                "must be base64",
            ),
            ("{".into(), "parse configuration file"),
        ] {
            let file = snapshot_file(contents.as_bytes());
            let error = format!(
                "{:#}",
                load_snapshot(Some(file.path()), &secret).unwrap_err()
            );
            assert!(error.contains(expected), "{expected}: {error}");
            assert!(!error.contains("hunter2"), "{error}");
        }
        let missing = Path::new("/nonexistent/scenery-config.json");
        let error = format!("{:#}", load_snapshot(Some(missing), &secret).unwrap_err());
        assert!(
            error.contains("read configuration file /nonexistent"),
            "{error}"
        );
    }

    #[test]
    fn snapshots_are_limited_to_four_mebibytes() {
        let lookup = environment(&[("REGION", "eu"), ("BURST", "1"), ("STRIPE_KEY", "k")]);
        let mut padded = SNAPSHOT.as_bytes().to_vec();
        padded.resize(SNAPSHOT_LIMIT as usize, b' ');
        let file = snapshot_file(&padded);
        assert!(load_snapshot(Some(file.path()), &lookup).is_ok());
        padded.push(b' ');
        let file = snapshot_file(&padded);
        let error = format!(
            "{:#}",
            load_snapshot(Some(file.path()), &lookup).unwrap_err()
        );
        assert!(error.contains("exceeds 4 MiB"), "{error}");

        // Repeated $env references cannot amplify memory past the 4 MiB cap.
        let chunk = "x".repeat(1 << 20);
        let amplified = json!({
            "kind": SNAPSHOT_KIND,
            "app_id": "app",
            "environment": "prod",
            "revision": "r1",
            "values": {
                "a": {"$env": "BIG"},
                "b": {"$env": "BIG"},
                "c": {"$env": "BIG"},
                "d": {"$env": "BIG"},
                "e": {"$env": "BIG"},
            }
        });
        let file = snapshot_file(amplified.to_string().as_bytes());
        let big_lookup = environment(&[("BIG", &chunk)]);
        let error = format!(
            "{:#}",
            load_snapshot(Some(file.path()), &big_lookup).unwrap_err()
        );
        assert!(error.contains("exceeds 4 MiB"), "{error}");
    }

    #[test]
    fn inherited_descriptor_is_the_fallback_and_excludes_a_file() {
        let fd = snapshot_file(SNAPSHOT.as_bytes())
            .reopen()
            .unwrap()
            .into_raw_fd()
            .to_string();
        let lookup = environment(&[
            (CONFIG_SNAPSHOT_FD, &fd),
            ("REGION", "eu"),
            ("BURST", "1"),
            ("STRIPE_KEY", "k"),
        ]);
        let snapshot = load_snapshot(None, &lookup).unwrap();
        assert_eq!(snapshot["values"]["region"], json!("eu"));

        let file = snapshot_file(SNAPSHOT.as_bytes());
        let both = environment(&[(CONFIG_SNAPSHOT_FD, "3"), ("REGION", "eu")]);
        let error = load_snapshot(Some(file.path()), &both).unwrap_err();
        assert!(error.to_string().contains("both"), "{error}");
        let closed = environment(&[(CONFIG_SNAPSHOT_FD, "999")]);
        assert!(load_snapshot(None, &closed).is_err());
    }
}
