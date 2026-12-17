#![allow(clippy::unwrap_used, clippy::expect_used)]

use axum::body::Body;
use axum::http::{header, Method, Request, StatusCode};
use axum::Router;
use companion::web_assets::{SiteAssets, SiteError};
use http_body_util::BodyExt;
use tower::ServiceExt;

const INDEX: &str = "<!doctype html><title>EVE Companion</title><div id=root></div>";

fn site() -> (tempfile::TempDir, Router) {
    let dir = tempfile::tempdir().unwrap();
    std::fs::write(dir.path().join("index.html"), INDEX).unwrap();
    std::fs::create_dir(dir.path().join("assets")).unwrap();
    std::fs::write(dir.path().join("assets/index-abc123.js"), "console.log(1)").unwrap();
    std::fs::write(dir.path().join("assets/index-abc123.css"), "body{}").unwrap();
    std::fs::write(dir.path().join("favicon.svg"), "<svg/>").unwrap();
    let router = SiteAssets::load(dir.path()).unwrap().router();
    (dir, router)
}

async fn call(
    app: &Router,
    method: Method,
    uri: &str,
) -> (StatusCode, axum::http::HeaderMap, String) {
    let response = app
        .clone()
        .oneshot(
            Request::builder()
                .method(method)
                .uri(uri)
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    let status = response.status();
    let headers = response.headers().clone();
    let body = response.into_body().collect().await.unwrap().to_bytes();
    (status, headers, String::from_utf8_lossy(&body).into_owned())
}

#[tokio::test]
async fn the_app_root_serves_the_shell_that_must_not_be_cached() {
    let (_dir, app) = site();
    for uri in ["/app", "/app/"] {
        let (status, headers, body) = call(&app, Method::GET, uri).await;
        assert_eq!(status, StatusCode::OK, "{uri}");
        assert_eq!(body, INDEX);
        assert_eq!(headers[header::CONTENT_TYPE], "text/html; charset=utf-8");
        assert_eq!(headers[header::CACHE_CONTROL], "no-cache");
    }
}

#[tokio::test]
async fn direct_paths_inside_the_app_reload_into_the_shell() {
    let (_dir, app) = site();
    for uri in [
        "/app/settings",
        "/app/a/b/c",
        "/app/%2e%2e/secret",
        "/app/x%00y",
    ] {
        let (status, _, body) = call(&app, Method::GET, uri).await;
        assert_eq!(status, StatusCode::OK, "{uri}");
        assert_eq!(body, INDEX, "{uri}");
    }
}

#[tokio::test]
async fn built_assets_are_served_with_their_type_and_cached_for_a_year() {
    let (_dir, app) = site();
    let (status, headers, body) = call(&app, Method::GET, "/app/assets/index-abc123.js").await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(body, "console.log(1)");
    assert_eq!(
        headers[header::CONTENT_TYPE],
        "text/javascript; charset=utf-8"
    );
    assert_eq!(
        headers[header::CACHE_CONTROL],
        "public, max-age=31536000, immutable"
    );
    let (_, headers, _) = call(&app, Method::GET, "/app/assets/index-abc123.css").await;
    assert_eq!(headers[header::CONTENT_TYPE], "text/css; charset=utf-8");
    let (_, headers, _) = call(&app, Method::GET, "/app/favicon.svg").await;
    assert_eq!(headers[header::CONTENT_TYPE], "image/svg+xml");
    assert_eq!(headers[header::CACHE_CONTROL], "no-cache");
}

#[tokio::test]
async fn a_missing_file_is_a_404_and_never_the_shell() {
    let (_dir, app) = site();
    for uri in [
        "/app/assets/missing.js",
        "/app/assets/",
        "/app/assets/index-abc123.js.map",
        "/app/other.png",
    ] {
        let (status, _, body) = call(&app, Method::GET, uri).await;
        assert_eq!(status, StatusCode::NOT_FOUND, "{uri}");
        assert!(!body.contains("EVE Companion"), "{uri}");
    }
}

#[tokio::test]
async fn files_outside_the_built_directory_cannot_be_reached() {
    let (dir, app) = site();
    std::fs::write(dir.path().parent().unwrap().join("outside.txt"), "secret").unwrap();
    for uri in [
        "/app/../outside.txt",
        "/app/%2e%2e/outside.txt",
        "/app/assets/..%2f..%2foutside.txt",
        "/app//etc/passwd",
        "/app/..%5coutside.txt",
    ] {
        let (_, _, body) = call(&app, Method::GET, uri).await;
        assert!(!body.contains("secret"), "{uri}");
    }
}

#[tokio::test]
async fn only_reads_are_allowed_and_head_works() {
    let (_dir, app) = site();
    for method in [Method::POST, Method::PUT, Method::DELETE, Method::PATCH] {
        let (status, _, _) = call(&app, method, "/app/").await;
        assert_eq!(status, StatusCode::METHOD_NOT_ALLOWED);
    }
    let (status, headers, body) = call(&app, Method::HEAD, "/app/").await;
    assert_eq!(status, StatusCode::OK);
    assert!(body.is_empty());
    assert!(headers.contains_key(header::CONTENT_TYPE));
}

#[tokio::test]
async fn every_response_carries_the_browser_hardening_headers() {
    let (_dir, app) = site();
    for uri in [
        "/app/",
        "/app/assets/index-abc123.js",
        "/app/assets/missing.js",
    ] {
        let (_, headers, _) = call(&app, Method::GET, uri).await;
        assert_eq!(headers["x-content-type-options"], "nosniff", "{uri}");
        assert_eq!(headers[header::REFERRER_POLICY], "no-referrer", "{uri}");
        assert_eq!(headers["x-frame-options"], "DENY", "{uri}");
    }
    let (_, headers, _) = call(&app, Method::GET, "/app/").await;
    let csp = headers[header::CONTENT_SECURITY_POLICY].to_str().unwrap();
    for part in [
        "default-src 'none'",
        "script-src 'self'",
        "style-src 'self'",
        "connect-src 'self'",
        "base-uri 'none'",
        "form-action 'self'",
        "frame-ancestors 'none'",
    ] {
        assert!(csp.contains(part), "{part} missing from {csp}");
    }
    assert!(!csp.contains("unsafe"), "{csp}");
}

#[tokio::test]
async fn routes_outside_the_app_are_not_served() {
    let (_dir, app) = site();
    for uri in ["/", "/api/v1/me", "/application", "/index.html"] {
        let (status, _, _) = call(&app, Method::GET, uri).await;
        assert_eq!(status, StatusCode::NOT_FOUND, "{uri}");
    }
}

#[test]
fn loading_fails_loudly_for_a_missing_directory_or_shell() {
    let missing = std::path::Path::new("/definitely/not/here");
    assert!(matches!(
        SiteAssets::load(missing),
        Err(SiteError::Unreadable { .. })
    ));
    let empty = tempfile::tempdir().unwrap();
    assert!(matches!(
        SiteAssets::load(empty.path()),
        Err(SiteError::NoShell { .. })
    ));
}

#[test]
fn loading_refuses_an_oversized_site() {
    let dir = tempfile::tempdir().unwrap();
    std::fs::write(dir.path().join("index.html"), INDEX).unwrap();
    std::fs::write(dir.path().join("big.js"), vec![b'x'; 9 * 1024 * 1024]).unwrap();
    assert!(matches!(
        SiteAssets::load(dir.path()),
        Err(SiteError::TooLarge { .. })
    ));
}

#[cfg(unix)]
#[test]
fn loading_ignores_symlinks_so_a_link_cannot_expose_other_files() {
    let dir = tempfile::tempdir().unwrap();
    std::fs::write(dir.path().join("index.html"), INDEX).unwrap();
    let secret = tempfile::NamedTempFile::new().unwrap();
    std::fs::write(secret.path(), "secret").unwrap();
    std::os::unix::fs::symlink(secret.path(), dir.path().join("leak.txt")).unwrap();
    let app = SiteAssets::load(dir.path()).unwrap().router();
    let rt = tokio::runtime::Builder::new_current_thread()
        .build()
        .unwrap();
    let (status, _, body) = rt.block_on(call(&app, Method::GET, "/app/leak.txt"));
    assert_eq!(status, StatusCode::NOT_FOUND);
    assert!(!body.contains("secret"));
}
