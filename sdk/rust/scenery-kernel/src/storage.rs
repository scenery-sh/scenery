use std::collections::HashMap;
use std::io;
use std::path::PathBuf;
use std::sync::Arc;

use anyhow::{Context, Result, ensure};
use base64::Engine;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use http_body_util::{BodyExt, StreamBody};
use hyper::body::{Frame, Incoming};
use hyper::{Method, Request, Response, StatusCode};
use hyper_util::rt::TokioIo;
use percent_encoding::{AsciiSet, CONTROLS, utf8_percent_encode};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use tokio::io::AsyncWriteExt;
use tokio::net::UnixStream;
use tokio::sync::{OwnedSemaphorePermit, Semaphore};
use tokio_util::io::ReaderStream;

use crate::config::Lookup;
use crate::host::{Fault, Host, Reply, Scope, empty, header, json_reply};
use crate::plan::{Service, StorageQuota};
use crate::process::{hex, random_hex};
use crate::values;

const PATH_COMPONENT: &AsciiSet = &CONTROLS
    .add(b'/')
    .add(b'?')
    .add(b'#')
    .add(b'%')
    .add(b' ')
    .add(b'\\')
    .add(b'"')
    .add(b'<')
    .add(b'>')
    .add(b'\x7f');

/// Per-tenant live usage counters for a single store partition.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub(crate) struct TenantUsage {
    pub bytes: u64,
    pub objects: u64,
}

/// Cached per-tenant usage paired with a backend-specific mutation version
/// (for local storage, the cross-process sequence written to `mutation.lock`).
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub(crate) struct CachedTenantUsage {
    pub usage: TenantUsage,
    pub version: u64,
}

/// Serializes quota-checked storage mutations per `(backend, store, tenant)`
/// partition and caches live `(bytes, objects)` usage after initial scan.
#[derive(Clone, Default)]
pub(crate) struct QuotaTracker {
    partitions:
        Arc<std::sync::Mutex<HashMap<String, Arc<tokio::sync::Mutex<Option<CachedTenantUsage>>>>>>,
    pg_quota_schema: Arc<tokio::sync::OnceCell<()>>,
}

impl QuotaTracker {
    pub(crate) fn partition_lock(
        &self,
        key: &str,
    ) -> Arc<tokio::sync::Mutex<Option<CachedTenantUsage>>> {
        let mut map = self.partitions.lock().expect("quota tracker mutex");
        map.entry(key.to_owned())
            .or_insert_with(|| Arc::new(tokio::sync::Mutex::new(None)))
            .clone()
    }

    pub(crate) fn has_partition(&self, key: &str) -> bool {
        self.partitions
            .lock()
            .expect("quota tracker mutex")
            .contains_key(key)
    }

    pub(crate) fn pg_quota_schema(&self) -> &tokio::sync::OnceCell<()> {
        &self.pg_quota_schema
    }

    pub(crate) fn apply_write(
        current: TenantUsage,
        old_size: Option<u64>,
        new_size: u64,
    ) -> TenantUsage {
        let objects = match old_size {
            Some(_) => current.objects,
            None => current.objects.saturating_add(1),
        };
        let bytes = match old_size {
            Some(prev) => current.bytes.saturating_sub(prev).saturating_add(new_size),
            None => current.bytes.saturating_add(new_size),
        };
        TenantUsage { bytes, objects }
    }

    pub(crate) fn check_write(
        store: &str,
        tenant_id: &str,
        quota: StorageQuota,
        current: TenantUsage,
        old_size: Option<u64>,
        new_size: u64,
    ) -> Result<TenantUsage, Fault> {
        let next_objects = match old_size {
            Some(_) => current.objects,
            None => current.objects.checked_add(1).ok_or_else(|| {
                quota_exceeded(
                    store,
                    tenant_id,
                    "objects",
                    quota.max_tenant_objects,
                    current.objects,
                    u64::MAX,
                )
            })?,
        };
        let base_bytes = match old_size {
            Some(prev) => current.bytes.saturating_sub(prev),
            None => current.bytes,
        };
        let next_bytes = base_bytes.checked_add(new_size).ok_or_else(|| {
            quota_exceeded(
                store,
                tenant_id,
                "bytes",
                quota.max_tenant_bytes,
                current.bytes,
                u64::MAX,
            )
        })?;
        if quota.max_tenant_objects > 0 && next_objects > quota.max_tenant_objects {
            return Err(quota_exceeded(
                store,
                tenant_id,
                "objects",
                quota.max_tenant_objects,
                current.objects,
                next_objects,
            ));
        }
        if quota.max_tenant_bytes > 0 && next_bytes > quota.max_tenant_bytes {
            return Err(quota_exceeded(
                store,
                tenant_id,
                "bytes",
                quota.max_tenant_bytes,
                current.bytes,
                next_bytes,
            ));
        }
        Ok(TenantUsage {
            bytes: next_bytes,
            objects: next_objects,
        })
    }
}

pub(crate) fn resolve_quota(store: &Value, plan_quota: Option<StorageQuota>) -> StorageQuota {
    let max_tenant_bytes = store["max_tenant_bytes"]
        .as_u64()
        .filter(|&v| v > 0)
        .or_else(|| plan_quota.map(|q| q.max_tenant_bytes).filter(|&v| v > 0))
        .unwrap_or(0);
    let max_tenant_objects = store["max_tenant_objects"]
        .as_u64()
        .filter(|&v| v > 0)
        .or_else(|| plan_quota.map(|q| q.max_tenant_objects).filter(|&v| v > 0))
        .unwrap_or(0);
    StorageQuota {
        max_tenant_bytes,
        max_tenant_objects,
    }
}

pub(crate) fn resolve_validated_quota(
    store: &Value,
    plan_quota: Option<StorageQuota>,
) -> Result<StorageQuota, Fault> {
    let quota = resolve_quota(store, plan_quota);
    if quota.is_enabled() && store["tenant_scoped"] != true {
        return Err(Fault::internal(
            "per-tenant storage quota requires a tenant_scoped store",
        ));
    }
    Ok(quota)
}

pub(crate) fn quota_exceeded(
    store: &str,
    tenant_id: &str,
    resource: &'static str,
    limit: u64,
    current: u64,
    requested: u64,
) -> Fault {
    Fault::new(
        413,
        "storage_quota_exceeded",
        "tenant storage quota exceeded",
    )
    .with_details(json!({
        "store": store,
        "tenant_id": tenant_id,
        "resource": resource,
        "quota": resource,
        "limit": limit,
        "current": current,
        "requested": requested,
        "projected": requested,
    }))
}

const DEFAULT_MAX_CONCURRENT_STAGED_UPLOADS: usize = 32;
const DEFAULT_STAGING_BUDGET_BYTES: usize = 1 << 30;
const MIN_STAGING_BUDGET_BYTES: usize = 1 << 20;

/// Host-wide resource budget bounding both concurrent staged uploads and total
/// host-wide staged bytes (local staging disk or S3 multipart buffers). Permits
/// are reserved before opening any staging writer and held until commit or discard.
#[derive(Clone)]
pub(crate) struct StagingBudget {
    concurrency: Arc<Semaphore>,
    bytes_kib: Arc<Semaphore>,
    capacity_kib: u32,
}

pub(crate) struct StagingPermit {
    budget: StagingBudget,
    _slot: OwnedSemaphorePermit,
    bytes_permit: Option<OwnedSemaphorePermit>,
    reserved_kib: u32,
}

impl StagingBudget {
    pub(crate) fn from_env() -> Self {
        let max_concurrent = std::env::var("SCENERY_MAX_CONCURRENT_STAGED_UPLOADS")
            .ok()
            .and_then(|v| v.trim().parse::<usize>().ok())
            .map(|v| v.max(1))
            .unwrap_or(DEFAULT_MAX_CONCURRENT_STAGED_UPLOADS);
        let max_bytes = std::env::var("SCENERY_MAX_STAGED_UPLOAD_BYTES")
            .ok()
            .and_then(|v| v.trim().parse::<usize>().ok())
            .map(|v| v.max(MIN_STAGING_BUDGET_BYTES))
            .unwrap_or(DEFAULT_STAGING_BUDGET_BYTES);
        Self::with_limits(max_concurrent, max_bytes)
    }

    pub(crate) fn with_limits(max_concurrent: usize, max_bytes: usize) -> Self {
        let slots = max_concurrent.max(1);
        let kib = max_bytes.div_ceil(1024).clamp(1, u32::MAX as usize) as u32;
        Self {
            concurrency: Arc::new(Semaphore::new(slots)),
            bytes_kib: Arc::new(Semaphore::new(kib as usize)),
            capacity_kib: kib,
        }
    }

    pub(crate) fn try_acquire(&self, initial_bytes: u64) -> Result<StagingPermit, Fault> {
        let slot = self
            .concurrency
            .clone()
            .try_acquire_owned()
            .map_err(|_| staging_overloaded())?;
        let mut permit = StagingPermit {
            budget: self.clone(),
            _slot: slot,
            bytes_permit: None,
            reserved_kib: 0,
        };
        if initial_bytes > 0 {
            permit.try_grow_to(initial_bytes)?;
        }
        Ok(permit)
    }
}

impl Default for StagingBudget {
    fn default() -> Self {
        Self::with_limits(
            DEFAULT_MAX_CONCURRENT_STAGED_UPLOADS,
            DEFAULT_STAGING_BUDGET_BYTES,
        )
    }
}

impl StagingPermit {
    pub(crate) fn try_grow_to(&mut self, total_bytes: u64) -> Result<(), Fault> {
        let need = total_bytes.div_ceil(1024);
        let need_u32 = u32::try_from(need).unwrap_or(u32::MAX);
        if need_u32 <= self.reserved_kib {
            return Ok(());
        }
        if need_u32 > self.budget.capacity_kib {
            return Err(staging_overloaded());
        }
        let delta = need_u32 - self.reserved_kib;
        let extra = self
            .budget
            .bytes_kib
            .clone()
            .try_acquire_many_owned(delta)
            .map_err(|_| staging_overloaded())?;
        match &mut self.bytes_permit {
            Some(existing) => existing.merge(extra),
            None => self.bytes_permit = Some(extra),
        }
        self.reserved_kib = need_u32;
        Ok(())
    }
}

