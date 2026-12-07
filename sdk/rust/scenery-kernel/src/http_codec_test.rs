use super::*;
use http_body_util::Full;
use hyper::service::service_fn;
use hyper_util::rt::TokioIo;
use tokio::net::TcpListener;

fn mapping(source: &str, ty: &str) -> Mapping {
    serde_json::from_value(json!({
        "Source": source, "Name": "rest", "Target": "rest", "Type": ty,
        "Encoding": "", "Optional": ty.starts_with("optional("), "EnumValues": [],
    }))
    .unwrap()
}

/// Decodes a captured path value the way `decode_request` maps it.
fn mapped(source: &str, ty: &str, captured: &str) -> Result<Option<Value>> {
    let mapping = mapping(source, ty);
    let values = path_values(&BTreeMap::from([("rest", captured)]), &mapping)?;
    if values.is_empty() && mapping.optional {
        return Ok(None);
    }
    mapped_json(&mapping, values).map(Some)
}

#[test]
fn path_tails_join_their_segments_and_map_the_empty_capture_by_type() {
    // A `string` tail used to answer 400 for anything but one segment.
    assert_eq!(
        mapped("path_tail", "string", "a/b").unwrap(),
        Some(json!("a/b"))
    );
    assert_eq!(mapped("path_tail", "string", "").unwrap(), Some(json!("")));
    assert_eq!(
        mapped("path_tail", "string", "a").unwrap(),
        Some(json!("a"))
    );
    assert_eq!(
        mapped("path_tail", "relative_path", "docs/a%20b.txt").unwrap(),
        Some(json!("docs/a b.txt"))
    );
    assert!(mapped("path_tail", "relative_path", "").is_err());
    assert_eq!(
        mapped("path_tail", "optional(relative_path)", "").unwrap(),
        None
    );
    for hazard in [
        "a//b",
        "a/./b",
        "a/../b",
        "a/%2e%2e/b",
        "a/b%2Fc",
        "a/b%5Cc",
        "a\\b",
        "a/%00",
        // Decoding once more would produce a dot segment or a separator.
        "a/%252e%252e/b",
        "a/b%252Fc",
        "a/%zz",
    ] {
        assert!(
            mapped("path_tail", "string", hazard).is_err(),
            "accepted {hazard}"
        );
    }
    // A percent sign that decodes no further is ordinary content.
    assert_eq!(
        mapped("path_tail", "string", "50%25/off").unwrap(),
        Some(json!("50%/off"))
    );
}

#[test]
fn path_parameters_are_one_safe_segment() {
    assert_eq!(
        mapped("path", "string", "a%20b").unwrap(),
        Some(json!("a b"))
    );
    for hazard in [".", "..", "%2E%2E", "a%2Fb", "a%5Cb", "%00"] {
        assert!(
            mapped("path", "string", hazard).is_err(),
            "accepted {hazard}"
        );
    }
}

#[test]
fn framework_json_routes_require_the_json_media_type() {
    let status = |content_type: Option<&'static str>| {
        let mut headers = HeaderMap::new();
        if let Some(value) = content_type {
            headers.insert("content-type", HeaderValue::from_static(value));
        }
        require_json(&headers)
            .err()
            .map(|fault| fault.status.as_u16())
    };
    assert_eq!(status(Some("application/json")), None);
    assert_eq!(status(Some("application/json; charset=UTF-8")), None);
    // What a cross-site form can send without a preflight is refused,
    // so it cannot plant a session in the victim's browser.
    assert_eq!(status(Some("text/plain")), Some(415));
    assert_eq!(status(Some("application/x-www-form-urlencoded")), Some(415));
    assert_eq!(status(Some("multipart/form-data; boundary=x")), Some(415));
    assert_eq!(status(None), Some(415));
    assert_eq!(status(Some("application/json; charset=latin1")), Some(400));
    assert_eq!(status(Some("not a media type")), Some(400));
}

