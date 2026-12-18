//! Adapters from `platform-eve` and `platform-jobs` to the grants ports.

use std::sync::Arc;
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{GrantError, GrantId, PortError};
use platform_eve::{GrantTokens, Pkce, SsoClient, SsoError};
use platform_jobs::{Keys, Lease, Leases, RedisPool};
use secrecy::SecretString;
use url::Url;

use crate::{CharacterLeases, ConsentSecrets, LeaseGuard, TokenSource};

const RECONNECT: &str = "EVE no longer honors this permission. Connect the character again.";
const DECLINED: &str = "EVE did not accept this request. Start again from the app.";

/// How a failed consent exchange reads to the player. The error's `Display` is safe to log: it
/// holds no body, code, token or secret.
fn exchange_error(error: &SsoError) -> GrantError {
    tracing::warn!(error = %error, "EVE SSO exchange failed");
    match error.category() {
        kernel::ErrorCategory::Authentication => GrantError::Rejected(DECLINED),
        _ => GrantError::Unavailable,
    }
}

/// Only an explicit `invalid_grant` ends a grant; every other refresh failure is retried later.
fn refresh_error(error: &SsoError) -> GrantError {
    tracing::warn!(error = %error, "EVE SSO refresh failed");
    match error {
        SsoError::GrantRejected => GrantError::Rejected(RECONNECT),
        _ => GrantError::Unavailable,
    }
}

/// [`TokenSource`] over the EVE SSO client.
pub struct EveTokenSource {
    sso: Arc<SsoClient>,
}

impl EveTokenSource {
    #[must_use]
    pub fn new(sso: Arc<SsoClient>) -> Self {
        Self { sso }
    }
}

impl TokenSource for EveTokenSource {
    fn authorize_url<'a>(
        &'a self,
        state: &'a str,
        challenge: &'a str,
        scopes: &'a [String],
    ) -> BoxFuture<'a, Result<Url, GrantError>> {
        Box::pin(async move {
            self.sso
                .authorize_url_with_scopes(state, challenge, scopes)
                .await
                .map_err(|e| exchange_error(&e))
        })
    }

    fn exchange<'a>(
        &'a self,
        code: &'a str,
        verifier: &'a SecretString,
    ) -> BoxFuture<'a, Result<GrantTokens, GrantError>> {
        Box::pin(async move {
            self.sso
                .exchange_code_for_grant(code, verifier)
                .await
                .map_err(|e| exchange_error(&e))
        })
    }

    fn refresh<'a>(
        &'a self,
        refresh_token: &'a SecretString,
    ) -> BoxFuture<'a, Result<GrantTokens, GrantError>> {
        Box::pin(async move {
            self.sso
                .refresh(refresh_token)
                .await
                .map_err(|e| refresh_error(&e))
        })
    }

    fn revoke<'a>(
        &'a self,
        refresh_token: &'a SecretString,
    ) -> BoxFuture<'a, Result<(), GrantError>> {
        Box::pin(async move {
            self.sso
                .revoke(refresh_token)
                .await
                .map_err(|e| exchange_error(&e))
        })
    }
}

/// [`ConsentSecrets`] from the operating system's random number generator.
pub struct OsConsentSecrets;

impl ConsentSecrets for OsConsentSecrets {
    fn state(&self) -> Result<String, GrantError> {
        platform_eve::random_state().map_err(|e| exchange_error(&e))
    }

    fn pkce(&self) -> Result<(SecretString, String), GrantError> {
        let pkce = Pkce::generate().map_err(|e| exchange_error(&e))?;
        Ok((pkce.verifier, pkce.challenge))
    }

    fn grant_id(&self) -> Result<GrantId, GrantError> {
        let mut bytes = [0u8; 16];
        aws_lc_rs::rand::fill(&mut bytes).map_err(|_| GrantError::Unavailable)?;
        let hex: String = bytes.iter().map(|b| format!("{b:02x}")).collect();
        hex.parse().map_err(|_| GrantError::Unavailable)
    }
}

/// [`CharacterLeases`] over the Redis leases of `platform-jobs`.
pub struct RedisCharacterLeases {
    pool: RedisPool,
    keys: Keys,
}

impl RedisCharacterLeases {
    #[must_use]
    pub fn new(pool: RedisPool, keys: Keys) -> Self {
        Self { pool, keys }
    }
}

struct RedisGuard {
    lease: Lease,
    pool: RedisPool,
    keys: Keys,
}

impl LeaseGuard for RedisGuard {
    fn release(self: Box<Self>) -> BoxFuture<'static, ()> {
        Box::pin(async move {
            // A lease that expired is already free; a failed release only waits out its TTL.
            if let Err(error) = self.lease.release(&self.pool, &self.keys).await {
                tracing::warn!(error = %error, "releasing a refresh lease failed");
            }
        })
    }
}

impl CharacterLeases for RedisCharacterLeases {
    fn acquire<'a>(
        &'a self,
        key: &'a str,
        ttl: Duration,
    ) -> BoxFuture<'a, Result<Option<Box<dyn LeaseGuard>>, PortError>> {
        Box::pin(async move {
            let lease = Leases::acquire(&self.pool, &self.keys, key, ttl)
                .await
                .map_err(|e| {
                    tracing::warn!(error = %e, "acquiring a refresh lease failed");
                    PortError::new(kernel::ErrorCategory::TransientInfra, "lease store failed")
                })?;
            Ok(lease.map(|lease| {
                Box::new(RedisGuard {
                    lease,
                    pool: self.pool.clone(),
                    keys: self.keys.clone(),
                }) as Box<dyn LeaseGuard>
            }))
        })
    }
}

#[cfg(test)]
mod tests {
    use kernel::GrantError;

    use super::*;

    #[test]
    fn os_secrets_are_random_valid_and_distinct() {
        let secrets = OsConsentSecrets;
        let a = secrets.grant_id().unwrap();
        let b = secrets.grant_id().unwrap();
        assert_ne!(a, b);
        assert_eq!(a.as_str().len(), 32);
        assert_ne!(secrets.state().unwrap(), secrets.state().unwrap());
        let (verifier, challenge) = secrets.pkce().unwrap();
        assert_eq!(secrecy::ExposeSecret::expose_secret(&verifier).len(), 43);
        assert!(!challenge.is_empty());
    }

    #[test]
    fn only_a_rejected_grant_is_a_rejection_on_refresh() {
        assert!(matches!(
            refresh_error(&SsoError::GrantRejected),
            GrantError::Rejected(_)
        ));
        for other in [
            SsoError::Transport("x"),
            SsoError::InvalidToken("x"),
            SsoError::TokenRejected { status: 503 },
            SsoError::UpstreamProtocol("x"),
        ] {
            assert_eq!(refresh_error(&other), GrantError::Unavailable, "{other:?}");
        }
    }

    #[test]
    fn exchange_authentication_failures_are_rejections_and_others_unavailable() {
        assert!(matches!(
            exchange_error(&SsoError::TokenRejected { status: 400 }),
            GrantError::Rejected(_)
        ));
        assert!(matches!(
            exchange_error(&SsoError::InvalidToken("x")),
            GrantError::Rejected(_)
        ));
        assert_eq!(
            exchange_error(&SsoError::Transport("x")),
            GrantError::Unavailable
        );
    }
}