fn staging_overloaded() -> Fault {
    Fault::new(
        503,
        "transport.overloaded",
        "server staging upload budget is exhausted",
    )
}

#[derive(Clone)]
pub(crate) enum StagedBackend {
    LocalFile {
        path: PathBuf,
        store_root: Option<PathBuf>,
        generation_id: Option<String>,
        staging_name: Option<String>,
        #[allow(dead_code)]
        lease: Option<Arc<crate::local_storage::StagingLease>>,
    },
    S3Object {
        bucket: Arc<crate::s3_storage::Bucket>,
        object_key: String,
    },
}

impl StagedBackend {
    async fn delete_async(&self) {
        match self {
            Self::LocalFile { path, .. } => {
                struct PendingLocalDelete(Option<PathBuf>);
                impl Drop for PendingLocalDelete {
                    fn drop(&mut self) {
                        if let Some(path) = self.0.take() {
                            let _ = std::fs::remove_file(path);
                        }
                    }
                }
                let mut guard = PendingLocalDelete(Some(path.clone()));
                let _ = tokio::fs::remove_file(path).await;
                guard.0 = None;
            }
            Self::S3Object { bucket, object_key } => {
                crate::s3_storage::delete_raw_with_retry(bucket.clone(), object_key.clone()).await;
            }
        }
    }

    fn delete_sync_or_spawn(&self) {
        match self {
            Self::LocalFile { path, .. } => {
                let _ = std::fs::remove_file(path);
            }
            Self::S3Object { bucket, object_key } => {
                crate::s3_storage::enqueue_delete_raw(bucket.clone(), object_key.clone());
            }
        }
    }
}

struct StagedEntry {
    scope_id: Option<String>,
    service: String,
    meta: scenery_wire::StagedObjectRef,
    backend: StagedBackend,
    _permit: Option<StagingPermit>,
}

struct StagedSlot {
    entry: StagedEntry,
    in_flight: bool,
    cleanup_pending: bool,
}

/// RAII checkout guard for an in-flight `commit_staged` capability call.
/// Automatically releases `in_flight` (and triggers deferred cleanup if the
/// owning request already ended) if the commit fails or is cancelled.
pub(crate) struct StagedCommitCheckout {
    uploads: StagedUploads,
    staging_id: String,
    pub meta: scenery_wire::StagedObjectRef,
    pub backend: StagedBackend,
    committed: bool,
}

impl StagedCommitCheckout {
    pub(crate) fn commit(mut self) -> Option<StagedBackend> {
        self.committed = true;
        self.uploads.finish_commit(&self.staging_id)
    }
}

impl Drop for StagedCommitCheckout {
    fn drop(&mut self) {
        if !self.committed {
            self.uploads.release_checkout(&self.staging_id);
        }
    }
}

/// Host registry of active scope-bound staged HTTP uploads awaiting worker
/// authorization and commit or automatic cleanup on request end.
#[derive(Clone, Default)]
pub(crate) struct StagedUploads {
    entries: Arc<std::sync::Mutex<HashMap<String, StagedSlot>>>,
}

impl StagedUploads {
    pub(crate) fn register(
        &self,
        scope_id: Option<String>,
        service: String,
        meta: scenery_wire::StagedObjectRef,
        backend: StagedBackend,
        permit: Option<StagingPermit>,
    ) -> StagedUploadGuard {
        let staging_id = meta.staging_id.clone();
        self.entries.lock().expect("staged uploads mutex").insert(
            staging_id.clone(),
            StagedSlot {
                entry: StagedEntry {
                    scope_id,
                    service,
                    meta: meta.clone(),
                    backend,
                    _permit: permit,
                },
                in_flight: false,
                cleanup_pending: false,
            },
        );
        StagedUploadGuard {
            uploads: self.clone(),
            staging_id,
            meta,
        }
    }

    /// Binds a newly staged upload to the exact non-inheritable capability
    /// `scope_id` created for its target direct worker invocation.
    pub(crate) fn bind_scope(
        &self,
        staging_id: &str,
        scope_id: &str,
        service: &str,
    ) -> Result<(), Fault> {
        let mut map = self.entries.lock().expect("staged uploads mutex");
        let Some(slot) = map.get_mut(staging_id) else {
            return Err(Fault::new(
                404,
                "not_found",
                "staged upload is unavailable",
            ));
        };
        if slot.entry.service != service || slot.cleanup_pending {
            return Err(Fault::new(
                404,
                "not_found",
                "staged upload is unavailable",
            ));
        }
        if let Some(existing) = &slot.entry.scope_id
            && existing != scope_id
        {
            return Err(Fault::new(
                404,
                "not_found",
                "staged upload is unavailable",
            ));
        }
        slot.entry.scope_id = Some(scope_id.to_owned());
        Ok(())
    }

    pub(crate) fn checkout(
        &self,
        staging_id: &str,
        scope_id: &str,
        service: &str,
    ) -> Result<StagedCommitCheckout, Fault> {
        let mut map = self.entries.lock().expect("staged uploads mutex");
        let Some(slot) = map.get_mut(staging_id) else {
            return Err(Fault::new(
                404,
                "not_found",
                "staged upload is unavailable",
            ));
        };
        if slot.entry.scope_id.as_deref() != Some(scope_id)
            || slot.entry.service != service
            || slot.cleanup_pending
        {
            return Err(Fault::new(
                404,
                "not_found",
                "staged upload is unavailable",
            ));
        }
        if slot.in_flight {
            return Err(Fault::new(
                409,
                "aborted",
                "staged upload is already being committed",
            ));
        }
        slot.in_flight = true;
        Ok(StagedCommitCheckout {
            uploads: self.clone(),
            staging_id: staging_id.to_owned(),
            meta: slot.entry.meta.clone(),
            backend: slot.entry.backend.clone(),
            committed: false,
        })
    }

    fn finish_commit(&self, staging_id: &str) -> Option<StagedBackend> {
        self.entries
            .lock()
            .expect("staged uploads mutex")
            .remove(staging_id)
            .map(|slot| slot.entry.backend)
    }

    fn release_checkout(&self, staging_id: &str) {
        let deferred_cleanup = {
            let mut map = self.entries.lock().expect("staged uploads mutex");
            if let Some(slot) = map.get_mut(staging_id) {
                slot.in_flight = false;
                if slot.cleanup_pending {
                    map.remove(staging_id).map(|slot| slot.entry.backend)
                } else {
                    None
                }
            } else {
                None
            }
        };
        if let Some(backend) = deferred_cleanup {
            backend.delete_sync_or_spawn();
        }
    }

    pub(crate) async fn discard(
        &self,
        staging_id: &str,
        scope_id: &str,
        service: &str,
    ) -> Result<(), Fault> {
        let removed = {
            let mut map = self.entries.lock().expect("staged uploads mutex");
            match map.get(staging_id) {
                None => None,
                Some(slot)
                    if slot.entry.scope_id.as_deref() != Some(scope_id)
                        || slot.entry.service != service =>
                {
                    return Err(Fault::new(
                        404,
                        "not_found",
                        "staged upload is unavailable",
                    ));
                }
                Some(slot) if slot.in_flight => {
                    return Err(Fault::new(
                        409,
                        "aborted",
                        "staged upload is already being committed",
                    ));
                }
                Some(_) => map.remove(staging_id).map(|slot| slot.entry.backend),
            }
        };
        if let Some(backend) = removed {
            backend.delete_async().await;
        }
        Ok(())
    }

    pub(crate) async fn cleanup_uncommitted(&self, staging_id: &str) {
        let removed = {
            let mut map = self.entries.lock().expect("staged uploads mutex");
            match map.get_mut(staging_id) {
                Some(slot) if !slot.in_flight => {
                    map.remove(staging_id).map(|slot| slot.entry.backend)
                }
                Some(slot) => {
                    slot.cleanup_pending = true;
                    None
                }
                None => None,
            }
        };
        if let Some(backend) = removed {
            backend.delete_async().await;
        }
    }

    fn cleanup_sync(&self, staging_id: &str) {
        let removed = {
            let mut map = self.entries.lock().expect("staged uploads mutex");
            match map.get_mut(staging_id) {
                Some(slot) if !slot.in_flight => {
                    map.remove(staging_id).map(|slot| slot.entry.backend)
                }
                Some(slot) => {
                    slot.cleanup_pending = true;
                    None
                }
                None => None,
            }
        };
        if let Some(backend) = removed {
            backend.delete_sync_or_spawn();
        }
    }
}

/// RAII guard for a registered staged upload. Dropping it guarantees cleanup
/// of uncommitted staged files or S3 objects even on cancellation or panic.
pub(crate) struct StagedUploadGuard {
    uploads: StagedUploads,
    staging_id: String,
    pub meta: scenery_wire::StagedObjectRef,
}

impl StagedUploadGuard {
    pub(crate) async fn cleanup(self) {
        self.uploads.cleanup_uncommitted(&self.staging_id).await;
    }
}

impl Drop for StagedUploadGuard {
    fn drop(&mut self) {
        self.uploads.cleanup_sync(&self.staging_id);
    }
}

pub(crate) struct CommitOptions {
    pub content_type: Option<String>,
    pub metadata: Option<Value>,
    pub if_match: Option<String>,
    pub if_none_match: bool,
}

enum StagingSink {
    Local {
        file: tokio::fs::File,
        path: PathBuf,
        store_root: Option<PathBuf>,
        generation_id: Option<String>,
        staging_name: Option<String>,
        #[allow(dead_code)]
        lease: Option<Arc<crate::local_storage::StagingLease>>,
        hash: Sha256,
        size: u64,
    },
    S3(crate::s3_storage::S3StagingWriter),
}

/// Streams incoming HTTP upload chunks directly to Host staging storage (local
/// staging file or S3 object/multipart upload) while incrementally computing
/// `size` and `sha256` with constant memory overhead and enforcing `StagingBudget`.
pub(crate) struct StagingWriter {
    staging_id: String,
    store_alias: Option<String>,
    tenant_id: Option<String>,
    content_type: String,
    filename: Option<String>,
    sink: Option<StagingSink>,
    permit: Option<StagingPermit>,
    staged_bytes: u64,
}

