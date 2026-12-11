package models

import (
	"time"
)

// Post represents a post in the system
type Post struct {
	ID        int       `json:"id" db:"id"`
	UserID    int       `json:"userId" db:"user_id"`
	Title     string    `json:"title" db:"title"`
	Body      string    `json:"body" db:"body"`
	CreatedAt time.Time `json:"createdAt" db:"created_at"`
	UpdatedAt time.Time `json:"updatedAt" db:"updated_at"`
}

// CreatePostRequest represents a request to create a post
type CreatePostRequest struct {
	UserID int    `json:"userId"`
	Title  string `json:"title" validate:"required,min=1,max=500"`
	Body   string `json:"body" validate:"required,min=1,max=10000"`
}

// UpdatePostRequest represents a request to update a post
type UpdatePostRequest struct {
	UserID int    `json:"userId,omitempty"`
	Title  string `json:"title,omitempty" validate:"omitempty,min=1,max=500"`
	Body   string `json:"body,omitempty" validate:"omitempty,min=1,max=10000"`
}

// PostFilter represents filtering options for posts
type PostFilter struct {
	UserID    *int   `json:"userId,omitempty"`
	Search    string `json:"search,omitempty"`
	SortBy    string `json:"sortBy,omitempty"`    // id, title, createdAt, updatedAt
	SortOrder string `json:"sortOrder,omitempty"` // asc, desc
}

// PaginationParams represents pagination parameters
type PaginationParams struct {
	Page     int `json:"page"`
	PageSize int `json:"pageSize"`
	Offset   int `json:"-"`
}

// PaginatedResponse represents a paginated API response
type PaginatedResponse struct {
	Data       interface{}    `json:"data"`
	Pagination PaginationMeta `json:"pagination"`
	Meta       *ResponseMeta  `json:"meta,omitempty"`
}

// PaginationMeta contains pagination metadata
type PaginationMeta struct {
	Page       int  `json:"page"`
	PageSize   int  `json:"pageSize"`
	TotalItems int  `json:"totalItems"`
	TotalPages int  `json:"totalPages"`
	HasNext    bool `json:"hasNext"`
	HasPrev    bool `json:"hasPrev"`
}

// ResponseMeta contains additional response metadata
type ResponseMeta struct {
	RequestID string        `json:"requestId,omitempty"`
	Timestamp time.Time     `json:"timestamp"`
	Duration  time.Duration `json:"duration,omitempty"`
}

// AnalyticsResult represents character frequency analysis results
type AnalyticsResult struct {
	TotalPosts      int             `json:"totalPosts"`
	TotalCharacters int             `json:"totalCharacters"`
	UniqueChars     int             `json:"uniqueChars"`
	CharFrequency   map[rune]int    `json:"charFrequency"`
	TopCharacters   []CharacterStat `json:"topCharacters"`
	Statistics      *AnalyticsStats `json:"statistics,omitempty"`
}

// CharacterStat represents statistics for a single character
type CharacterStat struct {
	Character rune    `json:"character"`
	Count     int     `json:"count"`
	Frequency float64 `json:"frequency"`
}

// AnalyticsStats represents overall analytics statistics
type AnalyticsStats struct {
	AveragePostLength float64        `json:"averagePostLength"`
	MedianPostLength  int            `json:"medianPostLength"`
	PostsPerUser      map[int]int    `json:"postsPerUser"`
	TimeDistribution  map[string]int `json:"timeDistribution"`
}

// BulkCreateRequest represents a bulk create request.
//
// RequestID is the client-supplied idempotency key for the whole batch:
// re-submitting the same RequestID (header Idempotency-Key on the HTTP
// surface, see internal/api) never creates duplicate posts and returns
// the exact same result as the first submission. When empty, the service
// mints one and echoes it back in the response.
type BulkCreateRequest struct {
	RequestID string              `json:"requestId,omitempty"`
	Posts     []CreatePostRequest `json:"posts" validate:"required,min=1,max=1000"`
}

