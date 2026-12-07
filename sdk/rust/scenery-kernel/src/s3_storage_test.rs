use std::collections::BTreeMap;
use std::ffi::OsString;
use std::sync::{Arc, Mutex};

use bytes::Bytes;
use http_body_util::{BodyExt, Full};
use hyper::Response;
use hyper::service::service_fn;
use hyper_util::rt::TokioIo;
use serde_json::{Value, json};
use time::macros::datetime;

use super::*;

const ACCESS_KEY: &str = "AKIAIOSFODNN7EXAMPLE";
const SECRET: &str = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY";

fn headers(pairs: &[(&str, &str)]) -> Vec<(String, String)> {
    pairs
        .iter()
        .map(|(name, value)| ((*name).to_owned(), (*value).to_owned()))
        .collect()
}

/// The examples of the Amazon S3 SigV4 documentation ("Signature
/// Calculations for the Authorization Header: Transferring Payload in a
/// Single Chunk").
#[test]
fn signatures_match_the_published_aws_examples() {
    let sign =
        |method: &str, path: &str, query: &str, headers: &[(String, String)], payload: &str| {
            let canonical = canonical_request(method, path, query, headers, payload);
            let scope = "20130524/us-east-1/s3/aws4_request";
            (
                hex(&Sha256::digest(canonical.as_bytes())),
                signature(
                    SECRET,
                    "20130524",
                    "us-east-1",
                    &string_to_sign("20130524T000000Z", scope, &canonical),
                ),
            )
        };
    let (hash, get) = sign(
        "GET",
        "/test.txt",
        "",
        &headers(&[
            ("host", "examplebucket.s3.amazonaws.com"),
            ("range", "bytes=0-9"),
            ("x-amz-content-sha256", EMPTY_PAYLOAD),
            ("x-amz-date", "20130524T000000Z"),
        ]),
        EMPTY_PAYLOAD,
    );
    assert_eq!(
        hash,
        "7344ae5b7ee6c3e7e6b0fe0640412a37625d1fbfff95c48bbb2dc43964946972"
    );
    assert_eq!(
        get,
        "f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
    );
    let payload = hex(&Sha256::digest(b"Welcome to Amazon S3."));
    let (_, put) = sign(
        "PUT",
        &format!("/{}", encode("test$file.text")),
        "",
        &headers(&[
            ("date", "Fri, 24 May 2013 00:00:00 GMT"),
            ("host", "examplebucket.s3.amazonaws.com"),
            ("x-amz-content-sha256", &payload),
            ("x-amz-date", "20130524T000000Z"),
            ("x-amz-storage-class", "REDUCED_REDUNDANCY"),
        ]),
        &payload,
    );
    assert_eq!(
        put,
        "98ad721746da40c64f1a55b78f14c238d841ea1380cd77a1b5971af0ece108bd"
    );
    let (_, list) = sign(
        "GET",
        "/",
        &canonical_query(&[("prefix", "J"), ("max-keys", "2")]),
        &headers(&[
            ("host", "examplebucket.s3.amazonaws.com"),
            ("x-amz-content-sha256", EMPTY_PAYLOAD),
            ("x-amz-date", "20130524T000000Z"),
        ]),
        EMPTY_PAYLOAD,
    );
    assert_eq!(
        list,
        "34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7"
    );
}

#[test]
fn signed_requests_carry_their_scope_and_encode_keys_strictly() {
    let bucket = Bucket::from_config(
        &json!({"region": "us-east-1", "bucket": "examplebucket",
            "access_key_id": ACCESS_KEY, "secret_access_key": SECRET, "session_token": "token"}),
        &|_: &str| None,
    )
    .unwrap();
    assert_eq!(
        bucket.url(Some("a b/c+d=ü"), &[]).as_str(),
        "https://examplebucket.s3.us-east-1.amazonaws.com/a%20b/c%2Bd%3D%C3%BC"
    );
    let url = bucket.url(None, &[("prefix", "x/y z"), ("list-type", "2")]);
    assert_eq!(url.query(), Some("list-type=2&prefix=x%2Fy%20z"));
    let mut headers = HeaderMap::new();
    sign(
        &Method::GET,
        &url,
        &mut headers,
        EMPTY_PAYLOAD,
        &bucket.credentials,
        &bucket.region,
        datetime!(2026-11-26 10:00:00 UTC),
    );
    let authorization = headers["authorization"].to_str().unwrap();
    assert!(authorization.starts_with(
        "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261126/us-east-1/s3/aws4_request, \
         SignedHeaders=host;x-amz-content-sha256;x-amz-date;x-amz-security-token, Signature="
    ));
    assert!(headers["authorization"].is_sensitive());
    assert_eq!(headers["x-amz-security-token"], "token");
    assert_eq!(headers["host"], "examplebucket.s3.us-east-1.amazonaws.com");
}

#[test]
fn bucket_configuration_has_safe_defaults_and_fails_fast() {
    let environment = |name: &str| -> Option<OsString> {
        match name {
            "AWS_ACCESS_KEY_ID" => Some("env-key".into()),
            "AWS_SECRET_ACCESS_KEY" => Some("env-secret".into()),
            _ => None,
        }
    };
    let minio = Bucket::from_config(
        &json!({"endpoint": "http://127.0.0.1:9000", "region": "us-east-1",
            "bucket": "media", "prefix": "app"}),
        &environment,
    )
    .unwrap();
    assert!(minio.path_style, "a custom endpoint defaults to path style");
    assert_eq!(minio.prefix, "app/");
    assert_eq!(minio.credentials.access_key_id, "env-key");
    assert_eq!(minio.credentials.secret_access_key, "env-secret");
    assert_eq!(
        minio.url(Some("k"), &[]).as_str(),
        "http://127.0.0.1:9000/media/k"
    );
    let virtual_host = Bucket::from_config(
        &json!({"endpoint": "https://account.r2.cloudflarestorage.com", "region": "auto",
            "bucket": "media", "path_style": false}),
        &environment,
    )
    .unwrap();
    assert_eq!(
        virtual_host.url(None, &[]).as_str(),
        "https://media.account.r2.cloudflarestorage.com/"
    );
    for (store, expected) in [
        (json!({"bucket": "b"}), "region is required"),
        (json!({"region": "r"}), "bucket is required"),
        (json!({"region": "r", "bucket": "a/b"}), "valid bucket name"),
        (
            json!({"region": "r", "bucket": "b", "endpoint": "https://u:p@host"}),
            "origin",
        ),
        (
            json!({"region": "r", "bucket": "b", "endpoint": "https://host/base"}),
            "origin",
        ),
        (
            json!({"region": "r", "bucket": "b", "prefix": "../up"}),
            "valid key prefix",
        ),
        (
            json!({"region": "r", "bucket": "b", "path_style": "yes"}),
            "boolean",
        ),
        (
            json!({"region": "r", "bucket": "b", "access_key_id": "k"}),
            "secret_access_key is required",
        ),
    ] {
        let error = Bucket::from_config(&store, &environment).err().unwrap();
        assert!(error.to_string().contains(expected), "{store}: {error}");
    }
    let error = Bucket::from_config(&json!({"region": "r", "bucket": "b"}), &|_: &str| None)
        .err()
        .unwrap();
    assert!(error.to_string().contains("AWS_ACCESS_KEY_ID"), "{error}");
}

#[test]
fn xml_entities_and_list_elements_decode() {
    assert_eq!(
        unescape("&quot;a&amp;b&quot; &#60;&#x3E; &bogus;"),
        "\"a&b\" <> &bogus;"
    );
    let document = "<R><Contents><Key>a</Key></Contents><Contents><Key>b&amp;c</Key></Contents>\
        <IsTruncated>false</IsTruncated></R>";
    let keys: Vec<_> = elements(document, "Contents")
        .filter_map(|entry| element(entry, "Key").map(unescape))
        .collect();
    assert_eq!(keys, ["a", "b&c"]);
    assert_eq!(element(document, "IsTruncated"), Some("false"));
}