impl StagingWriter {
    pub(crate) async fn open(
        service: &Service,
        budget: &StagingBudget,
        initial_bytes: u64,
        content_type: String,
        filename: Option<String>,
        tenant_id: Option<String>,
    ) -> Result<Self, Fault> {
        let permit = budget.try_acquire(initial_bytes)?;
        let staging_id = random_hex::<16>().map_err(Fault::internal)?;
        let mut store_alias = None;
        if let Ok(configuration) = config()
            && let Some((alias, runtime_name)) = preferred_staging_store(service, &configuration)
            && let Some(store) = configuration["stores"].get(runtime_name)
            && store["access"] != "read_only"
        {
            match store["kind"].as_str() {
                Some("local") => {
                    if let Ok((file, path, root, gen_id, name, lease)) =
                        crate::local_storage::open_staging_file(
                            store,
                            &configuration["namespace"],
                            &staging_id,
                        )
                        .await
                    {
                        return Ok(Self {
                            staging_id,
                            store_alias: Some(alias.to_owned()),
                            tenant_id,
                            content_type,
                            filename,
                            sink: Some(StagingSink::Local {
                                file,
                                path,
                                store_root: Some(root),
                                generation_id: Some(gen_id),
                                staging_name: Some(name),
                                lease: Some(Arc::new(lease)),
                                hash: Sha256::new(),
                                size: 0,
                            }),
                            permit: Some(permit),
                            staged_bytes: 0,
                        });
                    }
                }
                Some("s3") => {
                    if let Ok(bucket) = crate::s3_storage::Bucket::from_config(
                        store,
                        &|name: &str| std::env::var_os(name),
                    ) {
                        let bucket = Arc::new(bucket);
                        let object_key = bucket.staging_object_key(&staging_id);
                        return Ok(Self {
                            staging_id,
                            store_alias: Some(alias.to_owned()),
                            tenant_id,
                            content_type: content_type.clone(),
                            filename,
                            sink: Some(StagingSink::S3(crate::s3_storage::S3StagingWriter::new(
                                bucket,
                                object_key,
                                content_type,
                            ))),
                            permit: Some(permit),
                            staged_bytes: 0,
                        });
                    }
                }
                _ => {
                    store_alias = Some(alias.to_owned());
                }
            }
        }
        Self::open_temp_file(
            staging_id,
            store_alias,
            content_type,
            filename,
            tenant_id,
            permit,
        )
    }

    fn open_temp_file(
        staging_id: String,
        store_alias: Option<String>,
        content_type: String,
        filename: Option<String>,
        tenant_id: Option<String>,
        permit: StagingPermit,
    ) -> Result<Self, Fault> {
        use std::os::unix::fs::OpenOptionsExt;
        let dir = private_staging_temp_dir().map_err(Fault::internal)?;
        let path = dir.join(format!("up-{staging_id}.tmp"));
        let file = std::fs::OpenOptions::new()
            .write(true)
            .create_new(true)
            .mode(0o600)
            .open(&path)
            .map_err(Fault::internal)?;
        Ok(Self {
            staging_id,
            store_alias,
            tenant_id,
            content_type,
            filename,
            sink: Some(StagingSink::Local {
                file: tokio::fs::File::from_std(file),
                path,
                store_root: None,
                generation_id: None,
                staging_name: None,
                lease: None,
                hash: Sha256::new(),
                size: 0,
            }),
            permit: Some(permit),
            staged_bytes: 0,
        })
    }

    pub(crate) async fn write_chunk(&mut self, chunk: &[u8]) -> Result<(), Fault> {
        if chunk.is_empty() {
            return Ok(());
        }
        let next_bytes = self
            .staged_bytes
            .checked_add(chunk.len() as u64)
            .ok_or_else(Fault::invalid)?;
        if let Some(permit) = self.permit.as_mut() {
            permit.try_grow_to(next_bytes)?;
        }
        let Some(sink) = self.sink.as_mut() else {
            return Err(Fault::internal("staging writer is closed"));
        };
        match sink {
            StagingSink::Local {
                file, hash, size, ..
            } => {
                file.write_all(chunk).await.map_err(Fault::internal)?;
                hash.update(chunk);
                *size = next_bytes;
                self.staged_bytes = next_bytes;
                Ok(())
            }
            StagingSink::S3(writer) => {
                writer.write_chunk(chunk).await?;
                self.staged_bytes = next_bytes;
                Ok(())
            }
        }
    }

    pub(crate) async fn finish(
        mut self,
    ) -> Result<
        (
            scenery_wire::StagedObjectRef,
            StagedBackend,
            Option<StagingPermit>,
        ),
        Fault,
    > {
        // Keep `self.sink` intact while flushing and syncing a local staging
        // file so any error or future cancellation still drops `self` with the
        // file guarded for automatic unlink and lease release.
        if let Some(StagingSink::Local { file, .. }) = self.sink.as_mut() {
            file.flush().await.map_err(Fault::internal)?;
            file.sync_all().await.map_err(Fault::internal)?;
        }
        let Some(sink) = self.sink.take() else {
            return Err(Fault::internal("staging writer is closed"));
        };
        let (size, sha256, backend) = match sink {
            StagingSink::Local {
                file,
                path,
                store_root,
                generation_id,
                staging_name,
                lease,
                hash,
                size,
            } => {
                drop(file);
                (
                    size,
                    hex(&hash.finalize()),
                    StagedBackend::LocalFile {
                        path,
                        store_root,
                        generation_id,
                        staging_name,
                        lease,
                    },
                )
            }
            StagingSink::S3(writer) => {
                let (size, sha256, bucket, object_key) = writer.finish().await?;
                (size, sha256, StagedBackend::S3Object { bucket, object_key })
            }
        };
        let permit = self.permit.take();
        let meta = scenery_wire::StagedObjectRef {
            staging_id: self.staging_id.clone(),
            store: self.store_alias.clone(),
            tenant_id: self.tenant_id.clone(),
            size,
            sha256,
            content_type: self.content_type.clone(),
            filename: self.filename.clone(),
        };
        Ok((meta, backend, permit))
    }

    pub(crate) async fn abort(mut self) {
        if let Some(sink) = self.sink.take() {
            match sink {
                StagingSink::Local { file, path, lease, .. } => {
                    drop(file);
                    let _ = tokio::fs::remove_file(&path).await;
                    drop(lease);
                }
                StagingSink::S3(writer) => {
                    writer.abort().await;
                }
            }
        }
        self.permit.take();
    }
}

impl Drop for StagingWriter {
    fn drop(&mut self) {
        if let Some(sink) = self.sink.take() {
            match sink {
                StagingSink::Local { file, path, lease, .. } => {
                    drop(file);
                    let _ = std::fs::remove_file(&path);
                    drop(lease);
                }
                StagingSink::S3(writer) => {
                    drop(writer);
                }
            }
        }
        self.permit.take();
    }
}

fn preferred_staging_store<'a>(
    service: &'a Service,
    configuration: &Value,
) -> Option<(&'a str, &'a str)> {
    if service.stores.len() == 1 {
        let (alias, runtime_name) = service.stores.iter().next()?;
        return Some((alias.as_str(), runtime_name.as_str()));
    }
    let default_name = configuration["default"].as_str().unwrap_or_default();
    if !default_name.is_empty() {
        for (alias, runtime_name) in &service.stores {
            if runtime_name == default_name {
                return Some((alias.as_str(), runtime_name.as_str()));
            }
        }
    }
    None
}

fn private_staging_temp_dir() -> Result<PathBuf> {
    use std::os::unix::fs::PermissionsExt;
    let dir = std::env::temp_dir().join(format!(
        "scenery-stage-{}",
        rustix::process::getuid().as_raw()
    ));
    std::fs::create_dir_all(&dir)?;
    std::fs::set_permissions(&dir, std::fs::Permissions::from_mode(0o700))?;
    Ok(dir)
}

pub(crate) async fn serve(
    host: &Host,
    request: Request<Incoming>,
    scope: &Scope,
    service: &Service,
) -> Result<Reply, Fault> {
    let started = tokio::time::Instant::now();
    let query = values::query_pairs(request.uri().query());
    let one = |key: &str| {
        query
            .get(key)
            .filter(|values| values.len() == 1)
            .map(|values| values[0].as_str())
    };
    let action = request
        .uri()
        .path()
        .trim_start_matches("/host/v1/storage/")
        .to_owned();
    let method = request.method().clone();
    if !matches!(
        (action.as_str(), method),
        ("read", Method::GET | Method::HEAD)
            | ("write", Method::PUT)
            | ("delete", Method::DELETE)
            | ("list", Method::GET)
            | ("stat", Method::HEAD)
            | ("commit", Method::POST)
            | ("discard", Method::POST)
    ) {
        return Err(Fault::new(
            405,
            "method_not_allowed",
            "unsupported storage method",
        ));
    }
    let child = scope.call.child_span()?;
    let (span_store, result) = if action == "discard" {
        let store_label = one("store")
            .and_then(|name| service.stores.get(name))
            .map_or("staging", String::as_str);
        (store_label, serve_discard(host, request, scope).await)
    } else {
        let name = one("store")
            .and_then(|name| service.stores.get(name))
            .ok_or_else(Fault::forbidden)?;
        let res = if action == "commit" {
            serve_commit(host, request, scope, name, &query).await
        } else {
            serve_store(host, request, scope, name, &action, &query).await
        };
        (name.as_str(), res)
    };
    let status_code;
    let code = match &result {
        Ok(reply) if reply.status().is_client_error() || reply.status().is_server_error() => {
            status_code = format!("http_{}", reply.status().as_u16());
            status_code.as_str()
        }
        Ok(_) => "",
        Err(fault) => fault.code,
    };
    // Object keys and contents are deliberately excluded from telemetry.
    let mut attrs = serde_json::Map::new();
    attrs.insert(
        "storage".into(),
        json!({"store": span_store, "operation": action}),
    );
    host.telemetry.typed_span(
        "STORAGE",
        &child,
        service,
        &format!("{span_store}.{action}"),
        started.elapsed(),
        code,
        attrs,
    );
    result
}

