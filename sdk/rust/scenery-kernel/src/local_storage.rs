use std::collections::{BTreeMap, BTreeSet};
use std::fs::File;
use std::io::{self, Read, Write};
use std::os::unix::fs::MetadataExt;
use std::path::{Component, Path};
use std::time::Duration;

use anyhow::{Context, Result, ensure};
use base64::Engine;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use http_body_util::{BodyExt, StreamBody};
use hyper::body::{Frame, Incoming};
use hyper::{HeaderMap, Method, Request, StatusCode};
use rustix::fs::{self, AtFlags, Dir, FlockOperation, Mode, OFlags};
use rustix::io::Errno;
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use time::OffsetDateTime;
use tokio::io::{AsyncReadExt, AsyncSeekExt, AsyncWriteExt};
use tokio_util::io::ReaderStream;

use crate::host::{Fault, Reply, empty, header, json_reply, stamp};
use crate::process::{hex, random_hex};
use crate::values;

const OBJECT_FORMAT: &str = r#"{"store":"string","tenant":"string","key":"string","size_bytes":"integer","content_type":"string","etag":"string","sha256":"string","modified_at":"date-time","metadata":{"additionalProperties":"string"}}"#;
const RECORD_LIMIT: usize = 64 << 10;
const METADATA_LIMIT: usize = 16 << 10;
const PRIVATE_FILE: Mode = Mode::RUSR.union(Mode::WUSR);
const PRIVATE_DIR: Mode = PRIVATE_FILE.union(Mode::XUSR);

pub(crate) struct Selection<'a> {
    pub config: &'a Value,
    pub store: &'a Value,
    pub name: &'a str,
    pub tenant: &'a str,
    pub key: Option<&'a str>,
    pub recursive: bool,
    pub query: &'a BTreeMap<String, Vec<String>>,
    pub quota: crate::plan::StorageQuota,
    pub quota_tracker: Option<&'a crate::storage::QuotaTracker>,
    pub db: Option<&'a crate::database::Pool>,
}

/// Shared `maintenance.lock` lease held for the lifetime of an active local
/// staged upload so crash-recovery reclamation cannot race with live uploads.
pub(crate) struct StagingLease {
    _maintenance: File,
}

/// Atomically reads a local storage object's metadata and, when needed by the
/// conditional/range plan, opens the exact immutable version file described by
/// that metadata so concurrent overwrites cannot mix version A metadata with
/// version B bytes.
pub(crate) async fn read_direct(
    selection: Selection<'_>,
    max_bytes: u64,
    request_headers: &hyper::HeaderMap,
) -> Result<crate::storage::DirectObjectRead, Fault> {
    let Selection {
        config,
        store,
        name,
        tenant,
        key,
        recursive,
        ..
    } = selection;
    if tenant.len() > 256
        || tenant.chars().any(char::is_control)
        || key.is_some_and(|key| !path_valid(key, recursive))
    {
        return Err(Fault::invalid());
    }
    let Some(key) = key else {
        return Err(Fault::invalid());
    };
    let owner = Namespace::open(store, &config["namespace"])
        .await
        .map_err(Fault::internal)?;
    let partition = Partition::new(&owner, name, tenant);
    let reference = partition.reference_path(key);
    let current = partition
        .current(&reference, key)
        .map_err(Fault::internal)?
        .ok_or_else(|| Fault::new(404, "not_found", "storage object is unavailable"))?;
    let meta = current["object"].clone();
    let plan = crate::storage::evaluate_direct_read(&meta, max_bytes, request_headers)?;
    let (offset, length) = match plan {
        crate::storage::DirectReadPlan::NotModified
        | crate::storage::DirectReadPlan::RangeNotSatisfiable { .. } => {
            return Ok(crate::storage::DirectObjectRead {
                meta,
                plan,
                body: None,
            });
        }
        crate::storage::DirectReadPlan::Full { total_size } => (0, total_size),
        crate::storage::DirectReadPlan::Partial { start, end, .. } => (start, end - start + 1),
    };
    let version = current["version_id"]
        .as_str()
        .ok_or_else(|| Fault::internal("missing storage version"))?;
    let payload = partition.version_path(key, version);
    let file =
        open_file(&owner.generation, &payload, OFlags::RDONLY).map_err(Fault::internal)?;
    let size = meta["size_bytes"]
        .as_u64()
        .ok_or_else(|| Fault::internal("invalid storage object size"))?;
    if file.metadata().map_err(Fault::internal)?.len() != size {
        return Err(Fault::internal(
            "storage payload length does not match its reference",
        ));
    }
    let mut file = tokio::fs::File::from_std(file);
    file.seek(io::SeekFrom::Start(offset))
        .await
        .map_err(Fault::internal)?;
    let stream = futures_util::StreamExt::map(
        ReaderStream::new(file.take(length)),
        move |chunk| {
            let _keep_lease = &owner;
            chunk.map(Frame::data)
        },
    );
    Ok(crate::storage::DirectObjectRead {
        meta,
        plan,
        body: Some(StreamBody::new(stream).boxed_unsync()),
    })
}

