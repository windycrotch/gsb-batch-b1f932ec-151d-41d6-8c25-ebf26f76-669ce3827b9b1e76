package tokenverify

import (
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Family names a token family the service can verify.
type Family string

// The supported families.
const (
	// FamilyJWT is a JSON Web Token, signed with a JWS algorithm.
	FamilyJWT Family = "jwt"
	// FamilyPASETO is a PASETO token, either local (symmetric) or public
	// (asymmetric).
	FamilyPASETO Family = "paseto"
)

// Request describes a single token verification.
//
// It is the parsed, validated form of an HTTP submission: the raw JSON body has
// already been decoded and its family-specific fields reconciled with Family.
// A Request carries no state of its own and may be reused across calls.
type Request struct {
	// Token is the encoded token string.
	Token string
	// Family selects which verification path runs.
	Family Family
	// Algorithm is the JWT algorithm ("hs256", "rs256", "es256", ...) for
	// FamilyJWT. It is ignored for PASETO, where the version and purpose play
	// that role.
	Algorithm string
	// Version is the PASETO version ("v2", "v3", "v4") for FamilyPASETO.
	Version string
	// Purpose is the PASETO purpose ("local" or "public") for FamilyPASETO.
	Purpose string
	// Key holds the verification material. For JWT it is PEM or bare key bytes;
	// for PASETO local it is a hex-encoded symmetric key; for PASETO public it
	// is PEM or bare key bytes. It is carried as a string because JSON key
	// material arrives as a string and hex keys must preserve their exact form.
	Key string
	// ValidateClaims enables the time-based claim checks (exp, nbf, and the JWT
	// iat rule). When false, a token is accepted on its signature or
	// authentication tag alone.
	ValidateClaims bool
	// ClockSkew widens the acceptance window at both ends. It must be zero or
	// positive; a negative value is rejected as an invalid request rather than
	// narrowing the window.
	ClockSkew time.Duration
}

// Result is a successful verification.
type Result struct {
	// Claims is the token's claim set, decoded into generic Go values. Numeric
	// values are float64, as they arrive from JSON, except that PASETO time
	// claims are RFC 3339 strings the PASETO specification requires.
	Claims map[string]any
	// Footer is the authenticated PASETO footer, nil when the token carries
	// none or when the token is a JWT.
	Footer []byte
}

// jwtAlgorithm is the verification form of one JWT algorithm.
type jwtAlgorithm struct {
	// name is the canonical lower-case algorithm name.
	name string
	// family is the signing family: hs, rs or es.
	family string
	// method is the golang-jwt signing method, also used to pin the accepted
	// "alg" header so a token cannot select a different one.
	method jwt.SigningMethod
}

// jwtAlgorithms lists every JWT algorithm the service verifies. The set matches
// the decode commands' set, so the service accepts exactly what the CLI does.
var jwtAlgorithms = map[string]jwtAlgorithm{
	"hs256": {name: "hs256", family: "hs", method: jwt.SigningMethodHS256},
	"hs384": {name: "hs384", family: "hs", method: jwt.SigningMethodHS384},
	"hs512": {name: "hs512", family: "hs", method: jwt.SigningMethodHS512},
	"rs256": {name: "rs256", family: "rs", method: jwt.SigningMethodRS256},
	"rs384": {name: "rs384", family: "rs", method: jwt.SigningMethodRS384},
	"rs512": {name: "rs512", family: "rs", method: jwt.SigningMethodRS512},
	"es256": {name: "es256", family: "es", method: jwt.SigningMethodES256},
	"es384": {name: "es384", family: "es", method: jwt.SigningMethodES384},
	"es512": {name: "es512", family: "es", method: jwt.SigningMethodES512},
}

// maxClockSkew bounds the tolerance a request may ask for. A tolerance is
// meant to absorb clock difference, so 100 years is far beyond any legitimate
// value; the bound exists only to keep a hostile request from pushing the
// window past what time.Time can represent.
const maxClockSkew = 100 * 365 * 24 * time.Hour

// Validate checks the request's shape without touching key material or the
// token. It reports the invalid-request and unsupported-algorithm kinds.
func (r *Request) Validate() error {
	if r.Token == "" {
		return newError(KindInvalidRequest, nil, "token is required")
	}
	if r.ClockSkew < 0 {
		return newError(KindInvalidRequest, nil, "clock tolerance must not be negative: got %s", r.ClockSkew)
	}
	if r.ClockSkew > maxClockSkew {
		return newError(KindInvalidRequest, nil, "clock tolerance must not exceed %s: got %s", maxClockSkew, r.ClockSkew)
	}

	switch r.Family {
	case FamilyJWT:
		return r.validateJWTShape()
	case FamilyPASETO:
		return r.validatePasetoShape()
	default:
		return newError(KindInvalidRequest, nil, "unknown token family %q", r.Family)
	}
}

// validateJWTShape checks the JWT-specific fields.
func (r *Request) validateJWTShape() error {
	if _, ok := jwtAlgorithms[r.Algorithm]; !ok {
		return newError(KindUnsupportedAlgorithm, nil,
			"unsupported JWT algorithm %q; supported: hs256, hs384, hs512, rs256, rs384, rs512, es256, es384, es512",
			r.Algorithm)
	}
	return nil
}

// validatePasetoShape checks the PASETO-specific fields.
func (r *Request) validatePasetoShape() error {
	if _, ok := pasetoVersions[r.Version]; !ok {
		return newError(KindUnsupportedAlgorithm, nil,
			"unsupported PASETO version %q; supported: v2, v3, v4", r.Version)
	}
	if _, ok := pasetoPurposes[r.Purpose]; !ok {
		return newError(KindUnsupportedAlgorithm, nil,
			"unsupported PASETO purpose %q; supported: local, public", r.Purpose)
	}
	return nil
}

// Verify verifies a single token and returns its claims.
//
// The request is validated first, so a malformed request never reaches the
// crypto path. Verification failure kinds are reported through *Error; a nil
// error means the token verified, and claims checks - when enabled - passed.
func Verify(req Request) (*Result, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	switch req.Family {
	case FamilyJWT:
		return verifyJWT(&req)
	case FamilyPASETO:
		return verifyPaseto(&req)
	default:
		// Unreachable through Validate, kept to fail closed if a new family is
		// added without a matching verification path.
		return nil, newError(KindInvalidRequest, nil, "unknown token family %q", req.Family)
	}
}
