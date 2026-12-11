package models

import "gorm.io/gorm"

// `projects` table models

// ProjectState models the convergence state of a project's review lifecycle.
//
// State transitions (the only allowed ones):
//
//	Pending  --(approve)--> Approved          (terminal)
//	Pending  --(reject) ---> Rejected
//	Rejected --(resubmit)--> Pending          (remark is cleared on resubmit)
//
// Approved is terminal: repo_link and the primary mentor can no longer be
// modified and no further approval/rejection can change the conclusion.
const (
	// ProjectStatePending: submitted, waiting for an admin decision.
	ProjectStatePending = "PENDING"
	// ProjectStateApproved: approved by an admin. Publicly visible and frozen.
	ProjectStateApproved = "APPROVED"
	// ProjectStateRejected: rejected by an admin with a remark.
	// A rejected project can be corrected and resubmitted (back to PENDING).
	ProjectStateRejected = "REJECTED"
)

// Projects table row
type Project struct {
	gorm.Model

	Name        string `gorm:"column:name"`
	Description string `gorm:"size:2550;column:description"`
	Tags        string `gorm:"column:tags"`
	// RepoLink is unique across all live (non soft-deleted) projects.
	// Uniqueness is enforced by the partial unique index
	// idx_projects_repo_link_unique (see utils.MigrateModels), which also
	// serves lookups by repo_link and allows soft-deleted rows to be
	// re-registered.
	RepoLink      string `gorm:"column:repo_link"`
	CommChannel   string `gorm:"column:comm_channel"`
	ReadmeLink    string `gorm:"column:readme_link"`
	ProjectStatus bool   `gorm:"default:false;column:project_status"`
	// State is the review state of the project (PENDING/APPROVED/REJECTED).
	// ProjectStatus is kept in sync (APPROVED => true, otherwise false) so the
	// existing public-list queries and stats stay correct.
	State string `gorm:"default:PENDING;column:state"`
	// StatusRemark holds the rejection remark. It is non-empty only while the
	// project is in the REJECTED state and is cleared on resubmission and on
	// approval.
	StatusRemark string `gorm:"default:null;column:status_remark"`

	// for stats
	LastPullTime int64 `gorm:"column:last_pull_time"`

	// stats table
	CommitCount  uint `gorm:"column:commit_count"`
	PullCount    uint `gorm:"column:pull_count"`
	LinesAdded   uint `gorm:"column:lines_added"`
	LinesRemoved uint `gorm:"column:lines_removed"`

	// list of students who contributed to the project (a string of usernames separated by comma(,))
	Contributors string `gorm:"column:contributors"`

	// list of URLs to PRs contributed to the project (a string of links separated by comma(,))
	Pulls string `gorm:"column:pulls"`

	// foreign keys
	MentorId          int32  `gorm:"column:mentor_id"`
	Mentor            Mentor `gorm:"ForeignKey:mentor_id"`
	SecondaryMentorId *int32 `gorm:"column:secondary_mentor_id"`
	SecondaryMentor   Mentor `gorm:"ForeignKey:secondary_mentor_id"`
}