struct Stored {
    data: Bytes,
    etag: String,
    headers: HeaderMap,
}

#[derive(Default)]
struct Mock {
    objects: BTreeMap<String, Stored>,
    writes: Vec<HeaderMap>,
    version: u64,
    multiparts: BTreeMap<String, (String, HeaderMap, BTreeMap<u32, (Bytes, String)>)>,
    aborted_uploads: Vec<String>,
    complete_multipart_200_body: Option<String>,
    copy_object_200_body: Option<String>,
    fail_next_put_after_store: bool,
    fail_next_delete_after_remove: bool,
    fail_delete_remaining: usize,
    list_count: usize,
}

type Shared = Arc<Mutex<Mock>>;

/// A path-style S3 endpoint for bucket `media` that verifies every SigV4
/// signature with the secret it shares with the test.
async fn mock_s3() -> (String, Shared) {
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let endpoint = format!("http://{}", listener.local_addr().unwrap());
    let state = Shared::default();
    let shared = state.clone();
    tokio::spawn(async move {
        while let Ok((socket, _)) = listener.accept().await {
            let state = shared.clone();
            tokio::spawn(async move {
                let service = service_fn(move |request: Request<hyper::body::Incoming>| {
                    let state = state.clone();
                    async move {
                        let (parts, body) = request.into_parts();
                        let body = body.collect().await?.to_bytes();
                        Ok::<_, hyper::Error>(answer(&state, parts, body))
                    }
                });
                let _ = hyper::server::conn::http1::Builder::new()
                    .serve_connection(TokioIo::new(socket), service)
                    .await;
            });
        }
    });
    (endpoint, state)
}

fn reply(status: u16, headers: &[(&str, String)], body: impl Into<Bytes>) -> Response<Full<Bytes>> {
    let mut response = Response::new(Full::new(body.into()));
    *response.status_mut() = StatusCode::from_u16(status).unwrap();
    for (name, value) in headers {
        response.headers_mut().insert(
            HeaderName::from_bytes(name.as_bytes()).unwrap(),
            HeaderValue::from_str(value).unwrap(),
        );
    }
    response
}

fn error(status: u16, code: &str) -> Response<Full<Bytes>> {
    reply(status, &[], format!("<Error><Code>{code}</Code></Error>"))
}

fn verified(parts: &hyper::http::request::Parts) -> bool {
    let Some(authorization) = parts
        .headers
        .get("authorization")
        .and_then(|v| v.to_str().ok())
    else {
        return false;
    };
    let field = |name: &str| {
        authorization
            .split(", ")
            .find_map(|part| part.split_once(&format!("{name}=")).map(|(_, value)| value))
            .unwrap_or_default()
    };
    let date = parts.headers["x-amz-date"].to_str().unwrap();
    let signed: Vec<_> = field("SignedHeaders")
        .split(';')
        .map(|name| {
            let value = parts.headers[name].to_str().unwrap().to_owned();
            (name.to_owned(), value)
        })
        .collect();
    let payload = parts.headers["x-amz-content-sha256"].to_str().unwrap();
    let canonical = canonical_request(
        parts.method.as_str(),
        parts.uri.path(),
        parts.uri.query().unwrap_or_default(),
        &signed,
        payload,
    );
    let scope = format!("{}/us-east-1/s3/aws4_request", &date[..8]);
    let expected = signature(
        SECRET,
        &date[..8],
        "us-east-1",
        &string_to_sign(date, &scope, &canonical),
    );
    field("Credential").starts_with(ACCESS_KEY) && field("Signature") == expected
}

fn answer(
    state: &Shared,
    parts: hyper::http::request::Parts,
    body: Bytes,
) -> Response<Full<Bytes>> {
    if !verified(&parts) {
        return error(403, "SignatureDoesNotMatch");
    }
    let mut state = state.lock().unwrap();
    let path = parts.uri.path();
    let Some(object) = path.strip_prefix("/media/").map(decode) else {
        if path != "/media" {
            return error(404, "NoSuchBucket");
        }
        state.list_count += 1;
        return list(&state, parts.uri.query().unwrap_or_default());
    };
    let query_map: BTreeMap<String, String> =
        url::form_urlencoded::parse(parts.uri.query().unwrap_or_default().as_bytes())
            .map(|(k, v)| (k.into_owned(), v.into_owned()))
            .collect();
    // S3 multipart upload endpoints on an object key.
    if parts.method == Method::POST && query_map.contains_key("uploads") {
        state.version += 1;
        let upload_id = format!("upload-{}", state.version);
        let mut stored_headers = HeaderMap::new();
        for (name, value) in &parts.headers {
            if name.as_str().starts_with("x-amz-meta-") || name == "content-type" {
                stored_headers.insert(name.clone(), value.clone());
            }
        }
        state
            .multiparts
            .insert(upload_id.clone(), (object, stored_headers, BTreeMap::new()));
        return reply(
            200,
            &[],
            format!("<InitiateMultipartUploadResult><UploadId>{upload_id}</UploadId></InitiateMultipartUploadResult>"),
        );
    }
    if parts.method == Method::PUT
        && let (Some(upload_id), Some(part_num)) = (
            query_map.get("uploadId"),
            query_map.get("partNumber").and_then(|v| v.parse::<u32>().ok()),
        )
    {
        let Some((_, _, parts_map)) = state.multiparts.get_mut(upload_id) else {
            return error(404, "NoSuchUpload");
        };
        let digest = hex(&Sha256::digest(&body));
        let etag = format!("\"{}\"", &digest[..16]);
        parts_map.insert(part_num, (body, etag.clone()));
        return reply(200, &[("etag", etag)], "");
    }
    if parts.method == Method::POST
        && let Some(upload_id) = query_map.get("uploadId")
    {
        if let Some(override_body) = state.complete_multipart_200_body.take() {
            return reply(200, &[], override_body);
        }
        let Some((key, stored_headers, parts_map)) = state.multiparts.remove(upload_id) else {
            return error(404, "NoSuchUpload");
        };
        let mut assembled = Vec::new();
        for (_, (part_bytes, _)) in parts_map {
            assembled.extend_from_slice(&part_bytes);
        }
        let data = Bytes::from(assembled);
        let digest = hex(&Sha256::digest(&data));
        state.version += 1;
        let etag = format!("\"{}{}\"", &digest[..24], state.version);
        state.objects.insert(
            key,
            Stored {
                data,
                etag: etag.clone(),
                headers: stored_headers,
            },
        );
        return reply(
            200,
            &[("etag", etag.clone())],
            format!("<CompleteMultipartUploadResult><ETag>{etag}</ETag></CompleteMultipartUploadResult>"),
        );
    }
    if parts.method == Method::DELETE
        && let Some(upload_id) = query_map.get("uploadId")
    {
        if state.fail_delete_remaining > 0 {
            state.fail_delete_remaining -= 1;
            return error(500, "InternalError");
        }
        state.multiparts.remove(upload_id);
        state.aborted_uploads.push(upload_id.clone());
        return reply(204, &[], "");
    }
    let current = state.objects.get(&object);
    let if_match = parts
        .headers
        .get("if-match")
        .map(|value| value.to_str().unwrap().to_owned());
    if if_match.is_some_and(|etag| current.is_none_or(|stored| stored.etag != etag)) {
        return error(412, "PreconditionFailed");
    }
    match parts.method {
        Method::PUT => {
            if parts
                .headers
                .get("if-none-match")
                .is_some_and(|value| value == "*")
                && current.is_some()
            {
                return error(412, "PreconditionFailed");
            }
            if let Some(copy_source) = parts
                .headers
                .get("x-amz-copy-source")
                .and_then(|v| v.to_str().ok())
            {
                if let Some(override_body) = state.copy_object_200_body.take() {
                    return reply(200, &[], override_body);
                }
                let Some(src_key) = copy_source.strip_prefix("/media/").map(decode) else {
                    return error(404, "NoSuchKey");
                };
                let Some(src_obj) = state.objects.get(&src_key) else {
                    return error(404, "NoSuchKey");
                };
                let data = src_obj.data.clone();
                let digest = hex(&Sha256::digest(&data));
                state.version += 1;
                let etag = format!("\"{}{}\"", &digest[..24], state.version);
                let mut stored = HeaderMap::new();
                for (name, value) in &parts.headers {
                    if name.as_str().starts_with("x-amz-meta-") || name == "content-type" {
                        stored.insert(name.clone(), value.clone());
                    }
                }
                state.writes.push(parts.headers.clone());
                state.objects.insert(
                    object,
                    Stored {
                        data,
                        etag: etag.clone(),
                        headers: stored,
                    },
                );
                return reply(
                    200,
                    &[("etag", etag.clone())],
                    format!("<CopyObjectResult><ETag>{etag}</ETag></CopyObjectResult>"),
                );
            }
            let digest = hex(&Sha256::digest(&body));
            if parts.headers["x-amz-content-sha256"] != digest.as_str()
                || parts.headers["content-length"] != body.len().to_string().as_str()
                || parts.headers.contains_key("transfer-encoding")
            {
                return error(400, "BadDigest");
            }
            state.version += 1;
            let etag = format!("\"{}{}\"", &digest[..24], state.version);
            let mut stored = HeaderMap::new();
            for (name, value) in &parts.headers {
                if name.as_str().starts_with("x-amz-meta-") || name == "content-type" {
                    stored.insert(name.clone(), value.clone());
                }
            }
            state.writes.push(parts.headers.clone());
            state.objects.insert(
                object,
                Stored {
                    data: body,
                    etag: etag.clone(),
                    headers: stored,
                },
            );
            if state.fail_next_put_after_store {
                state.fail_next_put_after_store = false;
                return error(500, "InternalError");
            }
            reply(200, &[("etag", etag)], "")
        }
        Method::DELETE => {
            if state.fail_delete_remaining > 0 {
                state.fail_delete_remaining -= 1;
                return error(500, "InternalError");
            }
            if let Some(expected) = parts
                .headers
                .get("if-match")
                .and_then(|value| value.to_str().ok())
                && current.is_none_or(|stored| stored.etag != expected)
            {
                return error(412, "PreconditionFailed");
            }
            state.objects.remove(&object);
            if state.fail_next_delete_after_remove {
                state.fail_next_delete_after_remove = false;
                return error(500, "InternalError");
            }
            reply(204, &[], "")
        }
        Method::GET | Method::HEAD => {
            let Some(stored) = current else {
                return error(404, "NoSuchKey");
            };
            let mut response_headers: Vec<(&str, String)> = vec![
                ("etag", stored.etag.clone()),
                ("last-modified", "Wed, 25 Nov 2026 10:00:00 GMT".into()),
            ];
            for (name, value) in &stored.headers {
                response_headers.push((name.as_str(), value.to_str().unwrap().to_owned()));
            }
            let (status, data) = match parts.headers.get("range").map(|v| v.to_str().unwrap()) {
                Some(range) => {
                    let (start, end) = range.trim_start_matches("bytes=").split_once('-').unwrap();
                    let (start, end): (usize, usize) =
                        (start.parse().unwrap(), end.parse().unwrap());
                    (206, stored.data.slice(start..=end))
                }
                None => (200, stored.data.clone()),
            };
            if parts.method == Method::HEAD {
                response_headers.push(("content-length", data.len().to_string()));
                return reply(status, &response_headers, "");
            }
            reply(status, &response_headers, data)
        }
        _ => error(405, "MethodNotAllowed"),
    }
}