pub(crate) async fn serve(
    request: Request<Incoming>,
    selection: Selection<'_>,
) -> Result<Reply, Fault> {
    let Selection {
        config,
        store,
        name,
        tenant,
        key,
        recursive,
        query,
        quota,
        quota_tracker,
        ..
    } = selection;
    if tenant.len() > 256
        || tenant.chars().any(char::is_control)
        || key.is_some_and(|key| !path_valid(key, recursive))
    {
        return Err(Fault::invalid());
    }
    let owner = Namespace::open(store, &config["namespace"])
        .await
        .map_err(Fault::internal)?;
    let partition = Partition::new(&owner, name, tenant);
    let quota_key = partition.quota_key(store);
    let is_mutation = matches!(*request.method(), Method::PUT | Method::DELETE);
    if is_mutation && store["access"] == "read_only" {
        return Err(Fault::forbidden());
    }
    let Some(key) = key else {
        return list(&partition, query).await;
    };
    let reference = partition.reference_path(key);
    match *request.method() {
        Method::GET | Method::HEAD => {
            let current = partition
                .current(&reference, key)
                .map_err(Fault::internal)?
                .ok_or_else(|| Fault::new(404, "not_found", "storage object is unavailable"))?;
            let mut reply = object_reply(&current["object"])?;
            if request.method() == Method::GET {
                let version = current["version_id"]
                    .as_str()
                    .ok_or_else(|| Fault::internal("missing storage version"))?;
                let payload = partition.version_path(key, version);
                let file = open_file(&owner.generation, &payload, OFlags::RDONLY)
                    .map_err(Fault::internal)?;
                let size = current["object"]["size_bytes"]
                    .as_u64()
                    .ok_or_else(|| Fault::internal("invalid storage object size"))?;
                if file.metadata().map_err(Fault::internal)?.len() != size {
                    return Err(Fault::internal(
                        "storage payload length does not match its reference",
                    ));
                }
                let offset = get_usize(query, "offset")?.unwrap_or(0);
                let length = get_usize(query, "length")?.unwrap_or(u64::MAX);
                if offset > size {
                    return Err(Fault::invalid());
                }
                let length = (size - offset).min(length);
                let mut file = tokio::fs::File::from_std(file);
                file.seek(io::SeekFrom::Start(offset))
                    .await
                    .map_err(Fault::internal)?;
                header(reply.headers_mut(), "content-length", &length.to_string());
                let stream = futures_util::StreamExt::map(
                    ReaderStream::new(file.take(length)),
                    move |chunk| {
                        let _keep_lease = &owner;
                        chunk.map(Frame::data)
                    },
                );
                *reply.body_mut() = StreamBody::new(stream).boxed_unsync();
            }
            Ok(reply)
        }
        Method::PUT => {
            put(
                request,
                &partition,
                key,
                &reference,
                store["max_object_bytes"].as_u64(),
                quota,
                quota_tracker,
                &quota_key,
            )
            .await
        }
        Method::DELETE if recursive => {
            delete_prefix(request.headers(), &partition, key, quota_tracker, &quota_key).await
        }
        Method::DELETE => {
            let partition_lock = quota_tracker.map(|tracker| tracker.partition_lock(&quota_key));
            let mut usage_guard = match &partition_lock {
                Some(lock) => Some(lock.lock().await),
                None => None,
            };
            let mutation_lock = owner.lock(true).await.map_err(Fault::internal)?;
            let current_seq = read_mutation_seq(&mutation_lock);
            let current = partition
                .current(&reference, key)
                .map_err(Fault::internal)?;
            precondition(request.headers(), current.as_ref())?;
            if let Some(existing) = current {
                let prev_size = existing["object"]["size_bytes"].as_u64().unwrap_or(0);
                let next_usage = usage_guard
                    .as_deref()
                    .copied()
                    .flatten()
                    .filter(|cached| cached.version == current_seq && current_seq != 0)
                    .map(|cached| crate::storage::TenantUsage {
                        bytes: cached.usage.bytes.saturating_sub(prev_size),
                        objects: cached.usage.objects.saturating_sub(1),
                    });
                // Invalidate in-process cache and bump cross-process mutation
                // sequence BEFORE unlinking so any failure or concurrent process
                // forces an authoritative rescan.
                if let Some(slot) = usage_guard.as_deref_mut() {
                    *slot = None;
                }
                let next_seq = bump_mutation_seq(&mutation_lock, current_seq)
                    .map_err(Fault::internal)?;
                if let Some(parent) = reference.parent() {
                    let dir =
                        directory(&owner.generation, parent, false).map_err(Fault::internal)?;
                    fs::unlinkat(
                        &dir,
                        reference.file_name().expect("reference has a name"),
                        AtFlags::empty(),
                    )
                    .map_err(Fault::internal)?;
                    dir.sync_all().map_err(Fault::internal)?;
                }
                if let (Some(slot), Some(updated)) = (usage_guard.as_deref_mut(), next_usage) {
                    *slot = Some(crate::storage::CachedTenantUsage {
                        usage: updated,
                        version: next_seq,
                    });
                }
            }
            Ok(empty(StatusCode::NO_CONTENT))
        }
        _ => Err(Fault::invalid()),
    }
}

struct Namespace {
    root: File,
    _maintenance: File,
    generation: File,
    generation_id: String,
    incarnation: String,
    identity: Value,
}

impl Namespace {
    async fn open(store: &Value, config: &Value) -> Result<Self> {
        let root = Path::new(store["root"].as_str().context("missing storage root")?);
        ensure!(
            root.is_absolute() && root.canonicalize()? == root,
            "unsafe storage root"
        );
        if let Some(expected) = config["root"].as_str() {
            ensure!(
                root == Path::new(expected),
                "storage root does not match namespace"
            );
        }
        let root = File::from(fs::open(
            root,
            OFlags::DIRECTORY | OFlags::NOFOLLOW | OFlags::CLOEXEC,
            Mode::empty(),
        )?);
        owned(&root, true)?;
        let maintenance = lock(&root, "maintenance.lock", false).await?;
        match fs::statat(&root, "operation.json", AtFlags::SYMLINK_NOFOLLOW) {
            Err(Errno::NOENT) => {}
            _ => anyhow::bail!("storage recovery is required"),
        }
        let identity = record(&root, Path::new("owner.json"))?;
        let generation_id = identity["generation"]
            .as_str()
            .context("missing storage generation")?
            .to_owned();
        let incarnation = identity["incarnation"]
            .as_str()
            .context("missing storage incarnation")?
            .to_owned();
        ensure!(
            valid_id(&generation_id)
                && valid_id(&incarnation)
                && identity["kind"] == "scenery.storage.owner"
                && identity["state"] == "ready"
                && identity["binding"]["user_id"] == rustix::process::getuid().as_raw(),
            "retained storage owner is invalid"
        );
        ensure!(
            config.is_object()
                && config["binding"] == identity["binding"]
                && config["incarnation"] == incarnation,
            "storage ownership changed"
        );
        let generation = directory(&root, &Path::new("generations").join(&generation_id), false)?;
        let marker = record(&generation, Path::new("generation.json"))?;
        ensure!(
            marker["kind"] == "scenery.storage.generation"
                && marker["binding"] == identity["binding"]
                && marker["incarnation"] == incarnation
                && marker["generation"] == generation_id,
            "retained storage generation is invalid"
        );
        Ok(Self {
            root,
            _maintenance: maintenance,
            generation,
            generation_id,
            incarnation,
            identity,
        })
    }