// BulkItemResult reports the outcome of a single submitted post. Every
// submitted index appears exactly once across a BulkCreateResponse —
// either as a success (PostID set) or a failure (Reason carries a
// human-readable message), so len(Items) always equals the submitted
// count and Created+Failed == Submitted.
type BulkItemResult struct {
	Index   int    `json:"index"`
	Success bool   `json:"success"`
	PostID  int    `json:"postId,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// BulkCreateResponse represents a bulk create response. Replayed is true
// when this response was reconstructed from a previous submission with
// the same request id rather than executing new writes.
type BulkCreateResponse struct {
	RequestID string           `json:"requestId"`
	Submitted int              `json:"submitted"`
	Created   int              `json:"created"`
	Failed    int              `json:"failed"`
	Replayed  bool             `json:"replayed"`
	Items     []BulkItemResult `json:"items"`
	// Errors/PostIDs are kept for backwards compatibility with callers
	// written against the pre-idempotency response shape.
	Errors  []string `json:"errors,omitempty"`
	PostIDs []int    `json:"postIds,omitempty"`
}

// ExportFormat represents export file format
type ExportFormat string

const (
	ExportFormatJSON ExportFormat = "json"
	ExportFormatCSV  ExportFormat = "csv"
)

// HealthResponse represents health check response
type HealthResponse struct {
	Status    string          `json:"status"`
	Timestamp time.Time       `json:"timestamp"`
	Version   string          `json:"version,omitempty"`
	Uptime    time.Duration   `json:"uptime,omitempty"`
	Checks    map[string]bool `json:"checks,omitempty"`
}

// Reanalysis job lifecycle states. Transitions are strictly one-way:
// queued -> running -> succeeded | failed. Terminal states (succeeded,
// failed) can never move again — neither through the API nor through a
// worker restart.
const (
	JobStatusQueued    = "queued"
	JobStatusRunning   = "running"
	JobStatusSucceeded = "succeeded"
	JobStatusFailed    = "failed"
)

// ReanalysisJob is the durable, queryable record of one asynchronous
// reanalysis submission. It is the source of truth for job status —
// message-queue delivery is only a wake-up mechanism and must never be
// the place a client learns a job's state from.
type ReanalysisJob struct {
	// JobID is the public, stable identifier clients poll by. For
	// idempotent submissions it is derived deterministically from
	// RequestID, so repeated submissions resolve to the same job.
	JobID string `json:"jobId"`
	// RequestID is the client-supplied idempotency key (Idempotency-Key
	// header). Unique across all submissions.
	RequestID string `json:"requestId"`
	// RequestedBy records the authenticated subject that submitted it.
	RequestedBy string `json:"requestedBy"`
	Status      string `json:"status"`
	// Attempt counts how many worker runs have picked the job up. A
	// recovered (crashed) job shows Attempt >= 2, which makes restarts
	// observable.
	Attempt int `json:"attempt"`
	// Result holds the analysis output once the job succeeds.
	Result *AnalyticsResult `json:"result,omitempty"`
	// Error holds a human-readable failure reason once the job fails.
	Error string `json:"error,omitempty"`
	// EnqueuedAt/RunningAt/FinishedAt record every state transition.
	EnqueuedAt time.Time `json:"enqueuedAt"`
	RunningAt  time.Time `json:"runningAt,omitempty"`
	FinishedAt time.Time `json:"finishedAt,omitempty"`
	UpdatedAt  time.Time `json:"updatedAt"`
}

// IsTerminal reports whether the job can no longer change state.
func (j *ReanalysisJob) IsTerminal() bool {
	return j.Status == JobStatusSucceeded || j.Status == JobStatusFailed
}

// User represents a user in the system (for future auth)
type User struct {
	ID        int       `json:"id" db:"id"`
	Email     string    `json:"email" db:"email"`
	Username  string    `json:"username" db:"username"`
	Role      string    `json:"role" db:"role"`
	CreatedAt time.Time `json:"createdAt" db:"created_at"`
	UpdatedAt time.Time `json:"updatedAt" db:"updated_at"`
}

// AuditLog represents an audit log entry
type AuditLog struct {
	ID         int       `json:"id" db:"id"`
	UserID     int       `json:"userId" db:"user_id"`
	Action     string    `json:"action" db:"action"`
	Resource   string    `json:"resource" db:"resource"`
	ResourceID int       `json:"resourceId" db:"resource_id"`
	Changes    string    `json:"changes,omitempty" db:"changes"`
	IPAddress  string    `json:"ipAddress" db:"ip_address"`
	UserAgent  string    `json:"userAgent" db:"user_agent"`
	CreatedAt  time.Time `json:"createdAt" db:"created_at"`
}