fn escape(text: &str) -> String {
    text.replace('&', "&amp;")
        .replace('<', "&lt;")
        .replace('>', "&gt;")
        .replace('"', "&quot;")
}

fn list(state: &Mock, query: &str) -> Response<Full<Bytes>> {
    let query: BTreeMap<String, String> = url::form_urlencoded::parse(query.as_bytes())
        .map(|(key, value)| (key.into_owned(), value.into_owned()))
        .collect();
    assert_eq!(query["list-type"], "2");
    let prefix = query.get("prefix").cloned().unwrap_or_default();
    let delimiter = query.get("delimiter").cloned().unwrap_or_default();
    let limit: usize = query["max-keys"].parse().unwrap();
    let after = query.get("continuation-token").cloned().unwrap_or_default();
    let mut entries = BTreeMap::new();
    for (key, stored) in &state.objects {
        let Some(rest) = key.strip_prefix(&prefix) else {
            continue;
        };
        match rest.find(&delimiter).filter(|_| !delimiter.is_empty()) {
            Some(index) => entries.insert(format!("{prefix}{}", &rest[..=index]), None),
            None => entries.insert(key.clone(), Some(stored)),
        };
    }
    let remaining: Vec<_> = entries
        .into_iter()
        .filter(|(name, _)| *name > after)
        .collect();
    let page = &remaining[..remaining.len().min(limit)];
    let mut xml = String::from("<ListBucketResult>");
    for (name, stored) in page {
        match stored {
            Some(stored) => xml.push_str(&format!(
                "<Contents><Key>{}</Key><LastModified>2026-11-25T10:00:00.000Z</LastModified>\
                 <ETag>{}</ETag><Size>{}</Size></Contents>",
                escape(name),
                escape(&stored.etag),
                stored.data.len()
            )),
            None => xml.push_str(&format!(
                "<CommonPrefixes><Prefix>{}</Prefix></CommonPrefixes>",
                escape(name)
            )),
        }
    }
    let truncated = remaining.len() > page.len();
    xml.push_str(&format!("<IsTruncated>{truncated}</IsTruncated>"));
    if truncated {
        xml.push_str(&format!(
            "<NextContinuationToken>{}</NextContinuationToken>",
            escape(&page.last().unwrap().0)
        ));
    }
    xml.push_str("</ListBucketResult>");
    reply(200, &[("content-type", "application/xml".into())], xml)
}

struct Store {
    config: Value,
    store: Value,
}

impl Store {
    fn new(endpoint: &str, extra: Value) -> Self {
        let mut store = json!({"kind": "s3", "endpoint": endpoint, "region": "us-east-1",
            "bucket": "media", "prefix": "app", "tenant_scoped": true,
            "access_key_id": ACCESS_KEY, "secret_access_key": SECRET});
        for (key, value) in extra.as_object().unwrap() {
            store[key] = value.clone();
        }
        Self {
            config: json!({}),
            store,
        }
    }

    async fn call(
        &self,
        method: &str,
        tenant: &str,
        query: &[(&str, &str)],
        headers: &[(&str, &str)],
        body: &'static [u8],
    ) -> Result<(StatusCode, HeaderMap, Bytes), StatusCode> {
        let query: BTreeMap<String, Vec<String>> = query
            .iter()
            .map(|(key, value)| ((*key).to_owned(), vec![(*value).to_owned()]))
            .collect();
        let mut request = Request::builder()
            .method(method)
            .uri("/host/v1/storage/object");
        for (name, value) in headers {
            request = request.header(*name, *value);
        }
        let request = request.body(Full::new(Bytes::from_static(body))).unwrap();
        let recursive = query
            .get("recursive")
            .is_some_and(|values| matches!(values.first().map(String::as_str), Some("1" | "true")));
        let selection = Selection {
            config: &self.config,
            store: &self.store,
            name: "files",
            tenant,
            key: query.get("key").map(|values| values[0].as_str()),
            recursive,
            query: &query,
            quota: crate::storage::resolve_quota(&self.store, None),
            quota_tracker: None,
            db: None,
        };
        match serve(request, selection).await {
            Ok(reply) => {
                let (parts, body) = reply.into_parts();
                Ok((
                    parts.status,
                    parts.headers,
                    body.collect().await.unwrap().to_bytes(),
                ))
            }
            Err(fault) => Err(fault.status),
        }
    }
}

fn object(headers: &HeaderMap) -> Value {
    let encoded = headers["x-scenery-storage-object"].to_str().unwrap();
    values::parse(&URL_SAFE_NO_PAD.decode(encoded).unwrap()).unwrap()
}

