//! rizzbase-doctor: fully verify a Rizzbase encrypted project, read only.
//!
//! Usage: rizzbase-doctor [--json] <path>
//!
//! The passphrase comes from the RIZZBASE_DOCTOR_PASSPHRASE environment
//! variable or from an interactive prompt without echo. It is never
//! printed, logged or stored.
//!
//! Exit codes: 0 the project is sound, 1 damage or invalid format found,
//! 2 usage error (missing file, missing passphrase, bad arguments).

use std::path::{Path, PathBuf};
use std::process::ExitCode;

const USAGE: &str = "\
Usage: rizzbase-doctor [--json] <path>

Fully verify a Rizzbase V1 single file project or V2 paged directory
project, read only. The passphrase is read from the
RIZZBASE_DOCTOR_PASSPHRASE environment variable or prompted for without
echo; it is never printed, logged or stored.

Exit codes: 0 sound, 1 damage or invalid format found, 2 usage error.";

fn usage_error(message: &str) -> ExitCode {
    eprintln!("rizzbase-doctor: {message}");
    eprintln!("{USAGE}");
    ExitCode::from(2)
}

fn run() -> ExitCode {
    let mut json = false;
    let mut path: Option<PathBuf> = None;
    for arg in std::env::args().skip(1) {
        match arg.as_str() {
            "--json" => json = true,
            "-h" | "--help" => {
                println!("{USAGE}");
                return ExitCode::SUCCESS;
            }
            _ if arg.starts_with('-') => {
                return usage_error(&format!("unknown argument: {arg}"));
            }
            _ => {
                if path.is_some() {
                    return usage_error("expected exactly one project path");
                }
                path = Some(PathBuf::from(arg));
            }
        }
    }
    let path = match path {
        Some(p) => p,
        None => return usage_error("missing project path"),
    };
    if !path.exists() {
        return usage_error(&format!(
            "project path does not exist: {}",
            path.display()
        ));
    }

    let passphrase = match std::env::var("RIZZBASE_DOCTOR_PASSPHRASE") {
        Ok(p) => p,
        Err(_) => match rpassword::prompt_password("Passphrase: ") {
            Ok(p) => p,
            Err(e) => {
                return usage_error(&format!(
                    "could not read a passphrase ({e}); set RIZZBASE_DOCTOR_PASSPHRASE instead"
                ));
            }
        },
    };
    if passphrase.is_empty() {
        return usage_error("passphrase must not be empty");
    }

    // Belt and braces: hostile input must end in a clean report, never a
    // panic. The examination code is written to be total, but if anything
    // unexpected slips through, convert it into a damage report.
    let display = path.to_string_lossy().into_owned();
    let result = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
        rizzbase_doctor::examine_path(Path::new(&path), &passphrase)
    }));
    let report = match result {
        Ok(r) => r,
        Err(_) => {
            let mut r = rizzbase_doctor::Report::new(&display);
            r.stage = "format".to_string();
            r.problems
                .push("the file could not be examined (internal error)".to_string());
            r
        }
    };

    if json {
        println!("{}", report.to_json());
    } else {
        print!("{}", report.to_human());
    }
    if report.sound {
        ExitCode::SUCCESS
    } else {
        ExitCode::from(1)
    }
}

fn main() -> ExitCode {
    // Keep stderr clean of panic chatter; run() converts panics into
    // reports through catch_unwind.
    std::panic::set_hook(Box::new(|_| {}));
    run()
}
