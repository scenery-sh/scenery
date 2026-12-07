use std::convert::Infallible;
use std::sync::Arc;

use anyhow::{Result, ensure};
use base64::{Engine as _, engine::general_purpose::STANDARD};
use hyper::{Method, Request, StatusCode, body::Incoming, service::service_fn};
use hyper_util::rt::TokioIo;
use serde_json::{Value, json};
use tokio::net::TcpListener;
use tokio_util::sync::CancellationToken;

use crate::auth::Authentication;
use crate::host::{Host, Reply, empty, json_reply};
use crate::plan::Bundle;
use crate::process::BuildIdentity;
use crate::supervisor::Generation;
use crate::{assistant, durable, gateway, transport};

/// A browser sends `text/plain` and form bodies cross-site without asking.
/// The JSON routes must refuse them before they touch a session, and answer
/// the preflight of the origins the application trusts.
#[tokio::test]
async fn auth_routes_refuse_cross_site_forms_and_answer_trusted_origins() -> Result<()> {
    let app = TcpListener::bind("127.0.0.1:0").await?;
    let base = format!("http://{}", app.local_addr()?);
    let (host, generation) = auth_host_with_options(&base, "http://127.0.0.1:9", true, false, true)?;
    let mut host = Arc::try_unwrap(host).ok().expect("unshared host");
    host.origins = gateway::Origins::new("https://app.example", false);
    let host = Arc::new(host);
    let app_server = serve(app, move |request| {
        let (host, generation) = (host.clone(), generation.clone());
        async move { gateway::ingress(&host, generation, request, false).await }
    });
    let http = reqwest::Client::builder().no_proxy().build()?;
    let forged = r#"{"email":"attacker@evil.test","password":"attacker-pass-123","x":"="}"#;
    for route in ["login/email", "signup/email", "email-verification/confirm"] {
        for media in [
            Some("text/plain"),
            Some("application/x-www-form-urlencoded"),
            None,
        ] {
            let mut request = http
                .post(format!("{base}/auth/{route}"))
                .header("origin", "https://evil.example")
                .body(forged);
            if let Some(media) = media {
                request = request.header("content-type", media);
            }
            let response = request.send().await?;
            assert_eq!(
                response.status(),
                StatusCode::UNSUPPORTED_MEDIA_TYPE,
                "{route} {media:?}"
            );
            assert!(response.headers().get("set-cookie").is_none());
            assert!(
                response
                    .headers()
                    .get("access-control-allow-origin")
                    .is_none()
            );
            assert_eq!(response.headers()["vary"], "Origin");
        }
    }

    let preflight = |origin: &'static str| {
        http.request(Method::OPTIONS, format!("{base}/auth/login/email"))
            .header("origin", origin)
            .header("access-control-request-method", "POST")
            .header("access-control-request-headers", "content-type")
            .send()
    };
    let allowed = preflight("https://app.example").await?;
    assert_eq!(allowed.status(), StatusCode::NO_CONTENT);
    assert_eq!(
        allowed.headers()["access-control-allow-origin"],
        "https://app.example"
    );
    assert_eq!(
        allowed.headers()["access-control-allow-credentials"],
        "true"
    );
    assert_eq!(allowed.headers()["access-control-allow-methods"], "POST");
    assert_eq!(
        allowed.headers()["access-control-allow-headers"],
        "content-type"
    );
    assert_eq!(
        preflight("https://evil.example").await?.status(),
        StatusCode::FORBIDDEN
    );

    // The grant is on the actual response too, also when it is an error.
    let refused = http
        .post(format!("{base}/auth/login/email"))
        .header("origin", "https://app.example")
        .header("content-type", "text/plain")
        .body(forged)
        .send()
        .await?;
    assert_eq!(refused.status(), StatusCode::UNSUPPORTED_MEDIA_TYPE);
    assert_eq!(
        refused.headers()["access-control-allow-origin"],
        "https://app.example"
    );

    // Privileged operator/impersonation routes must reject CORS-allowlisted
    // cross-origin requests even when X-Forwarded-Host is spoofed, and only
    // grant preflight to the real same-origin boundary with safe headers.
    let op_preflight_cors = http
        .request(Method::OPTIONS, format!("{base}/auth/operator/refresh"))
        .header("origin", "https://app.example")
        .header("access-control-request-method", "POST")
        .header("access-control-request-headers", "content-type, x-forwarded-host")
        .send()
        .await?;
    assert_eq!(op_preflight_cors.status(), StatusCode::FORBIDDEN);
    assert!(
        op_preflight_cors
            .headers()
            .get("access-control-allow-origin")
            .is_none()
    );
    let op_spoofed_forwarded = http
        .post(format!("{base}/auth/operator/refresh"))
        .header("origin", "https://app.example")
        .header("x-forwarded-host", "app.example")
        .header("x-forwarded-proto", "https")
        .header("content-type", "application/json")
        .body(r#"{"operator_refresh_token":"00000000-0000-0000-0000-000000000001.secret"}"#)
        .send()
        .await?;
    assert_eq!(op_spoofed_forwarded.status(), StatusCode::FORBIDDEN);
    assert!(
        op_spoofed_forwarded
            .headers()
            .get("access-control-allow-origin")
            .is_none()
    );
    let op_preflight_same = http
        .request(Method::OPTIONS, format!("{base}/auth/operator/refresh"))
        .header("origin", &base)
        .header("access-control-request-method", "POST")
        .header("access-control-request-headers", "content-type, x-forwarded-host")
        .send()
        .await?;
    assert_eq!(op_preflight_same.status(), StatusCode::NO_CONTENT);
    assert_eq!(
        op_preflight_same.headers()["access-control-allow-origin"],
        base.as_str()
    );
    assert_eq!(
        op_preflight_same.headers()["access-control-allow-headers"],
        "authorization, content-type"
    );
    let cross_origin_logout = http
        .post(format!("{base}/auth/logout"))
        .header("origin", "https://app.example")
        .header("x-forwarded-host", "app.example")
        .send()
        .await?;
    assert_eq!(cross_origin_logout.status(), StatusCode::FORBIDDEN);
    assert!(cross_origin_logout.headers().get("set-cookie").is_none());
    app_server.abort();
    Ok(())
}