    async fn lock(&self, exclusive: bool) -> Result<File> {
        lock(&self.root, "mutation.lock", exclusive).await
    }
}

struct Partition<'a> {
    owner: &'a Namespace,
    name: &'a str,
    tenant: &'a str,
    path: std::path::PathBuf,
}

impl<'a> Partition<'a> {
    fn new(owner: &'a Namespace, name: &'a str, tenant: &'a str) -> Self {
        let tenant_token = if tenant.is_empty() {
            "unscoped".into()
        } else {
            digest("tenant", &[tenant])
        };
        Self {
            owner,
            name,
            tenant,
            path: Path::new(&digest("store", &[name])).join(tenant_token),
        }
    }

    fn reference_path(&self, key: &str) -> std::path::PathBuf {
        let hash = digest("key", &[key]);
        Path::new("refs")
            .join(&self.path)
            .join(&hash[..2])
            .join(format!("{hash}.json"))
    }

    fn version_path(&self, key: &str, version: &str) -> std::path::PathBuf {
        let hash = digest("key", &[key]);
        Path::new("versions")
            .join(&self.path)
            .join(&hash[..2])
            .join(hash.clone())
            .join(format!("{version}.data"))
    }

    fn current(&self, path: &Path, key: &str) -> Result<Option<Value>> {
        let value = match record(&self.owner.generation, path) {
            Ok(value) => value,
            Err(error) if missing(&error) => return Ok(None),
            Err(error) => return Err(error),
        };
        self.check_reference(&value)?;
        ensure!(
            value["object"]["key"] == key,
            "storage reference tuple differs"
        );
        Ok(Some(value))
    }

    fn check_reference(&self, value: &Value) -> Result<()> {
        let object = &value["object"];
        ensure!(
            value["kind"] == "scenery.storage.reference"
                && value["schema_revision"] == reference_revision()
                && value["version_id"].as_str().is_some_and(valid_id)
                && object["store"] == self.name
                && object["tenant"].as_str().unwrap_or_default() == self.tenant
                && object["key"]
                    .as_str()
                    .is_some_and(|key| path_valid(key, false))
                && object["size_bytes"].as_u64().is_some(),
            "invalid storage reference"
        );
        Ok(())
    }

    fn quota_key(&self, store: &Value) -> String {
        let root = store["root"].as_str().unwrap_or_default();
        format!(
            "local:{root}:{}:{}:{}",
            self.owner.generation_id, self.name, self.tenant
        )
    }

    fn scan_usage(&self) -> Result<crate::storage::TenantUsage> {
        let path = Path::new("refs").join(&self.path);
        let dir = match directory(&self.owner.generation, &path, false) {
            Ok(dir) => dir,
            Err(error) if missing(&error) => return Ok(crate::storage::TenantUsage::default()),
            Err(error) => return Err(error),
        };
        let mut usage = crate::storage::TenantUsage::default();
        for shard in Dir::read_from(&dir)? {
            let shard = shard?;
            let shard_name = shard.file_name().to_str()?;
            if matches!(shard_name, "." | "..") {
                continue;
            }
            let shard_dir = directory(&dir, Path::new(shard_name), false)?;
            for item in Dir::read_from(&shard_dir)? {
                let item = item?;
                let item_name = item.file_name().to_str()?;
                if matches!(item_name, "." | "..") {
                    continue;
                }
                let value = record(&shard_dir, Path::new(item_name))?;
                self.check_reference(&value)?;
                usage.objects = usage.objects.saturating_add(1);
                usage.bytes = usage
                    .bytes
                    .saturating_add(value["object"]["size_bytes"].as_u64().unwrap_or(0));
            }
        }
        Ok(usage)
    }
}

fn valid_id(value: &str) -> bool {
    value.len() == 32
        && value
            .bytes()
            .all(|byte| byte.is_ascii_digit() || (b'a'..=b'f').contains(&byte))
}

pub(crate) fn path_valid(value: &str, prefix: bool) -> bool {
    if prefix && value.is_empty() {
        return true;
    }
    let normalized = if prefix {
        value.strip_suffix('/').unwrap_or(value)
    } else {
        value
    };
    value.len() <= 4096
        && !value.contains('\\')
        && !value.chars().any(char::is_control)
        && normalized
            .split('/')
            .all(|part| !matches!(part, "" | "." | ".."))
}

fn digest(domain: &str, values: &[&str]) -> String {
    let domain = format!("scenery.storage.{domain}");
    let mut hash = Sha256::new();
    for value in std::iter::once(domain.as_str()).chain(values.iter().copied()) {
        hash.update((value.len() as u64).to_be_bytes());
        hash.update(value.as_bytes());
    }
    hex(&hash.finalize())
}

fn owned(file: &File, directory: bool) -> Result<()> {
    let info = file.metadata()?;
    ensure!(
        info.uid() == rustix::process::getuid().as_raw()
            && info.mode() & 0o077 == 0
            && if directory {
                info.is_dir()
            } else {
                info.is_file() && info.nlink() == 1
            },
        "storage requires exclusively owned private records"
    );
    Ok(())
}

fn directory(anchor: &File, path: &Path, create: bool) -> Result<File> {
    let mut parent = anchor.try_clone()?;
    for component in path.components() {
        let Component::Normal(name) = component else {
            anyhow::bail!("invalid relative storage path")
        };
        if create {
            match fs::mkdirat(&parent, name, PRIVATE_DIR) {
                Ok(()) => parent.sync_all()?,
                Err(Errno::EXIST) => {}
                Err(error) => return Err(error.into()),
            }
        }
        let next = File::from(fs::openat(
            &parent,
            name,
            OFlags::DIRECTORY | OFlags::NOFOLLOW | OFlags::CLOEXEC,
            Mode::empty(),
        )?);
        owned(&next, true)?;
        parent = next;
    }
    Ok(parent)
}

