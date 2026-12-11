package tokenverify_test

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/sgaunet/jwt-cli/pkg/tokenverify"
)

// jwtKeyCase is one JWT algorithm with a freshly generated key pair or secret
// and the request fields that name it.
type jwtKeyCase struct {
	algorithm string
	// signKey is what golang-jwt signs with.
	signKey any
	// verifyKey is what the service is given in the request.
	verifyKey string
}

// jwtKeyCases returns one case per JWT algorithm, generating real keys.
func jwtKeyCases(t *testing.T) []jwtKeyCase {
	t.Helper()
	rsaPrivate, rsaPublic := rsaKeyPair(t)
	es256Private, es256Public := ecdsaKeyPair(t, elliptic.P256())
	es384Private, es384Public := ecdsaKeyPair(t, elliptic.P384())
	es512Private, es512Public := ecdsaKeyPair(t, elliptic.P521())

	return []jwtKeyCase{
		{"hs256", []byte(hs256Secret), hs256Secret},
		{"hs384", []byte(hs384Secret), hs384Secret},
		{"hs512", []byte(hs512Secret), hs512Secret},
		{"rs256", rsaPrivate, pemPublicKey(t, rsaPublic)},
		{"rs384", rsaPrivate, pemPublicKey(t, rsaPublic)},
		{"rs512", rsaPrivate, pemPublicKey(t, rsaPublic)},
		{"es256", es256Private, pemPublicKey(t, es256Public)},
		{"es384", es384Private, pemPublicKey(t, es384Public)},
		{"es512", es512Private, pemPublicKey(t, es512Public)},
	}
}

// methodFor maps an algorithm name onto its golang-jwt signing method.
func methodFor(t *testing.T, algorithm string) jwt.SigningMethod {
	t.Helper()
	methods := map[string]jwt.SigningMethod{
		"hs256": jwt.SigningMethodHS256,
		"hs384": jwt.SigningMethodHS384,
		"hs512": jwt.SigningMethodHS512,
		"rs256": jwt.SigningMethodRS256,
		"rs384": jwt.SigningMethodRS384,
		"rs512": jwt.SigningMethodRS512,
		"es256": jwt.SigningMethodES256,
		"es384": jwt.SigningMethodES384,
		"es512": jwt.SigningMethodES512,
	}
	method, ok := methods[algorithm]
	if !ok {
		t.Fatalf("Unknown algorithm %q", algorithm)
	}
	return method
}

// TestVerifyJWTAcceptsValidToken checks that every supported JWT algorithm
// verifies a token signed with its own key, through a real signature.
func TestVerifyJWTAcceptsValidToken(t *testing.T) {
	payload := `{"sub":"user-1","email":"user@example.com","role":"admin"}`

	for _, c := range jwtKeyCases(t) {
		t.Run(c.algorithm, func(t *testing.T) {
			token := signJWT(t, methodFor(t, c.algorithm), c.signKey, payload)

			result, err := tokenverify.Verify(tokenverify.Request{
				Token:     token,
				Family:    tokenverify.FamilyJWT,
				Algorithm: c.algorithm,
				Key:       c.verifyKey,
			})
			requireVerified(t, result, err)

			if result.Claims["sub"] != "user-1" {
				t.Errorf("Expected sub claim, got: %v", result.Claims)
			}
		})
	}
}

// TestVerifyJWTAcceptsPrivateKeyForVerification checks that the public half of
// a private key is accepted, matching the decode commands.
func TestVerifyJWTAcceptsPrivateKeyForVerification(t *testing.T) {
	rsaPrivate, _ := rsaKeyPair(t)
	token := signJWT(t, jwt.SigningMethodRS256, rsaPrivate, `{"email":"user@example.com"}`)

	result, err := tokenverify.Verify(tokenverify.Request{
		Token:     token,
		Family:    tokenverify.FamilyJWT,
		Algorithm: "rs256",
		Key:       pemPrivateKey(t, rsaPrivate),
	})
	requireVerified(t, result, err)
}

