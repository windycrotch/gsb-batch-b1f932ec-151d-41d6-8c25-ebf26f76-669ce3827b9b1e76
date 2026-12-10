//! Examination of V1 single file projects and V2 paged directory
//! projects. Everything here is strictly read only: files are opened with
//! read access only, and nothing is created, modified or deleted inside an
//! examined project.

use crate::brainrot;
use crate::document;
use crate::envelope;
use crate::report::{DamagedPage, PagesInfo, Report};
use aes_gcm::aead::{Aead, KeyInit, Payload};
use aes_gcm::{Aes256Gcm, Key, Nonce};
use base64::engine::general_purpose::STANDARD as BASE64_STANDARD;
use base64::Engine as _;
use serde::Deserialize;
use std::collections::HashSet;
use std::fs::File;
use std::io::Read;
use std::path::{Path, PathBuf};

/// The engine's encoded file limit (`MaxFileSize` in engine/storage):
/// applies to a V1 project file and to a V2 manifest.
pub const MAX_FILE_SIZE: u64 = 64 << 20;
/// V2 page plaintext size (`PagedPageSize` in engine/storage/paged.go).
pub const PAGE_SIZE: u64 = 65_536;
const PAGE_NONCE_SIZE: usize = 12;
const PAGE_TAG_SIZE: usize = 16;
const MAX_PAGES: u64 = 1 << 16;
/// Above this decrypted size the Doctor still authenticates every page but
/// does not assemble the document in memory, so it reports page facts only.
const ASSEMBLY_LIMIT: u64 = 256 << 20;

const MANIFEST_NAME: &str = "manifest.rizz";
const PAGES_DIR_NAME: &str = "pages";

enum ReadFail {
    TooLarge,
    Io(String),
}

/// Read a whole file, refusing anything larger than `limit` bytes.
fn read_limited(path: &Path, limit: u64) -> Result<Vec<u8>, ReadFail> {
    let file = File::open(path).map_err(|e| ReadFail::Io(e.to_string()))?;
    let mut data = Vec::new();
    file.take(limit + 1)
        .read_to_end(&mut data)
        .map_err(|e| ReadFail::Io(e.to_string()))?;
    if data.len() as u64 > limit {
        return Err(ReadFail::TooLarge);
    }
    Ok(data)
}

/// Examine the project at `path` with `passphrase` and produce a report.
/// The passphrase must not be empty (the caller enforces this).
pub fn examine_path(path: &Path, passphrase: &str) -> Report {
    let display = path.to_string_lossy().into_owned();
    let mut report = Report::new(&display);
    let metadata = match std::fs::metadata(path) {
        Ok(m) => m,
        Err(e) => {
            // A missing path is handled by the caller as a usage error;
            // anything else lands here as an unreadable target.
            return report.fail("format", format!("cannot inspect project path: {e}"));
        }
    };
    if metadata.is_dir() {
        report.kind = "v2".to_string();
        examine_v2(path, passphrase, report)
    } else if metadata.is_file() {
        report.kind = "v1".to_string();
        examine_v1(path, passphrase, report)
    } else {
        report.fail(
            "format",
            "project path is not a regular file or a paged project directory",
        )
    }
}

/// A pending failure: the stage that failed and its plain language
/// problem, applied to the caller's report.
struct Failure {
    stage: &'static str,
    problem: String,
}

/// Open a Brainrot encoded V1 envelope file (a V1 project file or a V2
/// manifest) and return its decrypted bytes.
fn open_envelope_file(
    path: &Path,
    passphrase: &str,
    what: &str,
    report: &mut Report,
) -> Result<Vec<u8>, Failure> {
    let fail = |stage: &'static str, problem: String| Failure { stage, problem };
    let text = match read_limited(path, MAX_FILE_SIZE) {
        Ok(t) => t,
        Err(ReadFail::TooLarge) => {
            return Err(fail(
                "format",
                format!("{what} exceeds the 64 MiB encoded file limit"),
            ));
        }
        Err(ReadFail::Io(e)) => {
            return Err(fail("format", format!("{what} is not readable: {e}")));
        }
    };
    let text = match std::str::from_utf8(&text) {
        Ok(t) => t,
        Err(_) => {
            return Err(fail(
                "encoding",
                format!("{what} encoding is invalid: the file is not UTF-8 text"),
            ));
        }
    };
    let envelope_bytes = match brainrot::decode(text) {
        Ok(b) => b,
        Err(e) => {
            return Err(fail(
                "encoding",
                format!("{what} encoding is invalid: {e}"),
            ));
        }
    };
    if let Ok(version) = envelope::inspect_header(&envelope_bytes) {
        report.format_version = Some(version as u32);
    }
    envelope::open(&envelope_bytes, passphrase)
        .map_err(|e| fail(e.stage(), e.describe()))
}