async fn serve_discard(
    host: &Host,
    request: Request<Incoming>,
    scope: &Scope,
) -> Result<Reply, Fault> {
    #[derive(serde::Deserialize)]
    #[serde(deny_unknown_fields)]
    struct DiscardRequest {
        staging_id: String,
    }
    let raw = crate::transport::read(request.into_body(), 4 << 10)
        .await
        .map_err(|_| Fault::invalid())?;
    let req: DiscardRequest = serde_json::from_slice(&raw).map_err(|_| Fault::invalid())?;
    if req.staging_id.trim().is_empty() {
        return Err(Fault::invalid());
    }
    host.staged_uploads
        .discard(&req.staging_id, &scope.id, &scope.service)
        .await?;
    Ok(empty(StatusCode::NO_CONTENT))
}

async fn serve_commit(
    host: &Host,
    request: Request<Incoming>,
    scope: &Scope,
    name: &str,
    query: &std::collections::BTreeMap<String, Vec<String>>,
) -> Result<Reply, Fault> {
    #[derive(serde::Deserialize)]
    #[serde(deny_unknown_fields)]
    struct CommitRequest {
        staging_id: String,
        #[serde(default)]
        content_type: Option<String>,
        #[serde(default)]
        metadata: Option<Value>,
        #[serde(default)]
        if_match: Option<String>,
        #[serde(default)]
        if_none_match: bool,
    }
    let one = |key: &str| {
        query
            .get(key)
            .filter(|values| values.len() == 1)
            .map(|values| values[0].as_str())
    };
    let key = one("key")
        .filter(|value| !value.is_empty())
        .ok_or_else(Fault::invalid)?;
    if !crate::local_storage::path_valid(key, false) {
        return Err(Fault::invalid());
    }
    let raw_query = request.uri().query().map(str::to_owned);
    let raw = crate::transport::read(request.into_body(), 64 << 10)
        .await
        .map_err(|_| Fault::invalid())?;
    let req: CommitRequest = serde_json::from_slice(&raw).map_err(|_| Fault::invalid())?;
    if req.staging_id.trim().is_empty() {
        return Err(Fault::invalid());
    }
    if req.if_none_match && req.if_match.as_deref().is_some_and(|v| !v.is_empty()) {
        return Err(Fault::invalid());
    }
    if let Some(meta) = &req.metadata
        && (!meta
            .as_object()
            .is_some_and(|map| map.values().all(Value::is_string))
            || values::encode(meta).len() > (16 << 10))
    {
        return Err(Fault::invalid());
    }
    let configuration = config().map_err(Fault::internal)?;
    let store = configuration["stores"]
        .get(name)
        .ok_or_else(Fault::forbidden)?;
    if store["access"] == "read_only" {
        return Err(Fault::forbidden());
    }
    let explicit_tenant = strict_tenant_param(raw_query.as_deref())?;
    let tenant = resolve_tenant(store, explicit_tenant.as_deref(), scope.call.principal.as_ref())?;
    let quota =
        resolve_validated_quota(store, host.bundle.host.storage_quotas.get(name).copied())?;
    let checkout = host
        .staged_uploads
        .checkout(&req.staging_id, &scope.id, &scope.service)?;
    // On a tenant-scoped store, strictly require that the target tenant matches
    // the staged upload's bound tenant so a caller-supplied `?tenant=` can never
    // commit one tenant's staged upload into another tenant's partition.
    if store["tenant_scoped"] == true && checkout.meta.tenant_id.as_deref() != Some(tenant) {
        return Err(Fault::forbidden());
    }
    let opts = CommitOptions {
        content_type: req.content_type,
        metadata: req.metadata,
        if_match: req.if_match,
        if_none_match: req.if_none_match,
    };
    let selection = crate::local_storage::Selection {
        config: &configuration,
        store,
        name,
        tenant,
        key: Some(key),
        recursive: false,
        query,
        quota,
        quota_tracker: Some(&host.storage_quotas),
        db: Some(&host.sessions),
    };
    let (reply, moved_in_place) = match store["kind"].as_str() {
        Some("local") => {
            crate::local_storage::commit_staged(selection, &checkout.meta, &checkout.backend, &opts)
                .await?
        }
        Some("s3") => {
            crate::s3_storage::commit_staged(selection, &checkout.meta, &checkout.backend, &opts)
                .await?
        }
        Some("proxy") => {
            commit_staged_proxy(
                &configuration,
                store,
                name,
                tenant,
                key,
                quota,
                &checkout.meta,
                &checkout.backend,
                &opts,
            )
            .await?
        }
        _ => {
            return Err(Fault::new(
                503,
                "unavailable",
                "storage backend is unavailable",
            ));
        }
    };
    let backend = checkout.commit();
    if !moved_in_place
        && let Some(backend) = backend
    {
        backend.delete_async().await;
    }
    Ok(reply)
}

#[allow(clippy::too_many_arguments)]
async fn commit_staged_proxy(
    configuration: &Value,
    store: &Value,
    name: &str,
    tenant: &str,
    key: &str,
    quota: StorageQuota,
    staged: &scenery_wire::StagedObjectRef,
    backend: &StagedBackend,
    opts: &CommitOptions,
) -> Result<(Reply, bool), Fault> {
    let socket = store["proxy_socket"]
        .as_str()
        .ok_or_else(Fault::forbidden)?;
    let namespace = namespace_binding(&configuration["namespace"]).map_err(Fault::internal)?;
    let encoded_name = utf8_percent_encode(name, PATH_COMPONENT);
    let path = format!(
        "/v1/stores/{encoded_name}/objects/{}",
        utf8_percent_encode(key, PATH_COMPONENT)
    );
    let body: crate::host::Body = match backend {
        StagedBackend::LocalFile { path, .. } => {
            let file = tokio::fs::File::open(path)
                .await
                .map_err(|_| Fault::new(404, "not_found", "staged upload is unavailable"))?;
            let stream = futures_util::StreamExt::map(ReaderStream::new(file), |chunk| {
                chunk.map(Frame::data)
            });
            StreamBody::new(stream).boxed_unsync()
        }
        StagedBackend::S3Object { bucket, object_key } => {
            let stream = futures_util::StreamExt::map(
                bucket.read_raw_stream(object_key).await?,
                |chunk| chunk.map(Frame::data).map_err(io::Error::other),
            );
            StreamBody::new(stream).boxed_unsync()
        }
    };
    let mut builder = Request::builder().method(Method::PUT).uri(path);
    let media_type = opts
        .content_type
        .as_deref()
        .filter(|value| !value.is_empty())
        .or_else(|| (!staged.content_type.is_empty()).then_some(staged.content_type.as_str()))
        .unwrap_or("application/octet-stream");
    builder = builder.header("content-type", media_type);
    builder = builder.header("content-length", staged.size.to_string());
    if let Some(metadata) = &opts.metadata {
        builder = builder.header(
            "x-storage-metadata",
            values::base64url(values::encode(metadata).as_bytes()),
        );
    }
    if let Some(etag) = opts.if_match.as_deref().filter(|v| !v.is_empty()) {
        builder = builder.header("if-match", etag);
    }
    if opts.if_none_match {
        builder = builder.header("if-none-match", "*");
    }
    let mut request = builder.body(body).map_err(Fault::internal)?;
    header(request.headers_mut(), "host", "storage");
    header(
        request.headers_mut(),
        "x-scenery-storage-namespace",
        &namespace,
    );
    header(
        request.headers_mut(),
        "x-scenery-storage-tenant",
        &values::base64url(tenant.as_bytes()),
    );
    if quota.max_tenant_bytes > 0 {
        header(
            request.headers_mut(),
            "x-scenery-storage-max-tenant-bytes",
            &quota.max_tenant_bytes.to_string(),
        );
    }
    if quota.max_tenant_objects > 0 {
        header(
            request.headers_mut(),
            "x-scenery-storage-max-tenant-objects",
            &quota.max_tenant_objects.to_string(),
        );
    }
    let stream = UnixStream::connect(socket).await.map_err(Fault::internal)?;
    let (mut sender, connection) = hyper::client::conn::http1::handshake(TokioIo::new(stream))
        .await
        .map_err(Fault::internal)?;
    tokio::spawn(connection);
    let (parts, body) = sender
        .send_request(request)
        .await
        .map_err(Fault::internal)?
        .into_parts();
    if !parts.status.is_success() {
        let fault = decode_proxy_error(&parts.headers, parts.status, body).await;
        return Err(fault);
    }
    let reply = Response::from_parts(parts, body.map_err(io::Error::other).boxed_unsync());
    Ok((reply, false))
}

async fn decode_proxy_error(
    headers: &hyper::HeaderMap,
    status: StatusCode,
    body: Incoming,
) -> Fault {
    let parsed: Option<Value> = headers
        .get("x-storage-error")
        .and_then(|v| v.to_str().ok())
        .and_then(|raw| URL_SAFE_NO_PAD.decode(raw.trim()).ok())
        .and_then(|bytes| serde_json::from_slice(&bytes).ok());
    let envelope = match parsed {
        Some(v) => Some(v),
        None => http_body_util::Limited::new(body, 16 << 10)
            .collect()
            .await
            .ok()
            .and_then(|c| serde_json::from_slice(&c.to_bytes()).ok()),
    };
    if let Some(env) = envelope {
        let code = env["code"].as_str().unwrap_or_default();
        let details = env.get("details").cloned().unwrap_or(Value::Null);
        let mut fault = match code {
            "storage_quota_exceeded" => Fault::new(
                413,
                "storage_quota_exceeded",
                "tenant storage quota exceeded",
            ),
            "failed_precondition" | "already_exists" => {
                Fault::new(412, "failed_precondition", "storage precondition failed")
            }
            "not_found" => Fault::new(404, "not_found", "storage object is unavailable"),
            "permission_denied" => Fault::forbidden(),
            "tenant_required" => Fault::new(403, "tenant_required", "storage requires a tenant"),
            "invalid_argument" => Fault::invalid(),
            "capability_unavailable" => Fault::new(503, "unavailable", "storage backend is unavailable"),
            _ => Fault::new(
                status.as_u16(),
                "storage_error",
                "storage proxy rejected commit",
            ),
        };
        if !details.is_null() {
            fault = fault.with_details(details);
        }
        return fault;
    }
    Fault::new(
        status.as_u16(),
        "storage_error",
        "storage proxy rejected commit",
    )
}

