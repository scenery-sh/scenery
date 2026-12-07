use std::collections::HashMap;
use std::io;
use std::path::PathBuf;
use std::sync::Arc;

use anyhow::{Context, Result, ensure};
use http_body_util::{BodyExt, StreamBody};
use hyper::body::{Frame, Incoming};
use hyper::{Method, Request, Response, StatusCode};
use hyper_util::rt::TokioIo;
use percent_encoding::{AsciiSet, CONTROLS, utf8_percent_encode};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use tokio::io::AsyncWriteExt;
use tokio::net::UnixStream;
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

/// Serializes quota-checked storage mutations per `(backend, store, tenant)`
/// partition and caches live `(bytes, objects)` usage after initial scan.
#[derive(Clone, Default)]
pub(crate) struct QuotaTracker {
    partitions: Arc<std::sync::Mutex<HashMap<String, Arc<tokio::sync::Mutex<Option<TenantUsage>>>>>>,
}

impl QuotaTracker {
    pub(crate) fn partition_lock(&self, key: &str) -> Arc<tokio::sync::Mutex<Option<TenantUsage>>> {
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
        quota: StorageQuota,
        current: TenantUsage,
        old_size: Option<u64>,
        new_size: u64,
    ) -> Result<TenantUsage, Fault> {
        let next_objects = match old_size {
            Some(_) => current.objects,
            None => current.objects.checked_add(1).ok_or_else(|| {
                quota_exceeded("objects", quota.max_tenant_objects, current.objects, u64::MAX)
            })?,
        };
        let base_bytes = match old_size {
            Some(prev) => current.bytes.saturating_sub(prev),
            None => current.bytes,
        };
        let next_bytes = base_bytes.checked_add(new_size).ok_or_else(|| {
            quota_exceeded("bytes", quota.max_tenant_bytes, current.bytes, u64::MAX)
        })?;
        if quota.max_tenant_objects > 0 && next_objects > quota.max_tenant_objects {
            return Err(quota_exceeded(
                "objects",
                quota.max_tenant_objects,
                current.objects,
                next_objects,
            ));
        }
        if quota.max_tenant_bytes > 0 && next_bytes > quota.max_tenant_bytes {
            return Err(quota_exceeded(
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

pub(crate) fn quota_exceeded(
    dimension: &'static str,
    limit: u64,
    current: u64,
    projected: u64,
) -> Fault {
    Fault::new(
        413,
        "storage_quota_exceeded",
        "tenant storage quota exceeded",
    )
    .with_details(json!({
        "quota": dimension,
        "limit": limit,
        "current": current,
        "projected": projected,
    }))
}

#[derive(Clone)]
pub(crate) enum StagedBackend {
    LocalFile {
        path: PathBuf,
        store_root: Option<PathBuf>,
        generation_id: Option<String>,
        staging_name: Option<String>,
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
                let _ = tokio::fs::remove_file(path).await;
            }
            Self::S3Object { bucket, object_key } => {
                let _ = bucket.delete_raw(object_key).await;
            }
        }
    }

    fn delete_sync_or_spawn(&self) {
        match self {
            Self::LocalFile { path, .. } => {
                let _ = std::fs::remove_file(path);
            }
            Self::S3Object { bucket, object_key } => {
                if let Ok(handle) = tokio::runtime::Handle::try_current() {
                    let bucket = bucket.clone();
                    let object_key = object_key.clone();
                    handle.spawn(async move {
                        let _ = bucket.delete_raw(&object_key).await;
                    });
                }
            }
        }
    }
}

struct StagedEntry {
    invocation_id: String,
    service: String,
    meta: scenery_wire::StagedObjectRef,
    backend: StagedBackend,
}

struct StagedSlot {
    entry: StagedEntry,
    in_flight: bool,
}

/// Host registry of active invocation-scoped staged HTTP uploads awaiting
/// worker authorization and commit or automatic cleanup on request end.
#[derive(Clone, Default)]
pub(crate) struct StagedUploads {
    entries: Arc<std::sync::Mutex<HashMap<String, StagedSlot>>>,
}

impl StagedUploads {
    pub(crate) fn register(
        &self,
        invocation_id: String,
        service: String,
        meta: scenery_wire::StagedObjectRef,
        backend: StagedBackend,
    ) -> StagedUploadGuard {
        let staging_id = meta.staging_id.clone();
        self.entries.lock().expect("staged uploads mutex").insert(
            staging_id.clone(),
            StagedSlot {
                entry: StagedEntry {
                    invocation_id,
                    service,
                    meta: meta.clone(),
                    backend,
                },
                in_flight: false,
            },
        );
        StagedUploadGuard {
            uploads: self.clone(),
            staging_id,
            meta,
        }
    }

    fn checkout(
        &self,
        staging_id: &str,
        invocation_id: &str,
        service: &str,
    ) -> Result<(scenery_wire::StagedObjectRef, StagedBackend), Fault> {
        let mut map = self.entries.lock().expect("staged uploads mutex");
        let Some(slot) = map.get_mut(staging_id) else {
            return Err(Fault::new(
                404,
                "not_found",
                "staged upload is unavailable",
            ));
        };
        if slot.entry.invocation_id != invocation_id || slot.entry.service != service {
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
        Ok((slot.entry.meta.clone(), slot.entry.backend.clone()))
    }

    fn finish_commit(&self, staging_id: &str) -> Option<StagedBackend> {
        self.entries
            .lock()
            .expect("staged uploads mutex")
            .remove(staging_id)
            .map(|slot| slot.entry.backend)
    }

    fn release_checkout(&self, staging_id: &str) {
        if let Some(slot) = self
            .entries
            .lock()
            .expect("staged uploads mutex")
            .get_mut(staging_id)
        {
            slot.in_flight = false;
        }
    }

    pub(crate) async fn discard(
        &self,
        staging_id: &str,
        invocation_id: &str,
        service: &str,
    ) -> Result<(), Fault> {
        let removed = {
            let mut map = self.entries.lock().expect("staged uploads mutex");
            match map.get(staging_id) {
                None => None,
                Some(slot)
                    if slot.entry.invocation_id != invocation_id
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
            match map.get(staging_id) {
                Some(slot) if !slot.in_flight => {
                    map.remove(staging_id).map(|slot| slot.entry.backend)
                }
                _ => None,
            }
        };
        if let Some(backend) = removed {
            backend.delete_async().await;
        }
    }

    fn cleanup_sync(&self, staging_id: &str) {
        let removed = {
            let mut map = self.entries.lock().expect("staged uploads mutex");
            match map.get(staging_id) {
                Some(slot) if !slot.in_flight => {
                    map.remove(staging_id).map(|slot| slot.entry.backend)
                }
                _ => None,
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
        hash: Sha256,
        size: u64,
    },
    S3(crate::s3_storage::S3StagingWriter),
}

/// Streams incoming HTTP upload chunks directly to Host staging storage (local
/// staging file or S3 object/multipart upload) while incrementally computing
/// `size` and `sha256` with constant memory overhead.
pub(crate) struct StagingWriter {
    staging_id: String,
    store_alias: Option<String>,
    tenant_id: Option<String>,
    content_type: String,
    filename: Option<String>,
    sink: Option<StagingSink>,
}

impl StagingWriter {
    pub(crate) async fn open(
        service: &Service,
        content_type: String,
        filename: Option<String>,
        tenant_id: Option<String>,
    ) -> Result<Self, Fault> {
        let staging_id = random_hex::<16>().map_err(Fault::internal)?;
        let mut store_alias = None;
        if let Ok(configuration) = config()
            && let Some((alias, runtime_name)) = preferred_staging_store(service, &configuration)
            && let Some(store) = configuration["stores"].get(runtime_name)
            && store["access"] != "read_only"
        {
            match store["kind"].as_str() {
                Some("local") => {
                    if let Ok((file, path, root, gen_id, name)) =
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
                                hash: Sha256::new(),
                                size: 0,
                            }),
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
                        });
                    }
                }
                _ => {
                    store_alias = Some(alias.to_owned());
                }
            }
        }
        Self::open_temp_file(staging_id, store_alias, content_type, filename, tenant_id)
    }

    fn open_temp_file(
        staging_id: String,
        store_alias: Option<String>,
        content_type: String,
        filename: Option<String>,
        tenant_id: Option<String>,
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
                hash: Sha256::new(),
                size: 0,
            }),
        })
    }

    pub(crate) async fn write_chunk(&mut self, chunk: &[u8]) -> Result<(), Fault> {
        if chunk.is_empty() {
            return Ok(());
        }
        let Some(sink) = self.sink.as_mut() else {
            return Err(Fault::internal("staging writer is closed"));
        };
        match sink {
            StagingSink::Local {
                file, hash, size, ..
            } => {
                *size = size
                    .checked_add(chunk.len() as u64)
                    .ok_or_else(Fault::invalid)?;
                file.write_all(chunk).await.map_err(Fault::internal)?;
                hash.update(chunk);
                Ok(())
            }
            StagingSink::S3(writer) => writer.write_chunk(chunk).await,
        }
    }

    pub(crate) async fn finish(
        mut self,
    ) -> Result<(scenery_wire::StagedObjectRef, StagedBackend), Fault> {
        let Some(sink) = self.sink.take() else {
            return Err(Fault::internal("staging writer is closed"));
        };
        let (size, sha256, backend) = match sink {
            StagingSink::Local {
                mut file,
                path,
                store_root,
                generation_id,
                staging_name,
                hash,
                size,
            } => {
                file.flush().await.map_err(Fault::internal)?;
                file.sync_all().await.map_err(Fault::internal)?;
                drop(file);
                (
                    size,
                    hex(&hash.finalize()),
                    StagedBackend::LocalFile {
                        path,
                        store_root,
                        generation_id,
                        staging_name,
                    },
                )
            }
            StagingSink::S3(writer) => {
                let (size, sha256, bucket, object_key) = writer.finish().await?;
                (size, sha256, StagedBackend::S3Object { bucket, object_key })
            }
        };
        let meta = scenery_wire::StagedObjectRef {
            staging_id: self.staging_id.clone(),
            store: self.store_alias.clone(),
            tenant_id: self.tenant_id.clone(),
            size,
            sha256,
            content_type: self.content_type.clone(),
            filename: self.filename.clone(),
        };
        Ok((meta, backend))
    }

    pub(crate) async fn abort(mut self) {
        if let Some(sink) = self.sink.take() {
            match sink {
                StagingSink::Local { file, path, .. } => {
                    drop(file);
                    let _ = tokio::fs::remove_file(&path).await;
                }
                StagingSink::S3(writer) => {
                    writer.abort().await;
                }
            }
        }
    }
}

