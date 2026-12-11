package tokenverify_test

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	gopaseto "aidanwoods.dev/go-paseto"
	"github.com/sgaunet/jwt-cli/pkg/tokenverify"
)

// pasetoLocalCases returns one case per local version with a fresh key.
type pasetoLocalCase struct {
	version string
	key     string
}

func pasetoLocalCases(t *testing.T) []pasetoLocalCase {
	t.Helper()
	return []pasetoLocalCase{
		{"v4", pasetoLocalKey(t)},
		{"v3", pasetoLocalKey(t)},
		{"v2", pasetoLocalKey(t)},
	}
}

// TestVerifyPasetoLocalAcceptsValidToken checks that every local version decrypts
// a token minted by go-paseto directly.
func TestVerifyPasetoLocalAcceptsValidToken(t *testing.T) {
	payload := `{"sub":"user-1","email":"user@example.com"}`

	for _, c := range pasetoLocalCases(t) {
		t.Run(c.version, func(t *testing.T) {
			token := mintPasetoLocal(t, c.version, c.key, payload)

			result, err := tokenverify.Verify(tokenverify.Request{
				Token:   token,
				Family:  tokenverify.FamilyPASETO,
				Version: c.version,
				Purpose: "local",
				Key:     c.key,
			})
			requireVerified(t, result, err)
		})
	}
}

// TestVerifyPasetoLocalWrongKeyIsSignatureError checks that a wrong symmetric key
// fails at the authentication tag, not at the key loader.
func TestVerifyPasetoLocalWrongKeyIsSignatureError(t *testing.T) {
	for _, c := range pasetoLocalCases(t) {
		t.Run(c.version, func(t *testing.T) {
			token := mintPasetoLocal(t, c.version, c.key, `{"email":"user@example.com"}`)
			wrongKey := pasetoLocalKey(t)

			_, err := tokenverify.Verify(tokenverify.Request{
				Token:   token,
				Family:  tokenverify.FamilyPASETO,
				Version: c.version,
				Purpose: "local",
				Key:     wrongKey,
			})
			assertKind(t, err, tokenverify.KindSignature)
		})
	}
}

// TestVerifyPasetoPublicAcceptsValidToken checks every public version with a
// token signed by go-paseto directly and verified from a PEM public key.
func TestVerifyPasetoPublicAcceptsValidToken(t *testing.T) {
	edPrivate, edPublic := ed25519KeyPair(t)
	p384Private, p384Public := ecdsaKeyPair(t, ellipticP384())
	payload := `{"sub":"user-1","email":"user@example.com"}`

	cases := []struct {
		version    string
		privateKey any
		publicKey  string
	}{
		{"v4", edPrivate, pemPublicKey(t, edPublic)},
		{"v2", edPrivate, pemPublicKey(t, edPublic)},
		{"v3", p384Private, pemPublicKey(t, p384Public)},
	}
	for _, c := range cases {
		t.Run(c.version, func(t *testing.T) {
			token := mintPasetoPublic(t, c.version, c.privateKey, payload)

			result, err := tokenverify.Verify(tokenverify.Request{
				Token:   token,
				Family:  tokenverify.FamilyPASETO,
				Version: c.version,
				Purpose: "public",
				Key:     c.publicKey,
			})
			requireVerified(t, result, err)
		})
	}
}

// TestVerifyPasetoPublicWrongKeyIsSignatureError checks that another issuer's key
// fails at the signature.
func TestVerifyPasetoPublicWrongKeyIsSignatureError(t *testing.T) {
	edPrivate, _ := ed25519KeyPair(t)
	_, otherPublic := ed25519KeyPair(t)
	token := mintPasetoPublic(t, "v4", edPrivate, `{"email":"user@example.com"}`)

	_, err := tokenverify.Verify(tokenverify.Request{
		Token:   token,
		Family:  tokenverify.FamilyPASETO,
		Version: "v4",
		Purpose: "public",
		Key:     pemPublicKey(t, otherPublic),
	})
	assertKind(t, err, tokenverify.KindSignature)
}