// TestVerifyJWTWrongKeyIsSignatureError checks that a wrong key is reported as a
// signature failure, not as a key failure or a claim failure.
func TestVerifyJWTWrongKeyIsSignatureError(t *testing.T) {
	rsaPrivate, _ := rsaKeyPair(t)
	_, otherPublic := rsaKeyPair(t)
	token := signJWT(t, jwt.SigningMethodRS256, rsaPrivate, `{"email":"user@example.com"}`)

	_, err := tokenverify.Verify(tokenverify.Request{
		Token:     token,
		Family:    tokenverify.FamilyJWT,
		Algorithm: "rs256",
		Key:       pemPublicKey(t, otherPublic),
	})
	assertKind(t, err, tokenverify.KindSignature)
}

// TestVerifyJWTWrongHMACSecretIsSignatureError covers the symmetric equivalent.
func TestVerifyJWTWrongHMACSecretIsSignatureError(t *testing.T) {
	token := signJWT(t, jwt.SigningMethodHS256, []byte(hs256Secret), `{"email":"user@example.com"}`)

	_, err := tokenverify.Verify(tokenverify.Request{
		Token:     token,
		Family:    tokenverify.FamilyJWT,
		Algorithm: "hs256",
		Key:       "the-wrong-secret-but-still-32-bytes!",
	})
	assertKind(t, err, tokenverify.KindSignature)
}

// TestVerifyJWTAlgorithmPinningRejectsMismatch checks that a token's "alg"
// header cannot select a different algorithm from the one the request names: an
// HS384 token submitted as HS256 is a signature failure even though the same
// secret would verify it under HS384.
func TestVerifyJWTAlgorithmPinningRejectsMismatch(t *testing.T) {
	token := signJWT(t, jwt.SigningMethodHS384, []byte(hs384Secret), `{"email":"user@example.com"}`)

	_, err := tokenverify.Verify(tokenverify.Request{
		Token:     token,
		Family:    tokenverify.FamilyJWT,
		Algorithm: "hs256",
		Key:       hs384Secret,
	})
	assertKind(t, err, tokenverify.KindSignature)
}

// TestVerifyJWTUnusableKeyIsKeyError checks that malformed key material is
// reported as a key failure, before the token is examined.
func TestVerifyJWTUnusableKeyIsKeyError(t *testing.T) {
	rsaPrivate, _ := rsaKeyPair(t)
	token := signJWT(t, jwt.SigningMethodRS256, rsaPrivate, `{"email":"user@example.com"}`)

	cases := map[string]string{
		"empty key":      "",
		"garbage":        "not a key at all",
		"truncated PEM":  "-----BEGIN PUBLIC KEY-----\nAAAA\n-----END PUBLIC KEY-----",
		"wrong key type": pemPublicKey(t, mustEd25519Public(t)),
	}
	for name, key := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := tokenverify.Verify(tokenverify.Request{
				Token:     token,
				Family:    tokenverify.FamilyJWT,
				Algorithm: "rs256",
				Key:       key,
			})
			assertKind(t, err, tokenverify.KindKey)
		})
	}
}

// mustEd25519Public returns an Ed25519 public key, used as key material of the
// wrong type for an RSA algorithm.
func mustEd25519Public(t *testing.T) ed25519.PublicKey {
	t.Helper()
	_, public := ed25519KeyPair(t)
	return public
}

// TestVerifyJWTECDSACurveMismatchIsKeyError checks that an ECDSA key on the wrong
// curve is a key failure, not a signature failure.
func TestVerifyJWTECDSACurveMismatchIsKeyError(t *testing.T) {
	_, p384Public := ecdsaKeyPair(t, elliptic.P384())
	token := signJWT(t, jwt.SigningMethodES256, mustECDSAPrivate(t, elliptic.P256()), `{"email":"user@example.com"}`)

	_, err := tokenverify.Verify(tokenverify.Request{
		Token:     token,
		Family:    tokenverify.FamilyJWT,
		Algorithm: "es256",
		Key:       pemPublicKey(t, p384Public),
	})
	assertKind(t, err, tokenverify.KindKey)
}

// mustECDSAPrivate returns a private key on curve.
func mustECDSAPrivate(t *testing.T, curve elliptic.Curve) *ecdsa.PrivateKey {
	t.Helper()
	private, _ := ecdsaKeyPair(t, curve)
	return private
}

