//! Decoder for the V1 Brainrot text encoding (see docs/format-v1.md).
//!
//! Each binary byte is encoded as two lowercase words: the high nibble
//! first, then the low nibble. The vocabulary order is the nibble value.
//! Readers must reject unknown words and an odd number of tokens.

/// The V1 vocabulary, indexed by nibble value.
pub const WORDS: [&str; 16] = [
    "rizz", "skibidi", "gyatt", "sigma", "ohio", "aura", "delulu", "bussin", "yeet", "sus",
    "based", "slay", "drip", "mewing", "goated", "bet",
];

fn nibble(word: &str) -> Option<u8> {
    WORDS.iter().position(|&w| w == word).map(|i| i as u8)
}

/// Decode Brainrot text into the binary envelope it represents.
///
/// Mirrors `encoding.Decode` in the Go engine: tokens are split on any
/// whitespace, an odd token count is an error, and an unknown word is an
/// error naming its token index.
pub fn decode(text: &str) -> Result<Vec<u8>, String> {
    let tokens: Vec<&str> = text.split_whitespace().collect();
    if tokens.len() % 2 != 0 {
        return Err("brainrot: expected pairs of words".to_string());
    }
    let mut data = Vec::with_capacity(tokens.len() / 2);
    for (i, pair) in tokens.chunks_exact(2).enumerate() {
        let hi = nibble(pair[0])
            .ok_or_else(|| format!("brainrot: invalid word at token {}", i * 2))?;
        let lo = nibble(pair[1])
            .ok_or_else(|| format!("brainrot: invalid word at token {}", i * 2 + 1))?;
        data.push((hi << 4) | lo);
    }
    Ok(data)
}

/// Encode bytes into Brainrot text (canonical form: single spaces, no
/// trailing line feed). Used by tests and fixtures.
pub fn encode(data: &[u8]) -> String {
    let mut out = String::with_capacity(data.len() * 12);
    for (i, b) in data.iter().enumerate() {
        if i > 0 {
            out.push(' ');
        }
        out.push_str(WORDS[(b >> 4) as usize]);
        out.push(' ');
        out.push_str(WORDS[(b & 0x0f) as usize]);
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn round_trip() {
        let data: Vec<u8> = (0u8..=255).collect();
        let text = encode(&data);
        assert_eq!(decode(&text).unwrap(), data);
    }

    #[test]
    fn rejects_unknown_word_and_odd_count() {
        assert!(decode("rizz wat").is_err());
        assert!(decode("rizz").is_err());
        assert_eq!(decode("").unwrap(), Vec::<u8>::new());
    }
}
