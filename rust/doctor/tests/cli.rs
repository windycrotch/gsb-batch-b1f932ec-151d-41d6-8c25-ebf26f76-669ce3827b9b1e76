//! End to end CLI tests on hostile and ordinary inputs, driven through the
//! compiled binary. Every hostile input must end in a clean report and a
//! nonzero exit code, never a panic.

use rizzbase_doctor::brainrot;
use std::path::{Path, PathBuf};
use std::process::{Command, Output};

const PASSPHRASE: &str = "format-conformance-only";

fn test_dir(name: &str) -> PathBuf {
    let dir = std::env::temp_dir().join(format!(
        "rizzbase-doctor-cli-{}-{}",
        std::process::id(),
        name
    ));
    let _ = std::fs::remove_dir_all(&dir);
    std::fs::create_dir_all(&dir).unwrap();
    dir
}

fn doctor(path: &Path, passphrase: Option<&str>, extra: &[&str]) -> Output {
    let mut cmd = Command::new(env!("CARGO_BIN_EXE_rizzbase-doctor"));
    cmd.arg(path).args(extra);
    cmd.env_remove("RIZZBASE_DOCTOR_PASSPHRASE");
    if let Some(p) = passphrase {
        cmd.env("RIZZBASE_DOCTOR_PASSPHRASE", p);
    }
    cmd.output().unwrap()
}

fn stdout(out: &Output) -> String {
    String::from_utf8_lossy(&out.stdout).into_owned()
}

fn stderr(out: &Output) -> String {
    String::from_utf8_lossy(&out.stderr).into_owned()
}

/// The V1 conformance envelope as the bytes a real project file holds:
/// Brainrot text with the canonical trailing line feed.
fn vector_file_bytes() -> Vec<u8> {
    let path = PathBuf::from(env!("CARGO_MANIFEST_DIR"))
        .join("../../conformance/format-v1.json");
    let vector: serde_json::Value =
        serde_json::from_str(&std::fs::read_to_string(path).unwrap()).unwrap();
    let mut bytes = vector["brainrotText"].as_str().unwrap().as_bytes().to_vec();
    bytes.push(b'\n');
    bytes
}

#[test]
fn sound_v1_vector_project() {
    let dir = test_dir("sound");
    let file = dir.join("vector.rizz");
    std::fs::write(&file, vector_file_bytes()).unwrap();
    let out = doctor(&file, Some(PASSPHRASE), &[]);
    assert_eq!(out.status.code(), Some(0), "stderr: {}", stderr(&out));
    let text = stdout(&out);
    assert!(text.contains("SOUND"), "{text}");
    assert!(text.contains("Format vector"), "{text}");
}

#[test]
fn json_report_for_sound_project() {
    let dir = test_dir("json");
    let file = dir.join("vector.rizz");
    std::fs::write(&file, vector_file_bytes()).unwrap();
    let out = doctor(&file, Some(PASSPHRASE), &["--json"]);
    assert_eq!(out.status.code(), Some(0));
    let report: serde_json::Value = serde_json::from_str(&stdout(&out)).unwrap();
    assert_eq!(report["sound"], true);
    assert_eq!(report["kind"], "v1");
    assert_eq!(report["project"]["lobbies"], 0);
}

#[test]
fn wrong_passphrase_is_authentication_failure() {
    let dir = test_dir("wrongpass");
    let file = dir.join("vector.rizz");
    std::fs::write(&file, vector_file_bytes()).unwrap();
    let out = doctor(&file, Some("not-the-passphrase"), &[]);
    assert_eq!(out.status.code(), Some(1));
    let text = stdout(&out);
    assert!(text.contains("authentication failed"), "{text}");
    assert!(!stderr(&out).contains("panic"), "stderr: {}", stderr(&out));
}

#[test]
fn flipped_ciphertext_byte_is_authentication_failure() {
    let dir = test_dir("flipped");
    let text = String::from_utf8(vector_file_bytes()).unwrap();
    let mut envelope = brainrot::decode(&text).unwrap();
    // Flip one bit well inside the ciphertext (past the 36 byte header).
    envelope[60] ^= 0x01;
    let damaged = format!("{}\n", brainrot::encode(&envelope));
    let file = dir.join("damaged.rizz");
    std::fs::write(&file, damaged).unwrap();
    let out = doctor(&file, Some(PASSPHRASE), &[]);
    assert_eq!(out.status.code(), Some(1));
    assert!(stdout(&out).contains("authentication failed"), "{}", stdout(&out));
}

#[test]
fn truncations_are_clean_reports() {
    let dir = test_dir("truncated");
    let full = vector_file_bytes();
    // Dropping only the final line feed leaves a sound file: readers accept
    // flexible whitespace, exactly as the Go engine does.
    let file = dir.join("trunc-newline.rizz");
    std::fs::write(&file, &full[..full.len() - 1]).unwrap();
    let out = doctor(&file, Some(PASSPHRASE), &[]);
    assert_eq!(out.status.code(), Some(0));
    for len in [0usize, 1, 7, 40, 100, 500, full.len() / 2, full.len() - 2] {
        let file = dir.join(format!("trunc-{len}.rizz"));
        std::fs::write(&file, &full[..len]).unwrap();
        let out = doctor(&file, Some(PASSPHRASE), &[]);
        assert_eq!(
            out.status.code(),
            Some(1),
            "len {len}: stdout {} stderr {}",
            stdout(&out),
            stderr(&out)
        );
        assert!(
            !stderr(&out).contains("panic"),
            "len {len} panicked: {}",
            stderr(&out)
        );
    }
}

#[test]
fn empty_and_random_files_are_clean_reports() {
    let dir = test_dir("garbage");
    let empty = dir.join("empty.rizz");
    std::fs::write(&empty, b"").unwrap();
    let out = doctor(&empty, Some(PASSPHRASE), &[]);
    assert_eq!(out.status.code(), Some(1));
    assert!(stdout(&out).contains("truncated"), "{}", stdout(&out));

    // Deterministic pseudo random bytes, no valid words.
    let mut data = Vec::with_capacity(4096);
    let mut state: u32 = 0x1234_5678;
    for _ in 0..4096 {
        state = state.wrapping_mul(1_664_525).wrapping_add(1_013_904_223);
        data.push((state >> 24) as u8);
    }
    let random = dir.join("random.rizz");
    std::fs::write(&random, &data).unwrap();
    let out = doctor(&random, Some(PASSPHRASE), &[]);
    assert_eq!(out.status.code(), Some(1));
    assert!(!stderr(&out).contains("panic"));
}

#[test]
fn usage_errors_exit_2() {
    let dir = test_dir("usage");
    let missing = dir.join("does-not-exist.rizz");
    let out = doctor(&missing, Some(PASSPHRASE), &[]);
    assert_eq!(out.status.code(), Some(2));

    let file = dir.join("vector.rizz");
    std::fs::write(&file, vector_file_bytes()).unwrap();
    // Empty passphrase from the environment is a usage error.
    let out = doctor(&file, Some(""), &[]);
    assert_eq!(out.status.code(), Some(2));
    // Unknown flag is a usage error.
    let mut cmd = Command::new(env!("CARGO_BIN_EXE_rizzbase-doctor"));
    let out = cmd
        .arg(&file)
        .arg("--bogus")
        .env("RIZZBASE_DOCTOR_PASSPHRASE", PASSPHRASE)
        .output()
        .unwrap();
    assert_eq!(out.status.code(), Some(2));
}