// TestVerifyPasetoCrossVersionRejected checks that a token of one version cannot
// be verified as another: the header binds the version, so a v3 token presented
// as v4 fails authentication rather than being silently accepted.
func TestVerifyPasetoCrossVersionRejected(t *testing.T) {
	key := pasetoLocalKey(t)
	token := mintPasetoLocal(t, "v4", key, `{"email":"user@example.com"}`)

	_, err := tokenverify.Verify(tokenverify.Request{
		Token:   token,
		Family:  tokenverify.FamilyPASETO,
		Version: "v3",
		Purpose: "local",
		Key:     key,
	})
	assertKind(t, err, tokenverify.KindSignature)
}

// TestVerifyPasetoUnusableKeyIsKeyError checks malformed key material, including
// a key of the wrong length and one that is not hex.
func TestVerifyPasetoUnusableKeyIsKeyError(t *testing.T) {
	key := pasetoLocalKey(t)
	token := mintPasetoLocal(t, "v4", key, `{"email":"user@example.com"}`)

	cases := map[string]string{
		"not hex":   "zzzz",
		"short hex": "00112233",
		"empty key": "",
	}
	for name, badKey := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := tokenverify.Verify(tokenverify.Request{
				Token:   token,
				Family:  tokenverify.FamilyPASETO,
				Version: "v4",
				Purpose: "local",
				Key:     badKey,
			})
			assertKind(t, err, tokenverify.KindKey)
		})
	}
}

// TestVerifyPasetoPublicUnusableKeyIsKeyError checks a public key of the wrong
// curve for v3 and malformed bytes for v4.
func TestVerifyPasetoPublicUnusableKeyIsKeyError(t *testing.T) {
	edPrivate, _ := ed25519KeyPair(t)
	tokenV4 := mintPasetoPublic(t, "v4", edPrivate, `{"email":"user@example.com"}`)

	_, p256Public := ecdsaKeyPair(t, curveP256())
	_, err := tokenverify.Verify(tokenverify.Request{
		Token:   tokenV4,
		Family:  tokenverify.FamilyPASETO,
		Version: "v3",
		Purpose: "public",
		Key:     pemPublicKey(t, p256Public),
	})
	assertKind(t, err, tokenverify.KindKey)

	_, err = tokenverify.Verify(tokenverify.Request{
		Token:   tokenV4,
		Family:  tokenverify.FamilyPASETO,
		Version: "v4",
		Purpose: "public",
		Key:     "short",
	})
	assertKind(t, err, tokenverify.KindKey)
}

// TestVerifyPasetoExpiryBoundary pins the PASETO exp bound, which must match the
// JWT path's.
func TestVerifyPasetoExpiryBoundary(t *testing.T) {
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
			for _, c := range pasetoLocalCases(t) {
				token := mintPasetoLocal(t, c.version, c.key, payload)

				_, err := tokenverify.Verify(tokenverify.Request{
					Token:          token,
					Family:         tokenverify.FamilyPASETO,
					Version:        c.version,
					Purpose:        "local",
					Key:            c.key,
					ValidateClaims: true,
					ClockSkew:      tt.skew,
				})
				if tt.wantErr == "" {
					requireNoError(t, err)
					continue
				}
				assertKind(t, err, tt.wantErr)
			}
		})
	}
}