async fn serve_store(
    host: &Host,
    request: Request<Incoming>,
    scope: &Scope,
    name: &str,
    action: &str,
    query: &std::collections::BTreeMap<String, Vec<String>>,
) -> Result<Reply, Fault> {
    let one = |key: &str| {
        query
            .get(key)
            .filter(|values| values.len() == 1)
            .map(|values| values[0].as_str())
    };
    let recursive = match query.get("recursive") {
        None => false,
        Some(values) if values.len() == 1 && matches!(values[0].as_str(), "1" | "true") => true,
        Some(_) => return Err(Fault::invalid()),
    };
    if recursive && action != "delete" {
        return Err(Fault::invalid());
    }
    let key = if action == "list" {
        None
    } else if recursive {
        if query.contains_key("key") {
            Some(one("key").ok_or_else(Fault::invalid)?)
        } else {
            Some("")
        }
    } else {
        Some(
            one("key")
                .filter(|value| !value.is_empty())
                .ok_or_else(Fault::invalid)?,
        )
    };
    let configuration = config().map_err(Fault::internal)?;
    let store = configuration["stores"]
        .get(name)
        .ok_or_else(Fault::forbidden)?;
    let explicit_tenant = strict_tenant_param(request.uri().query())?;
    let tenant = resolve_tenant(store, explicit_tenant.as_deref(), scope.call.principal.as_ref())?;
    let quota =
        resolve_validated_quota(store, host.bundle.host.storage_quotas.get(name).copied())?;
    let selection = crate::local_storage::Selection {
        config: &configuration,
        store,
        name,
        tenant,
        key,
        recursive,
        query,
        quota,
        quota_tracker: Some(&host.storage_quotas),
        db: Some(&host.sessions),
    };
    if store["kind"] == "local" {
        return crate::local_storage::serve(request, selection).await;
    }
    if store["kind"] == "s3" {
        return crate::s3_storage::serve(request, selection).await;
    }
    if store["kind"] != "proxy" {
        return Err(Fault::new(
            503,
            "unavailable",
            "storage backend is unavailable",
        ));
    }
    let socket = store["proxy_socket"]
        .as_str()
        .ok_or_else(Fault::forbidden)?;
    let namespace = namespace_binding(&configuration["namespace"]).map_err(Fault::internal)?;
    let name = utf8_percent_encode(name, PATH_COMPONENT);
    let mut path = format!("/v1/stores/{name}");
    if let Some(key) = key.filter(|key| !key.is_empty()) {
        path.push_str(&format!(
            "/objects/{}",
            utf8_percent_encode(key, PATH_COMPONENT)
        ));
    }
    let options = proxy_query_options(query);
    if !options.is_empty() {
        path.push('?');
        path.push_str(&options);
    }
    let (mut parts, incoming) = request.into_parts();
    parts.uri = path.parse().map_err(Fault::internal)?;
    parts.headers.remove("authorization");
    parts.headers.remove("x-worker-scope");
    parts.headers.remove("x-scenery-storage-max-tenant-bytes");
    parts.headers.remove("x-scenery-storage-max-tenant-objects");
    header(&mut parts.headers, "host", "storage");
    header(
        &mut parts.headers,
        "x-scenery-storage-namespace",
        &namespace,
    );
    header(
        &mut parts.headers,
        "x-scenery-storage-tenant",
        &values::base64url(tenant.as_bytes()),
    );
    if quota.max_tenant_bytes > 0 {
        header(
            &mut parts.headers,
            "x-scenery-storage-max-tenant-bytes",
            &quota.max_tenant_bytes.to_string(),
        );
    }
    if quota.max_tenant_objects > 0 {
        header(
            &mut parts.headers,
            "x-scenery-storage-max-tenant-objects",
            &quota.max_tenant_objects.to_string(),
        );
    }
    let stream = UnixStream::connect(socket).await.map_err(Fault::internal)?;
    let (mut sender, connection) = hyper::client::conn::http1::handshake(TokioIo::new(stream))
        .await
        .map_err(Fault::internal)?;
    tokio::spawn(connection);
    let (parts, body) = sender
        .send_request(Request::from_parts(parts, incoming))
        .await
        .map_err(Fault::internal)?
        .into_parts();
    Ok(Response::from_parts(
        parts,
        body.map_err(io::Error::other).boxed_unsync(),
    ))
}

/// Streams an authorized storage object directly from local or S3 storage to
/// the HTTP client (zero-copy pass-through), supporting conditional GET
/// (`If-None-Match` -> `304 Not Modified`) and RFC 9110 byte ranges
/// (`Range` / `If-Range` -> `206 Partial Content` / `416 Range Not Satisfiable`).
pub(crate) enum DirectReadPlan {
    NotModified,
    RangeNotSatisfiable { total_size: u64 },
    Full { total_size: u64 },
    Partial { start: u64, end: u64, total_size: u64 },
}

pub(crate) struct DirectObjectRead {
    pub meta: serde_json::Value,
    pub plan: DirectReadPlan,
    pub body: Option<crate::host::Body>,
}

const DIRECT_READ_LIMIT_ERROR: &str = "response stream exceeds body limit";

pub(crate) fn evaluate_direct_read(
    meta: &serde_json::Value,
    max_bytes: u64,
    request_headers: &hyper::HeaderMap,
) -> Result<DirectReadPlan, Fault> {
    let size = meta["size_bytes"].as_u64().unwrap_or(0);
    let etag = meta["etag"].as_str().unwrap_or_default();
    if max_bytes > 0 && size > max_bytes {
        return Err(Fault::internal(DIRECT_READ_LIMIT_ERROR));
    }
    if let Some(if_none_match) = request_headers
        .get("if-none-match")
        .and_then(|v| v.to_str().ok())
        && etag_matches(if_none_match, etag)
    {
        return Ok(DirectReadPlan::NotModified);
    }
    let range_request = request_headers
        .get("range")
        .and_then(|v| v.to_str().ok())
        .filter(|_| {
            request_headers
                .get("if-range")
                .and_then(|v| v.to_str().ok())
                .is_none_or(|cond| !etag.is_empty() && etag_matches(cond, etag))
        });
    if let Some(raw_range) = range_request {
        match parse_byte_range(raw_range, size) {
            Some((start, end)) => Ok(DirectReadPlan::Partial {
                start,
                end,
                total_size: size,
            }),
            None => Ok(DirectReadPlan::RangeNotSatisfiable { total_size: size }),
        }
    } else {
        Ok(DirectReadPlan::Full { total_size: size })
    }
}

/// Resolves the HTTP `Content-Type` for a direct `ObjectStream` response
/// strictly within the route's declared contract media types so untrusted
/// stored object MIME types (e.g., `text/html`) cannot bypass the contract.
fn resolve_direct_content_type<'a>(
    plan: &'a crate::plan::ResponsePlan,
    request_headers: &hyper::HeaderMap,
    object_ref: &'a scenery_wire::ObjectRef,
    meta: &'a serde_json::Value,
) -> Result<&'a str, Fault> {
    if plan.codec.is_empty() && plan.media.is_empty() {
        return Ok("application/octet-stream");
    }
    let negotiated = crate::http_codec::negotiate_media(request_headers, &plan.media)
        .ok_or_else(crate::http_codec::not_acceptable)?;
    let candidate = object_ref
        .content_type
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .or_else(|| {
            meta["content_type"]
                .as_str()
                .map(str::trim)
                .filter(|s| !s.is_empty())
        });
    let Some(candidate) = candidate else {
        return Ok(if negotiated.contains('*') {
            "application/octet-stream"
        } else {
            negotiated
        });
    };
    let candidate_base = candidate
        .split(';')
        .next()
        .unwrap_or_default()
        .trim()
        .to_ascii_lowercase();
    if plan
        .media
        .iter()
        .any(|declared| declared.trim().eq_ignore_ascii_case(&candidate_base))
    {
        return Ok(candidate);
    }
    let active_content = matches!(
        candidate_base.as_str(),
        "text/html"
            | "application/xhtml+xml"
            | "image/svg+xml"
            | "text/javascript"
            | "application/javascript"
            | "application/x-javascript"
            | "text/xml"
            | "application/xml"
    );
    if !active_content
        && negotiated.contains('*')
        && media_matches_pattern(&candidate_base, negotiated)
    {
        return Ok(candidate);
    }
    Ok(if negotiated.contains('*') {
        "application/octet-stream"
    } else {
        negotiated
    })
}

fn media_matches_pattern(candidate_lower: &str, pattern: &str) -> bool {
    let pattern = pattern
        .split(';')
        .next()
        .unwrap_or_default()
        .trim()
        .to_ascii_lowercase();
    if pattern == "*/*" {
        return !candidate_lower.is_empty() && candidate_lower.contains('/');
    }
    if let Some(prefix) = pattern.strip_suffix("/*") {
        return candidate_lower
            .split_once('/')
            .is_some_and(|(t, sub)| t == prefix && !sub.is_empty());
    }
    candidate_lower == pattern
}