#[tokio::test]
async fn objects_round_trip_with_metadata_preconditions_and_tenant_isolation() {
    let (endpoint, state) = mock_s3().await;
    let store = Store::new(&endpoint, json!({}));
    let metadata = values::base64url(br#"{"Author":"Ana"}"#);
    let key = [("key", "docs/a.txt")];
    let (status, _, body) = store
        .call(
            "PUT",
            "acme",
            &key,
            &[
                ("content-type", "text/plain"),
                ("x-storage-metadata", &metadata),
            ],
            b"hello world",
        )
        .await
        .unwrap();
    assert_eq!(status, StatusCode::CREATED);
    let written = values::parse(&body).unwrap();
    assert_eq!(written["tenant"], "acme");
    assert_eq!(written["size_bytes"], 11);
    assert_eq!(written["metadata"]["Author"], "Ana");
    assert_eq!(written["sha256"], hex(&Sha256::digest(b"hello world")));
    let etag = written["etag"].as_str().unwrap().to_owned();
    assert!(
        state
            .lock()
            .unwrap()
            .objects
            .contains_key("app/files/tenants/YWNtZQ/docs/a.txt"),
        "objects live beneath the store and tenant"
    );

    let (status, headers, body) = store.call("GET", "acme", &key, &[], b"").await.unwrap();
    assert_eq!((status, &body[..]), (StatusCode::OK, &b"hello world"[..]));
    let read = object(&headers);
    assert_eq!(
        (read["etag"].as_str(), read["metadata"]["Author"].as_str()),
        (Some(etag.as_str()), Some("Ana"))
    );
    assert_eq!(read["content_type"], "text/plain");
    assert_eq!(read["modified_at"], "2026-11-25T10:00:00Z");
    assert_eq!(headers["x-storage-metadata"], metadata.as_str());

    let ranged = [("key", "docs/a.txt"), ("offset", "6"), ("length", "3")];
    let (_, headers, body) = store.call("GET", "acme", &ranged, &[], b"").await.unwrap();
    assert_eq!(
        (&body[..], headers["content-length"].to_str().unwrap()),
        (&b"wor"[..], "3")
    );
    let (status, headers, body) = store.call("HEAD", "acme", &key, &[], b"").await.unwrap();
    assert_eq!(
        (status, body.len(), object(&headers)["size_bytes"].as_u64()),
        (StatusCode::OK, 0, Some(11))
    );

    // Another tenant cannot see the object.
    assert_eq!(
        store
            .call("GET", "globex", &key, &[], b"")
            .await
            .unwrap_err(),
        StatusCode::NOT_FOUND
    );

    // Conditional writes and deletes.
    let absent = [("if-none-match", "*")];
    assert_eq!(
        store
            .call("PUT", "acme", &key, &absent, b"x")
            .await
            .unwrap_err(),
        StatusCode::PRECONDITION_FAILED
    );
    let stale = [("if-match", "\"stale\"")];
    assert_eq!(
        store
            .call("PUT", "acme", &key, &stale, b"x")
            .await
            .unwrap_err(),
        StatusCode::PRECONDITION_FAILED
    );
    let both = [("if-match", etag.as_str()), ("if-none-match", "*")];
    assert_eq!(
        store
            .call("PUT", "acme", &key, &both, b"x")
            .await
            .unwrap_err(),
        StatusCode::BAD_REQUEST
    );
    let current = [("if-match", etag.as_str())];
    let (status, _, body) = store
        .call("PUT", "acme", &key, &current, b"v2")
        .await
        .unwrap();
    assert_eq!(status, StatusCode::CREATED);
    let second = values::parse(&body).unwrap()["etag"]
        .as_str()
        .unwrap()
        .to_owned();
    assert_ne!(second, etag);
    assert_eq!(
        store
            .call("DELETE", "acme", &key, &current, b"")
            .await
            .unwrap_err(),
        StatusCode::PRECONDITION_FAILED
    );
    let current = [("if-match", second.as_str())];
    assert_eq!(
        store
            .call("DELETE", "acme", &key, &current, b"")
            .await
            .unwrap()
            .0,
        StatusCode::NO_CONTENT
    );
    assert_eq!(
        store.call("GET", "acme", &key, &[], b"").await.unwrap_err(),
        StatusCode::NOT_FOUND
    );
    assert_eq!(
        store
            .call("DELETE", "acme", &key, &[], b"")
            .await
            .unwrap()
            .0,
        StatusCode::NO_CONTENT
    );
    assert_eq!(
        store
            .call("DELETE", "acme", &key, &current, b"")
            .await
            .unwrap_err(),
        StatusCode::PRECONDITION_FAILED
    );

    // Every upload carried its signed digest and exact length.
    for write in &state.lock().unwrap().writes {
        assert_eq!(write["x-amz-content-sha256"], write["x-amz-meta-sha256"]);
    }
}

#[tokio::test]
async fn listing_pages_relative_keys_and_rejects_foreign_cursors() {
    let (endpoint, _) = mock_s3().await;
    let store = Store::new(&endpoint, json!({}));
    for key in [
        "list/1",
        "list/2",
        "list/3",
        "list/4",
        "list/5",
        "list/sub/x",
        "other",
    ] {
        store
            .call("PUT", "acme", &[("key", key)], &[], b"data")
            .await
            .unwrap();
    }
    store
        .call("PUT", "globex", &[("key", "list/9")], &[], b"data")
        .await
        .unwrap();
    let mut keys = Vec::new();
    let mut cursor = String::new();
    loop {
        let query = [
            ("prefix", "list/"),
            ("limit", "2"),
            ("cursor", cursor.as_str()),
        ];
        let (_, _, body) = store.call("GET", "acme", &query, &[], b"").await.unwrap();
        let page = values::parse(&body).unwrap();
        let objects = page["objects"].as_array().unwrap();
        assert!(objects.len() <= 2);
        for object in objects {
            assert_eq!(
                (object["tenant"].as_str(), object["size_bytes"].as_u64()),
                (Some("acme"), Some(4))
            );
            assert!(
                object["etag"]
                    .as_str()
                    .is_some_and(|etag| etag.starts_with('"'))
            );
            keys.push(object["key"].as_str().unwrap().to_owned());
        }
        match page["next_cursor"].as_str() {
            Some(next) => cursor = next.to_owned(),
            None => break,
        }
    }
    assert_eq!(
        keys,
        [
            "list/1",
            "list/2",
            "list/3",
            "list/4",
            "list/5",
            "list/sub/x"
        ]
    );

    let grouped = [("prefix", "list/"), ("delimiter", "/")];
    let (_, _, body) = store.call("GET", "acme", &grouped, &[], b"").await.unwrap();
    let page = values::parse(&body).unwrap();
    assert_eq!(page["objects"].as_array().unwrap().len(), 5);
    assert_eq!(page["prefixes"], json!(["list/sub/"]));

    // A cursor belongs to its tenant, prefix and delimiter.
    let first = [("prefix", "list/"), ("limit", "1")];
    let (_, _, body) = store.call("GET", "acme", &first, &[], b"").await.unwrap();
    let cursor = values::parse(&body).unwrap()["next_cursor"]
        .as_str()
        .unwrap()
        .to_owned();
    let foreign = [("prefix", "list/"), ("cursor", cursor.as_str())];
    assert_eq!(
        store
            .call("GET", "globex", &foreign, &[], b"")
            .await
            .unwrap_err(),
        StatusCode::BAD_REQUEST
    );
    let bad = [("prefix", "../")];
    assert_eq!(
        store.call("GET", "acme", &bad, &[], b"").await.unwrap_err(),
        StatusCode::BAD_REQUEST
    );
}

#[tokio::test]
async fn limits_access_and_backend_failures_map_to_storage_faults() {
    let (endpoint, _) = mock_s3().await;
    let limited = Store::new(&endpoint, json!({"max_object_bytes": 4}));
    assert_eq!(
        limited
            .call("PUT", "acme", &[("key", "big")], &[], b"12345")
            .await
            .unwrap_err(),
        StatusCode::PAYLOAD_TOO_LARGE
    );
    let read_only = Store::new(&endpoint, json!({"access": "read_only"}));
    assert_eq!(
        read_only
            .call("PUT", "acme", &[("key", "k")], &[], b"x")
            .await
            .unwrap_err(),
        StatusCode::FORBIDDEN
    );
    let store = Store::new(&endpoint, json!({}));
    for key in ["../escape", "a//b", "a/./b", "back\\slash"] {
        assert_eq!(
            store
                .call("GET", "acme", &[("key", key)], &[], b"")
                .await
                .unwrap_err(),
            StatusCode::BAD_REQUEST,
            "{key}"
        );
    }
    let wrong = Store::new(&endpoint, json!({"secret_access_key": "wrong"}));
    assert_eq!(
        wrong
            .call("GET", "acme", &[("key", "k")], &[], b"")
            .await
            .unwrap_err(),
        StatusCode::FORBIDDEN
    );
    let unreachable = Store::new("http://127.0.0.1:1", json!({}));
    assert_eq!(
        unreachable
            .call("GET", "acme", &[("key", "k")], &[], b"")
            .await
            .unwrap_err(),
        StatusCode::SERVICE_UNAVAILABLE
    );
}

#[tokio::test]
async fn delete_prefix_is_scoped_and_ignores_unsafe_listed_keys() {
    let (endpoint, state) = mock_s3().await;
    let store = Store::new(&endpoint, json!({}));
    for (tenant, key) in [
        ("acme", "logs/2026/a.txt"),
        ("acme", "logs/2026/b.txt"),
        ("acme", "keep/c.txt"),
        ("globex", "logs/2026/a.txt"),
    ] {
        store
            .call("PUT", tenant, &[("key", key)], &[], b"data")
            .await
            .unwrap();
    }
    // Inject a traversal key under acme's prefix directly into the mock bucket
    // to verify delete_prefix never normalizes and deletes outside the partition.
    let poisoned = "app/files/tenants/YWNtZQ/logs/2026/../../keep/c.txt".to_owned();
    state.lock().unwrap().objects.insert(
        poisoned.clone(),
        Stored {
            data: Bytes::from_static(b"poison"),
            etag: "\"poison\"".into(),
            headers: HeaderMap::new(),
        },
    );
    let (status, _, _) = store
        .call(
            "DELETE",
            "acme",
            &[("key", "logs/"), ("recursive", "1")],
            &[],
            b"",
        )
        .await
        .unwrap();
    assert_eq!(status, StatusCode::NO_CONTENT);
    let objects = &state.lock().unwrap().objects;
    assert!(!objects.contains_key("app/files/tenants/YWNtZQ/logs/2026/a.txt"));
    assert!(!objects.contains_key("app/files/tenants/YWNtZQ/logs/2026/b.txt"));
    assert!(objects.contains_key("app/files/tenants/YWNtZQ/keep/c.txt"));
    assert!(objects.contains_key("app/files/tenants/Z2xvYmV4/logs/2026/a.txt"));
    assert!(objects.contains_key(&poisoned));
}

#[tokio::test]
async fn s3_tenant_quotas_and_streaming_multipart_staged_commit() {
    let (endpoint, state) = mock_s3().await;
    let store = Store::new(
        &endpoint,
        json!({
            "max_tenant_bytes": 12,
            "max_tenant_objects": 2,
        }),
    );
    let tracker = crate::storage::QuotaTracker::default();
    let call_tracked = |method: &'static str,
                        tenant: &'static str,
                        query: &'static [(&'static str, &'static str)],
                        body: &'static [u8]| {
        let store_cfg = store.store.clone();
        let config = store.config.clone();
        let tracker = tracker.clone();
        async move {
            let mut qmap: BTreeMap<String, Vec<String>> = BTreeMap::new();
            for (k, v) in query {
                qmap.entry((*k).to_owned()).or_default().push((*v).to_owned());
            }
            let recursive = qmap
                .get("recursive")
                .is_some_and(|v| matches!(v.first().map(String::as_str), Some("1" | "true")));
            let req = Request::builder()
                .method(method)
                .uri("/host/v1/storage/object")
                .body(Full::new(Bytes::from_static(body)))
                .unwrap();
            let sel = Selection {
                config: &config,
                store: &store_cfg,
                name: "files",
                tenant,
                key: qmap.get("key").map(|v| v[0].as_str()),
                recursive,
                query: &qmap,
                quota: crate::storage::resolve_quota(&store_cfg, None),
                quota_tracker: Some(&tracker),
                db: None,
            };
            serve(req, sel).await
        }
    };

    // Write 6 bytes -> ok (6/12 bytes, 1/2 objects).
    assert_eq!(
        call_tracked("PUT", "acme", &[("key", "a.bin")], b"123456")
            .await
            .ok()
            .unwrap()
            .status(),
        StatusCode::CREATED
    );
    // Overwrite a.bin with 8 bytes -> delta +2 bytes, 0 objects -> ok (8/12 bytes, 1/2 objects).
    assert_eq!(
        call_tracked("PUT", "acme", &[("key", "a.bin")], b"12345678")
            .await
            .ok()
            .unwrap()
            .status(),
        StatusCode::CREATED
    );
    // Overwrite a.bin with 13 bytes -> exceeds 12-byte quota!
    let err = call_tracked("PUT", "acme", &[("key", "a.bin")], b"1234567890123")
        .await
        .err()
        .unwrap();
    assert_eq!(err.status, StatusCode::PAYLOAD_TOO_LARGE);
    assert_eq!(err.code, "storage_quota_exceeded");

    // Streaming S3 multipart staging upload (part_size = 2 bytes -> 2 parts of 2 bytes = 4 bytes total).
    let bucket = Arc::new(Bucket::from_config(&store.store, &|_: &str| None).unwrap());
    let staging_key = bucket.staging_object_key("stage-s3-1");
    let mut writer = S3StagingWriter::with_part_size(
        bucket.clone(),
        staging_key.clone(),
        "application/octet-stream".into(),
        2,
    );
    writer.write_chunk(b"ab").await.ok().unwrap();
    writer.write_chunk(b"cd").await.ok().unwrap();
    let (size, digest, _, _) = writer.finish().await.ok().unwrap();
    assert_eq!(size, 4);
    assert_eq!(digest, hex(&Sha256::digest(b"abcd")));
    assert!(state.lock().unwrap().objects.contains_key(&staging_key));

    // Commit staged S3 object via server-side CopyObject -> fits (8 + 4 = 12/12 bytes, 2/2 objects)!
    let staged_ref = scenery_wire::StagedObjectRef {
        staging_id: "stage-s3-1".into(),
        store: Some("files".into()),
        tenant_id: Some("acme".into()),
        size,
        sha256: digest.clone(),
        content_type: "application/octet-stream".into(),
        filename: None,
    };
    let backend = crate::storage::StagedBackend::S3Object {
        bucket: bucket.clone(),
        object_key: staging_key.clone(),
    };
    let empty_q = BTreeMap::new();
    let (reply, moved) = commit_staged(
        Selection {
            config: &store.config,
            store: &store.store,
            name: "files",
            tenant: "acme",
            key: Some("dir/b.bin"),
            recursive: false,
            query: &empty_q,
            quota: crate::storage::resolve_quota(&store.store, None),
            quota_tracker: Some(&tracker),
            db: None,
        },
        &staged_ref,
        &backend,
        &crate::storage::CommitOptions {
            content_type: Some("text/plain".into()),
            metadata: Some(json!({"tag": "v1"})),
            if_match: None,
            if_none_match: true,
        },
    )
    .await
    .ok()
    .unwrap();
    assert!(!moved);
    assert_eq!(reply.status(), StatusCode::CREATED);
    bucket.delete_raw(&staging_key).await.ok().unwrap();
    assert!(!state.lock().unwrap().objects.contains_key(&staging_key));
    let committed = state
        .lock()
        .unwrap()
        .objects
        .get("app/files/tenants/YWNtZQ/dir/b.bin")
        .unwrap()
        .data
        .clone();
    assert_eq!(committed, Bytes::from_static(b"abcd"));

    // Third object rejected by object-count quota (2/2 objects).
    let err = call_tracked("PUT", "acme", &[("key", "c.bin")], b"")
        .await
        .err()
        .unwrap();
    assert_eq!(err.status, StatusCode::PAYLOAD_TOO_LARGE);
    assert_eq!(err.code, "storage_quota_exceeded");
    assert_eq!(err.envelope()["meta"]["quota"], "objects");

    // Recursive delete under `dir/` frees 4 bytes and 1 object -> new 4-byte write succeeds.
    assert_eq!(
        call_tracked("DELETE", "acme", &[("key", "dir/"), ("recursive", "1")], b"")
            .await
            .ok()
            .unwrap()
            .status(),
        StatusCode::NO_CONTENT
    );
    assert_eq!(
        call_tracked("PUT", "acme", &[("key", "d.bin")], b"wxyz")
            .await
            .ok()
            .unwrap()
            .status(),
        StatusCode::CREATED
    );

    // Verify S3StagingWriter::abort aborts an in-progress multipart upload cleanly.
    let mut aborted = S3StagingWriter::with_part_size(
        bucket.clone(),
        bucket.staging_object_key("stage-abort"),
        "application/octet-stream".into(),
        2,
    );
    aborted.write_chunk(b"123").await.ok().unwrap();
    aborted.abort().await;
    assert_eq!(state.lock().unwrap().aborted_uploads.len(), 1);
}

