package tokenverify

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	gopaseto "aidanwoods.dev/go-paseto"
	"github.com/sgaunet/jwt-cli/internal/claimtime"
	"github.com/sgaunet/jwt-cli/internal/tokenclock"
)

// pasetoVersions and pasetoPurposes are the supported version and purpose names.
var (
	pasetoVersions = map[string]struct{}{"v2": {}, "v3": {}, "v4": {}}
	pasetoPurposes = map[string]struct{}{"local": {}, "public": {}}
)

// symmetricKeyBytes is the length of every supported PASETO local key.
const symmetricKeyBytes = 32

// verifyPaseto verifies a PASETO local or public token.
//
// The parser carries no rules: the token's authentication tag or signature is
// verified first, and the time window is applied afterwards by the shared
// tokenclock predicates. That keeps PASETO's exp and nbf bounds identical to the
// JWT path's, and leaves iat alone, which PASETO has no rule for.
func verifyPaseto(req *Request) (*Result, error) {
	decoded, err := decodePaseto(req)
	if err != nil {
		return nil, err
	}

	if err := checkPasetoTimeClaims(decoded.claims, req.ValidateClaims, req.ClockSkew, time.Now()); err != nil {
		return nil, err
	}

	return &Result{Claims: decoded.claims, Footer: decoded.footer}, nil
}

// pasetoDecoded is the payload of a successfully authenticated PASETO token.
type pasetoDecoded struct {
	claims map[string]any
	footer []byte
}

// decodePaseto resolves the key, verifies the token, and extracts its claims.
func decodePaseto(req *Request) (*pasetoDecoded, error) {
	parser := gopaseto.NewParserWithoutExpiryCheck()
	var token *gopaseto.Token
	var err error

	if req.Purpose == "local" {
		token, err = decodePasetoLocal(parser, req)
	} else {
		token, err = decodePasetoPublic(parser, req)
	}
	if err != nil {
		return nil, classifyPasetoError(err)
	}

	claims := token.Claims()
	return &pasetoDecoded{claims: claims, footer: token.Footer()}, nil
}

// decodePasetoLocal decrypts a local token with its hex-encoded symmetric key.
func decodePasetoLocal(parser gopaseto.Parser, req *Request) (*gopaseto.Token, error) {
	keyBytes, err := symmetricKey(req.Key, symmetricKeyBytes)
	if err != nil {
		return nil, err
	}

	switch req.Version {
	case "v4":
		key, err := gopaseto.V4SymmetricKeyFromBytes(keyBytes)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidKeyMaterial, err)
		}
		return parser.ParseV4Local(key, req.Token, nil)
	case "v3":
		key, err := gopaseto.V3SymmetricKeyFromBytes(keyBytes)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidKeyMaterial, err)
		}
		return parser.ParseV3Local(key, req.Token, nil)
	case "v2":
		key, err := gopaseto.V2SymmetricKeyFromBytes(keyBytes)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidKeyMaterial, err)
		}
		return parser.ParseV2Local(key, req.Token)
	default:
		return nil, newError(KindUnsupportedAlgorithm, nil, "unsupported PASETO version %q", req.Version)
	}
}

// decodePasetoPublic verifies a public token with its signing key pair's public
// half.
func decodePasetoPublic(parser gopaseto.Parser, req *Request) (*gopaseto.Token, error) {
	switch req.Version {
	case "v4", "v2":
		publicKey, err := ed25519PublicKey([]byte(req.Key))
		if err != nil {
			return nil, wrapKeyError(err)
		}
		if req.Version == "v4" {
			key, err := gopaseto.NewV4AsymmetricPublicKeyFromEd25519(publicKey)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", ErrInvalidKeyMaterial, err)
			}
			return parser.ParseV4Public(key, req.Token, nil)
		}
		key, err := gopaseto.NewV2AsymmetricPublicKeyFromEd25519(publicKey)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidKeyMaterial, err)
		}
		return parser.ParseV2Public(key, req.Token)
	case "v3":
		key, err := pasetoP384PublicKey(req.Key)
		if err != nil {
			return nil, err
		}
		return parser.ParseV3Public(key, req.Token, nil)
	default:
		return nil, newError(KindUnsupportedAlgorithm, nil, "unsupported PASETO version %q", req.Version)
	}
}

