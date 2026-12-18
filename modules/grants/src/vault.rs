//! Authenticated encryption of refresh tokens (ADR 0029): AES-256-GCM, a random nonce per seal,
//! and the grant, workspace and character as associated data, so a stored value cannot be moved
//! to another row. Keys come from configuration; the key ring holds the current key and, while a
//! rotation is in progress, the previous one for decrypting only.

use aws_lc_rs::aead::{Aad as AeadAad, LessSafeKey, Nonce, UnboundKey, AES_256_GCM, NONCE_LEN};
use kernel::{EveCharacterId, GrantId, WorkspaceId};
use secrecy::{ExposeSecret, SecretBox, SecretString};
use sha2::{Digest, Sha256};

use crate::VaultError;

/// What a ciphertext is bound to.
#[derive(Debug, Clone)]
pub struct Aad {
    pub grant_id: GrantId,
    pub workspace: WorkspaceId,
    pub character: EveCharacterId,
}

impl Aad {
    fn bytes(&self) -> Vec<u8> {
        format!(
            "grants/v1|{}|{}|{}",
            self.grant_id,
            self.workspace,
            self.character.get()
        )
        .into_bytes()
    }
}

/// A sealed credential: which key sealed it and `nonce || ciphertext || tag`.
#[derive(Clone, PartialEq, Eq)]
pub struct Sealed {
    pub key_id: String,
    pub bytes: Vec<u8>,
}

impl std::fmt::Debug for Sealed {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Sealed")
            .field("key_id", &self.key_id)
            .field("len", &self.bytes.len())
            .finish()
    }
}

struct Key {
    id: String,
    bytes: SecretBox<[u8; 32]>,
}

impl Key {
    fn new(raw: [u8; 32]) -> Self {
        // The id names the key without revealing it: four bytes of its digest.
        let digest = Sha256::digest(raw);
        let id = digest.iter().take(4).map(|b| format!("{b:02x}")).collect();
        Self {
            id,
            bytes: SecretBox::new(Box::new(raw)),
        }
    }

    fn aead(&self) -> Result<LessSafeKey, VaultError> {
        UnboundKey::new(&AES_256_GCM, self.bytes.expose_secret())
            .map(LessSafeKey::new)
            .map_err(|_| VaultError::Corrupt)
    }
}

/// The keys this process holds. `Debug` prints key ids only.
pub struct KeyRing {
    current: Key,
    previous: Option<Key>,
}

impl std::fmt::Debug for KeyRing {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("KeyRing")
            .field("current", &self.current.id)
            .field("previous", &self.previous.as_ref().map(|k| k.id.as_str()))
            .finish()
    }
}

impl KeyRing {
    #[must_use]
    pub fn new(current: [u8; 32], previous: Option<[u8; 32]>) -> Self {
        Self {
            current: Key::new(current),
            previous: previous.map(Key::new),
        }
    }

    #[must_use]
    pub fn current_key_id(&self) -> &str {
        &self.current.id
    }

    /// Whether a ciphertext sealed with `key_id` can be opened by this ring.
    #[must_use]
    pub fn knows(&self, key_id: &str) -> bool {
        self.find(key_id).is_some()
    }

    fn find(&self, key_id: &str) -> Option<&Key> {
        std::iter::once(&self.current)
            .chain(self.previous.as_ref())
            .find(|k| k.id == key_id)
    }

    /// Seals `plain` with the current key.
    pub fn seal(&self, plain: &SecretString, aad: &Aad) -> Result<Sealed, VaultError> {
        let mut nonce_bytes = [0u8; NONCE_LEN];
        aws_lc_rs::rand::fill(&mut nonce_bytes).map_err(|_| VaultError::Randomness)?;
        let mut in_out = plain.expose_secret().as_bytes().to_vec();
        let sealed = self.current.aead()?.seal_in_place_append_tag(
            Nonce::assume_unique_for_key(nonce_bytes),
            AeadAad::from(aad.bytes()),
            &mut in_out,
        );
        if sealed.is_err() {
            in_out.fill(0);
            return Err(VaultError::Corrupt);
        }
        let mut bytes = nonce_bytes.to_vec();
        bytes.extend_from_slice(&in_out);
        Ok(Sealed {
            key_id: self.current.id.clone(),
            bytes,
        })
    }