#[tokio::test]
async fn complete_multipart_and_copy_object_200_error_xml_and_missing_etag_are_rejected() {
    let (endpoint, state) = mock_s3().await;
    let store = Store::new(
        &endpoint,
        json!({
            "tenant_scoped": true,
            "max_tenant_bytes": 100,
            "max_tenant_objects": 5,
        }),
    );
    let bucket = Arc::new(Bucket::from_config(&store.store, &|_: &str| None).unwrap());
    let tracker = crate::storage::QuotaTracker::default();

    // 1. CompleteMultipartUpload returning HTTP 200 with <Error> XML must fail
    //    AND keep upload_id intact so Drop aborts the multipart upload!
    for bad_xml in [
        "<Error><Code>InternalError</Code><Message>try again</Message></Error>",
        "<CompleteMultipartUploadResult></CompleteMultipartUploadResult>",
    ] {
        state.lock().unwrap().aborted_uploads.clear();
        state.lock().unwrap().complete_multipart_200_body = Some(bad_xml.to_owned());
        let key = bucket.staging_object_key("stage-bad-complete");
        let mut writer = S3StagingWriter::with_part_size(
            bucket.clone(),
            key.clone(),
            "application/octet-stream".into(),
            2,
        );
        writer.write_chunk(b"abcd").await.ok().unwrap();
        let err = writer.finish().await.err().expect("must reject bad 200 XML");
        assert!(
            err.status == StatusCode::SERVICE_UNAVAILABLE
                || err.status == StatusCode::INTERNAL_SERVER_ERROR,
            "unexpected status {} for {bad_xml}",
            err.status
        );
        // Wait briefly for the Drop-enqueued abort to reach mock_s3.
        for _ in 0..40 {
            if !state.lock().unwrap().aborted_uploads.is_empty() {
                break;
            }
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
        assert_eq!(
            state.lock().unwrap().aborted_uploads.len(),
            1,
            "failed CompleteMultipartUpload must still abort multipart upload ({bad_xml})"
        );
    }

    // 2. CopyObject returning HTTP 200 with <Error> XML or missing <ETag> must
    //    reject the commit without crediting quota or deleting the staged object.
    let staging_key = bucket.staging_object_key("stage-copy-err");
    let mut writer = S3StagingWriter::with_part_size(
        bucket.clone(),
        staging_key.clone(),
        "application/octet-stream".into(),
        64,
    );
    writer.write_chunk(b"payload").await.ok().unwrap();
    let (size, digest, _, _) = writer.finish().await.ok().unwrap();
    let staged_ref = scenery_wire::StagedObjectRef {
        staging_id: "stage-copy-err".into(),
        store: Some("files".into()),
        tenant_id: Some("acme".into()),
        size,
        sha256: digest,
        content_type: "application/octet-stream".into(),
        filename: None,
    };
    let backend = crate::storage::StagedBackend::S3Object {
        bucket: bucket.clone(),
        object_key: staging_key.clone(),
    };
    let empty_q = BTreeMap::new();
    for bad_xml in [
        "<Error><Code>InternalError</Code><Message>copy failed</Message></Error>",
        "<CopyObjectResult></CopyObjectResult>",
    ] {
        state.lock().unwrap().copy_object_200_body = Some(bad_xml.to_owned());
        let err = commit_staged(
            Selection {
                config: &store.config,
                store: &store.store,
                name: "files",
                tenant: "acme",
                key: Some("dest.bin"),
                recursive: false,
                query: &empty_q,
                quota: crate::storage::resolve_quota(&store.store, None),
                quota_tracker: Some(&tracker),
                db: None,
            },
            &staged_ref,
            &backend,
            &crate::storage::CommitOptions {
                content_type: None,
                metadata: None,
                if_match: None,
                if_none_match: false,
            },
        )
        .await
        .err()
        .expect("CopyObject 200 error/missing ETag must fail");
        assert!(
            err.status == StatusCode::SERVICE_UNAVAILABLE
                || err.status == StatusCode::INTERNAL_SERVER_ERROR
        );
        assert!(
            state.lock().unwrap().objects.contains_key(&staging_key),
            "staged object must remain intact on CopyObject failure"
        );
        // Quota cache slot must remain dirty (None) after the failed mutation.
        let part = Partition::new(&bucket, "files", "acme").unwrap();
        let lock = tracker.partition_lock(&part.quota_key());
        assert!(
            lock.lock().await.is_none(),
            "failed CopyObject must leave quota slot dirty (None)"
        );
    }
}

#[tokio::test]
async fn s3_cleanup_retry_and_dirty_quota_invalidation_on_failed_mutations() {
    let (endpoint, state) = mock_s3().await;
    let store = Store::new(
        &endpoint,
        json!({
            "tenant_scoped": true,
            "max_tenant_bytes": 10,
            "max_tenant_objects": 5,
        }),
    );
    let bucket = Arc::new(Bucket::from_config(&store.store, &|_: &str| None).unwrap());
    let tracker = crate::storage::QuotaTracker::default();

    // 1. Retryable S3 cleanup retries transient 500s on DeleteObject and succeeds.
    let key = bucket.staging_object_key("stage-retry");
    let mut writer = S3StagingWriter::with_part_size(
        bucket.clone(),
        key.clone(),
        "application/octet-stream".into(),
        64,
    );
    writer.write_chunk(b"retry").await.ok().unwrap();
    writer.finish().await.ok().unwrap();
    state.lock().unwrap().fail_delete_remaining = 2;
    let ok = run_s3_cleanup_with_retry(
        S3CleanupTask::DeleteObject {
            bucket: bucket.clone(),
            object_key: key.clone(),
        },
        4,
        Duration::from_millis(5),
    )
    .await;
    assert!(ok, "retryable S3 cleanup must succeed after transient failures");
    assert!(!state.lock().unwrap().objects.contains_key(&key));

    // 2. Dirty invalidation on uncertain PUT error: S3 stores the 6-byte object
    //    but returns 500. The next 5-byte PUT must rescan S3 and reject with 413
    //    (6 + 5 = 11 > 10) instead of trusting a stale 0-byte cache!
    let put_with_tracker = |k: &'static str, body: &'static [u8]| {
        let store_cfg = store.store.clone();
        let config = store.config.clone();
        let tracker = tracker.clone();
        async move {
            let mut qmap: BTreeMap<String, Vec<String>> = BTreeMap::new();
            qmap.insert("key".into(), vec![k.into()]);
            let req = Request::builder()
                .method("PUT")
                .uri("/host/v1/storage/write")
                .body(Full::new(Bytes::from_static(body)))
                .unwrap();
            serve(
                req,
                Selection {
                    config: &config,
                    store: &store_cfg,
                    name: "files",
                    tenant: "acme",
                    key: Some(k),
                    recursive: false,
                    query: &qmap,
                    quota: crate::storage::resolve_quota(&store_cfg, None),
                    quota_tracker: Some(&tracker),
                    db: None,
                },
            )
            .await
        }
    };
    state.lock().unwrap().fail_next_put_after_store = true;
    let err = put_with_tracker("uncertain.bin", b"123456")
        .await
        .err()
        .expect("injected 500 PUT must fail");
    assert_eq!(err.status, StatusCode::SERVICE_UNAVAILABLE);
    let lists_before = state.lock().unwrap().list_count;
    let quota_err = put_with_tracker("next.bin", b"12345")
        .await
        .err()
        .expect("rescan after dirty invalidation must enforce 10-byte quota");
    assert_eq!(quota_err.status, StatusCode::PAYLOAD_TOO_LARGE);
    assert_eq!(quota_err.code, "storage_quota_exceeded");
    assert!(
        state.lock().unwrap().list_count > lists_before,
        "next quota check must perform authoritative S3 ListObjectsV2 rescan"
    );

    // 3. Dirty invalidation on uncertain DELETE error: S3 removes the 6-byte
    //    object but returns 500. The next 8-byte PUT must rescan S3 (seeing 0
    //    bytes) and succeed!
    state.lock().unwrap().fail_next_delete_after_remove = true;
    let mut del_q = BTreeMap::new();
    del_q.insert("key".into(), vec!["uncertain.bin".into()]);
    let del_req = Request::builder()
        .method("DELETE")
        .uri("/host/v1/storage/delete")
        .body(Full::new(Bytes::new()))
        .unwrap();
    let del_err = serve(
        del_req,
        Selection {
            config: &store.config,
            store: &store.store,
            name: "files",
            tenant: "acme",
            key: Some("uncertain.bin"),
            recursive: false,
            query: &del_q,
            quota: crate::storage::resolve_quota(&store.store, None),
            quota_tracker: Some(&tracker),
            db: None,
        },
    )
    .await
    .err()
    .expect("injected 500 DELETE must fail");
    assert_eq!(del_err.status, StatusCode::SERVICE_UNAVAILABLE);
    let reply = put_with_tracker("after-del.bin", b"12345678")
        .await
        .ok()
        .expect("rescan after dirty delete must observe freed quota");
    assert_eq!(reply.status(), StatusCode::CREATED);
}

#[test]
fn strict_s3_200_xml_validation_rejects_truncated_wrong_root_and_error_xml() {
    // Valid CopyObjectResult with prolog, namespace, and entity-escaped ETag.
    let copy_ok = r#"<?xml version="1.0" encoding="UTF-8"?>
        <CopyObjectResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
            <LastModified>2026-01-01T00:00:00.000Z</LastModified>
            <ETag>&quot;abc123&quot;</ETag>
        </CopyObjectResult>"#;
    assert_eq!(
        parse_s3_200_etag(copy_ok, "CopyObject", "CopyObjectResult")
            .ok()
            .as_deref(),
        Some("\"abc123\"")
    );

    // Valid CompleteMultipartUploadResult.
    let mp_ok = r#"<?xml version="1.0" encoding="UTF-8"?><CompleteMultipartUploadResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Location>http://example</Location><Bucket>b</Bucket><Key>k</Key><ETag>"mp-1"</ETag></CompleteMultipartUploadResult>"#;
    assert_eq!(
        parse_s3_200_etag(
            mp_ok,
            "CompleteMultipartUpload",
            "CompleteMultipartUploadResult"
        )
        .ok()
        .as_deref(),
        Some("\"mp-1\"")
    );

    // Truncated XML missing closing root tag MUST be rejected.
    for truncated in [
        r#"<CopyObjectResult><ETag>"x"</ETag>"#,
        r#"<?xml version="1.0"?><CopyObjectResult><ETag>"x"</ETag><LastModified>2026"#,
        r#"<CopyObjectResult><ETag>"x"</ETag></CopyObjectResult"#,
    ] {
        let err = parse_s3_200_etag(truncated, "CopyObject", "CopyObjectResult")
            .err()
            .expect("truncated CopyObjectResult XML must be rejected");
        assert_eq!(err.status, StatusCode::INTERNAL_SERVER_ERROR);
    }
    assert!(
        parse_s3_200_etag(
            r#"<CompleteMultipartUploadResult><ETag>"x"</ETag>"#,
            "CompleteMultipartUpload",
            "CompleteMultipartUploadResult"
        )
        .is_err(),
        "truncated CompleteMultipartUploadResult XML must be rejected"
    );

    // Error responses wrapping fake <ETag>, wrong root, trailing junk, mismatched tags, empty ETag.
    let err_wrapping = r#"<Error><Code>InternalError</Code><Message>fail</Message><ETag>"fake"</ETag></Error>"#;
    assert_eq!(
        parse_s3_200_etag(err_wrapping, "CopyObject", "CopyObjectResult")
            .err()
            .expect("Error root with ETag must be rejected")
            .status,
        StatusCode::SERVICE_UNAVAILABLE
    );
    assert_eq!(
        parse_s3_200_etag(
            r#"<Error><Code>AccessDenied</Code></Error>"#,
            "CopyObject",
            "CopyObjectResult"
        )
        .err()
        .unwrap()
        .status,
        StatusCode::FORBIDDEN
    );
    for invalid in [
        r#"<WrongRoot><ETag>"x"</ETag></WrongRoot>"#,
        r#"<CopyObjectResult><ETag>"x"</ETag></CopyObjectResult><Error><Code>Bad</Code></Error>"#,
        r#"<CopyObjectResult><ETag>"x"</Wrong></CopyObjectResult>"#,
        r#"<CopyObjectResult><ETag>   </ETag></CopyObjectResult>"#,
        r#"<CopyObjectResult><ETag><Nested>"x"</Nested></ETag></CopyObjectResult>"#,
        r#"<CopyObjectResult><Error><Code>Bad</Code></Error><ETag>"x"</ETag></CopyObjectResult>"#,
        r#"<CopyObjectResult/>"#,
    ] {
        assert!(
            parse_s3_200_etag(invalid, "CopyObject", "CopyObjectResult").is_err(),
            "malformed XML must be rejected: {invalid}"
        );
    }
}

#[tokio::test]
async fn cancelled_in_flight_s3_delete_and_abort_enqueue_retry_via_drop_guard() {
    use hyper::service::service_fn;
    use hyper_util::rt::TokioIo;
    use std::sync::atomic::{AtomicUsize, Ordering};

    // Mock S3 endpoint that stalls the FIRST DELETE for each path so we can
    // drop/cancel the cleanup future mid-await, then accepts the retry attempt!
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let endpoint = format!("http://{}", listener.local_addr().unwrap());
    let delete_attempts = Arc::new(AtomicUsize::new(0));
    let abort_attempts = Arc::new(AtomicUsize::new(0));
    let (first_delete_seen_tx, first_delete_seen_rx) = tokio::sync::oneshot::channel::<()>();
    let first_delete_seen = Arc::new(Mutex::new(Some(first_delete_seen_tx)));
    let (first_abort_seen_tx, first_abort_seen_rx) = tokio::sync::oneshot::channel::<()>();
    let first_abort_seen = Arc::new(Mutex::new(Some(first_abort_seen_tx)));

    let del_cnt = delete_attempts.clone();
    let abt_cnt = abort_attempts.clone();
    let del_tx = first_delete_seen.clone();
    let abt_tx = first_abort_seen.clone();
    let server = tokio::spawn(async move {
        while let Ok((stream, _)) = listener.accept().await {
            let del_cnt = del_cnt.clone();
            let abt_cnt = abt_cnt.clone();
            let del_tx = del_tx.clone();
            let abt_tx = abt_tx.clone();
            tokio::spawn(async move {
                let svc = service_fn(move |req: Request<hyper::body::Incoming>| {
                    let del_cnt = del_cnt.clone();
                    let abt_cnt = abt_cnt.clone();
                    let del_tx = del_tx.clone();
                    let abt_tx = abt_tx.clone();
                    async move {
                        let is_abort = req
                            .uri()
                            .query()
                            .is_some_and(|q| q.contains("uploadId="));
                        if is_abort {
                            let n = abt_cnt.fetch_add(1, Ordering::SeqCst);
                            if n == 0 {
                                if let Some(tx) = abt_tx.lock().unwrap().take() {
                                    let _ = tx.send(());
                                }
                                // Stall first attempt until client cancels.
                                tokio::time::sleep(Duration::from_secs(30)).await;
                            }
                        } else {
                            let n = del_cnt.fetch_add(1, Ordering::SeqCst);
                            if n == 0 {
                                if let Some(tx) = del_tx.lock().unwrap().take() {
                                    let _ = tx.send(());
                                }
                                // Stall first attempt until client cancels.
                                tokio::time::sleep(Duration::from_secs(30)).await;
                            }
                        }
                        Ok::<_, std::convert::Infallible>(
                            Response::builder()
                                .status(StatusCode::NO_CONTENT)
                                .body(Full::new(Bytes::new()))
                                .unwrap(),
                        )
                    }
                });
                let _ = hyper::server::conn::http1::Builder::new()
                    .serve_connection(TokioIo::new(stream), svc)
                    .await;
            });
        }
    });

    let store = Store::new(&endpoint, json!({}));
    let bucket = Arc::new(Bucket::from_config(&store.store, &|_: &str| None).unwrap());

    // 1. Start delete_raw_with_retry, wait until first DELETE hits the server,
    //    then abort/drop the task mid-await! Drop guard MUST enqueue retry.
    let del_task = tokio::spawn(delete_raw_with_retry(
        bucket.clone(),
        "app/_staging/cancelled-key".into(),
    ));
    first_delete_seen_rx.await.unwrap();
    del_task.abort();
    let _ = del_task.await;

    for _ in 0..80 {
        if delete_attempts.load(Ordering::SeqCst) >= 2 {
            break;
        }
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    assert!(
        delete_attempts.load(Ordering::SeqCst) >= 2,
        "dropping in-flight delete_raw_with_retry must enqueue retry via PendingS3CleanupGuard"
    );

    // 2. Start abort_multipart_with_retry, wait until first abort hits the server,
    //    then abort/drop the task mid-await! Drop guard MUST enqueue retry.
    let abt_task = tokio::spawn(abort_multipart_with_retry(
        bucket.clone(),
        "app/_staging/cancelled-mp".into(),
        "upload-xyz".into(),
    ));
    first_abort_seen_rx.await.unwrap();
    abt_task.abort();
    let _ = abt_task.await;

    for _ in 0..80 {
        if abort_attempts.load(Ordering::SeqCst) >= 2 {
            break;
        }
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    assert!(
        abort_attempts.load(Ordering::SeqCst) >= 2,
        "dropping in-flight abort_multipart_with_retry must enqueue retry via PendingS3CleanupGuard"
    );

    server.abort();
}

#[test]
fn pg_quota_reservation_rejects_concurrent_replicas_and_applies_relative_delete_deltas() {
    let quota = crate::plan::StorageQuota {
        max_tenant_bytes: 100,
        max_tenant_objects: 1,
    };

    // Initial dirty row seeded from S3 scan (0 bytes, 0 objects).
    let initial = PgQuotaRow {
        bytes: 0,
        objects: 0,
        reserved_bytes: 0,
        reserved_objects: 0,
        dirty: true,
        stale_reservation: false,
    };
    let scanned = Some(crate::storage::TenantUsage {
        bytes: 0,
        objects: 0,
    });

    // Replica A reserves a 60-byte new object under 1-object quota.
    let (after_a_reserve, delta_a) =
        plan_pg_reservation("files", "acme", quota, initial, scanned, None, 60)
            .ok()
            .expect("replica A reservation should succeed");
    assert_eq!(after_a_reserve.bytes, 0);
    assert_eq!(after_a_reserve.objects, 0);
    assert_eq!(after_a_reserve.reserved_bytes, 60);
    assert_eq!(after_a_reserve.reserved_objects, 1);
    assert!(!after_a_reserve.dirty);

    // Replica B arrives concurrently BEFORE Replica A finishes S3 PUT.
    // Because Replica A's reservation is committed in Postgres (`reserved_objects = 1`),
    // Replica B MUST be rejected with 413 storage_quota_exceeded!
    let err_b = plan_pg_reservation("files", "acme", quota, after_a_reserve, None, None, 10)
        .err()
        .expect("concurrent replica B must be rejected by active reservation");
    assert_eq!(err_b.status, StatusCode::PAYLOAD_TOO_LARGE);
    assert_eq!(err_b.code, "storage_quota_exceeded");

    // Replica A's S3 PUT succeeds and settles: reservation moves to used counters.
    let after_a_settle = apply_pg_settle_success(after_a_reserve, delta_a);
    assert_eq!(after_a_settle.bytes, 60);
    assert_eq!(after_a_settle.objects, 1);
    assert_eq!(after_a_settle.reserved_bytes, 0);
    assert_eq!(after_a_settle.reserved_objects, 0);

    // Overwrite growing 60B -> 90B reserves only the +30B delta (0 objects).
    let (after_grow_res, delta_grow) = plan_pg_reservation(
        "files",
        "acme",
        quota,
        after_a_settle,
        None,
        Some(60),
        90,
    )
    .ok()
    .expect("in-place overwrite within 100B budget should reserve +30B");
    assert_eq!(after_grow_res.reserved_bytes, 30);
    assert_eq!(after_grow_res.reserved_objects, 0);

    // Failed S3 PUT releases reservation and marks row dirty.
    let after_fail = apply_pg_release_dirty(after_grow_res, delta_grow);
    assert_eq!(after_fail.reserved_bytes, 0);
    assert_eq!(after_fail.reserved_objects, 0);
    assert!(after_fail.dirty);

    // Relative-delta delete on a shared row with concurrent in-flight reservation:
    // Replica B deletes a 40B object while Replica A has 100B committed and 25B reserved.
    // Relative delta updates bytes/objects WITHOUT clobbering concurrent writes/reservations!
    let shared_row = PgQuotaRow {
        bytes: 100,
        objects: 2,
        reserved_bytes: 25,
        reserved_objects: 1,
        dirty: false,
        stale_reservation: false,
    };
    let after_del = apply_pg_delete_delta_row(shared_row, 40, 1);
    assert_eq!(after_del.bytes, 60);
    assert_eq!(after_del.objects, 1);
    assert_eq!(after_del.reserved_bytes, 25);
    assert_eq!(after_del.reserved_objects, 1);
    assert!(!after_del.dirty);

    // Verify SQL statements enforce atomic row locking, reservation columns, and relative deltas.
    assert!(PG_QUOTA_SCHEMA_SQL.contains("reserved_bytes BIGINT"));
    assert!(PG_QUOTA_SCHEMA_SQL.contains("reserved_objects BIGINT"));
    assert!(PG_QUOTA_LOCK_ROW_SQL.contains("FOR UPDATE"));
    assert!(PG_QUOTA_SETTLE_SUCCESS_SQL.contains("reserved_bytes - $4"));
    assert!(PG_QUOTA_APPLY_DELETE_DELTA_SQL.contains("GREATEST(0, bytes - $2)"));
    assert!(PG_QUOTA_APPLY_DELETE_DELTA_SQL.contains("GREATEST(0, objects - $3)"));
}
