//! The V1 encrypted envelope, mirroring `engine/crypto/envelope.go` and
//! docs/format-v1.md.
//!
//! Layout (36 byte header, which is also the AES-GCM additional data):
//! `RIZZ` magic, format version byte (1), KDF identifier byte (1 for
//! PBKDF2-HMAC-SHA256), two reserved zero bytes, 16 byte salt, 12 byte
//! nonce, then AES-256-GCM ciphertext with its 16 byte tag. The key is
//! PBKDF2-HMAC-SHA256 over the exact UTF-8 passphrase bytes, 600,000
//! iterations, 32 byte output.

use aes_gcm::aead::{Aead, KeyInit, Payload};
use aes_gcm::{Aes256Gcm, Key, Nonce};
use pbkdf2::pbkdf2_hmac;
use sha2::Sha256;

pub const HEADER_SIZE: usize = 36;
pub const SALT_SIZE: usize = 16;
pub const NONCE_SIZE: usize = 12;
pub const TAG_SIZE: usize = 16;
pub const MIN_ENVELOPE_SIZE: usize = HEADER_SIZE + TAG_SIZE;
pub const ITERATIONS: u32 = 600_000;

/// The distinct ways opening an envelope can fail, named so the Doctor can
/// report the exact stage that failed.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum EnvelopeError {
    /// The envelope is shorter than the 52 byte minimum.
    Truncated,
    /// The first four bytes are not the ASCII `RIZZ` magic.
    InvalidMagic,
    /// The container format version byte is not 1.
    UnsupportedVersion(u8),
    /// The key derivation identifier byte is not 1.
    UnsupportedKdf(u8),
    /// One of the reserved header bytes is nonzero.
    ReservedNonZero,
    /// AES-GCM authentication failed: wrong passphrase or damaged data.
    /// The two are indistinguishable, exactly as in the Go engine.
    AuthenticationFailed,
}

impl EnvelopeError {
    /// Short stage name used in reports.
    pub fn stage(&self) -> &'static str {
        match self {
            EnvelopeError::Truncated => "truncated",
            EnvelopeError::InvalidMagic
            | EnvelopeError::UnsupportedVersion(_)
            | EnvelopeError::UnsupportedKdf(_)
            | EnvelopeError::ReservedNonZero => "format",
            EnvelopeError::AuthenticationFailed => "authentication",
        }
    }

    /// Plain language description used in reports.
    pub fn describe(&self) -> String {
        match self {
            EnvelopeError::Truncated => {
                "file is truncated: the envelope is shorter than the 52 byte minimum".to_string()
            }
            EnvelopeError::InvalidMagic => {
                "invalid magic: the file does not start with the RIZZ header".to_string()
            }
            EnvelopeError::UnsupportedVersion(v) => {
                format!("unsupported format version {v}: this doctor reads version 1 envelopes")
            }
            EnvelopeError::UnsupportedKdf(k) => {
                format!("unsupported key derivation identifier {k}")
            }
            EnvelopeError::ReservedNonZero => {
                "invalid header: reserved bytes are not zero".to_string()
            }
            EnvelopeError::AuthenticationFailed => {
                "authentication failed (wrong passphrase or damaged data)".to_string()
            }
        }
    }
}

/// Validate the envelope header without deriving a key. Returns the format
/// version on success.
pub fn inspect_header(envelope: &[u8]) -> Result<u8, EnvelopeError> {
    if envelope.len() < MIN_ENVELOPE_SIZE {
        return Err(EnvelopeError::Truncated);
    }
    if &envelope[0..4] != b"RIZZ" {
        return Err(EnvelopeError::InvalidMagic);
    }
    if envelope[4] != 1 {
        return Err(EnvelopeError::UnsupportedVersion(envelope[4]));
    }
    if envelope[5] != 1 {
        return Err(EnvelopeError::UnsupportedKdf(envelope[5]));
    }
    if envelope[6] != 0 || envelope[7] != 0 {
        return Err(EnvelopeError::ReservedNonZero);
    }
    Ok(envelope[4])
}

fn derive_key(passphrase: &str, salt: &[u8]) -> [u8; 32] {
    let mut key = [0u8; 32];
    pbkdf2_hmac::<Sha256>(passphrase.as_bytes(), salt, ITERATIONS, &mut key);
    key
}

/// Open a V1 envelope with a passphrase, exactly as the Go engine's
/// `crypto.Open` does. The passphrase must not be empty; callers reject an
/// empty passphrase before calling.
pub fn open(envelope: &[u8], passphrase: &str) -> Result<Vec<u8>, EnvelopeError> {
    inspect_header(envelope)?;
    let header = &envelope[..HEADER_SIZE];
    let salt = &header[8..8 + SALT_SIZE];
    let nonce = &header[8 + SALT_SIZE..HEADER_SIZE];
    let key = derive_key(passphrase, salt);
    let cipher = Aes256Gcm::new(Key::<Aes256Gcm>::from_slice(&key));
    cipher
        .decrypt(
            Nonce::from_slice(nonce),
            Payload {
                msg: &envelope[HEADER_SIZE..],
                aad: header,
            },
        )
        .map_err(|_| EnvelopeError::AuthenticationFailed)
}
