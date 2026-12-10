//! Conformance vector tests: the deterministic vectors from the repo's
//! conformance directory must verify exactly as the format documents say.

use rizzbase_doctor::{brainrot, envelope, examine};
use serde_json::Value;
use std::path::PathBuf;

fn conformance(name: &str) -> Value {
    let path = PathBuf::from(env!("CARGO_MANIFEST_DIR"))
        .join("../../conformance")
        .join(name);
    let text = std::fs::read_to_string(&path)
        .unwrap_or_else(|e| panic!("read {}: {e}", path.display()));
    serde_json::from_str(&text).unwrap()
}

fn hex_decode(s: &str) -> Vec<u8> {
    assert!(s.len() % 2 == 0);
    (0..s.len())
        .step_by(2)
        .map(|i| u8::from_str_radix(&s[i..i + 2], 16).unwrap())
        .collect()
}

#[test]
fn v1_envelope_vector_decrypts_to_expected_plaintext() {
    let vector = conformance("format-v1.json");
    let passphrase = vector["passphrase"].as_str().unwrap();
    let envelope_hex = hex_decode(vector["envelopeHex"].as_str().unwrap());
    let expected_plaintext = vector["plaintextUtf8"].as_str().unwrap().as_bytes();

    // The Brainrot text form decodes to exactly the envelope bytes.
    let from_text = brainrot::decode(vector["brainrotText"].as_str().unwrap()).unwrap();
    assert_eq!(from_text, envelope_hex);

    // The envelope opens with the vector passphrase to the vector plaintext.
    let plaintext = envelope::open(&envelope_hex, passphrase).unwrap();
    assert_eq!(plaintext, expected_plaintext);

    // The header carries the vector salt and nonce.
    let salt = hex_decode(vector["saltHex"].as_str().unwrap());
    let nonce = hex_decode(vector["nonceHex"].as_str().unwrap());
    assert_eq!(&envelope_hex[8..24], salt.as_slice());
    assert_eq!(&envelope_hex[24..36], nonce.as_slice());

    // A wrong passphrase is an authentication failure, not a panic.
    assert_eq!(
        envelope::open(&envelope_hex, "wrong-passphrase"),
        Err(envelope::EnvelopeError::AuthenticationFailed)
    );
}

#[test]
fn v2_page_vector_verifies() {
    let vector = conformance("format-v2-page.json");
    let key_bytes = hex_decode(vector["key"].as_str().unwrap());
    let mut key = [0u8; 32];
    key.copy_from_slice(&key_bytes);
    let store_id = vector["storeId"].as_str().unwrap();
    let page_id = vector["pageId"].as_str().unwrap();
    let index = vector["index"].as_u64().unwrap();

    // The Doctor's AAD construction matches the vector byte for byte.
    let aad = examine::page_aad(store_id, page_id, index);
    assert_eq!(aad, hex_decode(vector["aad"].as_str().unwrap()));

    // nonce || ciphertextAndTag authenticates and decrypts to the plaintext.
    let mut sealed = hex_decode(vector["nonce"].as_str().unwrap());
    sealed.extend_from_slice(&hex_decode(vector["ciphertextAndTag"].as_str().unwrap()));
    let plaintext = examine::open_page(&key, &sealed, &aad).unwrap();
    assert_eq!(plaintext, vector["plaintext"].as_str().unwrap().as_bytes());

    // A flipped ciphertext byte fails authentication.
    let mut damaged = sealed.clone();
    let mid = damaged.len() / 2;
    damaged[mid] ^= 0x01;
    assert!(examine::open_page(&key, &damaged, &aad).is_err());
}