// TestVerifyJWTMalformedToken checks that a string that is not a JWT is reported
// as malformed rather than as a signature failure.
func TestVerifyJWTMalformedToken(t *testing.T) {
	cases := map[string]string{
		"not a token":            "hello",
		"two segments":           "a.b",
		"undecodable header":     "!!!.payload.signature",
		"undecodable payload":    "eyJhbGciOiJIUzI1NiJ9.!!!.signature",
		"payload is an array":    signedRawHS256(t, `{"alg":"HS256","typ":"JWT"}`, `[1,2,3]`),
		"payload is a JSON null": signedRawHS256(t, `{"alg":"HS256","typ":"JWT"}`, `null`),
	}
	for name, token := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := tokenverify.Verify(tokenverify.Request{
				Token:     token,
				Family:    tokenverify.FamilyJWT,
				Algorithm: "hs256",
				Key:       hs256Secret,
			})
			assertKind(t, err, tokenverify.KindMalformed)
		})
	}
}

// signedRawHS256 builds an HS256 token from raw JSON segments, so a payload that
// is not a JSON object can be presented with a signature that would otherwise
// verify. jwt.NewWithClaims cannot produce such a token because it always
// marshals an object.
func signedRawHS256(t *testing.T, header, payload string) string {
	t.Helper()
	encode := base64.RawURLEncoding.EncodeToString
	signingInput := encode([]byte(header)) + "." + encode([]byte(payload))
	mac := hmac.New(sha256.New, []byte(hs256Secret))
	mac.Write([]byte(signingInput))
	return signingInput + "." + encode(mac.Sum(nil))
}

// TestVerifyJWTUnsupportedAlgorithm checks the unsupported-algorithm kind.
func TestVerifyJWTUnsupportedAlgorithm(t *testing.T) {
	_, err := tokenverify.Verify(tokenverify.Request{
		Token:     "a.b.c",
		Family:    tokenverify.FamilyJWT,
		Algorithm: "none",
		Key:       hs256Secret,
	})
	assertKind(t, err, tokenverify.KindUnsupportedAlgorithm)
}

// TestVerifyJWTExpiryBoundary pins the exp bound through the public API: a token
// whose exp is a minute in the past is expired, one a minute ahead is not.
func TestVerifyJWTExpiryBoundary(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name    string
		exp     time.Time
		skew    time.Duration
		wantErr tokenverify.Kind
	}{
		{"expired", now.Add(-time.Minute), 0, tokenverify.KindExpired},
		{"still valid", now.Add(time.Minute), 0, ""},
		{"expired inside tolerance", now.Add(-time.Minute), 2 * time.Minute, ""},
		{"expired outside tolerance", now.Add(-10 * time.Minute), time.Minute, tokenverify.KindExpired},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload := fmt.Sprintf(`{"email":"user@example.com","exp":%d}`, tt.exp.Unix())
			token := signJWT(t, jwt.SigningMethodHS256, []byte(hs256Secret), payload)

			_, err := tokenverify.Verify(tokenverify.Request{
				Token:          token,
				Family:         tokenverify.FamilyJWT,
				Algorithm:      "hs256",
				Key:            hs256Secret,
				ValidateClaims: true,
				ClockSkew:      tt.skew,
			})
			if tt.wantErr == "" {
				requireNoError(t, err)
				return
			}
			assertKind(t, err, tt.wantErr)
		})
	}
}

// TestVerifyJWTNotBeforeBoundary pins the nbf bound.
func TestVerifyJWTNotBeforeBoundary(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name    string
		nbf     time.Time
		skew    time.Duration
		wantErr tokenverify.Kind
	}{
		{"already valid", now.Add(-time.Minute), 0, ""},
		{"not yet valid", now.Add(time.Hour), 0, tokenverify.KindNotYetValid},
		{"not yet valid inside tolerance", now.Add(time.Minute), 5 * time.Minute, ""},
		{"not yet valid outside tolerance", now.Add(time.Hour), time.Minute, tokenverify.KindNotYetValid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload := fmt.Sprintf(`{"email":"user@example.com","nbf":%d}`, tt.nbf.Unix())
			token := signJWT(t, jwt.SigningMethodHS256, []byte(hs256Secret), payload)

			_, err := tokenverify.Verify(tokenverify.Request{
				Token:          token,
				Family:         tokenverify.FamilyJWT,
				Algorithm:      "hs256",
				Key:            hs256Secret,
				ValidateClaims: true,
				ClockSkew:      tt.skew,
			})
			if tt.wantErr == "" {
				requireNoError(t, err)
				return
			}
			assertKind(t, err, tt.wantErr)
		})
	}
}

