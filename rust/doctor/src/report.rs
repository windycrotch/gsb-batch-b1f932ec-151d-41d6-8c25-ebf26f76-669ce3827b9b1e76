//! The Doctor's report: the same facts rendered as plain language for a
//! human or as JSON for a machine.

use crate::document::ProjectInfo;
use serde::Serialize;

/// One damaged V2 page, identified by position and page ID.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
pub struct DamagedPage {
    pub index: usize,
    #[serde(rename = "pageId")]
    pub page_id: String,
    pub problem: String,
}

/// Page verification facts for a V2 project.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
pub struct PagesInfo {
    pub total: usize,
    pub verified: usize,
    pub damaged: Vec<DamagedPage>,
    #[serde(rename = "orphanPages")]
    pub orphan_pages: usize,
}

/// The full examination result for one path.
#[derive(Debug, Clone, Serialize)]
pub struct Report {
    pub tool: &'static str,
    pub version: &'static str,
    pub path: String,
    /// "v1" for a single file project, "v2" for a paged directory project,
    /// "unknown" when the path is neither.
    pub kind: String,
    /// True only when every check passed.
    pub sound: bool,
    /// The stage the examination reached: "complete" for a sound project,
    /// otherwise the stage that failed ("encoding", "format", "truncated",
    /// "authentication", "document", "manifest" or "pages").
    pub stage: String,
    #[serde(rename = "formatVersion")]
    pub format_version: Option<u32>,
    pub problems: Vec<String>,
    pub notes: Vec<String>,
    pub project: Option<ProjectInfo>,
    pub pages: Option<PagesInfo>,
}

impl Report {
    pub fn new(path: &str) -> Report {
        Report {
            tool: "rizzbase-doctor",
            version: env!("CARGO_PKG_VERSION"),
            path: path.to_string(),
            kind: "unknown".to_string(),
            sound: false,
            stage: "format".to_string(),
            format_version: None,
            problems: Vec::new(),
            notes: Vec::new(),
            project: None,
            pages: None,
        }
    }

    /// Record a problem at a stage and return the report.
    pub fn fail(mut self, stage: &str, problem: impl Into<String>) -> Report {
        self.stage = stage.to_string();
        self.problems.push(problem.into());
        self
    }

    /// Render the plain language human readable report.
    pub fn to_human(&self) -> String {
        let mut out = String::new();
        out.push_str("Rizzbase Doctor report\n");
        out.push_str(&format!("Path: {}\n", self.path));
        let kind_text = match self.kind.as_str() {
            "v1" => "V1 single file project",
            "v2" => "V2 paged directory project",
            _ => "not a recognised Rizzbase project",
        };
        out.push_str(&format!("Kind: {kind_text}\n"));
        if self.sound {
            out.push_str("Result: SOUND. The project decrypted and every check passed.\n");
        } else {
            out.push_str("Result: DAMAGE OR INVALID FORMAT FOUND.\n");
            out.push_str(&format!("Stage reached: {}\n", self.stage));
        }
        for problem in &self.problems {
            out.push_str(&format!("Problem: {problem}\n"));
        }
        if let Some(project) = &self.project {
            out.push_str(&format!("Project name: {}\n", project.name));
            if let Some(id) = &project.project_id {
                if !id.is_empty() {
                    out.push_str(&format!("Project ID: {id}\n"));
                }
            }
            out.push_str(&format!("Lobbies: {}\n", project.lobbies));
            out.push_str(&format!("Yaps: {}\n", project.yaps));
            out.push_str(&format!("Events: {}\n", project.events));
        }
        if let Some(pages) = &self.pages {
            out.push_str(&format!("Pages: {} total, {} verified\n", pages.total, pages.verified));
            for damaged in &pages.damaged {
                out.push_str(&format!(
                    "Damaged page {} of {} (page ID {}): {}\n",
                    damaged.index + 1,
                    pages.total,
                    damaged.page_id,
                    damaged.problem
                ));
            }
            if pages.orphan_pages > 0 {
                out.push_str(&format!(
                    "Orphan page files not referenced by the manifest: {}\n",
                    pages.orphan_pages
                ));
            }
        }
        for note in &self.notes {
            out.push_str(&format!("Note: {note}\n"));
        }
        out
    }

    /// Render the machine readable JSON report.
    pub fn to_json(&self) -> String {
        serde_json::to_string_pretty(self)
            .unwrap_or_else(|_| "{\"sound\":false}".to_string())
    }
}
