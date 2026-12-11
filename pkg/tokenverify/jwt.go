package tokenverify

import (
	"crypto/elliptic"
	"encoding/base64"
	"errors"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/sgaunet/jwt-cli/internal/claimtime"
	"github.com/sgaunet/jwt-cli/internal/tokenclock"
)

// jwtTimeClaims are the time claims the JWT path inspects.
var jwtTimeClaims = []string{"exp", "nbf", "iat"}

// curveForES maps an ECDSA JWT algorithm onto the curve its name fixes.
var curveForES = map[string]elliptic.Curve{
	"es256": elliptic.P256(),
	"es384": elliptic.P384(),
	"es512": elliptic.P521(),
}

// verifyJWT verifies a JWT token.
//
// The algorithm is pinned from the request, never read from the token: a token
// whose "alg" header names a different algorithm is rejected with a signature
// error rather than being verified with the algorithm it asked for.
//
// The sequence is deliberate. The key is resolved first, so unusable material is
// reported as such. The signature is then verified, and only a token that
// verified is examined for claims. Time claims are checked here, against the
// shared tokenclock bounds, rather than left to golang-jwt's validator: that
// keeps the JWT and PASETO windows on one implementation and makes a nonsensical
// numeric claim a claim error instead of a wrapped library failure.
func verifyJWT(req *Request) (*Result, error) {
	alg, ok := jwtAlgorithms[req.Algorithm]
	if !ok {
		return nil, newError(KindUnsupportedAlgorithm, nil, "unsupported JWT algorithm %q", req.Algorithm)
	}

	key, err := jwtVerificationKey(alg, req.Key)
	if err != nil {
		return nil, err
	}

	claims := jwt.MapClaims{}
	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{alg.method.Alg()}),
		jwt.WithoutClaimsValidation(),
	)
	_, err = parser.ParseWithClaims(req.Token, claims, func(_ *jwt.Token) (any, error) {
		return key, nil
	})
	if err != nil {
		return nil, classifyJWTParseError(err)
	}

	// The signature has verified; the claims can be trusted from here.
	if err := rejectNonObjectClaims(req.Token); err != nil {
		return nil, err
	}
	if err := checkJWTTimeClaims(claims, req.ValidateClaims, req.ClockSkew, time.Now()); err != nil {
		return nil, err
	}

	result := &Result{Claims: make(map[string]any, len(claims))}
	for name, value := range claims {
		result.Claims[name] = value
	}
	return result, nil
}

// rejectNonObjectClaims refuses a token whose payload segment is not a JSON
// object.
//
// golang-jwt unmarshals the payload into a map without complaint when the JSON
// value is null, leaving the caller's map untouched, so a null token would
// otherwise verify with no claims. RFC 7519 section 3 requires the payload to be
// a JSON object, so a null - or an array, which fails to unmarshal at all - is
// reported as a malformed token. The signature has already verified at this
// point, so this is a statement about the token's shape, not its authenticity.
func rejectNonObjectClaims(raw string) error {
	parts := strings.Split(raw, ".")
	if len(parts) < 2 {
		return newError(KindMalformed, nil, "token carries no claim segment")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return newError(KindMalformed, err, "token claim segment is not base64url: %v", err)
	}
	trimmed := strings.TrimLeft(string(payload), " \t\r\n")
	if !strings.HasPrefix(trimmed, "{") {
		return newError(KindMalformed, nil, "token payload is not a JSON object")
	}
	return nil
}

// jwtVerificationKey resolves the verification key for an algorithm.
func jwtVerificationKey(alg jwtAlgorithm, material string) (any, error) {
	switch alg.family {
	case "hs":
		// A symmetric secret may be any byte string, including one that is not
		// valid UTF-8, so the JSON string's bytes are used as-is. No minimum
		// length is imposed: the service verifies tokens minted elsewhere, and
		// refusing a short secret would turn a legitimate verification into a
		// key error without protecting anything.
		if material == "" {
			return nil, newError(KindKey, ErrInvalidKeyMaterial, "HMAC secret is required")
		}
		return []byte(material), nil
	case "rs":
		key, err := rsaPublicKey([]byte(material))
		if err != nil {
			return nil, wrapKeyError(err)
		}
		return key, nil
	case "es":
		curve, ok := curveForES[alg.name]
		if !ok {
			return nil, newError(KindUnsupportedAlgorithm, nil, "unsupported ECDSA algorithm %q", alg.name)
		}
		key, err := ecdsaPublicKey([]byte(material), curve)
		if err != nil {
			return nil, wrapKeyError(err)
		}
		return key, nil
	default:
		return nil, newError(KindUnsupportedAlgorithm, nil, "unsupported JWT family %q", alg.family)
	}
}

