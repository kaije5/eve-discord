use base64::{engine::general_purpose::URL_SAFE_NO_PAD, Engine};
use rand::rngs::SysRng;
use rand::TryRng;
use secrecy::SecretString;
use sha2::{Digest, Sha256};

use crate::SsoError;

fn random_token() -> Result<String, SsoError> {
    let mut bytes = [0u8; 32];
    SysRng
        .try_fill_bytes(&mut bytes)
        .map_err(|_| SsoError::Randomness)?;
    Ok(URL_SAFE_NO_PAD.encode(bytes))
}

/// A PKCE verifier and its S256 challenge (RFC 7636).
#[derive(Debug)]
pub struct Pkce {
    pub verifier: SecretString,
    pub challenge: String,
}

impl Pkce {
    /// 32 random bytes from the operating system, base64url without padding (43 characters).
    pub fn generate() -> Result<Pkce, SsoError> {
        let verifier = random_token()?;
        let challenge = challenge_for(&verifier);
        Ok(Pkce {
            verifier: SecretString::from(verifier),
            challenge,
        })
    }
}

/// `BASE64URL(SHA256(verifier))`.
#[must_use]
pub fn challenge_for(verifier: &str) -> String {
    URL_SAFE_NO_PAD.encode(Sha256::digest(verifier.as_bytes()))
}

/// An OAuth `state` value: 256 bits from the operating system.
pub fn random_state() -> Result<String, SsoError> {
    random_token()
}