// TestVerifyPasetoNotBeforeBoundary pins the PASETO nbf bound.
func TestVerifyPasetoNotBeforeBoundary(t *testing.T) {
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
			key := pasetoLocalKey(t)
			token := mintPasetoLocal(t, "v4", key, payload)

			_, err := tokenverify.Verify(tokenverify.Request{
				Token:          token,
				Family:         tokenverify.FamilyPASETO,
				Version:        "v4",
				Purpose:        "local",
				Key:            key,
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

// TestVerifyPasetoIgnoresIssuedAt checks the one deliberate divergence from the
// JWT path: PASETO never enforces iat, so a token issued in the future still
// verifies.
func TestVerifyPasetoIgnoresIssuedAt(t *testing.T) {
	key := pasetoLocalKey(t)
	payload := fmt.Sprintf(`{"email":"user@example.com","iat":%d}`, time.Now().Add(time.Hour).Unix())
	token := mintPasetoLocal(t, "v4", key, payload)

	_, err := tokenverify.Verify(tokenverify.Request{
		Token:          token,
		Family:         tokenverify.FamilyPASETO,
		Version:        "v4",
		Purpose:        "local",
		Key:            key,
		ValidateClaims: true,
	})
	requireNoError(t, err)
}

// TestVerifyPasetoClaimsIgnoredWhenValidationOff checks the default.
func TestVerifyPasetoClaimsIgnoredWhenValidationOff(t *testing.T) {
	key := pasetoLocalKey(t)
	payload := fmt.Sprintf(`{"email":"user@example.com","exp":%d}`, time.Now().Add(-time.Hour).Unix())
	token := mintPasetoLocal(t, "v4", key, payload)

	result, err := tokenverify.Verify(tokenverify.Request{
		Token:   token,
		Family:  tokenverify.FamilyPASETO,
		Version: "v4",
		Purpose: "local",
		Key:     key,
	})
	requireVerified(t, result, err)
}

// TestVerifyPasetoUnusableTimeClaim checks that a non-timestamp exp on an
// authenticated token is a claim failure.
func TestVerifyPasetoUnusableTimeClaim(t *testing.T) {
	key := pasetoLocalKey(t)
	token := mintPasetoLocal(t, "v4", key, `{"email":"user@example.com","exp":"tomorrow"}`)

	_, err := tokenverify.Verify(tokenverify.Request{
		Token:          token,
		Family:         tokenverify.FamilyPASETO,
		Version:        "v4",
		Purpose:        "local",
		Key:            key,
		ValidateClaims: true,
	})
	assertKind(t, err, tokenverify.KindClaimUnusable)
}

// TestVerifyPasetoMalformedToken checks structural failures.
func TestVerifyPasetoMalformedToken(t *testing.T) {
	key := pasetoLocalKey(t)
	cases := map[string]string{
		"not a token":     "hello",
		"two segments":    "v4.local",
		"wrong family":    "eyJhbGciOiJIUzI1NiJ9.e30.c2ln",
		"garbage payload": "v4.local.!!!!",
	}
	for name, token := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := tokenverify.Verify(tokenverify.Request{
				Token:   token,
				Family:  tokenverify.FamilyPASETO,
				Version: "v4",
				Purpose: "local",
				Key:     key,
			})
			// go-paseto reports a structural failure as a flat TokenError, which
			// this service classifies as an authentication failure: nothing about
			// the token could be verified. What matters is that it is never a
			// claim error, which would imply the token was trusted.
			assertKind(t, err, tokenverify.KindSignature)
		})
	}
}

// TestVerifyPasetoUnsupportedVersion checks the unsupported-algorithm kind.
func TestVerifyPasetoUnsupportedVersion(t *testing.T) {
	_, err := tokenverify.Verify(tokenverify.Request{
		Token:   "v9.local.abc",
		Family:  tokenverify.FamilyPASETO,
		Version: "v9",
		Purpose: "local",
		Key:     pasetoLocalKey(t),
	})
	assertKind(t, err, tokenverify.KindUnsupportedAlgorithm)
}

// TestVerifyPasetoUnsupportedPurpose checks the unsupported-algorithm kind for a
// bad purpose.
func TestVerifyPasetoUnsupportedPurpose(t *testing.T) {
	_, err := tokenverify.Verify(tokenverify.Request{
		Token:   "v4.public.abc",
		Family:  tokenverify.FamilyPASETO,
		Version: "v4",
		Purpose: "secret",
		Key:     pasetoLocalKey(t),
	})
	assertKind(t, err, tokenverify.KindUnsupportedAlgorithm)
}