/// Streams a storage object directly from the Host (local filesystem or S3) to
/// the HTTP client for a worker returning an `ObjectStream`, with native
/// `ETag`/`If-None-Match` (`304`) and RFC 9110 `Range`/`If-Range` (`206`/`416`)
/// handling and full contract response projection.
pub(crate) async fn serve_direct_object(
    service: &Service,
    call: &crate::host::Call,
    object_ref: &scenery_wire::ObjectRef,
    outcome_payload: &serde_json::Value,
    plan: &crate::plan::ResponsePlan,
    request_headers: &hyper::HeaderMap,
) -> Result<Reply, Fault> {
    let store_name = service
        .stores
        .get(object_ref.store.trim())
        .ok_or_else(Fault::forbidden)?;
    if object_ref.key.trim().is_empty() {
        return Err(Fault::invalid());
    }
    let configuration = config().map_err(Fault::internal)?;
    let store = configuration["stores"]
        .get(store_name)
        .ok_or_else(Fault::forbidden)?;
    let tenant = resolve_tenant(
        store,
        object_ref.tenant_id.as_deref(),
        call.principal.as_ref(),
    )?;

    let empty_query = std::collections::BTreeMap::new();
    let selection = crate::local_storage::Selection {
        config: &configuration,
        store,
        name: store_name,
        tenant,
        key: Some(&object_ref.key),
        recursive: false,
        query: &empty_query,
        quota: StorageQuota::default(),
        quota_tracker: None,
        db: None,
    };
    let read = match store["kind"].as_str() {
        Some("local") => {
            crate::local_storage::read_direct(selection, plan.options.max_bytes, request_headers)
                .await?
        }
        Some("s3") => {
            crate::s3_storage::read_direct(selection, plan.options.max_bytes, request_headers)
                .await?
        }
        _ => {
            return Err(Fault::new(
                503,
                "unavailable",
                "direct object streaming requires local or s3 storage",
            ));
        }
    };
    let content_type = resolve_direct_content_type(plan, request_headers, object_ref, &read.meta)?;
    let etag = read.meta["etag"].as_str().unwrap_or_default();
    let modified_at = read.meta["modified_at"]
        .as_str()
        .and_then(|s| {
            time::OffsetDateTime::parse(s, &time::format_description::well_known::Rfc3339).ok()
        })
        .map(|dt| httpdate::fmt_http_date(std::time::SystemTime::from(dt)));
    let cache_control = object_ref
        .cache_control
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .unwrap_or("private, no-store");

    let mut reply = match read.plan {
        DirectReadPlan::NotModified => crate::host::empty(hyper::StatusCode::NOT_MODIFIED),
        DirectReadPlan::RangeNotSatisfiable { total_size } => {
            let mut r = crate::host::empty(hyper::StatusCode::RANGE_NOT_SATISFIABLE);
            header(
                r.headers_mut(),
                "content-range",
                &format!("bytes */{total_size}"),
            );
            r
        }
        DirectReadPlan::Partial {
            start,
            end,
            total_size,
        } => {
            let mut r = crate::host::empty(hyper::StatusCode::PARTIAL_CONTENT);
            header(r.headers_mut(), "content-type", content_type);
            header(
                r.headers_mut(),
                "content-range",
                &format!("bytes {start}-{end}/{total_size}"),
            );
            header(
                r.headers_mut(),
                "content-length",
                &(end - start + 1).to_string(),
            );
            if let Some(body) = read.body {
                *r.body_mut() = body;
            }
            r
        }
        DirectReadPlan::Full { total_size } => {
            let status = hyper::StatusCode::from_u16(plan.status).unwrap_or(hyper::StatusCode::OK);
            let mut r = crate::host::empty(status);
            header(r.headers_mut(), "content-type", content_type);
            header(r.headers_mut(), "content-length", &total_size.to_string());
            if let Some(body) = read.body {
                *r.body_mut() = body;
            }
            r
        }
    };

    crate::http_codec::apply_response_headers_and_cookies(&mut reply, plan, outcome_payload)?;
    if !reply.headers().contains_key("cache-control") {
        header(reply.headers_mut(), "cache-control", cache_control);
    }
    header(reply.headers_mut(), "accept-ranges", "bytes");
    if !etag.is_empty() {
        header(reply.headers_mut(), "etag", etag);
    }
    if let Some(ref lm) = modified_at {
        header(reply.headers_mut(), "last-modified", lm);
    }
    if !reply.headers().contains_key("content-disposition")
        && let Some(disp) = object_ref
            .content_disposition
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
    {
        header(reply.headers_mut(), "content-disposition", disp);
    }
    Ok(reply)
}

/// Reads the full bytes of a worker-returned `ObjectStream` reference for
/// non-HTTP protocols such as MCP, enforcing store binding, tenant ownership,
/// and a hard byte ceiling.
pub(crate) async fn read_direct_object_bytes(
    service: &Service,
    call: &crate::host::Call,
    object_ref: &scenery_wire::ObjectRef,
    max_bytes: usize,
) -> Result<bytes::Bytes, Fault> {
    let configuration = config().map_err(Fault::internal)?;
    read_direct_object_bytes_with_config(&configuration, service, call, object_ref, max_bytes).await
}

pub(crate) async fn read_direct_object_bytes_with_config(
    configuration: &serde_json::Value,
    service: &Service,
    call: &crate::host::Call,
    object_ref: &scenery_wire::ObjectRef,
    max_bytes: usize,
) -> Result<bytes::Bytes, Fault> {
    let store_name = service
        .stores
        .get(object_ref.store.trim())
        .ok_or_else(Fault::forbidden)?;
    if object_ref.key.trim().is_empty() {
        return Err(Fault::invalid());
    }
    let store = configuration["stores"]
        .get(store_name)
        .ok_or_else(Fault::forbidden)?;
    let tenant = resolve_tenant(
        store,
        object_ref.tenant_id.as_deref(),
        call.principal.as_ref(),
    )?;

    let empty_query = std::collections::BTreeMap::new();
    let empty_headers = hyper::HeaderMap::new();
    let selection = crate::local_storage::Selection {
        config: configuration,
        store,
        name: store_name,
        tenant,
        key: Some(&object_ref.key),
        recursive: false,
        query: &empty_query,
        quota: StorageQuota::default(),
        quota_tracker: None,
        db: None,
    };
    let read_result = match store["kind"].as_str() {
        Some("local") => {
            crate::local_storage::read_direct(selection, max_bytes as u64, &empty_headers).await
        }
        Some("s3") => {
            crate::s3_storage::read_direct(selection, max_bytes as u64, &empty_headers).await
        }
        _ => {
            return Err(Fault::new(
                503,
                "unavailable",
                "direct object streaming requires local or s3 storage",
            ));
        }
    };
    let read = match read_result {
        Ok(read) => read,
        Err(fault) if fault.cause.as_deref() == Some(DIRECT_READ_LIMIT_ERROR) => {
            return Err(Fault::new(
                429,
                "resource_exhausted",
                "tool result exceeds configured limit",
            ));
        }
        Err(fault) => return Err(fault),
    };
    let Some(body) = read.body else {
        return Ok(bytes::Bytes::new());
    };
    let collected = http_body_util::Limited::new(body, max_bytes)
        .collect()
        .await
        .map_err(|err| {
            if err.downcast_ref::<http_body_util::LengthLimitError>().is_some() {
                Fault::new(
                    429,
                    "resource_exhausted",
                    "tool result exceeds configured limit",
                )
            } else {
                Fault::internal(err)
            }
        })?;
    Ok(collected.to_bytes())
}

pub(crate) fn etag_matches(header_value: &str, etag: &str) -> bool {
    if etag.is_empty() {
        return false;
    }
    let want = etag.trim().strip_prefix("W/").unwrap_or(etag.trim());
    for candidate in header_value.split(',') {
        let trimmed = candidate.trim();
        if trimmed == "*" || trimmed.strip_prefix("W/").unwrap_or(trimmed) == want {
            return true;
        }
    }
    false
}

pub(crate) fn parse_byte_range(value: &str, length: u64) -> Option<(u64, u64)> {
    if length == 0 {
        return None;
    }
    let spec = value.trim().strip_prefix("bytes=")?;
    if spec.contains(',') {
        return None;
    }
    let (start, end) = spec.split_once('-')?;
    let (start, end) = (start.trim(), end.trim());
    if start.is_empty() {
        let suffix: u64 = end.parse().ok()?;
        if suffix == 0 {
            return None;
        }
        let take = suffix.min(length);
        return Some((length - take, length - 1));
    }
    let start: u64 = start.parse().ok()?;
    if start >= length {
        return None;
    }
    let end = if end.is_empty() {
        length - 1
    } else {
        end.parse::<u64>().ok()?.min(length - 1)
    };
    (start <= end).then_some((start, end))
}

pub(crate) fn failure(host: &Host, fault: Fault) -> Reply {
    let (code, diagnostic) = match fault.code {
        "system.internal" => ("internal", "SCN9000"),
        "transport.invalid_request" => ("invalid_argument", "SCN8001"),
        "permission_denied" => ("permission_denied", "SCN8005"),
        "tenant_required" => ("tenant_required", "SCN8005"),
        "storage_quota_exceeded" => ("storage_quota_exceeded", "SCN8014"),
        "unavailable" => ("capability_unavailable", "SCN8004"),
        "deadline_exceeded" => ("canceled", "SCN8003"),
        code => (code, "SCN8003"),
    };
    let envelope = fault.envelope();
    let mut failure = json!({
        "code": code,
        "diagnostic": diagnostic,
        "message": envelope["message"],
    });
    if let Some(meta) = envelope.get("meta")
        && !meta.is_null()
    {
        failure["details"] = meta.clone();
    }
    let original = fault.reply(host, None);
    if let Some(token) = original
        .headers()
        .get("x-report-token")
        .and_then(|token| token.to_str().ok())
    {
        failure["report_token"] = json!(token);
    }
    let mut reply = json_reply(original.status(), &failure);
    header(
        reply.headers_mut(),
        "x-storage-error",
        &values::base64url(values::encode(&failure).as_bytes()),
    );
    header(reply.headers_mut(), "cache-control", "no-store");
    reply
}

fn config() -> Result<serde_json::Value> {
    load(&|name: &str| std::env::var_os(name))?.context("storage is not configured")
}

/// Reads `SCENERY_STORAGE_CONFIG`, inline JSON or a file path, and resolves
/// its `{"$env": "NAME"}` references.
fn load(lookup: Lookup) -> Result<Option<serde_json::Value>> {
    let Some(config) = lookup(STORAGE_CONFIG)
        .and_then(|value| value.into_string().ok())
        .filter(|value| !value.trim().is_empty())
    else {
        return Ok(None);
    };
    let data = if config.trim_start().starts_with('{') {
        ensure!(
            config.len() <= 4 << 20,
            "{STORAGE_CONFIG} exceeds 4 MiB"
        );
        config.into_bytes()
    } else {
        crate::config::read_file_limited(&PathBuf::from(&config))
            .with_context(|| format!("read {STORAGE_CONFIG} file {config}"))?
    };
    let mut value = values::parse(&data).with_context(|| format!("parse {STORAGE_CONFIG}"))?;
    ensure!(
        value["kind"] == "scenery.storage.runtime",
        "invalid storage runtime configuration"
    );
    crate::config::resolve_env(&mut value, lookup)
        .with_context(|| format!("resolve {STORAGE_CONFIG}"))?;
    Ok(Some(value))
}

