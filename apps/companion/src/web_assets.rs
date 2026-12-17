//! The built web shell (`apps/web`), served from memory under `/app/`.
//!
//! The site is read once at start-up: every regular file below the assets directory is loaded and
//! later requests are looked up by exact relative path, so no request ever touches the file system
//! and a crafted path cannot reach anything that was not loaded. Anything under `/app/` that is
//! not a file and does not look like one (no extension) gets the shell, so a reload of a direct
//! path works. The shell is the only page; there is no server-side rendering and no Node process.

use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::sync::Arc;

use axum::body::Body;
use axum::extract::{Request, State};
use axum::http::{header, HeaderValue, StatusCode};
use axum::response::Response;
use axum::routing::get;
use axum::Router;
use thiserror::Error;

/// Most bytes of built assets held in memory. The current build is a few hundred kilobytes.
const MAX_TOTAL_BYTES: u64 = 8 * 1024 * 1024;
/// Most files loaded; a bundler emitting more has changed shape and needs a look.
const MAX_FILES: usize = 500;

/// The shell may load only its own scripts and styles and talk only to its own origin. No inline
/// script or style is needed, so none is allowed.
const CONTENT_SECURITY_POLICY: &str = "default-src 'none'; script-src 'self'; style-src 'self'; \
img-src 'self' data:; font-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'self'; \
frame-ancestors 'none'";

/// Why the built site could not be loaded.
#[derive(Debug, Error)]
pub enum SiteError {
    /// The directory or one of its files could not be read.
    #[error("cannot read web assets at {path}: {source}")]
    Unreadable {
        /// What was being read.
        path: PathBuf,
        /// The OS error.
        source: std::io::Error,
    },
    /// The directory has no `index.html`: the frontend was not built or not copied.
    #[error("web assets at {path} have no index.html; build apps/web first")]
    NoShell {
        /// The assets directory.
        path: PathBuf,
    },
    /// The site is larger than the limits.
    #[error("web assets at {path} exceed the size or file count limit")]
    TooLarge {
        /// The assets directory.
        path: PathBuf,
    },
    /// A file name is not valid UTF-8 and cannot be a URL path.
    #[error("web assets at {path} contain a file name that is not valid UTF-8")]
    BadName {
        /// The assets directory.
        path: PathBuf,
    },
}

struct Asset {
    body: Arc<[u8]>,
    content_type: &'static str,
    cache_control: &'static str,
}

/// The loaded site.
pub struct SiteAssets {
    files: HashMap<String, Asset>,
}

impl SiteAssets {
    /// Loads the built site from `dir`. Symbolic links and other non-regular files are ignored.
    pub fn load(dir: &Path) -> Result<Self, SiteError> {
        let mut files = HashMap::new();
        let mut total = 0_u64;
        let mut pending = vec![(dir.to_path_buf(), String::new())];
        // Blocking reads are fine: this runs once, before the server starts.
        while let Some((current, prefix)) = pending.pop() {
            let entries = std::fs::read_dir(&current).map_err(|source| SiteError::Unreadable {
                path: current.clone(),
                source,
            })?;
            for entry in entries {
                let entry = entry.map_err(|source| SiteError::Unreadable {
                    path: current.clone(),
                    source,
                })?;
                let path = entry.path();
                let kind = entry.file_type().map_err(|source| SiteError::Unreadable {
                    path: path.clone(),
                    source,
                })?;
                let name = entry
                    .file_name()
                    .into_string()
                    .map_err(|_| SiteError::BadName { path: dir.into() })?;
                let relative = format!("{prefix}{name}");
                if kind.is_dir() {
                    pending.push((path, format!("{relative}/")));
                } else if kind.is_file() {
                    let size = entry
                        .metadata()
                        .map_err(|source| SiteError::Unreadable {
                            path: path.clone(),
                            source,
                        })?
                        .len();
                    total = total.saturating_add(size);
                    if total > MAX_TOTAL_BYTES || files.len() >= MAX_FILES {
                        return Err(SiteError::TooLarge { path: dir.into() });
                    }
                    let content = std::fs::read(&path).map_err(|source| SiteError::Unreadable {
                        path: path.clone(),
                        source,
                    })?;
                    let asset = Asset {
                        body: content.into(),
                        content_type: content_type(&relative),
                        cache_control: if relative.starts_with("assets/") {
                            // Bundler file names carry a content hash, so they never change.
                            "public, max-age=31536000, immutable"
                        } else {
                            "no-cache"
                        },
                    };
                    files.insert(relative, asset);
                }
            }
        }
        if !files.contains_key("index.html") {
            return Err(SiteError::NoShell { path: dir.into() });
        }
        Ok(Self { files })
    }

    /// Routes for `/app`, `/app/` and everything below. Only reads are allowed.
    pub fn router(self) -> Router {
        let site = Arc::new(self);
        Router::new()
            .route("/app", get(serve))
            .route("/app/", get(serve))
            .route("/app/{*path}", get(serve))
            .with_state(site)
    }

    fn lookup(&self, relative: &str) -> Option<&Asset> {
        if relative.is_empty() {
            return self.files.get("index.html");
        }
        if let Some(asset) = self.files.get(relative) {
            return Some(asset);
        }
        // A path that names a file (or the hashed-asset folder) but is not loaded is a real
        // miss; only extensionless paths are client-side routes.
        let last = relative.rsplit('/').next().unwrap_or("");
        let looks_like_file = relative.starts_with("assets/") || last.contains('.');
        if looks_like_file {
            None
        } else {
            self.files.get("index.html")
        }
    }
}

async fn serve(State(site): State<Arc<SiteAssets>>, request: Request) -> Response {
    let path = request.uri().path();
    let relative = path
        .strip_prefix("/app")
        .unwrap_or("")
        .trim_start_matches('/');
    let mut response = match site.lookup(relative) {
        Some(asset) => {
            let mut response = Response::new(Body::from(asset.body.to_vec()));
            let headers = response.headers_mut();
            headers.insert(
                header::CONTENT_TYPE,
                HeaderValue::from_static(asset.content_type),
            );
            headers.insert(
                header::CACHE_CONTROL,
                HeaderValue::from_static(asset.cache_control),
            );
            if asset.content_type.starts_with("text/html") {
                headers.insert(
                    header::CONTENT_SECURITY_POLICY,
                    HeaderValue::from_static(CONTENT_SECURITY_POLICY),
                );
            }
            response
        }
        None => {
            let mut response = Response::new(Body::from("not found"));
            *response.status_mut() = StatusCode::NOT_FOUND;
            response.headers_mut().insert(
                header::CONTENT_TYPE,
                HeaderValue::from_static("text/plain; charset=utf-8"),
            );
            response
        }
    };
    let headers = response.headers_mut();
    headers.insert(
        "x-content-type-options",
        HeaderValue::from_static("nosniff"),
    );
    headers.insert(
        header::REFERRER_POLICY,
        HeaderValue::from_static("no-referrer"),
    );
    headers.insert("x-frame-options", HeaderValue::from_static("DENY"));
    response
}

fn content_type(name: &str) -> &'static str {
    match name.rsplit('.').next().unwrap_or("") {
        "html" => "text/html; charset=utf-8",
        "js" | "mjs" => "text/javascript; charset=utf-8",
        "css" => "text/css; charset=utf-8",
        "json" | "webmanifest" => "application/json",
        "svg" => "image/svg+xml",
        "png" => "image/png",
        "ico" => "image/x-icon",
        "woff2" => "font/woff2",
        "txt" => "text/plain; charset=utf-8",
        _ => "application/octet-stream",
    }
}
