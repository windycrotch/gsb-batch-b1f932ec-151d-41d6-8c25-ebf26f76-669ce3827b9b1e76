package controllers

import "errors"

// errProjectAlreadyReviewed is returned (and mapped to HTTP 403) when an
// approve/reject is attempted against a project that is no longer in the
// PENDING state. It signals internally that a decision already exists and must
// not be overwritten; the HTTP response is written at the call site.
var errProjectAlreadyReviewed = errors.New("project has already been reviewed")