impl Drop for StagingWriter {
    fn drop(&mut self) {
        if let Some(sink) = self.sink.take() {
            match sink {
                StagingSink::Local { file, path, .. } => {
                    drop(file);
                    let _ = std::fs::remove_file(&path);
                }
                StagingSink::S3(writer) => {
                    drop(writer);
                }
            }
        }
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
        .discard(&req.staging_id, &scope.call.invocation_id, &scope.service)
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
    let quota = resolve_quota(store, host.bundle.host.storage_quotas.get(name).copied());
    let (staged_ref, staged_backend) = host.staged_uploads.checkout(
        &req.staging_id,
        &scope.call.invocation_id,
        &scope.service,
    )?;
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
    };
    let result = match store["kind"].as_str() {
        Some("local") => {
            crate::local_storage::commit_staged(selection, &staged_ref, &staged_backend, &opts)
                .await
        }
        Some("s3") => {
            crate::s3_storage::commit_staged(selection, &staged_ref, &staged_backend, &opts).await
        }
        Some("proxy") => {
            commit_staged_proxy(
                &configuration,
                store,
                name,
                tenant,
                key,
                &staged_ref,
                &staged_backend,
                &opts,
            )
            .await
        }
        _ => Err(Fault::new(
            503,
            "unavailable",
            "storage backend is unavailable",
        )),
    };
    match result {
        Ok((reply, moved_in_place)) => {
            let backend = host.staged_uploads.finish_commit(&req.staging_id);
            if !moved_in_place
                && let Some(backend) = backend
            {
                backend.delete_async().await;
            }
            Ok(reply)
        }
        Err(fault) => {
            host.staged_uploads.release_checkout(&req.staging_id);
            Err(fault)
        }
    }
}

