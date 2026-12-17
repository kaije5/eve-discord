use std::collections::HashSet;

use jsonwebtoken::{decode, decode_header, Algorithm, Validation};
use kernel::EveCharacterId;
use secrecy::{ExposeSecret, SecretString};
use serde::Deserialize;
use serde_json::Value;

use crate::body::{read_limited, BodyError, MAX_BODY};
use crate::{SsoClient, SsoError};

const EVE_AUDIENCE: &str = "EVE Online";
const SUB_PREFIX: &str = "CHARACTER:EVE:";
const MAX_NAME_CHARS: usize = 100;
const MAX_SCOPES: usize = 50;
const MAX_OWNER_CHARS: usize = 100;

/// An identity proven by a validated access token. The token itself is not kept.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct VerifiedIdentity {
    pub character_id: EveCharacterId,
    pub character_name: String,
    /// The `owner` claim: it identifies the EVE account that holds the character and changes
    /// when the character is transferred. `None` when the token carries none. Not a secret, but
    /// never shown to users or logged.
    pub owner_hash: Option<String>,
    pub scopes: Vec<String>,
}

/// Only the access token is read; any refresh token in the response is never deserialized.
#[derive(Deserialize)]
struct TokenResponse {
    access_token: String,
}

#[derive(Deserialize)]
struct Claims {
    iss: Option<String>,
    aud: Option<Value>,
    sub: Option<String>,
    name: Option<String>,
    owner: Option<Value>,
    scp: Option<Value>,
    exp: Option<i64>,
}

fn invalid(reason: &'static str) -> SsoError {
    SsoError::InvalidToken(reason)
}

fn parse_owner(owner: Option<Value>) -> Result<Option<String>, SsoError> {
    match owner {
        None | Some(Value::Null) => Ok(None),
        Some(Value::String(owner))
            if !owner.is_empty()
                && owner.chars().count() <= MAX_OWNER_CHARS
                && !owner.chars().any(char::is_control) =>
        {
            Ok(Some(owner))
        }
        Some(_) => Err(invalid("owner claim is not acceptable")),
    }
}

fn parse_sub(sub: &str) -> Result<EveCharacterId, SsoError> {
    let digits = sub
        .strip_prefix(SUB_PREFIX)
        .ok_or(invalid("subject is not a character"))?;
    if digits.is_empty() || digits.len() > 19 || !digits.bytes().all(|b| b.is_ascii_digit()) {
        return Err(invalid("subject id is malformed"));
    }
    let id: u64 = digits
        .parse()
        .map_err(|_| invalid("subject id is malformed"))?;
    if id == 0 || i64::try_from(id).is_err() {
        return Err(invalid("subject id is out of range"));
    }
    Ok(EveCharacterId::new(id))
}

fn parse_scopes(scp: Option<Value>) -> Result<Vec<String>, SsoError> {
    let scopes: Vec<String> = match scp {
        None | Some(Value::Null) => Vec::new(),
        Some(Value::String(s)) => s.split_whitespace().map(str::to_owned).collect(),
        Some(Value::Array(items)) => items
            .into_iter()
            .map(|v| match v {
                Value::String(s) => Ok(s),
                _ => Err(invalid("scope list is malformed")),
            })
            .collect::<Result<_, _>>()?,
        Some(_) => return Err(invalid("scope list is malformed")),
    };
    if scopes.len() > MAX_SCOPES {
        return Err(invalid("too many scopes"));
    }
    Ok(scopes)
}

fn audience_ok(aud: Option<&Value>, client_id: &str) -> bool {
    let Some(Value::Array(items)) = aud else {
        return false;
    };
    let has = |wanted: &str| items.iter().any(|v| v.as_str() == Some(wanted));
    has(client_id) && has(EVE_AUDIENCE)
}

impl SsoClient {
    /// Exchanges an authorization code for a token, validates it and returns the identity. The
    /// access token and any refresh token are dropped before this returns.
    pub async fn exchange_code(
        &self,
        code: &str,
        verifier: &SecretString,
    ) -> Result<VerifiedIdentity, SsoError> {
        let metadata = self.metadata.get().await?;
        let response = self
            .http
            .post(metadata.token_endpoint.clone())
            .basic_auth(
                &self.config.client_id,
                Some(self.config.client_secret.expose_secret()),
            )
            .form(&[
                ("grant_type", "authorization_code"),
                ("code", code),
                ("code_verifier", verifier.expose_secret()),
                ("redirect_uri", self.config.redirect_uri.as_str()),
            ])
            .send()
            .await
            .map_err(|_| SsoError::Transport("token request failed"))?;
        let status = response.status();
        if !status.is_success() {
            return Err(SsoError::TokenRejected {
                status: status.as_u16(),
            });
        }
        let bytes = read_limited(response, MAX_BODY)
            .await
            .map_err(|e| match e {
                BodyError::TooLarge => SsoError::UpstreamProtocol("token response is too large"),
                BodyError::CutOff => SsoError::Transport("token response was cut off"),
            })?;
        let token: TokenResponse = serde_json::from_slice(&bytes)
            .map_err(|_| SsoError::UpstreamProtocol("token response is not valid"))?;
        self.validate(&token.access_token, &metadata.jwks_uri).await
    }

    async fn validate(&self, jwt: &str, jwks_uri: &url::Url) -> Result<VerifiedIdentity, SsoError> {
        let header = decode_header(jwt).map_err(|_| invalid("token is malformed"))?;
        if header.alg != Algorithm::RS256 {
            return Err(invalid("unsupported signing algorithm"));
        }
        let kid = header.kid.ok_or(invalid("token has no key id"))?;
        let key = self.jwks.key_for(jwks_uri, &kid).await?;

        // Signature only: every claim is checked below so the rules live in one place and
        // expiry uses the injected clock.
        let mut validation = Validation::new(Algorithm::RS256);
        validation.validate_exp = false;
        validation.validate_nbf = false;
        validation.validate_aud = false;
        validation.leeway = 0;
        validation.required_spec_claims = HashSet::new();
        let claims = decode::<Claims>(jwt, &key, &validation)
            .map_err(|_| invalid("signature or claims are invalid"))?
            .claims;

        let exp = claims.exp.ok_or(invalid("token has no expiry"))?;
        if exp <= self.clock.now().as_i64() / 1000 {
            return Err(invalid("token has expired"));
        }
        let issuer = claims.iss.ok_or(invalid("token has no issuer"))?;
        if !self.issuer_forms.contains(&issuer) {
            return Err(invalid("issuer is not trusted"));
        }
        if !audience_ok(claims.aud.as_ref(), &self.config.client_id) {
            return Err(invalid("audience is wrong"));
        }
        let character_id = parse_sub(&claims.sub.ok_or(invalid("token has no subject"))?)?;
        let name = claims.name.ok_or(invalid("token has no character name"))?;
        if name.is_empty()
            || name.chars().count() > MAX_NAME_CHARS
            || name.chars().any(char::is_control)
        {
            return Err(invalid("character name is not acceptable"));
        }
        Ok(VerifiedIdentity {
            character_id,
            character_name: name,
            owner_hash: parse_owner(claims.owner)?,
            scopes: parse_scopes(claims.scp)?,
        })
    }
}