fn examine_v1(path: &Path, passphrase: &str, mut report: Report) -> Report {
    let plaintext = match open_envelope_file(path, passphrase, "project file", &mut report) {
        Ok(p) => p,
        Err(f) => return report.fail(f.stage, f.problem),
    };
    match document::inspect_document(&plaintext) {
        Ok(info) => {
            report.project = Some(info);
            report.sound = true;
            report.stage = "complete".to_string();
            report
        }
        Err(problem) => report.fail("document", problem),
    }
}

/// The V2 manifest document, mirroring `pagedManifest` in
/// engine/storage/paged.go. Unknown fields are rejected, as the Go
/// decoder rejects them.
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Manifest {
    version: i64,
    #[serde(rename = "pageSize")]
    page_size: i64,
    #[serde(rename = "storeId")]
    store_id: String,
    key: String,
    size: i64,
    pages: Vec<String>,
}

/// Go's `validPageID`: exactly 32 hexadecimal characters (the Go hex
/// decoder accepts either case; the format specification asks writers for
/// lowercase).
fn valid_page_id(id: &str) -> bool {
    id.len() == 32 && id.bytes().all(|b| b.is_ascii_hexdigit())
}

/// The page additional authenticated data from docs/format-v2.md:
/// ASCII("RIZZBASE-PAGE-V2") || ASCII(storeId) || ASCII(pageId) ||
/// U64BE(pageIndex).
pub fn page_aad(store_id: &str, page_id: &str, index: u64) -> Vec<u8> {
    let mut aad = Vec::with_capacity(16 + store_id.len() + page_id.len() + 8);
    aad.extend_from_slice(b"RIZZBASE-PAGE-V2");
    aad.extend_from_slice(store_id.as_bytes());
    aad.extend_from_slice(page_id.as_bytes());
    aad.extend_from_slice(&index.to_be_bytes());
    aad
}

/// Authenticate and decrypt one sealed page (nonce || ciphertext || tag).
pub fn open_page(key: &[u8; 32], sealed: &[u8], aad: &[u8]) -> Result<Vec<u8>, ()> {
    if sealed.len() < PAGE_NONCE_SIZE + PAGE_TAG_SIZE {
        return Err(());
    }
    let cipher = Aes256Gcm::new(Key::<Aes256Gcm>::from_slice(key));
    cipher
        .decrypt(
            Nonce::from_slice(&sealed[..PAGE_NONCE_SIZE]),
            Payload {
                msg: &sealed[PAGE_NONCE_SIZE..],
                aad,
            },
        )
        .map_err(|_| ())
}

/// Validate a parsed manifest the way `validatePagedManifest` does in the
/// Go engine. Returns the decoded 32 byte data key on success.
fn validate_manifest(manifest: &Manifest) -> Result<[u8; 32], String> {
    if manifest.version != 2 || manifest.page_size != PAGE_SIZE as i64 || manifest.size < 0 {
        return Err("unsupported or invalid paged project manifest".to_string());
    }
    let key_bytes = BASE64_STANDARD
        .decode(manifest.key.as_bytes())
        .map_err(|_| "paged project manifest key is not valid base64".to_string())?;
    if key_bytes.len() != 32 {
        return Err("unsupported or invalid paged project manifest".to_string());
    }
    if !valid_page_id(&manifest.store_id) {
        return Err("unsupported or invalid paged project manifest".to_string());
    }
    let size = manifest.size as u64;
    let expected_pages = if size == 0 {
        0
    } else {
        1 + (size - 1) / PAGE_SIZE
    };
    if expected_pages > MAX_PAGES || expected_pages != manifest.pages.len() as u64 {
        return Err("paged project manifest has an invalid page count".to_string());
    }
    let mut seen: HashSet<&str> = HashSet::with_capacity(manifest.pages.len());
    for page_id in &manifest.pages {
        if !valid_page_id(page_id) {
            return Err("paged project manifest contains an invalid page ID".to_string());
        }
        if !seen.insert(page_id.as_str()) {
            return Err("paged project manifest contains duplicate page IDs".to_string());
        }
    }
    let mut key = [0u8; 32];
    key.copy_from_slice(&key_bytes);
    Ok(key)
}