/// Checks a production host's storage configuration once at startup, so a
/// missing secret, malformed bucket, or per-tenant quota on an unscoped store
/// stops the host before it serves.
pub(crate) fn validate(lookup: Lookup) -> Result<()> {
    validate_with_plan(lookup, &std::collections::BTreeMap::new())
}

pub(crate) fn validate_with_plan(
    lookup: Lookup,
    plan_quotas: &std::collections::BTreeMap<String, StorageQuota>,
) -> Result<()> {
    let Some(config) = load(lookup)? else {
        return Ok(());
    };
    let stores = config["stores"]
        .as_object()
        .context("storage configuration has no stores")?;
    for (name, store) in stores {
        match store["kind"].as_str() {
            Some("s3") => {
                crate::s3_storage::Bucket::from_config(store, lookup)
                    .with_context(|| format!("storage store {name}"))?;
            }
            Some("local" | "proxy") => {}
            _ => anyhow::bail!("storage store {name} has an unsupported kind"),
        }
        let quota = resolve_quota(store, plan_quotas.get(name).copied());
        ensure!(
            !quota.is_enabled() || store["tenant_scoped"] == true,
            "storage store {name} defines per-tenant quotas but is not tenant_scoped"
        );
    }
    Ok(())
}

const STORAGE_CONFIG: &str = "SCENERY_STORAGE_CONFIG";

fn namespace_binding(namespace: &serde_json::Value) -> Result<String> {
    // The existing storage service signs the Go struct's field order.
    use serde::{Deserialize, Serialize};
    #[derive(Deserialize, Serialize)]
    struct Namespace {
        root: String,
        binding: Binding,
        incarnation: String,
    }
    #[derive(Deserialize, Serialize)]
    struct Binding {
        app_id: String,
        app_root: String,
        worktree_key: String,
        user_id: u32,
        managed: bool,
    }
    let namespace: Namespace = serde_json::from_value(namespace.clone())?;
    let payload = serde_json::to_vec(&namespace)?;
    Ok(hex(&Sha256::digest(payload)))
}

fn strict_query_decode(raw: &str) -> Result<String, Fault> {
    let bytes = raw.as_bytes();
    let mut out = Vec::with_capacity(bytes.len());
    let mut index = 0;
    while index < bytes.len() {
        match bytes[index] {
            b'+' => {
                out.push(b' ');
                index += 1;
            }
            b'%' => {
                if index + 2 >= bytes.len() {
                    return Err(Fault::invalid());
                }
                let hi = (bytes[index + 1] as char)
                    .to_digit(16)
                    .ok_or_else(Fault::invalid)?;
                let lo = (bytes[index + 2] as char)
                    .to_digit(16)
                    .ok_or_else(Fault::invalid)?;
                out.push(((hi << 4) | lo) as u8);
                index += 3;
            }
            byte => {
                out.push(byte);
                index += 1;
            }
        }
    }
    String::from_utf8(out).map_err(|_| Fault::invalid())
}

fn strict_tenant_param(raw_query: Option<&str>) -> Result<Option<String>, Fault> {
    let Some(raw_query) = raw_query else {
        return Ok(None);
    };
    let mut found: Option<String> = None;
    for part in raw_query.split('&').filter(|part| !part.is_empty()) {
        let (raw_key, raw_value) = part.split_once('=').unwrap_or((part, ""));
        if strict_query_decode(raw_key)? != "tenant" {
            continue;
        }
        if found.is_some() {
            return Err(Fault::invalid());
        }
        let decoded = strict_query_decode(raw_value)?;
        if decoded.is_empty()
            || decoded.len() > 256
            || decoded.chars().any(char::is_control)
            || decoded.trim() != decoded
        {
            return Err(Fault::invalid());
        }
        found = Some(decoded);
    }
    Ok(found)
}

fn resolve_tenant<'a>(
    store: &serde_json::Value,
    explicit_tenant: Option<&'a str>,
    principal: Option<&'a crate::auth::Claims>,
) -> Result<&'a str, Fault> {
    if store["tenant_scoped"] == true {
        explicit_tenant
            .or_else(|| {
                principal
                    .map(|claims| claims.tenant.as_str())
                    .filter(|tenant| !tenant.is_empty())
            })
            .ok_or_else(|| Fault::new(403, "tenant_required", "storage requires a tenant"))
    } else if explicit_tenant.is_some() {
        Err(Fault::invalid())
    } else {
        Ok("")
    }
}

