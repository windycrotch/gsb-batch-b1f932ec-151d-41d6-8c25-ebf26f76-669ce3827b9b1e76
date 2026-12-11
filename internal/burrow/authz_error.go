package burrow

import (
	"errors"

	"github.com/zitadel/oidc/v3/pkg/oidc"
)

// Sentinel authorization failures. They let protocol handlers distinguish a
// dead session or token (the caller must re-authenticate) from a live identity
// that lacks permission for the application (the caller must not retry login).
var (
	// errSessionInvalid covers disabled/changed accounts, revoked or expired
	// sessions and tokens, and authentication-method/MFA mismatches.
	errSessionInvalid = errors.New("session_invalid")
	// errAccessDenied covers an enabled user with a live session whose current
	// roles no longer grant the application login permission.
	errAccessDenied = errors.New("access_denied")
)

// authorizationError tags an authorization failure with its category while
// preserving the underlying OIDC error for the existing authorization and
// token-exchange call paths.
type authorizationError struct {
	category error
	oidc     *oidc.Error
}

func (e *authorizationError) Error() string { return e.category.Error() }
func (e *authorizationError) Unwrap() error { return e.oidc }
func (e *authorizationError) Is(target error) bool {
	return target == e.category || (e.oidc != nil && errors.Is(e.oidc, target))
}

func sessionInvalid(oidcErr *oidc.Error) error {
	return &authorizationError{category: errSessionInvalid, oidc: oidcErr}
}

func accessDenied(oidcErr *oidc.Error) error {
	return &authorizationError{category: errAccessDenied, oidc: oidcErr}
}

// authorizationCategory returns the stable machine-readable category for an
// authorization failure. Unknown errors collapse to session_invalid because the
// default posture is to force re-authentication rather than leak access.
func authorizationCategory(err error) string {
	switch {
	case errors.Is(err, errAccessDenied):
		return "insufficient_permission"
	default:
		return "session_invalid"
	}
}
