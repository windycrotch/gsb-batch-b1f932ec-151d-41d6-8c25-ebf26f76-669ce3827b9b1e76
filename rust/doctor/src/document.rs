//! Validation and counting for the decrypted Project document, following
//! docs/format-v1.md and the Go engine's `decodeProject` in
//! engine/core/project.go: strict JSON (no trailing values, no unknown
//! fields), document version 1, and the ID, name and timestamp rules the
//! engine enforces when it loads a project.
//!
//! One deliberate difference: the Go engine verifies the optional `sync`
//! extension cryptographically. The format specification instructs
//! implementations that do not support synchronization to reject a Project
//! containing `sync` rather than silently discarding it, so the Doctor
//! reports such a project at the document stage instead of passing it.

use serde_json::{Map, Value};
use std::collections::HashSet;

/// Counts and identity facts the Doctor reports for a sound document.
#[derive(Debug, Clone, PartialEq, Eq, serde::Serialize)]
pub struct ProjectInfo {
    pub name: String,
    #[serde(rename = "projectId")]
    pub project_id: Option<String>,
    pub lobbies: u64,
    pub yaps: u64,
    pub events: u64,
}

/// The Go engine's `validID`: non-whitespace content and at most 128 bytes.
fn valid_id(id: &str) -> bool {
    !id.trim().is_empty() && id.len() <= 128
}

/// Structural RFC 3339 validation, including the Go zero time check.
/// This is a shape and range check, not a full calendar parser; it accepts
/// the forms the Go engine's RFC 3339 parser accepts for engine written
/// timestamps.
pub fn valid_rfc3339_nonzero(s: &str) -> bool {
    let b = s.as_bytes();
    // YYYY-MM-DDTHH:MM:SS is 19 bytes; fraction and offset follow.
    if b.len() < 20 {
        return false;
    }
    let digit = |i: usize| b[i].is_ascii_digit();
    let num = |i: usize, n: usize| -> Option<u32> {
        let mut v: u32 = 0;
        for k in 0..n {
            if !digit(i + k) {
                return None;
            }
            v = v * 10 + (b[i + k] - b'0') as u32;
        }
        Some(v)
    };
    let (year, month, day) = match (num(0, 4), num(5, 2), num(8, 2)) {
        (Some(y), Some(m), Some(d)) if b[4] == b'-' && b[7] == b'-' => (y, m, d),
        _ => return false,
    };
    if b[10] != b'T' && b[10] != b't' {
        return false;
    }
    let (hour, minute, second) = match (num(11, 2), num(14, 2), num(17, 2)) {
        (Some(h), Some(m), Some(sec)) if b[13] == b':' && b[16] == b':' => (h, m, sec),
        _ => return false,
    };
    if !(1..=12).contains(&month) || day == 0 || hour > 23 || minute > 59 || second > 59 {
        return false;
    }
    let leap = (year % 4 == 0 && year % 100 != 0) || year % 400 == 0;
    let days_in_month = match month {
        1 | 3 | 5 | 7 | 8 | 10 | 12 => 31,
        4 | 6 | 9 | 11 => 30,
        2 => {
            if leap {
                29
            } else {
                28
            }
        }
        _ => return false,
    };
    if day > days_in_month {
        return false;
    }
    let mut i = 19;
    let mut fraction_nonzero = false;
    if i < b.len() && b[i] == b'.' {
        i += 1;
        let start = i;
        while i < b.len() && b[i].is_ascii_digit() {
            if b[i] != b'0' {
                fraction_nonzero = true;
            }
            i += 1;
        }
        if i == start {
            return false;
        }
    }
    if i >= b.len() {
        return false;
    }
    let offset_zero = match b[i] {
        b'Z' | b'z' => {
            i += 1;
            true
        }
        b'+' | b'-' => {
            let sign = b[i];
            // Offset is HH:MM, five more bytes, and must end the string.
            if i + 6 != b.len() || b[i + 3] != b':' {
                return false;
            }
            let (oh, om) = match (num(i + 1, 2), num(i + 4, 2)) {
                (Some(h), Some(m)) if h <= 23 && m <= 59 => (h, m),
                _ => return false,
            };
            i += 6;
            sign == b'+' && oh == 0 && om == 0 || sign == b'-' && oh == 0 && om == 0
        }
        _ => return false,
    };
    if i != b.len() {
        return false;
    }
    // Reject the Go zero time: 0001-01-01T00:00:00 at offset zero.
    let zero = year == 1
        && month == 1
        && day == 1
        && hour == 0
        && minute == 0
        && second == 0
        && !fraction_nonzero
        && offset_zero;
    !zero
}