// TestVerifyPasetoFooterReturned checks that an authenticated footer is reported
// alongside the claims.
func TestVerifyPasetoFooterReturned(t *testing.T) {
	keyHex := pasetoLocalKey(t)
	keyBytes, err := hex.DecodeString(keyHex)
	if err != nil {
		t.Fatalf("Failed to decode key: %v", err)
	}
	key, err := gopaseto.V4SymmetricKeyFromBytes(keyBytes)
	if err != nil {
		t.Fatalf("Failed to build key: %v", err)
	}

	raw := gopaseto.NewToken()
	if err := raw.Set("email", "user@example.com"); err != nil {
		t.Fatalf("Failed to set claim: %v", err)
	}
	raw.SetFooter([]byte(`{"kid":"key-1"}`))
	token := raw.V4Encrypt(key, nil)

	result, err := tokenverify.Verify(tokenverify.Request{
		Token:   token,
		Family:  tokenverify.FamilyPASETO,
		Version: "v4",
		Purpose: "local",
		Key:     keyHex,
	})
	requireVerified(t, result, err)
	if string(result.Footer) != `{"kid":"key-1"}` {
		t.Errorf("Expected the footer to be returned, got: %q", result.Footer)
	}
}

// TestVerifyPasetoPublicKeyRawBytes checks that the 49-byte compressed form and
// the 32-byte Ed25519 form are accepted as raw key material, since that is what
// PASETO tooling often exports.
func TestVerifyPasetoPublicKeyRawBytes(t *testing.T) {
	edPrivate, edPublic := ed25519KeyPair(t)
	token := mintPasetoPublic(t, "v4", edPrivate, `{"email":"user@example.com"}`)

	// A raw Ed25519 public key is not valid UTF-8 in general, so it travels as
	// its byte string; json would escape it, but the service's Request.Key is a
	// string, so the exact bytes are what matter.
	_, err := tokenverify.Verify(tokenverify.Request{
		Token:   token,
		Family:  tokenverify.FamilyPASETO,
		Version: "v4",
		Purpose: "public",
		Key:     string(edPublic),
	})
	requireNoError(t, err)
}

// TestVerifyPasetoV3RawCompressedKey checks the 49-byte compressed P-384 form.
func TestVerifyPasetoV3RawCompressedKey(t *testing.T) {
	p384Private, p384Public := ecdsaKeyPair(t, ellipticP384())
	token := mintPasetoPublic(t, "v3", p384Private, `{"email":"user@example.com"}`)

	compressed := ellipticMarshalCompressed(p384Public)
	_, err := tokenverify.Verify(tokenverify.Request{
		Token:   token,
		Family:  tokenverify.FamilyPASETO,
		Version: "v3",
		Purpose: "public",
		Key:     string(compressed),
	})
	requireNoError(t, err)
}

// TestVerifyPasetoPrivateKeyForVerification checks that a private key file is
// accepted for public-token verification, matching the decode commands.
func TestVerifyPasetoPrivateKeyForVerification(t *testing.T) {
	edPrivate, _ := ed25519KeyPair(t)
	token := mintPasetoPublic(t, "v4", edPrivate, `{"email":"user@example.com"}`)

	_, err := tokenverify.Verify(tokenverify.Request{
		Token:   token,
		Family:  tokenverify.FamilyPASETO,
		Version: "v4",
		Purpose: "public",
		Key:     pemPrivateKey(t, edPrivate),
	})
	requireNoError(t, err)
}

// Compile-time guard that the key types used above are the ones the helper
// helpers return.
var (
	_ ed25519.PrivateKey = nil
	_ *ecdsa.PrivateKey  = nil
)