fn open_file(anchor: &File, path: &Path, flags: OFlags) -> Result<File> {
    let parent = directory(anchor, path.parent().context("invalid record path")?, false)?;
    let file = File::from(fs::openat(
        &parent,
        path.file_name().context("invalid record name")?,
        flags | OFlags::NOFOLLOW | OFlags::NONBLOCK | OFlags::CLOEXEC,
        Mode::empty(),
    )?);
    owned(&file, false)?;
    Ok(file)
}

async fn lock(anchor: &File, name: &str, exclusive: bool) -> Result<File> {
    let file = open_file(anchor, Path::new(name), OFlags::RDWR)?;
    let mode = if exclusive {
        FlockOperation::NonBlockingLockExclusive
    } else {
        FlockOperation::NonBlockingLockShared
    };
    loop {
        match fs::flock(&file, mode) {
            Ok(()) => return Ok(file),
            Err(Errno::AGAIN | Errno::INTR) => tokio::time::sleep(Duration::from_millis(5)).await,
            Err(error) => return Err(error.into()),
        }
    }
}

fn record(anchor: &File, path: &Path) -> Result<Value> {
    let mut output = Vec::new();
    open_file(anchor, path, OFlags::RDONLY)?
        .take(RECORD_LIMIT as u64 + 1)
        .read_to_end(&mut output)?;
    ensure!(output.len() <= RECORD_LIMIT, "storage record exceeds limit");
    values::parse(&output)
}

fn missing(error: &anyhow::Error) -> bool {
    error.downcast_ref::<Errno>() == Some(&Errno::NOENT)
}

struct Stage<'a> {
    directory: &'a File,
    name: String,
}

impl Drop for Stage<'_> {
    fn drop(&mut self) {
        let _ = fs::unlinkat(self.directory, self.name.as_str(), AtFlags::empty());
    }
}

fn create(parent: &File, name: &str) -> Result<File> {
    Ok(File::from(fs::openat(
        parent,
        name,
        OFlags::WRONLY | OFlags::CREATE | OFlags::EXCL | OFlags::CLOEXEC,
        PRIVATE_FILE,
    )?))
}