fn examine_v2(path: &Path, passphrase: &str, mut report: Report) -> Report {
    let manifest_path = path.join(MANIFEST_NAME);
    if !manifest_path.is_file() {
        return report.fail("manifest", "paged project manifest is missing or not a file");
    }
    let manifest_plaintext =
        match open_envelope_file(&manifest_path, passphrase, "paged project manifest", &mut report)
        {
            Ok(p) => p,
            Err(f) => return report.fail(f.stage, f.problem),
        };
    // The manifest envelope is a V1 envelope; the manifest document itself
    // carries format version 2.
    report.format_version = Some(2);
    let manifest: Manifest = match serde_json::from_slice(&manifest_plaintext) {
        Ok(m) => m,
        Err(e) => {
            return report.fail(
                "manifest",
                format!("paged project manifest could not be parsed: {e}"),
            )
        }
    };
    let key = match validate_manifest(&manifest) {
        Ok(k) => k,
        Err(problem) => return report.fail("manifest", problem),
    };

    let pages_dir = path.join(PAGES_DIR_NAME);
    let total = manifest.pages.len();
    let mut pages_info = PagesInfo {
        total,
        verified: 0,
        damaged: Vec::new(),
        orphan_pages: 0,
    };
    if !pages_dir.is_dir() {
        report.pages = Some(pages_info);
        return report.fail("pages", "paged project pages directory is missing");
    }

    // Count orphan .page files: present on disk but not in the manifest.
    // Orphans are harmless leftovers of interrupted updates, so they are a
    // note, never damage.
    if let Ok(entries) = std::fs::read_dir(&pages_dir) {
        let referenced: HashSet<String> =
            manifest.pages.iter().map(|id| format!("{id}.page")).collect();
        for entry in entries.flatten() {
            let name = entry.file_name().to_string_lossy().into_owned();
            if name.ends_with(".page") && !referenced.contains(&name) {
                pages_info.orphan_pages += 1;
            }
        }
    }

    let size = manifest.size as u64;
    let assemble = size <= ASSEMBLY_LIMIT;
    if !assemble {
        report.notes.push(format!(
            "project plaintext is {size} bytes, too large to assemble in memory; every page was authenticated but the document was not parsed"
        ));
    }
    let mut assembled: Vec<u8> = Vec::with_capacity(if assemble { size as usize } else { 0 });
    let mut decrypted_bytes: u64 = 0;

    for (index, page_id) in manifest.pages.iter().enumerate() {
        let page_path: PathBuf = pages_dir.join(format!("{page_id}.page"));
        let expected_plain = if index + 1 < total {
            PAGE_SIZE
        } else {
            size - (index as u64) * PAGE_SIZE
        };
        let expected_file_len = expected_plain + (PAGE_NONCE_SIZE + PAGE_TAG_SIZE) as u64;
        let problem: Option<String> = match std::fs::metadata(&page_path) {
            Err(_) => Some("page file is missing".to_string()),
            Ok(md) if !md.is_file() => Some("page path is not a regular file".to_string()),
            Ok(md) if md.len() != expected_file_len => Some(format!(
                "page has an unexpected length: {} bytes, expected {}",
                md.len(),
                expected_file_len
            )),
            Ok(_) => match std::fs::read(&page_path) {
                Err(e) => Some(format!("page file is not readable: {e}")),
                Ok(sealed) => {
                    let aad = page_aad(&manifest.store_id, page_id, index as u64);
                    match open_page(&key, &sealed, &aad) {
                        Ok(plaintext) => {
                            decrypted_bytes += plaintext.len() as u64;
                            if assemble {
                                assembled.extend_from_slice(&plaintext);
                            }
                            None
                        }
                        Err(()) => Some(
                            "authentication failed (damaged page or wrong project key)"
                                .to_string(),
                        ),
                    }
                }
            },
        };
        match problem {
            None => pages_info.verified += 1,
            Some(problem) => pages_info.damaged.push(DamagedPage {
                index,
                page_id: page_id.clone(),
                problem,
            }),
        }
    }

    let damaged_count = pages_info.damaged.len();
    report.pages = Some(pages_info);
    if damaged_count > 0 {
        return report.fail(
            "pages",
            format!("{damaged_count} of {total} pages failed verification"),
        );
    }
    if decrypted_bytes != size {
        return report.fail(
            "pages",
            format!(
                "decrypted pages hold {decrypted_bytes} bytes but the manifest declares {size}"
            ),
        );
    }
    if !assemble {
        report.sound = true;
        report.stage = "complete".to_string();
        return report;
    }
    match document::inspect_document(&assembled) {
        Ok(info) => {
            report.project = Some(info);
            report.sound = true;
            report.stage = "complete".to_string();
            report
        }
        Err(problem) => report.fail("document", problem),
    }
}
