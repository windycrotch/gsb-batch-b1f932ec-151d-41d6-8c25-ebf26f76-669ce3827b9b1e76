package jobs

import (
	"Post_Analyzer_Webserver/internal/models"
)

// allowedTransitions encodes the one-way job lifecycle. A state appears
// as a key only if it can still transition; terminal states are absent,
// so any transition out of them is rejected.
var allowedTransitions = map[string]map[string]bool{
	models.JobStatusQueued: {
		models.JobStatusRunning: true,
	},
	models.JobStatusRunning: {
		models.JobStatusSucceeded: true,
		models.JobStatusFailed:    true,
		// Recovery path: a dead worker's running job is requeued. This is
		// the only "backwards" edge, and it can only be taken by the
		// recovery sweep on jobs whose worker is presumed dead — never by
		// an API call and never on a terminal job.
		models.JobStatusQueued: true,
	},
}

// CanTransition reports whether moving from -> to is legal under the
// lifecycle rules.
func CanTransition(from, to string) bool {
	return allowedTransitions[from][to]
}

// AssertTransition returns ErrConflict when from -> to is illegal.
func AssertTransition(from, to string) error {
	if !CanTransition(from, to) {
		return ErrConflict
	}
	return nil
}