fn proxy_query_options(query: &std::collections::BTreeMap<String, Vec<String>>) -> String {
    url::form_urlencoded::Serializer::new(String::new())
        .extend_pairs(
            query
                .iter()
                .filter(|(key, _)| !matches!(key.as_str(), "store" | "key" | "tenant"))
                .flat_map(|(key, values)| {
                    values.iter().map(move |value| {
                        if key == "recursive" && value == "true" {
                            (key.as_str(), "1")
                        } else {
                            (key.as_str(), value.as_str())
                        }
                    })
                }),
        )
        .finish()
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::auth::Claims;

    fn claims(tenant: &str) -> Claims {
        Claims {
            tenant: tenant.into(),
            ..Claims::default()
        }
    }

    #[test]
    fn resolve_tenant_supports_explicit_override_principal_fallback_and_unscoped_rejection() {
        let scoped = json!({"tenant_scoped": true});
        let unscoped = json!({"tenant_scoped": false});
        let principal = claims("tenant-a");

        // Schedule / public route without principal uses explicit tenant.
        let explicit = strict_tenant_param(Some("store=app&key=a&tenant=shared-weather"))
            .ok()
            .flatten();
        assert_eq!(
            resolve_tenant(&scoped, explicit.as_deref(), None).ok(),
            Some("shared-weather")
        );
        // Authenticated route can override to an explicit shared partition.
        assert_eq!(
            resolve_tenant(&scoped, explicit.as_deref(), Some(&principal)).ok(),
            Some("shared-weather")
        );
        // Omitting tenant falls back to principal tenant.
        let no_tenant = strict_tenant_param(Some("store=app&key=a")).ok().flatten();
        assert_eq!(
            resolve_tenant(&scoped, no_tenant.as_deref(), Some(&principal)).ok(),
            Some("tenant-a")
        );
        // Missing both fails with tenant_required (403).
        let missing = match resolve_tenant(&scoped, no_tenant.as_deref(), None) {
            Err(fault) => fault,
            Ok(tenant) => panic!("expected tenant_required, got {tenant}"),
        };
        assert_eq!(missing.status, 403);
        assert_eq!(missing.code, "tenant_required");
        // Explicit tenant on unscoped store fails with invalid_request (400).
        let forbidden = match resolve_tenant(&unscoped, explicit.as_deref(), Some(&principal)) {
            Err(fault) => fault,
            Ok(tenant) => panic!("expected invalid_request, got {tenant}"),
        };
        assert_eq!(forbidden.status, 400);
        // Empty, duplicate, padded, oversized, control-char, or invalid UTF-8 tenant fails with 400.
        let padded_over_256 = format!("store=app&tenant={}team", "%20".repeat(253));
        for bad in [
            "store=app&tenant=",
            "store=app&tenant=a&tenant=b",
            "store=app&tenant=a%00b",
            "store=app&tenant=%09team",
            "store=app&tenant=team%0A",
            "store=app&tenant=+team",
            "store=app&tenant=team%20",
            "store=app&tenant=team%FF",
            "store=app&tenant=team%ZZ",
            padded_over_256.as_str(),
        ] {
            let fault = match strict_tenant_param(Some(bad)) {
                Err(fault) => fault,
                Ok(tenant) => panic!("expected invalid_request for {bad}, got {tenant:?}"),
            };
            assert_eq!(fault.status, 400, "bad query {bad}");
        }
        // Valid percent-encoded UTF-8 tenant (e.g. slash or replacement char) is accepted verbatim.
        assert_eq!(
            strict_tenant_param(Some("store=app&tenant=tenant%2Fa"))
                .ok()
                .flatten()
                .as_deref(),
            Some("tenant/a")
        );
        assert_eq!(
            strict_tenant_param(Some("store=app&tenant=team%EF%BF%BD"))
                .ok()
                .flatten()
                .as_deref(),
            Some("team\u{FFFD}")
        );
        // Proxy forwarding strips store, key, and tenant while keeping list/delete options.
        let proxy_query = values::query_pairs(Some("store=app&key=old/&tenant=shared-weather&recursive=true"));
        assert_eq!(proxy_query_options(&proxy_query), "recursive=1");
    }

    #[test]
    fn direct_object_etag_and_byte_ranges() {
        assert!(etag_matches("*", "\"abc\""));
        assert!(etag_matches("W/\"abc\"", "\"abc\""));
        assert!(etag_matches("\"other\", \"abc\"", "\"abc\""));
        assert!(!etag_matches("\"other\"", "\"abc\""));
        assert!(!etag_matches("*", ""));

        assert_eq!(parse_byte_range("bytes=0-9", 100), Some((0, 9)));
        assert_eq!(parse_byte_range("bytes=50-", 100), Some((50, 99)));
        assert_eq!(parse_byte_range("bytes=-10", 100), Some((90, 99)));
        assert_eq!(parse_byte_range("bytes=0-999", 100), Some((0, 99)));
        assert_eq!(parse_byte_range("bytes=100-", 100), None);
        assert_eq!(parse_byte_range("bytes=-0", 100), None);
        assert_eq!(parse_byte_range("bytes=0-1,2-3", 100), None);
    }

    #[test]
    fn direct_object_content_type_enforces_contract_media_types() {
        let headers = hyper::HeaderMap::new();
        let html_meta = serde_json::json!({"content_type": "text/html"});
        let png_meta = serde_json::json!({"content_type": "image/png"});
        let empty_ref = scenery_wire::ObjectRef {
            store: "files".into(),
            key: "a".into(),
            tenant_id: None,
            cache_control: None,
            content_disposition: None,
            content_type: None,
        };
        let octet_plan: crate::plan::ResponsePlan = serde_json::from_value(serde_json::json!({
            "Status": 200, "Codec": "bytes", "Stream": true, "Events": false,
            "Media": ["application/octet-stream"],
            "Body": {"Path": [], "Optional": false, "DefaultEmpty": false}, "Headers": [], "Cookies": [],
            "Options": {"MaxBytes": 0, "CompressionAlgorithms": [], "CompressionThreshold": 0}
        }))
        .unwrap();
        assert_eq!(
            resolve_direct_content_type(&octet_plan, &headers, &empty_ref, &html_meta)
                .ok()
                .unwrap(),
            "application/octet-stream"
        );

        let image_wildcard: crate::plan::ResponsePlan = serde_json::from_value(serde_json::json!({
            "Status": 200, "Codec": "bytes", "Stream": true, "Events": false,
            "Media": ["image/*"],
            "Body": {"Path": [], "Optional": false, "DefaultEmpty": false}, "Headers": [], "Cookies": [],
            "Options": {"MaxBytes": 0, "CompressionAlgorithms": [], "CompressionThreshold": 0}
        }))
        .unwrap();
        assert_eq!(
            resolve_direct_content_type(&image_wildcard, &headers, &empty_ref, &png_meta)
                .ok()
                .unwrap(),
            "image/png"
        );
        let svg_meta = serde_json::json!({"content_type": "image/svg+xml"});
        assert_eq!(
            resolve_direct_content_type(&image_wildcard, &headers, &empty_ref, &svg_meta)
                .ok()
                .unwrap(),
            "application/octet-stream"
        );
    }

    #[test]
    fn quota_tracker_and_failure_preserve_structured_quota_exceeded_details() {
        let quota = StorageQuota {
            max_tenant_bytes: 100,
            max_tenant_objects: 2,
        };
        let u1 = QuotaTracker::check_write("files", "tenant-a", quota, TenantUsage::default(), None, 60)
            .ok()
            .unwrap();
        assert_eq!(u1, TenantUsage { bytes: 60, objects: 1 });
        // Overwrite replaces 60 bytes with 90 bytes (+30 delta, 0 object delta).
        let u2 = QuotaTracker::check_write("files", "tenant-a", quota, u1, Some(60), 90)
            .ok()
            .unwrap();
        assert_eq!(u2, TenantUsage { bytes: 90, objects: 1 });
        // Exceeding bytes quota returns 413 storage_quota_exceeded with meta details.
        let err = QuotaTracker::check_write("files", "tenant-a", quota, u2, None, 20)
            .err()
            .unwrap();
        assert_eq!(err.status, StatusCode::PAYLOAD_TOO_LARGE);
        assert_eq!(err.code, "storage_quota_exceeded");
        let env = err.envelope();
        assert_eq!(env["meta"]["store"], "files");
        assert_eq!(env["meta"]["tenant_id"], "tenant-a");
        assert_eq!(env["meta"]["resource"], "bytes");
        assert_eq!(env["meta"]["quota"], "bytes");
        assert_eq!(env["meta"]["limit"], 100);
        assert_eq!(env["meta"]["current"], 90);
        assert_eq!(env["meta"]["requested"], 110);
        assert_eq!(env["meta"]["projected"], 110);

        // Exceeding objects quota returns 413 storage_quota_exceeded with resource = "objects".
        let u3 = QuotaTracker::check_write("files", "tenant-a", quota, u2, None, 5)
            .ok()
            .unwrap();
        assert_eq!(u3, TenantUsage { bytes: 95, objects: 2 });
        let err = QuotaTracker::check_write("files", "tenant-a", quota, u3, None, 0)
            .err()
            .unwrap();
        assert_eq!(err.status, StatusCode::PAYLOAD_TOO_LARGE);
        assert_eq!(err.code, "storage_quota_exceeded");
        assert_eq!(err.envelope()["meta"]["resource"], "objects");
        assert_eq!(err.envelope()["meta"]["quota"], "objects");
        assert_eq!(err.envelope()["meta"]["requested"], 3);

        // resolve_quota prefers runtime config override and falls back to declarative HostPlan quota.
        let plan_quota = StorageQuota {
            max_tenant_bytes: 500,
            max_tenant_objects: 10,
        };
        assert_eq!(resolve_quota(&json!({}), Some(plan_quota)), plan_quota);
        assert_eq!(
            resolve_quota(&json!({"max_tenant_bytes": 250}), Some(plan_quota)),
            StorageQuota {
                max_tenant_bytes: 250,
                max_tenant_objects: 10,
            }
        );
    }

    #[test]
    fn validate_rejects_tenant_quotas_on_non_tenant_scoped_stores() {
        let unscoped_runtime = json!({
            "kind": "scenery.storage.runtime",
            "stores": {
                "app": {
                    "kind": "local",
                    "root": "/tmp/scenery-test",
                    "tenant_scoped": false,
                    "max_tenant_bytes": 1024
                }
            }
        });
        let raw = unscoped_runtime.to_string();
        let lookup = |name: &str| (name == STORAGE_CONFIG).then(|| std::ffi::OsString::from(&raw));
        let err = validate(&lookup).unwrap_err();
        assert!(
            err.to_string().contains("not tenant_scoped"),
            "unexpected error: {err}"
        );

        // Plan-level quota against an unscoped store must also be rejected.
        let unscoped_no_inline = json!({
            "kind": "scenery.storage.runtime",
            "stores": {
                "app": {
                    "kind": "local",
                    "root": "/tmp/scenery-test",
                    "tenant_scoped": false
                }
            }
        })
        .to_string();
        let lookup2 = |name: &str| {
            (name == STORAGE_CONFIG).then(|| std::ffi::OsString::from(&unscoped_no_inline))
        };
        let mut plan_quotas = std::collections::BTreeMap::new();
        plan_quotas.insert(
            "app".to_owned(),
            StorageQuota {
                max_tenant_bytes: 0,
                max_tenant_objects: 5,
            },
        );
        let err = validate_with_plan(&lookup2, &plan_quotas).unwrap_err();
        assert!(
            err.to_string().contains("not tenant_scoped"),
            "unexpected plan quota error: {err}"
        );

        // Runtime helper resolve_validated_quota also fails closed on unscoped stores.
        let fault = resolve_validated_quota(
            &json!({"tenant_scoped": false, "max_tenant_objects": 2}),
            None,
        )
        .err()
        .unwrap();
        assert_eq!(fault.status, StatusCode::INTERNAL_SERVER_ERROR);

        // Tenant-scoped store with quotas passes cleanly.
        let scoped = json!({"tenant_scoped": true, "max_tenant_bytes": 1024});
        assert_eq!(
            resolve_validated_quota(&scoped, None).ok().unwrap().max_tenant_bytes,
            1024
        );
    }

    #[test]
    fn staging_budget_enforces_concurrency_and_bytes_and_releases_on_drop() {
        let budget = StagingBudget::with_limits(2, 4096);
        let mut p1 = budget.try_acquire(2048).ok().unwrap();
        let p2 = budget.try_acquire(2048).ok().unwrap();
        // Concurrency exhausted (2/2).
        let err = budget.try_acquire(0).err().unwrap();
        assert_eq!(err.status, StatusCode::SERVICE_UNAVAILABLE);
        assert_eq!(err.code, "transport.overloaded");
        // Byte budget exhausted (4096/4096).
        let err = p1.try_grow_to(3072).err().unwrap();
        assert_eq!(err.status, StatusCode::SERVICE_UNAVAILABLE);
        assert_eq!(err.code, "transport.overloaded");
        // Dropping p2 frees both a concurrency slot and 2048 bytes.
        drop(p2);
        assert!(p1.try_grow_to(3072).is_ok());
        let p3 = budget.try_acquire(1024).ok().unwrap();
        assert!(budget.try_acquire(1024).is_err());
        drop(p3);
        drop(p1);
        assert!(budget.try_acquire(4096).is_ok());
    }

    #[tokio::test]
    async fn staged_commit_checkout_raii_guard_and_scope_binding() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("staged-guard.tmp");
        std::fs::write(&path, b"hello").unwrap();

        let uploads = StagedUploads::default();
        let budget = StagingBudget::with_limits(1, 4096);
        let permit = budget.try_acquire(1024).ok().unwrap();
        let meta = scenery_wire::StagedObjectRef {
            staging_id: "0123456789abcdef0123456789abcdef".into(),
            store: Some("files".into()),
            tenant_id: Some("tenant-a".into()),
            size: 5,
            sha256: "abc".into(),
            content_type: "application/octet-stream".into(),
            filename: None,
        };
        let guard = uploads.register(
            None,
            "svc/a".into(),
            meta.clone(),
            StagedBackend::LocalFile {
                path: path.clone(),
                store_root: None,
                generation_id: None,
                staging_name: None,
                lease: None,
            },
            Some(permit),
        );
        // Unbound upload cannot be checked out yet.
        assert_eq!(
            uploads.checkout(&meta.staging_id, "scope-1", "svc/a").err().unwrap().status,
            StatusCode::NOT_FOUND
        );
        // Bind strictly to scope-1; nested child scope-2 is rejected.
        uploads.bind_scope(&meta.staging_id, "scope-1", "svc/a").ok().unwrap();
        assert_eq!(
            uploads.checkout(&meta.staging_id, "scope-2", "svc/a").err().unwrap().status,
            StatusCode::NOT_FOUND
        );
        // Checkout sets in_flight; concurrent checkout returns 409.
        let checkout = uploads.checkout(&meta.staging_id, "scope-1", "svc/a").ok().unwrap();
        assert_eq!(
            uploads.checkout(&meta.staging_id, "scope-1", "svc/a").err().unwrap().status,
            StatusCode::CONFLICT
        );
        // Budget slot is still held while registered.
        assert!(budget.try_acquire(0).is_err());

        // Dropping checkout (simulating capability deadline cancellation) releases in_flight.
        drop(checkout);
        let checkout2 = uploads.checkout(&meta.staging_id, "scope-1", "svc/a").ok().unwrap();

        // If the owning request guard cleans up while checkout2 is in_flight, cleanup is deferred
        // until checkout2 drops without committing, then deletes the file and releases the budget!
        guard.cleanup().await;
        assert!(path.exists(), "file remains readable while checkout is in_flight");
        drop(checkout2);
        assert!(!path.exists(), "deferred cleanup must delete staged file on checkout drop");
        assert!(budget.try_acquire(1024).is_ok(), "staging budget released after cleanup");
    }
}