#[allow(clippy::too_many_arguments)]
async fn commit_staged_proxy(
    configuration: &Value,
    store: &Value,
    name: &str,
    tenant: &str,
    key: &str,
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
    let reply = Response::from_parts(parts, body.map_err(io::Error::other).boxed_unsync());
    if !reply.status().is_success() {
        return Err(Fault::new(
            reply.status().as_u16(),
            "storage_error",
            "storage proxy rejected commit",
        ));
    }
    Ok((reply, false))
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
    let quota = resolve_quota(store, host.bundle.host.storage_quotas.get(name).copied());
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
/// missing secret or a malformed bucket stops the host before it serves.
pub(crate) fn validate(lookup: Lookup) -> Result<()> {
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
        let u1 = QuotaTracker::check_write(quota, TenantUsage::default(), None, 60)
            .ok()
            .unwrap();
        assert_eq!(u1, TenantUsage { bytes: 60, objects: 1 });
        // Overwrite replaces 60 bytes with 90 bytes (+30 delta, 0 object delta).
        let u2 = QuotaTracker::check_write(quota, u1, Some(60), 90)
            .ok()
            .unwrap();
        assert_eq!(u2, TenantUsage { bytes: 90, objects: 1 });
        // Exceeding bytes quota returns 413 storage_quota_exceeded with meta details.
        let err = QuotaTracker::check_write(quota, u2, None, 20).err().unwrap();
        assert_eq!(err.status, StatusCode::PAYLOAD_TOO_LARGE);
        assert_eq!(err.code, "storage_quota_exceeded");
        let env = err.envelope();
        assert_eq!(env["meta"]["quota"], "bytes");
        assert_eq!(env["meta"]["limit"], 100);
        assert_eq!(env["meta"]["current"], 90);
        assert_eq!(env["meta"]["projected"], 110);

        // Exceeding objects quota returns 413 storage_quota_exceeded with quota = "objects".
        let u3 = QuotaTracker::check_write(quota, u2, None, 5).ok().unwrap();
        assert_eq!(u3, TenantUsage { bytes: 95, objects: 2 });
        let err = QuotaTracker::check_write(quota, u3, None, 0).err().unwrap();
        assert_eq!(err.status, StatusCode::PAYLOAD_TOO_LARGE);
        assert_eq!(err.code, "storage_quota_exceeded");
        assert_eq!(err.envelope()["meta"]["quota"], "objects");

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
}