#[tokio::test]
async fn email_password_routes_are_disabled_by_default_and_google_callback_requires_binding_cookie() -> Result<()> {
    let app = TcpListener::bind("127.0.0.1:0").await?;
    let base = format!("http://{}", app.local_addr()?);
    let (host, generation) = auth_host_with_options(&base, "http://127.0.0.1:9", false, true, false)?;
    let app_server = serve(app, move |request| {
        let (host, generation) = (host.clone(), generation.clone());
        async move { gateway::ingress(&host, generation, request, false).await }
    });
    let http = reqwest::Client::builder()
        .no_proxy()
        .redirect(reqwest::redirect::Policy::none())
        .build()?;
    for route in ["signup/email", "login/email", "email-verification/confirm"] {
        let response = http
            .post(format!("{base}/auth/{route}"))
            .header("content-type", "application/json")
            .body(r#"{"email":"user@example.test","password":"secret-password-123"}"#)
            .send()
            .await?;
        assert_eq!(response.status(), StatusCode::NOT_FOUND, "{route}");
    }
    let csrf = http
        .get(format!("{base}/auth/google/callback?state=forged-state&code=forged-code"))
        .send()
        .await?;
    assert_eq!(csrf.status(), StatusCode::FOUND);
    assert!(
        csrf.headers()["location"]
            .to_str()?
            .ends_with("/sign-in?error=oauth_state"),
        "unexpected redirect: {:?}",
        csrf.headers().get("location")
    );
    assert!(csrf.headers().get("set-cookie").is_none());
    app_server.abort();
    Ok(())
}

#[tokio::test]
#[ignore = "requires an empty local PostgreSQL database in DATABASE_URL"]
async fn development_email_session_and_oauth_connection_routes() -> Result<()> {
    let (db, _driver) = durable::connect().await?;
    let clean: bool = db
        .query_one(
            "SELECT to_regclass('scenery.scenery_auth_users') IS NULL",
            &[],
        )
        .await?
        .get(0);
    ensure!(clean, "connection test requires an empty database");

    let app = TcpListener::bind("127.0.0.1:0").await?;
    let base = format!("http://{}", app.local_addr()?);
    let issuer = TcpListener::bind("127.0.0.1:0").await?;
    let issuer_url = format!("http://{}", issuer.local_addr()?);
    let mock = serve(issuer, |request| async move {
        let route = request.uri().path();
        match (request.method(), route) {
            (&Method::POST, "/token") => {
                let body = transport::read(request.into_body(), 4096).await.unwrap();
                let params: std::collections::BTreeMap<_, _> =
                    url::form_urlencoded::parse(&body).collect();
                assert_eq!(params["grant_type"], "authorization_code");
                assert_eq!(params["code"], "mock-code");
                assert_eq!(params["client_id"], "example-client");
                assert!(!params["code_verifier"].is_empty());
                json_reply(
                    StatusCode::OK,
                    &json!({
                        "access_token":"example-access", "refresh_token":"example-refresh",
                        "token_type":"Bearer", "scope":"files.read", "expires_in":3600,
                    }),
                )
            }
            (&Method::GET, "/account") => {
                assert_eq!(request.headers()["authorization"], "Bearer example-access");
                json_reply(
                    StatusCode::OK,
                    &json!({"id":"example-account","email":"account@example.test"}),
                )
            }
            (&Method::POST, "/revoke") => {
                let body = transport::read(request.into_body(), 4096).await.unwrap();
                let params: std::collections::BTreeMap<_, _> =
                    url::form_urlencoded::parse(&body).collect();
                assert_eq!(params["token"], "example-refresh");
                empty(StatusCode::OK)
            }
            _ => empty(StatusCode::NOT_FOUND),
        }
    });
    let (host, generation) = auth_host(&base, &issuer_url)?;
    let app_server = serve(app, {
        let host = host.clone();
        move |request| {
            let host = host.clone();
            let generation = generation.clone();
            async move {
                let private = request.headers().contains_key("x-test-private");
                gateway::ingress(&host, generation, request, private).await
            }
        }
    });
    let http = reqwest::Client::builder()
        .no_proxy()
        .redirect(reqwest::redirect::Policy::none())
        .build()?;
    let bootstrap = || {
        http.post(format!("{base}/users/dev-bootstrap"))
            .header("x-test-private", "1")
            .json(&json!({}))
    };
    let response = bootstrap().send().await?.error_for_status()?;
    assert!(
        response.headers()["set-cookie"]
            .to_str()?
            .contains("HttpOnly")
    );
    let session: Value = response.json().await?;
    let user = session["user"]["id"].as_str().unwrap();
    let workspace = session["current_tenant_id"].as_str().unwrap();
    assert!(crate::connections::valid_uuid(user));
    assert_eq!(workspace, "00000000-0000-0000-0000-000000000001");
    assert_eq!(session["user"]["email"], "Developer@example.test");
    let repeated: Value = bootstrap().send().await?.error_for_status()?.json().await?;
    assert_eq!(repeated["user"]["id"], user);
    assert_eq!(repeated["current_tenant_id"], workspace);
    // A developing host signs in its default identity publicly too; explicit
    // identity claims remain private.
    let public: Value = http
        .post(format!("{base}/users/dev-bootstrap"))
        .json(&json!({}))
        .send()
        .await?
        .error_for_status()?
        .json()
        .await?;
    assert_eq!(public["user"]["id"], user);
    let claimed = http
        .post(format!("{base}/users/dev-bootstrap"))
        .json(&json!({"user_id": "owner"}))
        .send()
        .await?;
    assert_eq!(claimed.status(), StatusCode::FORBIDDEN);

    let token = session["token"].as_str().unwrap();
    let path = format!("{base}/auth/connections/files");
    assert_eq!(
        http.get(&path).send().await?.status(),
        StatusCode::UNAUTHORIZED
    );
    let start = http
        .post(format!("{path}/start"))
        .bearer_auth(token)
        .json(&json!({"scopes":["files.read"],"redirect_path":"/settings?tab=connections"}))
        .send()
        .await?
        .error_for_status()?;
    let cookies = start.headers()["set-cookie"].to_str()?.to_owned();
    assert!(
        cookies.contains("HttpOnly; SameSite=Lax") && !cookies.to_lowercase().contains("scenery")
    );
    let start: Value = start.json().await?;
    let authorize = url::Url::parse(start["authorize_url"].as_str().unwrap())?;
    let state = authorize
        .query_pairs()
        .find(|(k, _)| k == "state")
        .unwrap()
        .1;
    assert!(
        authorize
            .query_pairs()
            .any(|(k, v)| k == "code_challenge_method" && v == "S256")
    );
    let callback = || {
        http.get(format!("{path}/callback"))
            .query(&[("state", state.as_ref()), ("code", "mock-code")])
    };
    assert_eq!(callback().send().await?.status(), StatusCode::BAD_REQUEST);
    let cookie = cookies.split(';').next().unwrap();
    let response = callback().header("cookie", cookie).send().await?;
    assert_eq!(response.status(), StatusCode::FOUND);
    assert_eq!(
        response.headers()["location"],
        format!("{base}/settings?connection_connected=files&tab=connections")
    );
    assert!(
        response.headers()["set-cookie"]
            .to_str()?
            .contains("Max-Age=0")
    );
    assert_eq!(
        callback().header("cookie", cookie).send().await?.status(),
        StatusCode::BAD_REQUEST
    );

    let status: Value = http
        .get(&path)
        .bearer_auth(token)
        .send()
        .await?
        .error_for_status()?
        .json()
        .await?;
    assert_eq!(status["scopes"], json!(["files.read"]));
    assert_eq!(status["subject"], "example-account");
    assert_eq!(status["status"], "active");
    assert!(!status.to_string().contains("example-access"));
    let stored = db.query_one(
        "SELECT access_token_ciphertext,refresh_token_ciphertext FROM scenery.scenery_auth_connections
         WHERE user_id=$1::text::uuid AND provider_id='files'", &[&user],
    ).await?;
    let access: Vec<u8> = stored.get(0);
    let refresh: Vec<u8> = stored.get(1);
    assert_eq!(access[0], 1);
    assert_eq!(refresh[0], 1);
    assert!(!access.windows(14).any(|part| part == b"example-access"));
    let disconnected: Value = http
        .post(format!("{path}/disconnect"))
        .bearer_auth(token)
        .send()
        .await?
        .error_for_status()?
        .json()
        .await?;
    assert_eq!(disconnected["status"], "disconnected");
    assert_eq!(disconnected["revocation_status"], "succeeded");
    assert!(disconnected.get("subject").is_none());
    let cleared: bool = db.query_one(
        "SELECT access_token_ciphertext IS NULL AND refresh_token_ciphertext IS NULL
         FROM scenery.scenery_auth_connections WHERE user_id=$1::text::uuid AND provider_id='files'",
        &[&user],
    ).await?.get(0);
    assert!(cleared);

    // Email signup -> verification confirm -> authority-scoped refresh cookie
    // lifecycle -> logout (replaces the former manual verify skill recipe).
    let expected_cookie_name = {
        let authority = base.strip_prefix("http://").unwrap();
        let suffix: String = authority
            .chars()
            .map(|ch| {
                if ch.is_ascii_alphanumeric() {
                    ch.to_ascii_lowercase()
                } else {
                    '_'
                }
            })
            .collect();
        format!("app_refresh_{suffix}")
    };
    let signup_resp = http
        .post(format!("{base}/auth/signup/email"))
        .json(&json!({
            "email": "cookie-lifecycle@example.test",
            "password": "valid-password-1234",
            "display_name": "Cookie Tester"
        }))
        .send()
        .await?
        .error_for_status()?;
    let signup_body: Value = signup_resp.json().await?;
    let verify_token = signup_body["dev_verification_token"]
        .as_str()
        .expect("development signup returns dev_verification_token");

    let confirm_resp = http
        .post(format!("{base}/auth/email-verification/confirm"))
        .json(&json!({"token": verify_token}))
        .send()
        .await?
        .error_for_status()?;
    let confirm_set_cookies: Vec<&str> = confirm_resp
        .headers()
        .get_all("set-cookie")
        .iter()
        .map(|v| v.to_str().unwrap())
        .collect();
    assert_eq!(confirm_set_cookies.len(), 1, "confirm must issue one refresh cookie");
    let confirm_cookie_pair = confirm_set_cookies[0].split(';').next().unwrap().to_owned();
    assert!(
        confirm_cookie_pair.starts_with(&format!("{expected_cookie_name}=")),
        "expected {expected_cookie_name}=..., got {confirm_cookie_pair}"
    );
    assert!(!confirm_set_cookies[0].to_ascii_lowercase().contains("scenery"));
    let confirm_raw_token = confirm_cookie_pair
        .strip_prefix(&format!("{expected_cookie_name}="))
        .unwrap()
        .to_owned();

    // Missing, empty, and canonical app_refresh (ignored locally) -> "refresh session is missing".
    for cookie_header in [
        None,
        Some(format!("{expected_cookie_name}=")),
        Some(format!("app_refresh={confirm_raw_token}")),
    ] {
        let mut req = http.post(format!("{base}/auth/refresh")).header("origin", &base);
        if let Some(header) = cookie_header.as_deref() {
            req = req.header("cookie", header);
        }
        let resp = req.send().await?;
        assert_eq!(resp.status(), StatusCode::UNAUTHORIZED, "cookie={cookie_header:?}");
        let body = resp.text().await?;
        assert!(
            body.contains("refresh session is missing"),
            "cookie={cookie_header:?} body={body}"
        );
        assert!(!body.to_ascii_lowercase().contains("scenery"));
    }

    // Malformed and unknown session tokens -> "refresh session is invalid".
    for bad_token in [
        "not-a-valid-token",
        "00000000-0000-0000-0000-000000000099.wrongsecret",
    ] {
        let resp = http
            .post(format!("{base}/auth/refresh"))
            .header("origin", &base)
            .header("cookie", format!("{expected_cookie_name}={bad_token}"))
            .send()
            .await?;
        assert_eq!(resp.status(), StatusCode::UNAUTHORIZED, "bad_token={bad_token}");
        let body = resp.text().await?;
        assert!(
            body.contains("refresh session is invalid"),
            "bad_token={bad_token} body={body}"
        );
        assert!(!body.to_ascii_lowercase().contains("scenery"));
    }

    // Valid refresh rotates and emits only the authority-scoped cookie.
    let refresh_resp = http
        .post(format!("{base}/auth/refresh"))
        .header("origin", &base)
        .header("cookie", &confirm_cookie_pair)
        .send()
        .await?
        .error_for_status()?;
    let refresh_set_cookies: Vec<&str> = refresh_resp
        .headers()
        .get_all("set-cookie")
        .iter()
        .map(|v| v.to_str().unwrap())
        .collect();
    assert_eq!(refresh_set_cookies.len(), 1);
    let rotated_cookie_pair = refresh_set_cookies[0].split(';').next().unwrap().to_owned();
    assert!(
        rotated_cookie_pair.starts_with(&format!("{expected_cookie_name}=")),
        "expected {expected_cookie_name}=..., got {rotated_cookie_pair}"
    );
    assert_ne!(rotated_cookie_pair, confirm_cookie_pair, "refresh must rotate token");

    // Logout returns {"ok":true} and clears both the authority-scoped refresh
    // cookie and the media-access cookie with brand-neutral Set-Cookie headers.
    let logout_resp = http
        .post(format!("{base}/auth/logout"))
        .header("origin", &base)
        .header("cookie", &rotated_cookie_pair)
        .send()
        .await?
        .error_for_status()?;
    let logout_set_cookies: Vec<String> = logout_resp
        .headers()
        .get_all("set-cookie")
        .iter()
        .map(|v| v.to_str().unwrap().to_owned())
        .collect();
    assert_eq!(logout_set_cookies.len(), 2, "logout clears refresh + media_access cookies");
    let refresh_clears: Vec<&String> = logout_set_cookies
        .iter()
        .filter(|v| v.starts_with(&format!("{expected_cookie_name}=;")) && v.contains("Max-Age=0"))
        .collect();
    assert_eq!(refresh_clears.len(), 1, "logout must clear {expected_cookie_name} once: {logout_set_cookies:?}");
    assert!(
        logout_set_cookies
            .iter()
            .any(|v| v.starts_with("app_media_access=;") && v.contains("Max-Age=0")),
        "logout must clear app_media_access: {logout_set_cookies:?}"
    );
    for header in &logout_set_cookies {
        assert!(!header.to_ascii_lowercase().contains("scenery"));
    }
    let logout_body: Value = logout_resp.json().await?;
    assert_eq!(logout_body, json!({"ok": true}));

    app_server.abort();
    mock.abort();
    Ok(())
}

/// Builds a host with the standard auth routes and one OAuth connection.
fn auth_host(base: &str, issuer_url: &str) -> Result<(Arc<Host>, Arc<Generation>)> {
    auth_host_with_options(base, issuer_url, true, false, true)
}

fn auth_host_with_bootstrap(
    base: &str,
    issuer_url: &str,
    dev_bootstrap_enabled: bool,
) -> Result<(Arc<Host>, Arc<Generation>)> {
    auth_host_with_options(base, issuer_url, dev_bootstrap_enabled, false, false)
}

fn auth_host_with_options(
    base: &str,
    issuer_url: &str,
    dev_bootstrap_enabled: bool,
    google_oauth_enabled: bool,
    email_password_enabled: bool,
) -> Result<(Arc<Host>, Arc<Generation>)> {
    let bundle: Bundle = serde_json::from_value(json!({
        "version":1,"contract_revision":"contract","programs":[],
        "reports":{"schema_revision":"sha256:fixture","producer_version":"test"},
        "host":{"Name":"connections","Workers":[]},"types":{},
        "host_config_keys":["auth.jwt_secret"],
        "auth":{
            "Enabled":true,
            "GoogleOAuth":{"Enabled":google_oauth_enabled},
            "EmailPassword":{"Enabled":email_password_enabled},
            "DevBootstrap":{"Enabled":dev_bootstrap_enabled,"DefaultUserEmail":"Developer@example.test","DefaultTenantID":""},
            "Connections":[{
                "id":"files","protocol":"oauth2","issuer":issuer_url,"client_auth":"none",
                "authorize_url":format!("{issuer_url}/authorize"),"token_url":format!("{issuer_url}/token"),
                "account_url":format!("{issuer_url}/account"),"revoke_url":format!("{issuer_url}/revoke"),
                "subject_field":"id","allowed_scopes":["files.read"]
            }],
            "bootstrap_sql":include_str!("../../../../auth/db/gen/schema.sql"),
        }
    }))?;
    let generation = Arc::new(Generation {
        number: 1,
        identity: BuildIdentity {
            contract_revision: "contract".into(),
            implementation_revision: "implementation".into(),
            build_input_digest: "inputs".into(),
            go_target: "test".into(),
        },
        workers: Default::default(),
        retired: CancellationToken::new(),
    });
    let (_sender, receiver) = tokio::sync::watch::channel(Some(generation.clone()));
    let mut host = Host::new(
        bundle,
        json!({
            "secrets":{
                "auth.jwt_secret":STANDARD.encode("test-key"),
                "auth.google_client_secret":STANDARD.encode("google-secret"),
                "auth.token_cipher_key":STANDARD.encode(STANDARD.encode([9;32])),
            },
            "values":{
                "auth.google_client_id":"google-client",
                "auth.connections.files.client_id":"example-client",
                "auth.connections.files.callback_uri":format!("{base}/auth/connections/files/callback"),
            },
        }),
        Default::default(),
        "control".into(),
        crate::host::Mode::Production,
        (
            CancellationToken::new(),
            assistant::Gateway::new(None, None, &[])?,
        ),
        receiver,
    )?;
    host.development = true;
    host.auth = Authentication::new(host.bundle.auth.as_ref(), &host.configuration, true)?;
    Ok((Arc::new(host), generation))
}

#[tokio::test]
async fn public_dev_bootstrap_returns_not_found_when_disabled() -> Result<()> {
    let listener = TcpListener::bind("127.0.0.1:0").await?;
    let base = format!("http://{}", listener.local_addr()?);
    let (host, generation) = auth_host_with_bootstrap(&base, "http://127.0.0.1:1", false)?;
    let _server = serve(listener, {
        let host = host.clone();
        let generation = generation.clone();
        move |request| {
            let host = host.clone();
            let generation = generation.clone();
            async move {
                let private = request.headers().contains_key("x-test-private");
                gateway::ingress(&host, generation, request, private).await
            }
        }
    });
    let http = reqwest::Client::builder().no_proxy().build()?;
    let public = http
        .post(format!("{base}/users/dev-bootstrap"))
        .json(&json!({}))
        .send()
        .await?;
    assert_eq!(public.status(), StatusCode::NOT_FOUND);
    let private = http
        .post(format!("{base}/users/dev-bootstrap"))
        .header("x-test-private", "1")
        .json(&json!({}))
        .send()
        .await?;
    assert_eq!(private.status(), StatusCode::FORBIDDEN);
    Ok(())
}

/// Local development hosts scope refresh cookies to their listen authority
/// (`app_refresh_<authority>`) and ignore canonical `app_refresh`, whereas
/// production hosts use `app_refresh`, with brand-neutral Set-Cookie headers.
#[test]
fn refresh_cookie_scoping_separates_local_authority_from_production() -> Result<()> {
    let base = "http://127.0.0.1:4624";
    let (dev_host, _) = auth_host(base, "http://127.0.0.1:1")?;
    let uri: hyper::Uri = "/auth/refresh".parse()?;

    let mut canonical_only = hyper::HeaderMap::new();
    canonical_only.insert("host", "127.0.0.1:4624".parse()?);
    canonical_only.insert("cookie", "app_refresh=canonical-token".parse()?);
    let dev_browser = crate::browser_auth::Browser::new(&dev_host, &canonical_only, &uri, None, "");
    assert_eq!(
        dev_browser.refresh_token(),
        "",
        "local development host must ignore canonical app_refresh"
    );

    let mut scoped_headers = hyper::HeaderMap::new();
    scoped_headers.insert("host", "127.0.0.1:4624".parse()?);
    scoped_headers.insert(
        "cookie",
        "app_refresh=ignored; app_refresh_127_0_0_1_4624=local-token".parse()?,
    );
    let dev_browser = crate::browser_auth::Browser::new(&dev_host, &scoped_headers, &uri, None, "");
    assert_eq!(dev_browser.refresh_token(), "local-token");

    let mut reply = empty(StatusCode::OK);
    dev_browser.set_cookie(&mut reply, "local-token", 3600);
    let set_cookie = reply.headers()["set-cookie"].to_str()?;
    assert!(set_cookie.starts_with("app_refresh_127_0_0_1_4624=local-token;"));
    assert!(set_cookie.contains("HttpOnly"));
    assert!(!set_cookie.to_ascii_lowercase().contains("scenery"));

    let mut prod_host = Arc::try_unwrap(dev_host).ok().expect("unshared host");
    prod_host.development = false;
    let peer: std::net::IpAddr = "198.51.100.77".parse()?;
    let mut spoofed_ip_headers = canonical_only.clone();
    spoofed_ip_headers.insert("x-forwarded-for", "203.0.113.99".parse()?);
    spoofed_ip_headers.insert("x-real-ip", "203.0.113.100".parse()?);
    let prod_browser =
        crate::browser_auth::Browser::new(&prod_host, &spoofed_ip_headers, &uri, Some(peer), "");
    assert_eq!(prod_browser.refresh_token(), "canonical-token");
    // Spoofed X-Forwarded-For / X-Real-IP must NOT override peer IP when no trusted proxy is configured.
    assert_eq!(
        prod_browser.ip_hash(),
        crate::browser_auth::token_hash("198.51.100.77")
    );
    let mut prod_reply = empty(StatusCode::OK);
    prod_browser.set_cookie(&mut prod_reply, "", 0);
    let cleared = prod_reply.headers()["set-cookie"].to_str()?;
    assert!(cleared.starts_with("app_refresh=;"));
    assert!(cleared.contains("Max-Age=0"));
    assert!(!cleared.to_ascii_lowercase().contains("scenery"));
    Ok(())
}

/// Verifies configurable `error_redirect_path` for Google OAuth & OIDC callbacks,
/// OIDC route gating + same-origin admin enforcement, and password reset gating
/// + cross-site form refusal.
#[tokio::test]
async fn custom_error_redirect_path_oidc_and_password_reset_routes() -> Result<()> {
    let app = TcpListener::bind("127.0.0.1:0").await?;
    let base = format!("http://{}", app.local_addr()?);
    let (host, generation) = auth_host_with_options(&base, "http://127.0.0.1:9", true, true, true)?;
    let mut host = Arc::try_unwrap(host).ok().expect("unshared host");
    {
        let auth = host.bundle.auth.as_mut().expect("auth plan");
        auth.error_redirect_path = "/custom-login".into();
        auth.oidc.enabled = true;
    }
    let host = Arc::new(host);
    let app_server = serve(app, move |request| {
        let (host, generation) = (host.clone(), generation.clone());
        async move { gateway::ingress(&host, generation, request, false).await }
    });
    let http = reqwest::Client::builder()
        .no_proxy()
        .redirect(reqwest::redirect::Policy::none())
        .build()?;

    // Google callback without binding cookie redirects to custom error_redirect_path.
    let google_cb = http
        .get(format!("{base}/auth/google/callback?state=s1&code=c1"))
        .send()
        .await?;
    assert_eq!(google_cb.status(), StatusCode::FOUND);
    assert!(
        google_cb.headers()["location"]
            .to_str()?
            .ends_with("/custom-login?error=oauth_state")
    );

    // OIDC callback without binding cookie redirects to custom error_redirect_path.
    let oidc_cb = http
        .get(format!("{base}/auth/oidc/callback?state=s1&code=c1"))
        .send()
        .await?;
    assert_eq!(oidc_cb.status(), StatusCode::FOUND);
    assert!(
        oidc_cb.headers()["location"]
            .to_str()?
            .ends_with("/custom-login?error=oidc_state")
    );

    // OIDC callback with provider error query redirects to custom error_redirect_path
    // and ignores spoofed X-Forwarded-Host headers (no open redirect hijack).
    let oidc_err = http
        .get(format!("{base}/auth/oidc/callback?error=access_denied"))
        .header("x-forwarded-host", "evil.example")
        .header("x-forwarded-proto", "https")
        .send()
        .await?;
    assert_eq!(oidc_err.status(), StatusCode::FOUND);
    let oidc_loc = oidc_err.headers()["location"].to_str()?;
    assert!(!oidc_loc.contains("evil.example"), "spoofed X-Forwarded-Host hijacked redirect: {oidc_loc}");
    assert!(oidc_loc.ends_with("/custom-login?error=oidc_oauth"));

    let google_spoofed = http
        .get(format!("{base}/auth/google/callback?error=access_denied"))
        .header("x-forwarded-host", "evil.example")
        .header("x-forwarded-proto", "https")
        .send()
        .await?;
    assert_eq!(google_spoofed.status(), StatusCode::FOUND);
    let google_loc = google_spoofed.headers()["location"].to_str()?;
    assert!(!google_loc.contains("evil.example"), "spoofed X-Forwarded-Host hijacked Google redirect: {google_loc}");
    assert!(google_loc.ends_with("/custom-login?error=google_oauth"));

    // Password reset endpoints refuse non-JSON cross-site forms.
    for path in ["password-reset/request", "password-reset/confirm"] {
        let resp = http
            .post(format!("{base}/auth/{path}"))
            .header("content-type", "text/plain")
            .body(r#"{"email":"a@b.com"}"#)
            .send()
            .await?;
        assert_eq!(resp.status(), StatusCode::UNSUPPORTED_MEDIA_TYPE, "{path}");
    }

    // Tenant-admin OIDC provider management requires same-origin & bearer auth.
    let cross_origin_oidc_admin = http
        .post(format!(
            "{base}/auth/organizations/00000000-0000-0000-0000-000000000001/oidc-providers"
        ))
        .header("origin", "https://evil.example")
        .header("content-type", "application/json")
        .body(r#"{"issuer":"https://idp.example","client_id":"cid"}"#)
        .send()
        .await?;
    assert_eq!(cross_origin_oidc_admin.status(), StatusCode::FORBIDDEN);

    let unauth_oidc_admin = http
        .get(format!(
            "{base}/auth/organizations/00000000-0000-0000-0000-000000000001/oidc-providers"
        ))
        .send()
        .await?;
    assert_eq!(unauth_oidc_admin.status(), StatusCode::UNAUTHORIZED);

    // Explicit OIDC account link start requires same-origin & bearer auth.
    let cross_origin_oidc_link = http
        .post(format!("{base}/auth/oidc/link/start"))
        .header("origin", "https://evil.example")
        .header("content-type", "application/json")
        .body(r#"{"provider_id":"00000000-0000-0000-0000-000000000001"}"#)
        .send()
        .await?;
    assert_eq!(cross_origin_oidc_link.status(), StatusCode::FORBIDDEN);

    let unauth_oidc_link = http
        .post(format!("{base}/auth/oidc/link/start"))
        .header("origin", &base)
        .header("content-type", "application/json")
        .body(r#"{"provider_id":"00000000-0000-0000-0000-000000000001"}"#)
        .send()
        .await?;
    assert_eq!(unauth_oidc_link.status(), StatusCode::UNAUTHORIZED);

    app_server.abort();
    Ok(())
}

/// Verifies handler-level enforcement for:
/// - P1 #1: SSO-pinned sessions get 403 on cross-tenant `:tenant` routes (even as owner).
/// - P1 #2: SSO-pinned sessions get 403 on global user OAuth connection management and token issuance.
/// - P1 #3: OIDC link start rejects impersonation/operator sessions, and session cookie binding
///   rejects mismatching sessions/users.
/// - P1 #6: Production Unix sockets without trusted proxy produce an empty `ip_hash` that is
///   never collapsed into a shared global password-reset rate-limit bucket.
#[tokio::test]
async fn sso_tenant_scope_global_connections_oidc_link_and_unix_ip_bucket() -> Result<()> {
    let base = "http://127.0.0.1:4625";
    let (host, generation) = auth_host(base, "http://127.0.0.1:9")?;
    let mut host = Arc::try_unwrap(host).ok().expect("unshared host");
    host.bundle.auth.as_mut().unwrap().oidc.enabled = true;
    let host = Arc::new(host);

    let tenant_a = "11111111-1111-1111-1111-111111111111";
    let tenant_b = "22222222-2222-2222-2222-222222222222";
    let user_id = "33333333-3333-3333-3333-333333333333";
    let session_a = "44444444-4444-4444-4444-444444444444";
    let session_b = "55555555-5555-5555-5555-555555555555";

    let sso_claims = crate::auth::Claims {
        user: user_id.into(),
        tenant: tenant_a.into(),
        session: session_a.into(),
        org_role: "owner".into(),
        sso_tenant_id: tenant_a.into(),
        auth_method: "session".into(),
        ..crate::auth::Claims::default()
    };

    let headers = hyper::HeaderMap::new();
    let uri: hyper::Uri = "/auth/organizations".parse()?;
    let browser = crate::browser_auth::Browser::new(&host, &headers, &uri, None, "");

    // P1 #1: Route matching + handler-level invite guard reject cross-tenant SSO session with 403.
    let paths = [
        (Method::GET, format!("/auth/organizations/{tenant_b}/members")),
        (Method::POST, format!("/auth/organizations/{tenant_b}/invites")),
        (
            Method::PATCH,
            format!("/auth/organizations/{tenant_b}/members/{user_id}"),
        ),
        (
            Method::POST,
            format!("/auth/organizations/{tenant_b}/members/disable"),
        ),
        (
            Method::GET,
            format!("/auth/organizations/{tenant_b}/oidc-providers"),
        ),
        (
            Method::POST,
            format!("/auth/organizations/{tenant_b}/oidc-providers"),
        ),
        (
            Method::PATCH,
            format!("/auth/organizations/{tenant_b}/oidc-providers/{session_b}"),
        ),
        (
            Method::DELETE,
            format!("/auth/organizations/{tenant_b}/oidc-providers/{session_b}"),
        ),
    ];
    for (method, path) in &paths {
        let matched = crate::browser_auth::route(&host, method, path)
            .expect("tenant route must match");
        let target = matched
            .target_tenant()
            .expect("tenant route must expose target_tenant");
        let err = crate::browser_auth::enforce_sso_tenant_scope(&sso_claims, target)
            .expect_err("SSO session pinned to tenant A must be denied on tenant B");
        assert_eq!(err.status, 403, "{method} {path}");
        assert_eq!(err.code, "permission_denied", "{method} {path}");
    }
    let invite_err = crate::auth_organizations::serve_invite(
        &browser,
        &sso_claims,
        tenant_b,
        &json!({"email": "new@example.test", "role": "member"}),
    )
    .await
    .expect_err("serve_invite must reject cross-tenant SSO session before DB/delivery");
    assert_eq!(invite_err.status, 403);
    assert_eq!(invite_err.code, "permission_denied");

    // P1 #2: Global user OAuth connection management (start/status/disconnect) and token
    // issuance reject tenant-pinned SSO sessions with 403 permission_denied.
    for route in [
        crate::connections::browser::Route::Start("files"),
        crate::connections::browser::Route::Status("files"),
        crate::connections::browser::Route::Disconnect("files"),
    ] {
        let err = crate::connections::browser::serve(
            &browser,
            route,
            &sso_claims,
            json!({"scopes": ["files.read"]}),
            None,
        )
        .await
        .expect_err("SSO-pinned session must be rejected on global OAuth connection routes");
        assert_eq!(err.status, 403);
        assert_eq!(err.code, "permission_denied");
    }
    let mut call = crate::host::Call::new(
        generation,
        &headers,
        "GET",
        "/test",
        std::time::Duration::from_secs(5),
    )?;
    call.principal = Some(sso_claims.clone());
    let scope = crate::host::Scope {
        id: "test-scope".into(),
        call,
        service: "svc".into(),
        operation: "op".into(),
        endpoint: "ep".into(),
        token: String::new(),
        cancel: CancellationToken::new(),
    };
    let token_err = crate::connections::token(
        &host,
        &scope,
        scenery_wire::ConnectionTokenRequest {
            provider: "files".into(),
            scopes: vec!["files.read".into()],
        },
    )
    .await
    .expect_err("SSO-pinned session must be rejected when minting global connection token");
    assert_eq!(token_err.status, 403);
    assert_eq!(token_err.code, "permission_denied");

    // P1 #3: Session cookie verification binds link completion strictly to the initiating session.
    let good_raw = format!("{session_a}.secret-a");
    let wrong_session_raw = format!("{session_b}.secret-b");
    let good_hash = crate::browser_auth::token_hash(&good_raw);
    let mut matching_headers = hyper::HeaderMap::new();
    matching_headers.insert("host", "127.0.0.1:4625".parse()?);
    matching_headers.insert(
        "cookie",
        format!("app_refresh_127_0_0_1_4625={good_raw}").parse()?,
    );
    let matching_browser =
        crate::browser_auth::Browser::new(&host, &matching_headers, &uri, None, "");
    assert!(
        crate::auth_sessions::verify_refresh_cookie_for_session(
            &matching_browser,
            session_a,
            &good_hash,
            ""
        )
        .is_ok()
    );
    let mut hijacker_headers = hyper::HeaderMap::new();
    hijacker_headers.insert("host", "127.0.0.1:4625".parse()?);
    hijacker_headers.insert(
        "cookie",
        format!("app_refresh_127_0_0_1_4625={wrong_session_raw}").parse()?,
    );
    let hijacker_browser =
        crate::browser_auth::Browser::new(&host, &hijacker_headers, &uri, None, "");
    assert!(
        crate::auth_sessions::verify_refresh_cookie_for_session(
            &hijacker_browser,
            session_a,
            &good_hash,
            ""
        )
        .is_err(),
        "mismatching session cookie must not complete another session's OIDC link state"
    );

    // P1 #6: Production Unix listener with no trusted proxy yields empty ip_hash, which
    // produces NO shared global IP rate-limit bucket for password reset confirmation.
    let mut prod_host = Arc::try_unwrap(host).ok().expect("unshared host");
    prod_host.development = false;
    let unix_browser = crate::browser_auth::Browser::new(&prod_host, &headers, &uri, None, "");
    assert_eq!(unix_browser.ip_hash(), "");
    assert_eq!(
        crate::auth_sessions::password_reset_confirm_ip_bucket(&unix_browser.ip_hash()),
        None
    );
    Ok(())
}

fn serve<F, R>(listener: TcpListener, route: F) -> tokio::task::JoinHandle<()>
where
    F: Fn(Request<Incoming>) -> R + Clone + Send + 'static,
    R: Future<Output = Reply> + Send + 'static,
{
    tokio::spawn(async move {
        while let Ok((socket, _)) = listener.accept().await {
            let route = route.clone();
            tokio::spawn(async move {
                let service = service_fn(move |request| {
                    let response = route(request);
                    async { Ok::<_, Infallible>(response.await) }
                });
                let _ = hyper::server::conn::http1::Builder::new()
                    .serve_connection(TokioIo::new(socket), service)
                    .await;
            });
        }
    })
}
