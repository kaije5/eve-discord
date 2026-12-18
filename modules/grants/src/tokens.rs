//! How grants talks to EVE SSO. The adapter over `platform-eve` lives in `eve_adapter`; tests use
//! a fake.

use futures_util::future::BoxFuture;
use kernel::GrantError;
use platform_eve::GrantTokens;
use secrecy::SecretString;
use url::Url;

pub trait TokenSource: Send + Sync {
    /// The EVE URL that asks for exactly `scopes`.
    fn authorize_url<'a>(
        &'a self,
        state: &'a str,
        challenge: &'a str,
        scopes: &'a [String],
    ) -> BoxFuture<'a, Result<Url, GrantError>>;

    /// Trades the callback code for validated tokens, refresh token included.
    fn exchange<'a>(
        &'a self,
        code: &'a str,
        verifier: &'a SecretString,
    ) -> BoxFuture<'a, Result<GrantTokens, GrantError>>;
}
