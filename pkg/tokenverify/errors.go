package tokenverify

import (
	"errors"
	"fmt"
)

// Kind classifies every verification failure into one stable bucket.
//
// The HTTP layer turns a Kind into a status code and a machine-readable code,
// so callers can branch on the category of failure without matching on error
// text. The set is deliberately small: a failure that does not fit one of these
// buckets is a bug, not a new category.
type Kind string

// The failure kinds. These strings are part of the service's contract.
const (
	// KindInvalidRequest indicates the request itself was malformed: a missing
	// token, an unknown family or algorithm, or a negative tolerance. The token
	// was never examined.
	KindInvalidRequest Kind = "invalid_request"
	// KindUnsupportedAlgorithm indicates a well-formed request naming an
	// algorithm this service does not implement.
	KindUnsupportedAlgorithm Kind = "unsupported_algorithm"
	// KindKey indicates the key material could not be turned into a usable
	// verification key. The token was never examined, and the failure belongs to
	// this request alone.
	KindKey Kind = "key_unusable"
	// KindMalformed indicates the token is not structurally a token of the
	// requested family: wrong number of segments, undecodable header, or a
	// header naming the other family's version.
	KindMalformed Kind = "token_malformed"
	// KindSignature indicates the token's signature or authentication tag did
	// not verify with the supplied key.
	KindSignature Kind = "signature_invalid"
	// KindExpired indicates a token whose signature verified but whose exp claim
	// has been reached.
	KindExpired Kind = "claim_expired"
	// KindNotYetValid indicates a token whose signature verified but whose nbf
	// claim has not been reached.
	KindNotYetValid Kind = "claim_not_yet_valid"
	// KindClaimUnusable indicates a token whose signature verified but one of its
	// time claims is not a usable timestamp, or whose iat lies too far in the
	// future (JWT only).
	KindClaimUnusable Kind = "claim_unusable"
)

// Error is a classified verification failure.
//
// It wraps the underlying cause, so errors.Is against the jwt, go-paseto and
// stdlib sentinels keeps working, while Kind gives the HTTP layer a stable
// category to report. Errors carry no token or key material: the message is
// built from library diagnostics only, which describe the structural problem
// without echoing secrets.
type Error struct {
	// Kind is the stable failure category.
	Kind Kind
	// Message is a human-readable explanation, safe to return to a caller.
	Message string
	// err is the wrapped cause, if any.
	err error
}

// Error implements the error interface.
func (e *Error) Error() string {
	if e.Message == "" {
		return string(e.Kind)
	}
	return e.Message
}

// Unwrap exposes the underlying cause to errors.Is and errors.As.
func (e *Error) Unwrap() error {
	return e.err
}

// newError builds a classified error, wrapping cause when one is supplied.
func newError(kind Kind, cause error, format string, args ...any) *Error {
	return &Error{Kind: kind, Message: fmt.Sprintf(format, args...), err: cause}
}

// NewInvalidRequestError builds an invalid-request failure. It is exported so
// the HTTP layer can report body-level problems - non-JSON, an oversized body, a
// contradictory field combination - through the same classified error type the
// verification path uses, keeping one error shape across the whole service.
func NewInvalidRequestError(format string, args ...any) *Error {
	return newError(KindInvalidRequest, nil, format, args...)
}

// KindOf reports the classification of err, or KindInvalidRequest when err is
// not a classified verification failure. Classification is reached through
// errors.As, so a wrapped *Error is still recognised.
func KindOf(err error) Kind {
	var classified *Error
	if errors.As(err, &classified) {
		return classified.Kind
	}
	return KindInvalidRequest
}