// TestVerifyJWTIssuedInFuture checks the JWT-only iat rule.
func TestVerifyJWTIssuedInFuture(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name    string
		iat     time.Time
		skew    time.Duration
		wantErr tokenverify.Kind
	}{
		{"issued in the past", now.Add(-time.Hour), 0, ""},
		{"issued in the future", now.Add(time.Hour), 0, tokenverify.KindClaimUnusable},
		{"issued in the future inside tolerance", now.Add(time.Minute), 5 * time.Minute, ""},
		{"issued in the future outside tolerance", now.Add(time.Hour), time.Minute, tokenverify.KindClaimUnusable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload := fmt.Sprintf(`{"email":"user@example.com","iat":%d}`, tt.iat.Unix())
			token := signJWT(t, jwt.SigningMethodHS256, []byte(hs256Secret), payload)

			_, err := tokenverify.Verify(tokenverify.Request{
				Token:          token,
				Family:         tokenverify.FamilyJWT,
				Algorithm:      "hs256",
				Key:            hs256Secret,
				ValidateClaims: true,
				ClockSkew:      tt.skew,
			})
			if tt.wantErr == "" {
				requireNoError(t, err)
				return
			}
			assertKind(t, err, tt.wantErr)
		})
	}
}

// TestVerifyJWTClaimsIgnoredWhenValidationOff checks the default: an expired
// token still verifies when validation is not requested.
func TestVerifyJWTClaimsIgnoredWhenValidationOff(t *testing.T) {
	payload := fmt.Sprintf(`{"email":"user@example.com","exp":%d}`, time.Now().Add(-time.Hour).Unix())
	token := signJWT(t, jwt.SigningMethodHS256, []byte(hs256Secret), payload)

	result, err := tokenverify.Verify(tokenverify.Request{
		Token:     token,
		Family:    tokenverify.FamilyJWT,
		Algorithm: "hs256",
		Key:       hs256Secret,
	})
	requireVerified(t, result, err)
}

// TestVerifyJWTUnusableTimeClaim checks that a time claim of the wrong type is a
// claim failure, not a signature failure.
func TestVerifyJWTUnusableTimeClaim(t *testing.T) {
	payload := `{"email":"user@example.com","exp":"tomorrow"}`
	token := signJWT(t, jwt.SigningMethodHS256, []byte(hs256Secret), payload)

	_, err := tokenverify.Verify(tokenverify.Request{
		Token:          token,
		Family:         tokenverify.FamilyJWT,
		Algorithm:      "hs256",
		Key:            hs256Secret,
		ValidateClaims: true,
	})
	assertKind(t, err, tokenverify.KindClaimUnusable)
}

// TestVerifyJWTNegativeSkewRejected checks that a negative tolerance is refused
// as an invalid request rather than silently narrowing the window.
func TestVerifyJWTNegativeSkewRejected(t *testing.T) {
	token := signJWT(t, jwt.SigningMethodHS256, []byte(hs256Secret), `{"email":"user@example.com"}`)

	_, err := tokenverify.Verify(tokenverify.Request{
		Token:          token,
		Family:         tokenverify.FamilyJWT,
		Algorithm:      "hs256",
		Key:            hs256Secret,
		ValidateClaims: true,
		ClockSkew:      -time.Minute,
	})
	assertKind(t, err, tokenverify.KindInvalidRequest)
}

// TestVerifyJWTErrorPreservesCause checks that a classified error still unwraps
// to the library sentinel, so callers can inspect the cause if they need to.
func TestVerifyJWTErrorPreservesCause(t *testing.T) {
	token := signJWT(t, jwt.SigningMethodHS256, []byte(hs256Secret), `{"email":"user@example.com"}`)

	_, err := tokenverify.Verify(tokenverify.Request{
		Token:     token,
		Family:    tokenverify.FamilyJWT,
		Algorithm: "hs256",
		Key:       "the-wrong-secret-but-still-32-bytes!",
	})
	if !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
		t.Errorf("Expected the wrapped cause to be jwt.ErrTokenSignatureInvalid, got: %v", err)
	}
}