fn as_object<'a>(value: &'a Value, what: &str) -> Result<&'a Map<String, Value>, String> {
    value
        .as_object()
        .ok_or_else(|| format!("decrypted document could not be parsed: {what} is not an object"))
}

fn check_unknown_fields(
    object: &Map<String, Value>,
    allowed: &[&str],
    what: &str,
) -> Result<(), String> {
    for key in object.keys() {
        if !allowed.contains(&key.as_str()) {
            return Err(format!(
                "decrypted document could not be parsed: unknown field \"{key}\" in {what}"
            ));
        }
    }
    Ok(())
}

fn timestamp_field(object: &Map<String, Value>, field: &str, what: &str) -> Result<(), String> {
    match object.get(field) {
        Some(Value::String(s)) if valid_rfc3339_nonzero(s) => Ok(()),
        _ => Err(format!(
            "decrypted document could not be parsed: {what} has an invalid \"{field}\" timestamp"
        )),
    }
}

/// Parse and validate a decrypted Project document, returning the counts
/// the Doctor reports. Any failure is a document stage problem.
pub fn inspect_document(data: &[u8]) -> Result<ProjectInfo, String> {
    let parsed: Value = serde_json::from_slice(data).map_err(|_| {
        "decrypted document could not be parsed: it is not valid JSON".to_string()
    })?;
    let root = as_object(&parsed, "the project document")?;
    check_unknown_fields(
        root,
        &["version", "projectId", "name", "createdAt", "lobbies", "events", "sync"],
        "the project document",
    )?;

    match root.get("version") {
        Some(v) if (v.is_i64() || v.is_u64()) && v.as_i64() == Some(1) => {}
        _ => {
            return Err(
                "decrypted document could not be parsed: unsupported project version"
                    .to_string(),
            )
        }
    }

    let name = match root.get("name") {
        Some(Value::String(s)) if !s.trim().is_empty() && s.len() <= 256 => s.clone(),
        _ => {
            return Err(
                "decrypted document could not be parsed: invalid project name".to_string(),
            )
        }
    };
    timestamp_field(root, "createdAt", "the project document")?;

    let project_id = match root.get("projectId") {
        None => None,
        Some(Value::String(s)) => {
            if !s.is_empty() && !valid_id(s) {
                return Err(
                    "decrypted document could not be parsed: invalid project ID".to_string(),
                );
            }
            Some(s.clone())
        }
        Some(_) => {
            return Err(
                "decrypted document could not be parsed: project ID is not a string".to_string(),
            )
        }
    };

    if let Some(sync) = root.get("sync") {
        if !sync.is_null() {
            return Err(
                "project contains a sync extension, which this doctor does not verify"
                    .to_string(),
            );
        }
    }

    // Lobbies: missing or null reads as an empty object (V1 compatibility).
    let mut lobby_count: u64 = 0;
    let mut yap_count: u64 = 0;
    match root.get("lobbies") {
        None | Some(Value::Null) => {}
        Some(lobbies_value) => {
            let lobbies = as_object(lobbies_value, "\"lobbies\"")?;
            for (id, lobby_value) in lobbies {
                if !valid_id(id) {
                    return Err(
                        "decrypted document could not be parsed: invalid lobby ID".to_string(),
                    );
                }
                let lobby = as_object(lobby_value, "a lobby")?;
                check_unknown_fields(lobby, &["id", "name", "createdAt", "yaps"], "a lobby")?;
                match lobby.get("id") {
                    Some(Value::String(s)) if s == id => {}
                    _ => {
                        return Err(
                            "decrypted document could not be parsed: lobby ID does not match its key"
                                .to_string(),
                        )
                    }
                }
                match lobby.get("name") {
                    Some(Value::String(s)) if !s.trim().is_empty() => {}
                    _ => {
                        return Err(
                            "decrypted document could not be parsed: invalid lobby name"
                                .to_string(),
                        )
                    }
                }
                timestamp_field(lobby, "createdAt", "a lobby")?;
                match lobby.get("yaps") {
                    None | Some(Value::Null) => {}
                    Some(yaps_value) => {
                        let yaps = as_object(yaps_value, "\"yaps\"")?;
                        for yap_id in yaps.keys() {
                            if !valid_id(yap_id) {
                                return Err(
                                    "decrypted document could not be parsed: invalid yap ID"
                                        .to_string(),
                                );
                            }
                        }
                        yap_count += yaps.len() as u64;
                    }
                }
                lobby_count += 1;
            }
        }
    }

    // Events: optional; IDs unique, kinds and timestamps valid, data present.
    let mut event_count: u64 = 0;
    match root.get("events") {
        None | Some(Value::Null) => {}
        Some(Value::Array(events)) => {
            let mut seen: HashSet<&str> = HashSet::with_capacity(events.len());
            for event_value in events {
                let event = as_object(event_value, "an event")?;
                check_unknown_fields(
                    event,
                    &["id", "kind", "source", "createdAt", "data"],
                    "an event",
                )?;
                let id = match event.get("id") {
                    Some(Value::String(s)) if valid_id(s) => s.as_str(),
                    _ => {
                        return Err(
                            "decrypted document could not be parsed: invalid event ID"
                                .to_string(),
                        )
                    }
                };
                if !seen.insert(id) {
                    return Err(
                        "decrypted document could not be parsed: duplicate event ID".to_string(),
                    );
                }
                match event.get("kind") {
                    Some(Value::String(s)) if !s.trim().is_empty() && s.len() <= 256 => {}
                    _ => {
                        return Err(
                            "decrypted document could not be parsed: invalid event kind"
                                .to_string(),
                        )
                    }
                }
                if let Some(source) = event.get("source") {
                    if !source.is_string() {
                        return Err(
                            "decrypted document could not be parsed: event source is not a string"
                                .to_string(),
                        );
                    }
                }
                timestamp_field(event, "createdAt", "an event")?;
                if !event.contains_key("data") {
                    return Err(
                        "decrypted document could not be parsed: event has no data".to_string(),
                    );
                }
                event_count += 1;
            }
        }
        Some(_) => {
            return Err(
                "decrypted document could not be parsed: \"events\" is not an array".to_string(),
            )
        }
    }

    Ok(ProjectInfo {
        name,
        project_id,
        lobbies: lobby_count,
        yaps: yap_count,
        events: event_count,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn timestamps() {
        assert!(valid_rfc3339_nonzero("2025-01-02T03:04:05Z"));
        assert!(valid_rfc3339_nonzero("2025-01-02T03:04:05.123+02:30"));
        assert!(!valid_rfc3339_nonzero("0001-01-01T00:00:00Z"));
        assert!(!valid_rfc3339_nonzero("2025-13-02T03:04:05Z"));
        assert!(!valid_rfc3339_nonzero("2025-02-29T03:04:05Z"));
        assert!(valid_rfc3339_nonzero("2024-02-29T03:04:05Z"));
        assert!(!valid_rfc3339_nonzero("not a time"));
    }

    #[test]
    fn minimal_document() {
        let doc = br#"{"version":1,"name":"P","createdAt":"2025-01-02T03:04:05Z","lobbies":{}}"#;
        let info = inspect_document(doc).unwrap();
        assert_eq!(info.lobbies, 0);
        assert_eq!(info.yaps, 0);
        assert_eq!(info.events, 0);
    }

    #[test]
    fn counts() {
        let doc = br#"{"version":1,"name":"P","createdAt":"2025-01-02T03:04:05Z",
          "lobbies":{"a":{"id":"a","name":"L","createdAt":"2025-01-02T03:04:05Z","yaps":{"x":1,"y":null}}},
          "events":[{"id":"e1","kind":"k","createdAt":"2025-01-02T03:04:05Z","data":{}}]}"#;
        let info = inspect_document(doc).unwrap();
        assert_eq!(info.lobbies, 1);
        assert_eq!(info.yaps, 2);
        assert_eq!(info.events, 1);
    }
}
