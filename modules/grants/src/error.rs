/// A vault failure. Messages are fixed phrases: they never contain keys, tokens or ciphertext.
#[derive(Debug, Clone, Copy, PartialEq, Eq, thiserror::Error)]
pub enum VaultError {
    /// The ciphertext names a key this process does not hold.
    #[error("the stored credential was sealed with an unknown key")]
    UnknownKey,
    /// Authentication failed: wrong key, wrong row, or altered bytes.
    #[error("the stored credential cannot be opened")]
    Corrupt,
    #[error("no secure randomness available")]
    Randomness,
}
