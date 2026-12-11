package flock

import "errors"

var errLocked = errors.New("file lock already held")