// pasetoP384PublicKey builds a V3 public key from PEM or the 49-byte compressed
// form PASETO V3 uses on the wire.
func pasetoP384PublicKey(material string) (gopaseto.V3AsymmetricPublicKey, error) {
	key, err := p384PublicKey([]byte(material))
	if err != nil {
		return gopaseto.V3AsymmetricPublicKey{}, wrapKeyError(err)
	}
	compressed := p384CompressedBytes(key)
	parsed, err := gopaseto.NewV3AsymmetricPublicKeyFromBytes(compressed)
	if err != nil {
		return gopaseto.V3AsymmetricPublicKey{}, fmt.Errorf("%w: %w", ErrInvalidKeyMaterial, err)
	}
	return parsed, nil
}

// classifyPasetoError maps a go-paseto failure onto a failure kind.
//
// A key-material error is detected by sentinel before the token is consulted: it
// is raised by the loaders above, never by the parser, so it belongs to this
// request's key and not to the token. Everything else from the parser is a
// structural or authentication failure, which go-paseto reports as a flat error
// rather than a typed one; the message is used to separate a bad tag or
// signature from a malformed token.
func classifyPasetoError(err error) *Error {
	if errors.Is(err, ErrInvalidKeyMaterial) {
		return newError(KindKey, err, "%s", err.Error())
	}

	var classified *Error
	if errors.As(err, &classified) {
		return classified
	}

	return newError(KindSignature, err, "token could not be authenticated: %v", err)
}

// checkPasetoTimeClaims applies the shared time-window rules to an authenticated
// PASETO token.
//
// Only exp and nbf are enforced, and only when present. iat is never checked, as
// PASETO has no iat rule. A claim present in an unusable form is a claim error,
// not an authentication failure: the token has already verified by this point.
func checkPasetoTimeClaims(claims map[string]any, validate bool, skew time.Duration, now time.Time) error {
	if !validate {
		return nil
	}

	if exp, present, err := pasetoClaimTime(claims, "exp"); err != nil {
		return err
	} else if present && tokenclock.Expired(now, exp, skew) {
		return newError(KindExpired, nil, "token has expired (exp %s)", exp.UTC().Format(time.RFC3339))
	}

	if nbf, present, err := pasetoClaimTime(claims, "nbf"); err != nil {
		return err
	} else if present && tokenclock.NotYetValid(now, nbf, skew) {
		return newError(KindNotYetValid, nil, "token is not valid yet (nbf %s)", nbf.UTC().Format(time.RFC3339))
	}

	return nil
}

// pasetoClaimTime interprets a PASETO time claim, which the specification
// requires to be an RFC 3339 string. A numeric value is still accepted, and read
// the way the encode commands read it, so a token minted with a Unix timestamp
// is not rejected out of hand.
func pasetoClaimTime(claims map[string]any, name string) (time.Time, bool, error) {
	value, ok := claims[name]
	if !ok {
		return time.Time{}, false, nil
	}

	switch v := value.(type) {
	case string:
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return time.Time{}, false, newError(KindClaimUnusable, err,
				"claim %q is not an RFC 3339 timestamp: %q", name, v)
		}
		return t, true, nil
	case float64:
		t, err := claimtime.FromSeconds(v)
		if err != nil {
			return time.Time{}, false, newError(KindClaimUnusable, err,
				"claim %q holds an out-of-range timestamp: %g", name, v)
		}
		return t, true, nil
	case json.Number:
		seconds, err := v.Float64()
		if err != nil {
			return time.Time{}, false, newError(KindClaimUnusable, err,
				"claim %q holds an unreadable timestamp: %q", name, v.String())
		}
		t, err := claimtime.FromSeconds(seconds)
		if err != nil {
			return time.Time{}, false, newError(KindClaimUnusable, err,
				"claim %q holds an out-of-range timestamp: %s", name, v.String())
		}
		return t, true, nil
	default:
		return time.Time{}, false, newError(KindClaimUnusable, nil,
			"claim %q must be a timestamp, got %T", name, value)
	}
}