fn reference_revision() -> String {
    let descriptor =
        format!(r#"{{"identity":"artifact","object":{OBJECT_FORMAT},"version_id":"string"}}"#);
    let mut hash = Sha256::new();
    hash.update(b"scenery.schema\0");
    hash.update(values::encode(&json!(descriptor)));
    format!("sha256:{}", hex(&hash.finalize()))
}

fn precondition(headers: &HeaderMap, current: Option<&Value>) -> Result<(), Fault> {
    let expected = headers
        .get("if-match")
        .and_then(|value| value.to_str().ok())
        .filter(|value| !value.is_empty());
    let absent = headers
        .get("if-none-match")
        .is_some_and(|value| value == "*");
    precondition_values(expected, absent, current)
}

fn precondition_values(
    expected: Option<&str>,
    absent: bool,
    current: Option<&Value>,
) -> Result<(), Fault> {
    if absent && expected.is_some() {
        return Err(Fault::invalid());
    }
    if absent && current.is_some()
        || expected.is_some_and(|etag| current.is_none_or(|value| value["object"]["etag"] != etag))
    {
        return Err(Fault::new(
            412,
            "failed_precondition",
            "storage precondition failed",
        ));
    }
    Ok(())
}

/// Opens a private `0600` staging file directly inside a local store's
/// `<generation>/staging/` directory using the 32-hex naming convention
/// expected by `internal/storagefs/reclaim_scan.go` and holds a shared
/// `maintenance.lock` lease until the staged upload is committed or removed.
pub(crate) async fn open_staging_file(
    store: &Value,
    namespace: &Value,
    staging_id: &str,
) -> Result<(
    tokio::fs::File,
    std::path::PathBuf,
    std::path::PathBuf,
    String,
    String,
    StagingLease,
)> {
    ensure!(valid_id(staging_id), "staging upload id must be 32 lowercase hex characters");
    let owner = Namespace::open(store, namespace).await?;
    let root = std::path::PathBuf::from(store["root"].as_str().context("missing storage root")?);
    let staging = directory(&owner.generation, Path::new("staging"), false)?;
    let name = staging_id.to_owned();
    let file = tokio::fs::File::from_std(create(&staging, &name)?);
    let full_path = root
        .join("generations")
        .join(&owner.generation_id)
        .join("staging")
        .join(&name);
    let lease = StagingLease {
        _maintenance: owner._maintenance,
    };
    Ok((file, full_path, root, owner.generation_id, name, lease))
}

/// Reads the monotonic cross-process mutation sequence stored inside `mutation.lock`.
fn read_mutation_seq(lock_file: &File) -> u64 {
    let mut buf = [0u8; 8];
    match rustix::io::pread(lock_file, &mut buf, 0) {
        Ok(8) => u64::from_be_bytes(buf),
        _ => 0,
    }
}

/// Bumps the monotonic cross-process mutation sequence stored inside `mutation.lock`
/// while the caller holds the exclusive flock.
fn bump_mutation_seq(lock_file: &File, current: u64) -> Result<u64> {
    let next = current.saturating_add(1).max(1);
    let bytes = next.to_be_bytes();
    let written = rustix::io::pwrite(lock_file, &bytes, 0)?;
    ensure!(written == 8, "short write updating storage mutation sequence");
    Ok(next)
}

/// Commits a Host-staged upload into a local store, performing a zero-copy
/// `renameat` when the staged file is already in the same store generation's
/// staging directory and streaming-copying otherwise. Returns `(reply, consumed)`
/// where `consumed` indicates whether the original staged file was moved away.
pub(crate) async fn commit_staged(
    selection: Selection<'_>,
    staged: &scenery_wire::StagedObjectRef,
    backend: &crate::storage::StagedBackend,
    opts: &crate::storage::CommitOptions,
) -> Result<(Reply, bool), Fault> {
    let Selection {
        config,
        store,
        name,
        tenant,
        key,
        quota,
        quota_tracker,
        ..
    } = selection;
    if tenant.len() > 256
        || tenant.chars().any(char::is_control)
        || key.is_none_or(|key| !path_valid(key, false))
    {
        return Err(Fault::invalid());
    }
    if store["access"] == "read_only" {
        return Err(Fault::forbidden());
    }
    let key = key.expect("validated key");
    let limit = store["max_object_bytes"].as_u64();
    if limit.is_some_and(|limit| limit > 0 && staged.size > limit) {
        return Err(Fault::new(
            413,
            "resource_exhausted",
            "storage object exceeds size limit",
        ));
    }
    let owner = Namespace::open(store, &config["namespace"])
        .await
        .map_err(Fault::internal)?;
    let partition = Partition::new(&owner, name, tenant);
    let quota_key = partition.quota_key(store);
    let reference = partition.reference_path(key);
    let staging =
        directory(&owner.generation, Path::new("staging"), false).map_err(Fault::internal)?;
    let store_root = Path::new(store["root"].as_str().unwrap_or_default());
    let media_type = opts
        .content_type
        .as_deref()
        .filter(|value| !value.is_empty())
        .or_else(|| (!staged.content_type.is_empty()).then_some(staged.content_type.as_str()))
        .map(str::to_owned)
        .unwrap_or_else(|| {
            mime_guess::from_path(key)
                .first_or_octet_stream()
                .to_string()
        });
    if media_type.len() > 255 {
        return Err(Fault::invalid());
    }

    let version = random_hex::<16>().map_err(Fault::internal)?;
    let mut owned_stage: Option<Stage<'_>> = None;
    let (staged_name, moved_in_place) = match backend {
        crate::storage::StagedBackend::LocalFile {
            path,
            store_root: Some(src_root),
            generation_id: Some(src_gen),
            staging_name: Some(src_name),
            ..
        } if src_root == store_root && src_gen == &owner.generation_id => {
            let _ = path;
            (src_name.clone(), true)
        }
        crate::storage::StagedBackend::LocalFile { path, .. } => {
            let mut src = tokio::fs::File::open(path)
                .await
                .map_err(|_| Fault::new(404, "not_found", "staged upload is unavailable"))?;
            let mut dst =
                tokio::fs::File::from_std(create(&staging, &version).map_err(Fault::internal)?);
            owned_stage = Some(Stage {
                directory: &staging,
                name: version.clone(),
            });
            let mut buf = vec![0u8; 64 << 10];
            let mut copied = 0u64;
            loop {
                let n = src.read(&mut buf).await.map_err(Fault::internal)?;
                if n == 0 {
                    break;
                }
                copied = copied.checked_add(n as u64).ok_or_else(Fault::invalid)?;
                dst.write_all(&buf[..n]).await.map_err(Fault::internal)?;
            }
            if copied != staged.size {
                return Err(Fault::internal("staged upload size mismatch"));
            }
            finalize_staged_file(&mut dst, staged.size).await?;
            drop(dst);
            (version.clone(), false)
        }
        crate::storage::StagedBackend::S3Object { bucket, object_key } => {
            let mut stream = bucket.read_raw_stream(object_key).await?;
            let mut dst =
                tokio::fs::File::from_std(create(&staging, &version).map_err(Fault::internal)?);
            owned_stage = Some(Stage {
                directory: &staging,
                name: version.clone(),
            });
            let mut copied = 0u64;
            while let Some(chunk) = futures_util::StreamExt::next(&mut stream).await {
                let bytes = chunk.map_err(Fault::internal)?;
                copied = copied
                    .checked_add(bytes.len() as u64)
                    .ok_or_else(Fault::invalid)?;
                dst.write_all(&bytes).await.map_err(Fault::internal)?;
            }
            if copied != staged.size {
                return Err(Fault::internal("staged upload size mismatch"));
            }
            finalize_staged_file(&mut dst, staged.size).await?;
            drop(dst);
            (version.clone(), false)
        }
    };

    let reply = publish_staged_object(
        &partition,
        &staging,
        &staged_name,
        &version,
        key,
        &reference,
        staged.size,
        &staged.sha256,
        media_type,
        opts.metadata.clone(),
        opts.if_match.as_deref(),
        opts.if_none_match,
        quota,
        quota_tracker,
        &quota_key,
    )
    .await?;
    // If publish succeeded, `staged_name` was atomically moved into `versions/`;
    // disarm `owned_stage` if present (unlinkat on ENOENT is a no-op anyway).
    drop(owned_stage);
    Ok((reply, moved_in_place))
}

#[allow(clippy::too_many_arguments)]
async fn put(
    request: Request<Incoming>,
    partition: &Partition<'_>,
    key: &str,
    reference: &Path,
    limit: Option<u64>,
    quota: crate::plan::StorageQuota,
    quota_tracker: Option<&crate::storage::QuotaTracker>,
    quota_key: &str,
) -> Result<Reply, Fault> {
    let owner = partition.owner;
    let version = random_hex::<16>().map_err(Fault::internal)?;
    let staging =
        directory(&owner.generation, Path::new("staging"), false).map_err(Fault::internal)?;
    let mut file = tokio::fs::File::from_std(create(&staging, &version).map_err(Fault::internal)?);
    let stage = Stage {
        directory: &staging,
        name: version.clone(),
    };
    let (parts, mut data) = request.into_parts();
    let media_type = parts
        .headers
        .get("content-type")
        .and_then(|header| header.to_str().ok())
        .map(str::to_owned)
        .unwrap_or_else(|| {
            mime_guess::from_path(key)
                .first_or_octet_stream()
                .to_string()
        });
    if media_type.len() > 255 {
        return Err(Fault::invalid());
    }
    let metadata = user_metadata(&parts.headers)?;
    let if_match = parts
        .headers
        .get("if-match")
        .and_then(|value| value.to_str().ok())
        .filter(|value| !value.is_empty());
    let if_none_match = parts
        .headers
        .get("if-none-match")
        .is_some_and(|value| value == "*");
    let mut hash = Sha256::new();
    let mut size = 0_u64;
    while let Some(frame) = data.frame().await {
        if let Ok(bytes) = frame.map_err(|_| Fault::invalid())?.into_data() {
            size = size
                .checked_add(bytes.len() as u64)
                .ok_or_else(Fault::invalid)?;
            if limit.is_some_and(|limit| limit > 0 && size > limit) {
                return Err(Fault::new(
                    413,
                    "resource_exhausted",
                    "storage object exceeds size limit",
                ));
            }
            file.write_all(&bytes).await.map_err(Fault::internal)?;
            hash.update(bytes);
        }
    }
    finalize_staged_file(&mut file, size).await?;
    drop(file);
    let sha256 = hex(&hash.finalize());

    let reply = publish_staged_object(
        partition,
        &staging,
        stage.name.as_str(),
        &version,
        key,
        reference,
        size,
        &sha256,
        media_type,
        metadata,
        if_match,
        if_none_match,
        quota,
        quota_tracker,
        quota_key,
    )
    .await?;
    drop(stage);
    Ok(reply)
}

#[allow(clippy::too_many_arguments)]
async fn publish_staged_object(
    partition: &Partition<'_>,
    staging: &File,
    staged_payload_name: &str,
    version: &str,
    key: &str,
    reference: &Path,
    size: u64,
    sha256: &str,
    media_type: String,
    metadata: Option<Value>,
    if_match: Option<&str>,
    if_none_match: bool,
    quota: crate::plan::StorageQuota,
    quota_tracker: Option<&crate::storage::QuotaTracker>,
    quota_key: &str,
) -> Result<Reply, Fault> {
    let owner = partition.owner;
    let etag = random_hex::<16>().map_err(Fault::internal)?;
    let mut object = json!({"store": partition.name, "key": key, "size_bytes": size, "content_type": media_type,
        "etag": format!("\"{etag}\""), "sha256": sha256, "modified_at": stamp(OffsetDateTime::now_utc())});
    if !partition.tenant.is_empty() {
        object["tenant"] = json!(partition.tenant);
    }
    if let Some(metadata) = metadata {
        object["metadata"] = metadata;
    }
    let record = encode_reference(
        &json!({"kind": "scenery.storage.reference", "schema_revision": reference_revision(),
        "spec_revision": owner.identity["spec_revision"], "producer": owner.identity["producer"], "object": object, "version_id": version}),
    )?;
    let payload = partition.version_path(key, version);
    let payload_dir = directory(
        &owner.generation,
        payload.parent().expect("payload parent"),
        true,
    )
    .map_err(Fault::internal)?;
    let ref_dir = directory(
        &owner.generation,
        reference.parent().expect("reference parent"),
        true,
    )
    .map_err(Fault::internal)?;
    let mut file = create(staging, &format!("{version}.ref")).map_err(Fault::internal)?;
    let staged_ref = Stage {
        directory: staging,
        name: format!("{version}.ref"),
    };
    file.write_all(record.as_bytes()).map_err(Fault::internal)?;
    file.sync_all().map_err(Fault::internal)?;
    drop(file);

    let partition_lock = quota_tracker.map(|tracker| tracker.partition_lock(quota_key));
    let mut usage_guard = match &partition_lock {
        Some(lock) => Some(lock.lock().await),
        None => None,
    };
    let mutation_lock = owner.lock(true).await.map_err(Fault::internal)?;
    let current_seq = read_mutation_seq(&mutation_lock);
    let current = partition.current(reference, key).map_err(Fault::internal)?;
    precondition_values(if_match, if_none_match, current.as_ref())?;
    let old_size = current
        .as_ref()
        .and_then(|value| value["object"]["size_bytes"].as_u64());
    let cached_valid = usage_guard
        .as_deref()
        .copied()
        .flatten()
        .filter(|cached| cached.version == current_seq && current_seq != 0)
        .map(|cached| cached.usage);
    let next_usage = if quota.is_enabled() {
        let base_usage = match cached_valid {
            Some(cached) => cached,
            None => partition.scan_usage().map_err(Fault::internal)?,
        };
        if let Some(slot) = usage_guard.as_deref_mut()
            && current_seq != 0
        {
            *slot = Some(crate::storage::CachedTenantUsage {
                usage: base_usage,
                version: current_seq,
            });
        }
        Some(crate::storage::QuotaTracker::check_write(
            partition.name,
            partition.tenant,
            quota,
            base_usage,
            old_size,
            size,
        )?)
    } else if let Some(cached) = cached_valid {
        Some(crate::storage::QuotaTracker::apply_write(
            cached, old_size, size,
        ))
    } else {
        None
    };

    let payload_name = payload.file_name().expect("payload name");
    match fs::statat(&payload_dir, payload_name, AtFlags::SYMLINK_NOFOLLOW) {
        Err(Errno::NOENT) => {}
        _ => return Err(Fault::internal("immutable storage version already exists")),
    }
    // Invalidate in-process cache and bump cross-process mutation sequence
    // BEFORE renaming payload/reference so any partial failure or concurrent
    // host process forces an authoritative rescan on the next check.
    if let Some(slot) = usage_guard.as_deref_mut() {
        *slot = None;
    }
    let next_seq = bump_mutation_seq(&mutation_lock, current_seq).map_err(Fault::internal)?;
    fs::renameat(staging, staged_payload_name, &payload_dir, payload_name)
        .map_err(Fault::internal)?;
    payload_dir.sync_all().map_err(Fault::internal)?;
    staging.sync_all().map_err(Fault::internal)?;
    fs::renameat(
        staging,
        staged_ref.name.as_str(),
        &ref_dir,
        reference.file_name().expect("reference name"),
    )
    .map_err(Fault::internal)?;
    ref_dir.sync_all().map_err(Fault::internal)?;
    if let (Some(slot), Some(updated)) = (usage_guard.as_deref_mut(), next_usage) {
        *slot = Some(crate::storage::CachedTenantUsage {
            usage: updated,
            version: next_seq,
        });
    }
    Ok(json_reply(StatusCode::CREATED, &object))
}

/// Decodes the user metadata of a write. A reference stores the canonical
/// encoding, which escapes `<`, `>` and `&` to six bytes each, so the limit
/// applies to that form and not to the bytes the header carried.
pub(crate) fn user_metadata(headers: &HeaderMap) -> Result<Option<Value>, Fault> {
    let Some(header) = headers.get("x-storage-metadata") else {
        return Ok(None);
    };
    let decoded = URL_SAFE_NO_PAD
        .decode(header.as_bytes())
        .map_err(|_| Fault::invalid())?;
    if decoded.len() > METADATA_LIMIT {
        return Err(Fault::invalid());
    }
    let data = values::parse(&decoded).map_err(|_| Fault::invalid())?;
    if !data
        .as_object()
        .is_some_and(|map| map.values().all(Value::is_string))
        || values::encode(&data).len() > METADATA_LIMIT
    {
        return Err(Fault::invalid());
    }
    Ok(Some(data))
}

/// Encodes a reference for publication. `record` refuses to read a longer
/// one, which would hide the object and fail every listing of its partition.
fn encode_reference(reference: &Value) -> Result<String, Fault> {
    let encoded = values::encode(reference);
    if encoded.len() > RECORD_LIMIT {
        return Err(Fault::invalid());
    }
    Ok(encoded)
}

pub(crate) fn get_usize(
    query: &BTreeMap<String, Vec<String>>,
    key: &str,
) -> Result<Option<u64>, Fault> {
    query
        .get(key)
        .and_then(|values| values.first())
        .filter(|value| !value.is_empty())
        .map(|value| value.parse().map_err(|_| Fault::invalid()))
        .transpose()
}

pub(crate) fn object_reply(object: &Value) -> Result<Reply, Fault> {
    let mut response = empty(StatusCode::OK);
    let headers = response.headers_mut();
    header(
        headers,
        "x-scenery-storage-object",
        &values::base64url(values::encode(object).as_bytes()),
    );
    if let Some(kind) = object["content_type"].as_str() {
        header(headers, "content-type", kind);
    }
    if let Some(etag) = object["etag"].as_str() {
        header(headers, "etag", etag);
    }
    if let Some(size) = object["size_bytes"].as_u64() {
        header(headers, "content-length", &size.to_string());
    }
    if let Some(metadata) = object.get("metadata") {
        header(
            headers,
            "x-storage-metadata",
            &values::base64url(values::encode(metadata).as_bytes()),
        );
    }
    Ok(response)
}

async fn list(
    partition: &Partition<'_>,
    query: &BTreeMap<String, Vec<String>>,
) -> Result<Reply, Fault> {
    let query_string = |key: &str| {
        query
            .get(key)
            .and_then(|values| values.first())
            .map_or("", String::as_str)
    };
    let prefix = query_string("prefix");
    let delimiter = query_string("delimiter");
    let limit = get_usize(query, "limit")?
        .filter(|limit| *limit != 0)
        .unwrap_or(100)
        .min(1000) as usize;
    if !path_valid(prefix, true) || !matches!(delimiter, "" | "/") {
        return Err(Fault::invalid());
    }
    let owner = partition.owner;
    let binding = digest(
        "list-cursor",
        &[
            &owner.incarnation,
            &owner.generation_id,
            partition.name,
            partition.tenant,
            prefix,
            delimiter,
        ],
    );
    let cursor = query_string("cursor");
    let cursor = if cursor.is_empty() {
        None
    } else {
        if cursor.len() > 12 << 10 {
            return Err(Fault::invalid());
        }
        let cursor = URL_SAFE_NO_PAD
            .decode(cursor)
            .map_err(|_| Fault::invalid())?;
        let cursor = values::parse(&cursor).map_err(|_| Fault::invalid())?;
        if cursor["binding"] != binding
            || !matches!(cursor["type"].as_str(), Some("object" | "prefix"))
        {
            return Err(Fault::invalid());
        }
        Some((
            cursor["last"]
                .as_str()
                .ok_or_else(Fault::invalid)?
                .to_owned(),
            cursor["type"].as_str().unwrap().to_owned(),
        ))
    };
    let _lock = owner.lock(false).await.map_err(Fault::internal)?;
    let path = Path::new("refs").join(&partition.path);
    let dir = match directory(&owner.generation, &path, false) {
        Ok(dir) => dir,
        Err(error) if missing(&error) => {
            return Ok(json_reply(StatusCode::OK, &json!({"objects": []})));
        }
        Err(error) => return Err(Fault::internal(error)),
    };
    let mut entries = BTreeMap::new();
    let mut seen = 0;
    for shard in Dir::read_from(&dir).map_err(Fault::internal)? {
        let shard = shard.map_err(Fault::internal)?;
        let name = shard.file_name().to_str().map_err(Fault::internal)?;
        if matches!(name, "." | "..") {
            continue;
        }
        let shard = directory(&dir, Path::new(name), false).map_err(Fault::internal)?;
        for item in Dir::read_from(&shard).map_err(Fault::internal)? {
            let item = item.map_err(Fault::internal)?;
            let name = item.file_name().to_str().map_err(Fault::internal)?;
            if matches!(name, "." | "..") {
                continue;
            }
            let value = record(&shard, Path::new(name)).map_err(Fault::internal)?;
            partition.check_reference(&value).map_err(Fault::internal)?;
            let mut object = value["object"].clone();
            let key = object["key"].as_str().expect("validated key").to_owned();
            if let Some(suffix) = key.strip_prefix(prefix) {
                let grouping = delimiter == "/" && suffix.contains('/');
                let item = if grouping {
                    (
                        key[..prefix.len() + suffix.find('/').unwrap() + 1].to_owned(),
                        "prefix".to_owned(),
                    )
                } else {
                    (key, "object".to_owned())
                };
                if cursor.as_ref().is_none_or(|cursor| &item > cursor) {
                    object
                        .as_object_mut()
                        .expect("validated object")
                        .remove("metadata");
                    entries.insert(item, object);
                    if entries.len() > limit + 1 {
                        entries.pop_last();
                    }
                }
            }
            seen += 1;
            if seen % 64 == 0 {
                tokio::task::yield_now().await;
            }
        }
    }
    let mut objects = Vec::new();
    let mut prefixes = BTreeSet::new();
    let mut page_bytes = 0;
    let mut last = None;
    let count = entries.len();
    for (index, ((key, kind), object)) in entries.into_iter().enumerate() {
        page_bytes += if kind == "prefix" {
            key.len() * 2 + 8
        } else {
            values::encode(&object).len() + 2
        };
        if index == limit || page_bytes > RECORD_LIMIT - (12 << 10) {
            break;
        }
        if kind == "prefix" {
            prefixes.insert(key.clone());
        } else {
            objects.push(object);
        }
        last = Some((key, kind));
    }
    let length = objects.len() + prefixes.len();
    let mut result = json!({"objects": objects});
    if !prefixes.is_empty() {
        result["prefixes"] = json!(prefixes);
    }
    if length < count
        && let Some((last, kind)) = last
    {
        result["next_cursor"] = json!(values::base64url(
            values::encode(&json!({"binding": binding, "last": last, "type": kind})).as_bytes()
        ));
    }
    Ok(json_reply(StatusCode::OK, &result))
}

async fn delete_prefix(
    headers: &HeaderMap,
    partition: &Partition<'_>,
    prefix: &str,
    quota_tracker: Option<&crate::storage::QuotaTracker>,
    quota_key: &str,
) -> Result<Reply, Fault> {
    if headers.contains_key("if-match") || headers.contains_key("if-none-match") {
        return Err(Fault::invalid());
    }
    let owner = partition.owner;
    let partition_lock = quota_tracker.map(|tracker| tracker.partition_lock(quota_key));
    let mut usage_guard = match &partition_lock {
        Some(lock) => Some(lock.lock().await),
        None => None,
    };
    let mutation_lock = owner.lock(true).await.map_err(Fault::internal)?;
    let current_seq = read_mutation_seq(&mutation_lock);
    let base_usage = usage_guard
        .as_deref()
        .copied()
        .flatten()
        .filter(|cached| cached.version == current_seq && current_seq != 0)
        .map(|cached| cached.usage);
    let refs_dir = match directory(
        &owner.generation,
        &Path::new("refs").join(&partition.path),
        false,
    ) {
        Ok(dir) => dir,
        Err(error) if missing(&error) => return Ok(empty(StatusCode::NO_CONTENT)),
        Err(error) => return Err(Fault::internal(error)),
    };
    let mut shards = BTreeMap::new();
    let mut matches = Vec::new();
    let mut seen = 0;
    for shard in Dir::read_from(&refs_dir).map_err(Fault::internal)? {
        let shard = shard.map_err(Fault::internal)?;
        let shard_name = shard.file_name().to_str().map_err(Fault::internal)?;
        if matches!(shard_name, "." | "..") {
            continue;
        }
        let shard_dir =
            directory(&refs_dir, Path::new(shard_name), false).map_err(Fault::internal)?;
        for item in Dir::read_from(&shard_dir).map_err(Fault::internal)? {
            let item = item.map_err(Fault::internal)?;
            let item_name = item.file_name().to_str().map_err(Fault::internal)?;
            if matches!(item_name, "." | "..") {
                continue;
            }
            let value = record(&shard_dir, Path::new(item_name)).map_err(Fault::internal)?;
            partition.check_reference(&value).map_err(Fault::internal)?;
            let key = value["object"]["key"]
                .as_str()
                .expect("validated key")
                .to_owned();
            if key.starts_with(prefix) {
                let size_bytes = value["object"]["size_bytes"].as_u64().unwrap_or(0);
                matches.push((key, shard_name.to_owned(), item_name.to_owned(), size_bytes));
            }
            seen += 1;
            if seen % 64 == 0 {
                tokio::task::yield_now().await;
            }
        }
        shards.insert(shard_name.to_owned(), shard_dir);
    }
    if matches.is_empty() {
        return Ok(empty(StatusCode::NO_CONTENT));
    }
    matches.sort_by(|a, b| {
        a.0.cmp(&b.0)
            .then_with(|| a.1.cmp(&b.1))
            .then_with(|| a.2.cmp(&b.2))
    });
    // Invalidate cached usage and bump cross-process mutation sequence BEFORE
    // unlinking any reference.
    if let Some(slot) = usage_guard.as_deref_mut() {
        *slot = None;
    }
    let next_seq = bump_mutation_seq(&mutation_lock, current_seq).map_err(Fault::internal)?;
    let mut touched = BTreeSet::new();
    let mut deleted_bytes = 0u64;
    let mut deleted_objects = 0u64;
    for (_, shard_name, item_name, size_bytes) in matches {
        let shard_dir = &shards[&shard_name];
        fs::unlinkat(shard_dir, item_name.as_str(), AtFlags::empty()).map_err(Fault::internal)?;
        deleted_bytes = deleted_bytes.saturating_add(size_bytes);
        deleted_objects = deleted_objects.saturating_add(1);
        touched.insert(shard_name);
    }
    for shard_name in touched {
        shards[&shard_name].sync_all().map_err(Fault::internal)?;
    }
    if let (Some(slot), Some(mut usage)) = (usage_guard.as_deref_mut(), base_usage) {
        usage.bytes = usage.bytes.saturating_sub(deleted_bytes);
        usage.objects = usage.objects.saturating_sub(deleted_objects);
        *slot = Some(crate::storage::CachedTenantUsage {
            usage,
            version: next_seq,
        });
    }
    Ok(empty(StatusCode::NO_CONTENT))
}

async fn finalize_staged_file(file: &mut tokio::fs::File, expected_size: u64) -> Result<(), Fault> {
    file.flush().await.map_err(Fault::internal)?;
    file.sync_all().await.map_err(Fault::internal)?;
    let actual = file.metadata().await.map_err(Fault::internal)?.len();
    if actual != expected_size {
        return Err(Fault::internal(format!(
            "staged storage payload truncated: wrote {actual} of {expected_size} bytes"
        )));
    }
    Ok(())
}

#[cfg(test)]
#[path = "local_storage_test.rs"]
mod tests;