    /// Opens a sealed credential for the row `aad` names. Any mismatch is `Corrupt`.
    pub fn open(&self, sealed: &Sealed, aad: &Aad) -> Result<SecretString, VaultError> {
        let key = self.find(&sealed.key_id).ok_or(VaultError::UnknownKey)?;
        if sealed.bytes.len() < NONCE_LEN {
            return Err(VaultError::Corrupt);
        }
        let (nonce, body) = sealed.bytes.split_at(NONCE_LEN);
        let nonce: [u8; NONCE_LEN] = nonce.try_into().map_err(|_| VaultError::Corrupt)?;
        let mut in_out = body.to_vec();
        let opened = key.aead()?.open_in_place(
            Nonce::assume_unique_for_key(nonce),
            AeadAad::from(aad.bytes()),
            &mut in_out,
        );
        let text = match opened {
            Ok(plain) => String::from_utf8(plain.to_vec()).map_err(|_| VaultError::Corrupt),
            Err(_) => Err(VaultError::Corrupt),
        };
        in_out.fill(0);
        text.map(SecretString::from)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use kernel::{EveCharacterId, GrantId, WorkspaceId};
    use proptest::prelude::*;
    use secrecy::{ExposeSecret, SecretString};

    const GRANT: &str = "0123456789abcdef0123456789abcdef";
    const OTHER_GRANT: &str = "fedcba9876543210fedcba9876543210";
    const WS: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
    const OTHER_WS: &str = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";

    fn aad() -> Aad {
        Aad {
            grant_id: GRANT.parse::<GrantId>().unwrap(),
            workspace: WS.parse::<WorkspaceId>().unwrap(),
            character: EveCharacterId::new(2_112_625_428),
        }
    }

    fn ring() -> KeyRing {
        KeyRing::new([7; 32], None)
    }

    fn secret(s: &str) -> SecretString {
        SecretString::from(s.to_owned())
    }

    #[test]
    fn round_trips() {
        let sealed = ring().seal(&secret("refresh-token"), &aad()).unwrap();
        let opened = ring().open(&sealed, &aad()).unwrap();
        assert_eq!(opened.expose_secret(), "refresh-token");
    }

    #[test]
    fn two_seals_of_the_same_plaintext_differ() {
        let a = ring().seal(&secret("same"), &aad()).unwrap();
        let b = ring().seal(&secret("same"), &aad()).unwrap();
        assert_ne!(a.bytes, b.bytes);
    }

    #[test]
    fn ciphertext_does_not_contain_the_plaintext() {
        let sealed = ring().seal(&secret("refresh-token"), &aad()).unwrap();
        assert!(!sealed
            .bytes
            .windows(13)
            .any(|w| w == "refresh-token".as_bytes()));
    }

    #[test]
    fn wrong_aad_fails_to_open() {
        let sealed = ring().seal(&secret("t"), &aad()).unwrap();
        let mut other = aad();
        other.grant_id = OTHER_GRANT.parse().unwrap();
        assert_eq!(
            ring().open(&sealed, &other).unwrap_err(),
            VaultError::Corrupt
        );
        let mut other = aad();
        other.workspace = OTHER_WS.parse().unwrap();
        assert_eq!(
            ring().open(&sealed, &other).unwrap_err(),
            VaultError::Corrupt
        );
        let mut other = aad();
        other.character = EveCharacterId::new(1);
        assert_eq!(
            ring().open(&sealed, &other).unwrap_err(),
            VaultError::Corrupt
        );
    }

    #[test]
    fn tampered_byte_fails() {
        let mut sealed = ring().seal(&secret("t"), &aad()).unwrap();
        let last = sealed.bytes.len() - 1;
        sealed.bytes[last] ^= 1;
        assert_eq!(
            ring().open(&sealed, &aad()).unwrap_err(),
            VaultError::Corrupt
        );
    }

    #[test]
    fn truncated_bytes_are_corrupt_not_a_panic() {
        let mut sealed = ring().seal(&secret("t"), &aad()).unwrap();
        sealed.bytes.truncate(5);
        assert_eq!(
            ring().open(&sealed, &aad()).unwrap_err(),
            VaultError::Corrupt
        );
    }

    #[test]
    fn previous_key_opens_old_ciphertext() {
        let old = KeyRing::new([1; 32], None);
        let sealed = old.seal(&secret("t"), &aad()).unwrap();
        let rotated = KeyRing::new([2; 32], Some([1; 32]));
        assert_eq!(rotated.open(&sealed, &aad()).unwrap().expose_secret(), "t");
        assert_ne!(sealed.key_id, rotated.current_key_id());
        assert!(rotated.knows(&sealed.key_id));
    }

    #[test]
    fn unknown_key_id_is_unknown_key() {
        let sealed = KeyRing::new([1; 32], None)
            .seal(&secret("t"), &aad())
            .unwrap();
        let other = KeyRing::new([2; 32], None);
        assert_eq!(
            other.open(&sealed, &aad()).unwrap_err(),
            VaultError::UnknownKey
        );
        assert!(!other.knows(&sealed.key_id));
    }

    #[test]
    fn current_key_id_changes_with_key() {
        assert_ne!(
            KeyRing::new([1; 32], None).current_key_id(),
            KeyRing::new([2; 32], None).current_key_id()
        );
        assert_eq!(KeyRing::new([1; 32], None).current_key_id().len(), 8);
    }

    #[test]
    fn debug_of_keyring_and_sealed_hides_material() {
        let sealed = ring().seal(&secret("refresh-token"), &aad()).unwrap();
        let shown = format!("{:?} {:?}", ring(), sealed);
        assert!(!shown.contains("refresh-token"));
        assert!(!shown.contains("[7, 7"));
        assert!(!shown.contains(&format!("{:?}", sealed.bytes)));
    }

    proptest! {
        #[test]
        fn any_plaintext_round_trips(text in ".{0,200}") {
            let sealed = ring().seal(&secret(&text), &aad()).unwrap();
            let opened = ring().open(&sealed, &aad()).unwrap();
            prop_assert_eq!(opened.expose_secret(), text.as_str());
        }
    }
}