#[tokio::test]
async fn response_projects_exact_header_numbers_and_cookie_defaults() {
    let plan = serde_json::from_value(json!({
        "Status": 200, "Codec": "json", "Media": ["application/json"],
        "Body": {"Path": ["data"], "Optional": false, "DefaultEmpty": false},
        "Stream": false,
        "Options": {"MaxBytes": 1024, "CompressionAlgorithms": [], "CompressionThreshold": 0},
        "Headers": [
            {"Name": "X-Ids", "Encoding": "repeated", "Value": {"Path": ["data","ids"],"Optional": false,"DefaultEmpty":false}},
            {"Name":"X-Json","Encoding":"json","Value":{"Path":["data"],"Optional":false,"DefaultEmpty":false}},
            {"Name":"X-Missing","Encoding":"repeated","Value":{"Path":["absent"],"Optional":true,"DefaultEmpty":false}}
        ],
        "Cookies": [{
            "Cookie": {"Name":"quote","Path":"","Domain":"","MaxAge":0,"Expires":"","Secure":true,"HTTPOnly":true,"SameSite":2},
            "Value": {"Path":["cookie"],"Optional":false,"DefaultEmpty":false}
        }]
    })).unwrap();
    let outcome = Outcome {
        kind: "result".into(),
        name: "ok".into(),
        payload: values::parse(br#"{"cookie":"two words","data":{"ids":[9007199254740993,2]}}"#)
            .unwrap(),
        stream: None,
        object: None,
        events: None,
        worker: None,
    };
    let response = encode_response(&plan, outcome, &HeaderMap::new())
        .unwrap_or_else(|fault| panic!("encoding returned {}", fault.code));
    assert_eq!(response.status(), StatusCode::OK);
    assert_eq!(
        response.headers()["x-json"],
        r#"{"ids":[9007199254740993,2]}"#
    );
    assert_eq!(
        response
            .headers()
            .get_all("x-ids")
            .iter()
            .collect::<Vec<_>>(),
        ["9007199254740993", "2"]
    );
    assert!(!response.headers().contains_key("x-missing"));
    assert_eq!(
        response.headers()["set-cookie"],
        "quote=two%20words; Path=/; HttpOnly; Secure; SameSite=Lax"
    );
    assert_eq!(
        response.into_body().collect().await.unwrap().to_bytes(),
        r#"{"ids":[9007199254740993,2]}"#
    );
}

async fn incoming_bytes(payload: Bytes) -> Result<Incoming> {
    let listener = TcpListener::bind("127.0.0.1:0").await?;
    let addr = listener.local_addr()?;
    let (tx, rx) = tokio::sync::oneshot::channel();
    let server = tokio::spawn(async move {
        let (socket, _) = listener.accept().await.unwrap();
        let tx = std::sync::Mutex::new(Some(tx));
        let service = service_fn(move |req: hyper::Request<Incoming>| {
            if let Some(tx) = tx.lock().unwrap().take() {
                let _ = tx.send(req.into_body());
            }
            async { Ok::<_, std::convert::Infallible>(crate::host::empty(StatusCode::OK)) }
        });
        let _ = hyper::server::conn::http1::Builder::new()
            .serve_connection(TokioIo::new(socket), service)
            .await;
    });
    let stream = tokio::net::TcpStream::connect(addr).await?;
    let (mut sender, conn) = hyper::client::conn::http1::handshake(TokioIo::new(stream)).await?;
    tokio::spawn(conn);
    let req = hyper::Request::post("http://localhost/").body(Full::new(payload))?;
    let _ = sender.send_request(req).await;
    let body = rx.await?;
    server.abort();
    Ok(body)
}

#[tokio::test]
async fn streaming_responses_negotiate_gzip_and_reject_unacceptable_encodings() -> Result<()> {
    let plan: ResponsePlan = serde_json::from_value(json!({
        "Status": 200, "Codec": "bytes", "Media": ["text/plain"],
        "Body": {"Path": [], "Optional": false, "DefaultEmpty": false},
        "Stream": true,
        "Options": {"MaxBytes": 16384, "CompressionAlgorithms": ["gzip"], "CompressionThreshold": 16},
        "Headers": [], "Cookies": []
    }))?;
    let raw = Bytes::from("hello streaming gzip compression world ".repeat(20));

    let incoming = incoming_bytes(raw.clone()).await?;
    let outcome = Outcome {
        kind: "result".into(),
        name: "ok".into(),
        payload: json!(null),
        stream: Some(crate::abi::Stream::for_test(incoming, raw.len() as u64)),
        object: None,
        events: None,
        worker: None,
    };
    let mut headers = HeaderMap::new();
    headers.insert("accept-encoding", HeaderValue::from_static("gzip"));
    let response = encode_response(&plan, outcome, &headers)
        .unwrap_or_else(|fault| panic!("streaming gzip failed: {}", fault.code));
    assert_eq!(response.headers()["content-encoding"], "gzip");
    assert_eq!(response.headers()["vary"], "Accept-Encoding");
    assert!(!response.headers().contains_key("content-length"));
    let compressed = response.into_body().collect().await?.to_bytes();
    let mut decoded = Vec::new();
    GzDecoder::new(&compressed[..]).read_to_end(&mut decoded)?;
    assert_eq!(decoded, raw);

    let incoming = incoming_bytes(raw.clone()).await?;
    let outcome = Outcome {
        kind: "result".into(),
        name: "ok".into(),
        payload: json!(null),
        stream: Some(crate::abi::Stream::for_test(incoming, raw.len() as u64)),
        object: None,
        events: None,
        worker: None,
    };
    let mut reject = HeaderMap::new();
    reject.insert(
        "accept-encoding",
        HeaderValue::from_static("br;q=1, identity;q=0"),
    );
    let Err(fault) = encode_response(&plan, outcome, &reject) else {
        panic!("expected 406 not acceptable for identity;q=0 without gzip");
    };
    assert_eq!(fault.status, StatusCode::NOT_ACCEPTABLE);
    Ok(())
}

#[tokio::test]
async fn request_and_response_media_type_parameters_are_matched() -> Result<()> {
    let body_plan: crate::plan::BodyPlan = serde_json::from_value(json!({
        "Codec": "json",
        "Target": "",
        "Include": [],
        "Except": [],
        "AcceptedMediaTypes": ["application/json; profile=v1"],
        "SupportedContentEncoding": [],
        "MaxCompressedBytes": 0,
        "MaxDecompressedBytes": 0,
        "MaxMultipartParts": 0,
        "Fields": [],
        "MultipartParts": []
    }))?;

    let mut mismatch = Request::builder()
        .method("POST")
        .uri("/")
        .header(
            "content-type",
            "application/json; charset=utf-8; profile=v2",
        )
        .body(incoming_bytes(Bytes::from_static(br#"{"ok":true}"#)).await?)?;
    let Err(fault) = decode_body(mismatch, &body_plan).await else {
        panic!("mismatched media type parameter must return 415");
    };
    assert_eq!(fault.status, StatusCode::UNSUPPORTED_MEDIA_TYPE);

    mismatch = Request::builder()
        .method("POST")
        .uri("/")
        .header(
            "content-type",
            "application/json; profile=v1; charset=utf-8",
        )
        .body(incoming_bytes(Bytes::from_static(br#"{"ok":true}"#)).await?)?;
    let decoded = decode_body(mismatch, &body_plan)
        .await
        .unwrap_or_else(|fault| panic!("matching parameter failed: {}", fault.code));
    assert_eq!(decoded["ok"], true);

    let response_plan: ResponsePlan = serde_json::from_value(json!({
        "Status": 200, "Codec": "json", "Media": ["application/json; profile=v1"],
        "Body": {"Path": ["data"], "Optional": false, "DefaultEmpty": false},
        "Stream": false,
        "Options": {"MaxBytes": 1024, "CompressionAlgorithms": [], "CompressionThreshold": 0},
        "Headers": [], "Cookies": []
    }))?;
    let make_outcome = || Outcome {
        kind: "result".into(),
        name: "ok".into(),
        payload: values::parse(br#"{"data":{"ok":true}}"#).unwrap(),
        stream: None,
        object: None,
        events: None,
        worker: None,
    };

    let mut wrong_accept = HeaderMap::new();
    wrong_accept.insert(
        "accept",
        HeaderValue::from_static("application/json; profile=v2"),
    );
    let Err(fault) = encode_response(&response_plan, make_outcome(), &wrong_accept) else {
        panic!("mismatched Accept parameter must return 406");
    };
    assert_eq!(fault.status, StatusCode::NOT_ACCEPTABLE);

    for accept in ["application/json; profile=v1", "application/json"] {
        let mut headers = HeaderMap::new();
        headers.insert("accept", HeaderValue::from_static(accept));
        let reply = encode_response(&response_plan, make_outcome(), &headers)
            .unwrap_or_else(|fault| panic!("Accept={accept} failed: {}", fault.code));
        assert_eq!(
            reply.headers()["content-type"],
            "application/json; profile=v1"
        );
    }
    Ok(())
}

#[tokio::test]
async fn gzip_request_body_rejects_trailing_bytes_and_second_member() -> Result<()> {
    let body_plan: crate::plan::BodyPlan = serde_json::from_value(json!({
        "Codec": "json",
        "Target": "",
        "Include": [],
        "Except": [],
        "AcceptedMediaTypes": ["application/json"],
        "SupportedContentEncoding": ["gzip"],
        "MaxCompressedBytes": 4096,
        "MaxDecompressedBytes": 4096,
        "MaxMultipartParts": 0,
        "Fields": [],
        "MultipartParts": []
    }))?;
    let gzip_member = |raw: &[u8]| -> Vec<u8> {
        let mut encoder = GzEncoder::new(Vec::new(), Compression::default());
        encoder.write_all(raw).unwrap();
        encoder.finish().unwrap()
    };
    let valid = gzip_member(br#"{"ok":true}"#);

    let ok_req = Request::builder()
        .method("POST")
        .uri("/")
        .header("content-type", "application/json")
        .header("content-encoding", "gzip")
        .body(incoming_bytes(Bytes::from(valid.clone())).await?)?;
    let decoded = decode_body(ok_req, &body_plan)
        .await
        .unwrap_or_else(|fault| panic!("valid gzip failed: {}", fault.code));
    assert_eq!(decoded["ok"], true);

    let mut with_trailing = valid.clone();
    with_trailing.extend_from_slice(b"trailing");
    let trailing_req = Request::builder()
        .method("POST")
        .uri("/")
        .header("content-type", "application/json")
        .header("content-encoding", "gzip")
        .body(incoming_bytes(Bytes::from(with_trailing)).await?)?;
    let Err(fault) = decode_body(trailing_req, &body_plan).await else {
        panic!("gzip payload with trailing bytes was accepted");
    };
    assert_eq!(fault.status, StatusCode::BAD_REQUEST);

    let mut two_members = valid;
    two_members.extend_from_slice(&gzip_member(br#"{"second":true}"#));
    let multi_req = Request::builder()
        .method("POST")
        .uri("/")
        .header("content-type", "application/json")
        .header("content-encoding", "gzip")
        .body(incoming_bytes(Bytes::from(two_members)).await?)?;
    let Err(fault) = decode_body(multi_req, &body_plan).await else {
        panic!("multi-member gzip payload was accepted");
    };
    assert_eq!(fault.status, StatusCode::BAD_REQUEST);
    Ok(())
}

#[tokio::test]
async fn mime_structured_suffix_and_encoding_negotiation_match_contract_rules() -> Result<()> {
    let problem_body: crate::plan::BodyPlan = serde_json::from_value(json!({
        "Codec": "problem_json",
        "Target": "",
        "Include": [],
        "Except": [],
        "AcceptedMediaTypes": ["application/problem+json"],
        "SupportedContentEncoding": ["gzip"],
        "MaxCompressedBytes": 4096,
        "MaxDecompressedBytes": 4096,
        "MaxMultipartParts": 0,
        "Fields": [],
        "MultipartParts": []
    }))?;
    let wrong_suffix = Request::builder()
        .method("POST")
        .uri("/")
        .header("content-type", "application/problem+xml")
        .body(incoming_bytes(Bytes::from_static(br#"{"title":"err"}"#)).await?)?;
    let Err(fault) = decode_body(wrong_suffix, &problem_body).await else {
        panic!("application/problem+xml must not match application/problem+json");
    };
    assert_eq!(fault.status, StatusCode::UNSUPPORTED_MEDIA_TYPE);

    for bad_encodings in [vec!["gzip", "gzip"], vec!["gzip, identity"]] {
        let mut builder = Request::builder()
            .method("POST")
            .uri("/")
            .header("content-type", "application/problem+json");
        for enc in bad_encodings {
            builder = builder.header("content-encoding", enc);
        }
        let req = builder.body(incoming_bytes(Bytes::from_static(br#"{"ok":true}"#)).await?)?;
        let Err(fault) = decode_body(req, &problem_body).await else {
            panic!("multiple content-encodings must be rejected");
        };
        assert_eq!(fault.status, StatusCode::BAD_REQUEST);
    }

    let problem_resp: ResponsePlan = serde_json::from_value(json!({
        "Status": 400, "Codec": "problem_json", "Media": ["application/problem+json"],
        "Body": {"Path": ["data"], "Optional": false, "DefaultEmpty": false},
        "Stream": false,
        "Options": {"MaxBytes": 1024, "CompressionAlgorithms": ["gzip"], "CompressionThreshold": 8},
        "Headers": [], "Cookies": []
    }))?;
    let make_outcome = || Outcome {
        kind: "result".into(),
        name: "ok".into(),
        payload: values::parse(br#"{"data":{"detail":"long enough for compression threshold"}}"#)
            .unwrap(),
        stream: None,
        object: None,
        events: None,
        worker: None,
    };

    let mut accept_xml = HeaderMap::new();
    accept_xml.insert(
        "accept",
        HeaderValue::from_static("application/problem+xml"),
    );
    assert!(encode_response(&problem_resp, make_outcome(), &accept_xml).is_err());

    // gzip;q=0.5 leaves implicit identity at q=1.0, so identity wins over gzip.
    let mut low_gzip = HeaderMap::new();
    low_gzip.insert("accept-encoding", HeaderValue::from_static("gzip;q=0.5"));
    let reply = encode_response(&problem_resp, make_outcome(), &low_gzip)
        .unwrap_or_else(|fault| panic!("gzip;q=0.5 failed: {}", fault.code));
    assert!(!reply.headers().contains_key("content-encoding"));

    // Duplicate coding uses the last occurrence: q=1 then q=0 leaves identity.
    let mut last_wins = HeaderMap::new();
    last_wins.insert(
        "accept-encoding",
        HeaderValue::from_static("gzip;q=1, gzip;q=0"),
    );
    let reply = encode_response(&problem_resp, make_outcome(), &last_wins)
        .unwrap_or_else(|fault| panic!("duplicate gzip failed: {}", fault.code));
    assert!(!reply.headers().contains_key("content-encoding"));

    // Unknown parameter -> 406.
    let mut bad_param = HeaderMap::new();
    bad_param.insert("accept-encoding", HeaderValue::from_static("br;other=x"));
    assert_eq!(
        encode_response(&problem_resp, make_outcome(), &bad_param)
            .err()
            .map(|f| f.status),
        Some(StatusCode::NOT_ACCEPTABLE)
    );

    // Case-insensitive Q=0 across multiple Accept-Encoding header lines -> 406.
    let mut upper_q = HeaderMap::new();
    upper_q.append("accept-encoding", HeaderValue::from_static("gzip; Q=0"));
    upper_q.append("accept-encoding", HeaderValue::from_static("identity; Q=0"));
    assert_eq!(
        encode_response(&problem_resp, make_outcome(), &upper_q)
            .err()
            .map(|f| f.status),
        Some(StatusCode::NOT_ACCEPTABLE)
    );
    let mut nan_q = HeaderMap::new();
    nan_q.insert("accept-encoding", HeaderValue::from_static("gzip;q=NaN"));
    assert_eq!(
        encode_response(&problem_resp, make_outcome(), &nan_q)
            .err()
            .map(|f| f.status),
        Some(StatusCode::NOT_ACCEPTABLE)
    );

    // When identity is rejected (q=0), gzip is required even below threshold.
    let small_resp: ResponsePlan = serde_json::from_value(json!({
        "Status": 200, "Codec": "json", "Media": ["application/json"],
        "Body": {"Path": ["data"], "Optional": false, "DefaultEmpty": false},
        "Stream": false,
        "Options": {"MaxBytes": 1024, "CompressionAlgorithms": ["gzip"], "CompressionThreshold": 4096},
        "Headers": [], "Cookies": []
    }))?;
    let mut force_gzip = HeaderMap::new();
    force_gzip.insert(
        "accept-encoding",
        HeaderValue::from_static("gzip;q=0.5, identity;q=0"),
    );
    let reply = encode_response(&small_resp, make_outcome(), &force_gzip)
        .unwrap_or_else(|fault| panic!("forced gzip failed: {}", fault.code));
    assert_eq!(reply.headers()["content-encoding"], "gzip");
    Ok(())
}

#[test]
fn runtime_parity_v1_http_negotiation() {
    let raw = std::fs::read_to_string(
        std::path::Path::new(env!("CARGO_MANIFEST_DIR"))
            .join("../../../internal/contract/testdata/runtime-parity-v1.json"),
    )
    .expect("read runtime-parity-v1.json");
    let doc: Value = serde_json::from_str(&raw).expect("parse runtime-parity-v1.json");
    let cases = doc["http_negotiation"]
        .as_array()
        .expect("http_negotiation array");
    for case in cases {
        let name = case["name"].as_str().unwrap();
        let mut headers = HeaderMap::new();
        for line in case["accept"].as_array().unwrap() {
            headers.append(
                "accept",
                HeaderValue::from_str(line.as_str().unwrap()).unwrap(),
            );
        }
        let offered: Vec<String> = case["offered"]
            .as_array()
            .unwrap()
            .iter()
            .map(|v| v.as_str().unwrap().to_string())
            .collect();
        let reject = case["reject"].as_bool().unwrap_or(false);
        let result = negotiate_media(&headers, &offered);
        if reject {
            assert!(
                result.is_none(),
                "parity case {name}: expected rejection, got {:?}",
                result
            );
        } else {
            let want = case["want_media"].as_str().unwrap();
            let got = result.unwrap_or_else(|| panic!("parity case {name}: expected {want}, got None"));
            assert_eq!(got, want, "parity case {name}");
        }
    }
}

#[tokio::test]
async fn decode_body_rejects_oversize_content_length_stream_and_gzip_as_413() -> Result<()> {
    let bytes_plan: crate::plan::BodyPlan = serde_json::from_value(json!({
        "Codec": "bytes",
        "Target": "content",
        "Include": [],
        "Except": [],
        "AcceptedMediaTypes": ["application/octet-stream"],
        "SupportedContentEncoding": ["gzip"],
        "MaxCompressedBytes": 209715200,
        "MaxDecompressedBytes": 209715200,
        "MaxMultipartParts": 0,
        "MultipartParts": [],
        "Fields": []
    }))?;

    let budget = BodyBudget::with_bytes(DEFAULT_BODY_BUDGET_BYTES);
    // 1. A Content-Length above the declared 200 MiB bytes limit returns 413 before buffering.
    let incoming = incoming_bytes(Bytes::new()).await?;
    let oversized_len = (209715200_usize + 1).to_string();
    let req = hyper::Request::post("http://localhost/upload")
        .header("content-type", "application/octet-stream")
        .header("content-length", oversized_len)
        .body(incoming)?;
    let Err(fault) = decode_body_with_budget(req, &bytes_plan, &budget, true).await else {
        panic!("expected 413 payload_too_large for Content-Length above declared 200 MiB limit");
    };
    assert_eq!(fault.status, StatusCode::PAYLOAD_TOO_LARGE);
    assert_eq!(fault.code, "transport.payload_too_large");

    // 1b. Exhausted host-wide body budget returns 503 overloaded before buffering.
    let tiny_budget = BodyBudget::with_bytes(1024);
    let _held = tiny_budget.try_acquire(1024).ok().expect("acquire full tiny budget");
    let incoming = incoming_bytes(Bytes::from_static(b"hello")).await?;
    let req = hyper::Request::post("http://localhost/upload")
        .header("content-type", "application/octet-stream")
        .header("content-length", "5")
        .body(incoming)?;
    let Err(fault) = decode_body_with_budget(req, &bytes_plan, &tiny_budget, true).await else {
        panic!("expected 503 transport.overloaded when body budget is exhausted");
    };
    assert_eq!(fault.status, StatusCode::SERVICE_UNAVAILABLE);
    assert_eq!(fault.code, "transport.overloaded");

    // 1c. Chunked upload without Content-Length hits 503 before allocating past budget.
    let small_budget = BodyBudget::with_bytes(2048);
    let incoming = incoming_bytes(Bytes::from(vec![b'x'; 4096])).await?;
    let req = hyper::Request::post("http://localhost/upload")
        .header("content-type", "application/octet-stream")
        .body(incoming)?;
    let Err(fault) = decode_body_with_budget(req, &bytes_plan, &small_budget, true).await else {
        panic!("expected 503 transport.overloaded for chunked upload exceeding budget");
    };
    assert_eq!(fault.status, StatusCode::SERVICE_UNAVAILABLE);
    assert_eq!(fault.code, "transport.overloaded");

    // 2. A streamed body exceeding MaxDecompressedBytes returns 413.
    let small_plan: crate::plan::BodyPlan = serde_json::from_value(json!({
        "Codec": "bytes",
        "Target": "content",
        "Include": [],
        "Except": [],
        "AcceptedMediaTypes": ["application/octet-stream"],
        "SupportedContentEncoding": ["gzip"],
        "MaxCompressedBytes": 64,
        "MaxDecompressedBytes": 32,
        "MaxMultipartParts": 0,
        "MultipartParts": [],
        "Fields": []
    }))?;
    let incoming = incoming_bytes(Bytes::from(vec![b'a'; 33])).await?;
    let req = hyper::Request::post("http://localhost/upload")
        .header("content-type", "application/octet-stream")
        .body(incoming)?;
    let Err(fault) = decode_body_with_budget(req, &small_plan, &budget, true).await else {
        panic!("expected 413 for streamed body above limit");
    };
    assert_eq!(fault.status, StatusCode::PAYLOAD_TOO_LARGE);
    assert_eq!(fault.code, "transport.payload_too_large");

    // 3. A gzip body that decompresses past MaxDecompressedBytes returns 413 (not 400).
    let mut encoder = GzEncoder::new(Vec::new(), Compression::default());
    encoder.write_all(&vec![b'z'; 64])?;
    let gz = encoder.finish()?;
    assert!(gz.len() <= 64);
    let incoming = incoming_bytes(Bytes::from(gz)).await?;
    let req = hyper::Request::post("http://localhost/upload")
        .header("content-type", "application/octet-stream")
        .header("content-encoding", "gzip")
        .body(incoming)?;
    let Err(fault) = decode_body_with_budget(req, &small_plan, &budget, true).await else {
        panic!("expected 413 for gzip body expanding past decompressed limit");
    };
    assert_eq!(fault.status, StatusCode::PAYLOAD_TOO_LARGE);
    assert_eq!(fault.code, "transport.payload_too_large");
    Ok(())
}

async fn incoming_stream_bytes(
    payload: Bytes,
) -> Result<(Incoming, tokio::sync::oneshot::Sender<()>)> {
    let listener = TcpListener::bind("127.0.0.1:0").await?;
    let addr = listener.local_addr()?;
    let (tx, rx) = tokio::sync::oneshot::channel();
    let (done_tx, done_rx) = tokio::sync::oneshot::channel::<()>();
    tokio::spawn(async move {
        let Ok((socket, _)) = listener.accept().await else {
            return;
        };
        let tx = std::sync::Mutex::new(Some(tx));
        let done_rx = std::sync::Mutex::new(Some(done_rx));
        let service = service_fn(move |req: hyper::Request<Incoming>| {
            if let Some(tx) = tx.lock().unwrap().take() {
                let _ = tx.send(req.into_body());
            }
            let wait = done_rx.lock().unwrap().take();
            async move {
                if let Some(wait) = wait {
                    let _ = wait.await;
                }
                Ok::<_, std::convert::Infallible>(crate::host::empty(StatusCode::OK))
            }
        });
        let _ = hyper::server::conn::http1::Builder::new()
            .serve_connection(TokioIo::new(socket), service)
            .await;
    });
    tokio::spawn(async move {
        let Ok(stream) = tokio::net::TcpStream::connect(addr).await else {
            return;
        };
        let Ok((mut sender, conn)) = hyper::client::conn::http1::handshake(TokioIo::new(stream)).await
        else {
            return;
        };
        tokio::spawn(conn);
        let req = hyper::Request::post("http://localhost/")
            .body(Full::new(payload))
            .unwrap();
        let _ = sender.send_request(req).await;
    });
    Ok((rx.await?, done_tx))
}

async fn incoming_chunked_stream_bytes(
    chunks: Vec<Bytes>,
) -> Result<(Incoming, tokio::sync::oneshot::Sender<()>)> {
    let listener = TcpListener::bind("127.0.0.1:0").await?;
    let addr = listener.local_addr()?;
    let (tx, rx) = tokio::sync::oneshot::channel();
    let (done_tx, done_rx) = tokio::sync::oneshot::channel::<()>();
    tokio::spawn(async move {
        let Ok((socket, _)) = listener.accept().await else {
            return;
        };
        let tx = std::sync::Mutex::new(Some(tx));
        let done_rx = std::sync::Mutex::new(Some(done_rx));
        let service = service_fn(move |req: hyper::Request<Incoming>| {
            if let Some(tx) = tx.lock().unwrap().take() {
                let _ = tx.send(req.into_body());
            }
            let wait = done_rx.lock().unwrap().take();
            async move {
                if let Some(wait) = wait {
                    let _ = wait.await;
                }
                Ok::<_, std::convert::Infallible>(crate::host::empty(StatusCode::OK))
            }
        });
        let _ = hyper::server::conn::http1::Builder::new()
            .serve_connection(TokioIo::new(socket), service)
            .await;
    });
    tokio::spawn(async move {
        let Ok(stream) = tokio::net::TcpStream::connect(addr).await else {
            return;
        };
        let Ok((mut sender, conn)) = hyper::client::conn::http1::handshake(TokioIo::new(stream)).await
        else {
            return;
        };
        tokio::spawn(conn);
        let stream = futures_util::stream::iter(
            chunks
                .into_iter()
                .map(|b| Ok::<_, std::convert::Infallible>(hyper::body::Frame::data(b))),
        );
        let body = http_body_util::StreamBody::new(stream);
        let req = hyper::Request::post("http://localhost/")
            .header("transfer-encoding", "chunked")
            .body(body)
            .unwrap();
        let _ = sender.send_request(req).await;
    });
    Ok((rx.await?, done_tx))
}

#[tokio::test]
async fn staged_upload_streams_without_ram_budget_supports_chunked_gzip_and_budget() -> Result<()> {
    use sha2::{Digest, Sha256};

    let service: crate::plan::Service = serde_json::from_value(json!({
        "Address": "drive/service/drive",
        "Module": "drive",
        "Name": "drive",
        "Process": "drive",
        "Runtime": "go",
        "Operations": {},
        "Clients": {},
        "Bindings": [],
        "Durable": {},
        "Schedules": [],
        "Stores": {}
    }))?;
    let plan: crate::plan::BodyPlan = serde_json::from_value(json!({
        "Codec": "bytes",
        "Target": "content",
        "Include": [],
        "Except": [],
        "AcceptedMediaTypes": ["application/octet-stream"],
        "SupportedContentEncoding": ["gzip"],
        "MaxCompressedBytes": 262144,
        "MaxDecompressedBytes": 262144,
        "MaxMultipartParts": 0,
        "MultipartParts": [],
        "Fields": [],
        "Staged": true
    }))?;
    let uploads = crate::storage::StagedUploads::default();
    let staging_budget = crate::storage::StagingBudget::with_limits(2, 512 << 10);

    // 1. Streaming 128 KiB upload succeeds even when BodyBudget is completely exhausted (0 bytes free).
    let tiny_budget = BodyBudget::with_bytes(1024);
    let _held = tiny_budget.try_acquire(1024).ok().expect("exhaust budget");
    let big_payload = vec![0x5Au8; 128 << 10];
    let want_sha = crate::process::hex(&Sha256::digest(&big_payload));
    let (incoming, _done1) = incoming_stream_bytes(Bytes::from(big_payload.clone())).await?;
    let req = hyper::Request::post("http://localhost/upload")
        .header("content-type", "application/octet-stream")
        .header("content-disposition", "attachment; filename=\"../dir/scene.glb\"")
        .body(incoming)?;
    let (value, streamed, staged_guard, permit) = decode_body_with_staging(
        req,
        &plan,
        &tiny_budget,
        true,
        Some(StagingOptions {
            uploads: &uploads,
            budget: &staging_budget,
            service: &service,
            tenant_id: Some("tenant-a".into()),
        }),
    )
    .await
    .map_err(|f| anyhow::anyhow!("staged decode failed: {} {}", f.status, f.code))?;
    assert_eq!(value, json!(""));
    assert!(streamed.is_none());
    assert!(permit.is_none());
    let guard = staged_guard.expect("expected staged upload guard");
    assert_eq!(guard.meta.size, big_payload.len() as u64);
    assert_eq!(guard.meta.sha256, want_sha);
    assert_eq!(guard.meta.content_type, "application/octet-stream");
    assert_eq!(guard.meta.tenant_id.as_deref(), Some("tenant-a"));
    assert_eq!(guard.meta.filename.as_deref(), Some("scene.glb"));
    // Unbound / cross-scope discard is rejected with 404.
    let foreign_err = uploads
        .discard(&guard.meta.staging_id, "scope-other", &service.address)
        .await
        .unwrap_err();
    assert_eq!(foreign_err.status, StatusCode::NOT_FOUND);
    // Cleanup removes the uncommitted staged entry and releases staging budget.
    guard.cleanup().await;

    // 2. Chunked gzip upload WITHOUT Content-Length streams incrementally through
    //    flate2::write::GzDecoder directly to staging with zero RAM BodyBudget!
    let mut raw_text = Vec::with_capacity(8192);
    for i in 0..8192u32 {
        raw_text.push(((i.wrapping_mul(31) ^ (i >> 3)) & 0xff) as u8);
    }
    let mut enc = GzEncoder::new(Vec::new(), Compression::default());
    enc.write_all(&raw_text)?;
    let compressed = enc.finish()?;
    let chunked_parts: Vec<Bytes> = compressed
        .chunks(64)
        .map(Bytes::copy_from_slice)
        .collect();
    assert!(chunked_parts.len() > 2, "must exercise multi-chunk streaming");
    let (incoming, _done2) = incoming_chunked_stream_bytes(chunked_parts).await?;
    let req = hyper::Request::post("http://localhost/upload")
        .header("content-type", "application/octet-stream")
        .header("content-encoding", "gzip")
        .body(incoming)?;
    assert!(
        req.headers().get(hyper::header::CONTENT_LENGTH).is_none(),
        "chunked upload must have no Content-Length"
    );
    let (_, _, staged_guard, _) = decode_body_with_staging(
        req,
        &plan,
        &tiny_budget,
        true,
        Some(StagingOptions {
            uploads: &uploads,
            budget: &staging_budget,
            service: &service,
            tenant_id: Some("tenant-a".into()),
        }),
    )
    .await
    .map_err(|f| anyhow::anyhow!("chunked gzip staged decode failed: {} {}", f.status, f.code))?;
    let guard = staged_guard.expect("expected chunked gzip staged upload");
    assert_eq!(guard.meta.size, raw_text.len() as u64);
    assert_eq!(
        guard.meta.sha256,
        crate::process::hex(&Sha256::digest(&raw_text))
    );
    guard.cleanup().await;

    // 3. Gzip bomb exceeding MaxDecompressedBytes returns 413 cleanly.
    let tight_plan: crate::plan::BodyPlan = serde_json::from_value(json!({
        "Codec": "bytes",
        "Target": "content",
        "Include": [],
        "Except": [],
        "AcceptedMediaTypes": ["application/octet-stream"],
        "SupportedContentEncoding": ["gzip"],
        "MaxCompressedBytes": 65536,
        "MaxDecompressedBytes": 128,
        "MaxMultipartParts": 0,
        "MultipartParts": [],
        "Fields": [],
        "Staged": true
    }))?;
    let (incoming, _done3) = incoming_stream_bytes(Bytes::from(compressed)).await?;
    let req = hyper::Request::post("http://localhost/upload")
        .header("content-type", "application/octet-stream")
        .header("content-encoding", "gzip")
        .body(incoming)?;
    let Err(fault) = decode_body_with_staging(
        req,
        &tight_plan,
        &tiny_budget,
        true,
        Some(StagingOptions {
            uploads: &uploads,
            budget: &staging_budget,
            service: &service,
            tenant_id: None,
        }),
    )
    .await
    else {
        panic!("expected 413 for staged gzip bomb");
    };
    assert_eq!(fault.status, StatusCode::PAYLOAD_TOO_LARGE);
    assert_eq!(fault.code, "transport.payload_too_large");

    // 4. Exhausted StagingBudget rejects new staged uploads with 503 before opening writer.
    let saturated_budget = crate::storage::StagingBudget::with_limits(1, 2048);
    let _held_staging = saturated_budget.try_acquire(0).ok().unwrap();
    let (incoming, _done4) = incoming_stream_bytes(Bytes::from_static(b"hello")).await?;
    let req = hyper::Request::post("http://localhost/upload")
        .header("content-type", "application/octet-stream")
        .body(incoming)?;
    let Err(fault) = decode_body_with_staging(
        req,
        &plan,
        &tiny_budget,
        true,
        Some(StagingOptions {
            uploads: &uploads,
            budget: &saturated_budget,
            service: &service,
            tenant_id: None,
        }),
    )
    .await
    else {
        panic!("expected 503 when StagingBudget concurrency is exhausted");
    };
    assert_eq!(fault.status, StatusCode::SERVICE_UNAVAILABLE);
    assert_eq!(fault.code, "transport.overloaded");
    Ok(())
}

#[tokio::test]
async fn non_staged_bytes_route_never_activates_staging_and_delivers_raw_bytes() -> Result<()> {
    let service: crate::plan::Service = serde_json::from_value(json!({
        "Address": "drive/service/drive",
        "Module": "drive",
        "Name": "drive",
        "Process": "drive",
        "Runtime": "go",
        "Operations": {},
        "Clients": {},
        "Bindings": [],
        "Durable": {},
        "Schedules": [],
        "Stores": {}
    }))?;
    // Non-staged bytes route (`Staged: false`).
    let non_staged_plan: crate::plan::BodyPlan = serde_json::from_value(json!({
        "Codec": "bytes",
        "Target": "content",
        "Include": [],
        "Except": [],
        "AcceptedMediaTypes": ["application/octet-stream"],
        "SupportedContentEncoding": [],
        "MaxCompressedBytes": 33554432,
        "MaxDecompressedBytes": 33554432,
        "MaxMultipartParts": 0,
        "MultipartParts": [],
        "Fields": [],
        "Staged": false
    }))?;
    let uploads = crate::storage::StagedUploads::default();
    let staging_budget = crate::storage::StagingBudget::with_limits(2, 64 << 20);
    let ram_budget = BodyBudget::with_bytes(64 << 20);

    // Payload exceeding MAX_ENVELOPE_RAW_BYTES (~23.8 MiB) must use existing
    // binary Worker ABI stream delivery (`streamed.is_some()`), NEVER staging!
    let big_len = MAX_ENVELOPE_RAW_BYTES + 1024;
    let payload = vec![0x42u8; big_len];
    let (incoming, _done) = incoming_stream_bytes(Bytes::from(payload)).await?;
    let req = hyper::Request::post("http://localhost/raw")
        .header("content-type", "application/octet-stream")
        .header("content-length", big_len.to_string())
        .body(incoming)?;
    let (value, streamed, staged_guard, permit) = decode_body_with_staging(
        req,
        &non_staged_plan,
        &ram_budget,
        true,
        Some(StagingOptions {
            uploads: &uploads,
            budget: &staging_budget,
            service: &service,
            tenant_id: None,
        }),
    )
    .await
    .map_err(|f| anyhow::anyhow!("non-staged raw decode failed: {} {}", f.status, f.code))?;
    assert_eq!(value, json!(""));
    assert!(staged_guard.is_none(), "non-staged route must NOT stage uploads");
    let (chunks, len) = streamed.expect("non-staged route must deliver binary Worker ABI stream");
    assert_eq!(len, big_len);
    assert_eq!(chunks.iter().map(Bytes::len).sum::<usize>(), big_len);
    assert!(permit.is_some());
    Ok(())
}
