//! Adapters from `platform-eve` to the accounts ports.

use std::sync::Arc;

use futures_util::future::BoxFuture;
use platform_eve::{Pkce, SsoClient, SsoError};
use secrecy::SecretString;
use url::Url;

use crate::{AccountsError, IdentityClaim, IdentityProvider, LoginSecrets};

fn identity_error(error: &SsoError) -> AccountsError {
    // The error's Display is safe to log: it holds no body, code, token or secret.
    tracing::warn!(error = %error, "EVE SSO call failed");
    AccountsError::Identity(error.category())
}

/// [`IdentityProvider`] over the EVE SSO client.
pub struct EveIdentityProvider {
    sso: Arc<SsoClient>,
}

impl EveIdentityProvider {
    #[must_use]
    pub fn new(sso: Arc<SsoClient>) -> Self {
        Self { sso }
    }
}

impl IdentityProvider for EveIdentityProvider {
    fn authorize_url(
        &self,
        state: &str,
        challenge: &str,
    ) -> BoxFuture<'_, Result<Url, AccountsError>> {
        let (state, challenge) = (state.to_owned(), challenge.to_owned());
        Box::pin(async move {
            self.sso
                .authorize_url(&state, &challenge)
                .await
                .map_err(|e| identity_error(&e))
        })
    }

    fn exchange(
        &self,
        code: &str,
        verifier: &SecretString,
    ) -> BoxFuture<'_, Result<IdentityClaim, AccountsError>> {
        let code = code.to_owned();
        let verifier = verifier.clone();
        Box::pin(async move {
            let identity = self
                .sso
                .exchange_code(&code, &verifier)
                .await
                .map_err(|e| identity_error(&e))?;
            // Scopes are not needed to link an account; the access token is already gone.
            Ok(IdentityClaim {
                character_id: identity.character_id,
                name: identity.character_name,
                owner_hash: identity.owner_hash,
            })
        })
    }
}

/// [`LoginSecrets`] from the operating system's random number generator.
pub struct OsLoginSecrets;

impl LoginSecrets for OsLoginSecrets {
    fn state(&self) -> Result<String, AccountsError> {
        platform_eve::random_state().map_err(|e| identity_error(&e))
    }

    fn pkce(&self) -> Result<(SecretString, String), AccountsError> {
        let pkce = Pkce::generate().map_err(|e| identity_error(&e))?;
        Ok((pkce.verifier, pkce.challenge))
    }
}