// wrapKeyError converts a key-parsing failure into a classified error, keeping
// the underlying sentinel reachable through errors.Is.
func wrapKeyError(err error) *Error {
	return newError(KindKey, err, "%s", err.Error())
}

// classifyJWTParseError maps a golang-jwt parse failure onto a failure kind.
//
// Claims validation is disabled in the parser, so every error here is structural
// or signature-related. The distinction matters: ErrTokenSignatureInvalid covers
// both a bad signature and an algorithm mismatch, while ErrTokenMalformed covers
// a token that is not a JWT at all.
func classifyJWTParseError(err error) *Error {
	switch {
	case errors.Is(err, jwt.ErrTokenMalformed):
		return newError(KindMalformed, err, "token is not a well-formed JWT: %v", err)
	case errors.Is(err, jwt.ErrTokenUnverifiable):
		return newError(KindSignature, err, "token could not be verified: %v", err)
	case errors.Is(err, jwt.ErrTokenSignatureInvalid):
		return newError(KindSignature, err, "signature is invalid: %v", err)
	case errors.Is(err, jwt.ErrTokenInvalidClaims):
		// Unreachable while claims validation is disabled, but a claim error is
		// still the honest classification if the parser ever reports one.
		return newError(KindClaimUnusable, err, "%v", err)
	default:
		return newError(KindSignature, err, "token could not be verified: %v", err)
	}
}

// checkJWTTimeClaims applies the shared time-window rules to a verified token.
//
// Nothing is checked unless validation was asked for. When it was, a claim that
// is present must be a usable timestamp; a claim that is absent is not enforced.
// The iat rule rejects a token issued farther in the future than the tolerance,
// matching the decode commands.
func checkJWTTimeClaims(claims jwt.MapClaims, validate bool, skew time.Duration, now time.Time) error {
	if !validate {
		return nil
	}

	// A numeric claim outside int64 range wraps when narrowed, which would make
	// an exp of math.MaxInt64 read as long past and an nbf read as already
	// reached. It is caught before any comparison, as a claim error.
	if err := checkJWTClaimRanges(claims); err != nil {
		return err
	}

	if exp, present, err := jwtClaimTime(claims, "exp"); err != nil {
		return err
	} else if present && tokenclock.Expired(now, exp, skew) {
		return newError(KindExpired, nil, "token has expired (exp %s)", exp.UTC().Format(time.RFC3339))
	}

	if nbf, present, err := jwtClaimTime(claims, "nbf"); err != nil {
		return err
	} else if present && tokenclock.NotYetValid(now, nbf, skew) {
		return newError(KindNotYetValid, nil, "token is not valid yet (nbf %s)", nbf.UTC().Format(time.RFC3339))
	}

	if iat, present, err := jwtClaimTime(claims, "iat"); err != nil {
		return err
	} else if present && tokenclock.IssuedInFuture(now, iat, skew) {
		return newError(KindClaimUnusable, nil, "token was issued in the future (iat %s)", iat.UTC().Format(time.RFC3339))
	}

	return nil
}

// jwtClaimTime interprets a numeric date claim.
//
// A present claim of zero is the Unix epoch, so an exp of 0 is expired, not
// absent. golang-jwt's own validator treats 0 as missing; this path does not,
// because the PASETO path reads 0 as the epoch too and the two families must
// agree on what a claim means. A missing claim is still not enforced. Only
// float64 is accepted, which is what encoding/json produces for a JSON number.
func jwtClaimTime(claims jwt.MapClaims, name string) (time.Time, bool, error) {
	value, ok := claims[name]
	if !ok {
		return time.Time{}, false, nil
	}
	seconds, ok := value.(float64)
	if !ok {
		return time.Time{}, false, newError(KindClaimUnusable, nil,
			"claim %q must be a numeric timestamp, got %T", name, value)
	}
	t, err := claimtime.FromSeconds(seconds)
	if err != nil {
		return time.Time{}, false, newError(KindClaimUnusable, err,
			"claim %q holds an out-of-range timestamp", name)
	}
	return t, true, nil
}

// checkJWTClaimRanges rejects a numeric time claim that cannot be represented as
// a Unix timestamp. It runs before the comparisons so the failure is reported as
// a claim problem rather than as a spurious expiry.
func checkJWTClaimRanges(claims jwt.MapClaims) error {
	for _, name := range jwtTimeClaims {
		seconds, ok := claims[name].(float64)
		if ok && !claimtime.InRange(seconds) {
			return newError(KindClaimUnusable, nil,
				"claim %q is %g, outside the representable range", name, seconds)
		}
	}
	return nil
}
