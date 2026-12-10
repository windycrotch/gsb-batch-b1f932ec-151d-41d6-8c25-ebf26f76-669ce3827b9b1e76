//! Library for the Rizzbase Doctor: a strictly read only verifier for
//! Rizzbase V1 single file projects and V2 paged directory projects.
//!
//! The Doctor opens an encrypted project with its passphrase, verifies the
//! envelope (V1) or the manifest and every page (V2), parses the decrypted
//! Project document, and reports whether the project is sound and, when it
//! is not, exactly which stage failed. It never writes to the examined
//! project: files are opened read only and nothing is created, modified or
//! deleted inside a project directory.

pub mod brainrot;
pub mod document;
pub mod envelope;
pub mod examine;
pub mod report;

pub use examine::examine_path;
pub use report::Report;
