package tokenverify_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/sgaunet/jwt-cli/pkg/tokenverify"
)

// verifyBothFamilies verifies the same timed claims through the JWT and PASETO
// paths, returning each result.
//
// The two tokens carry the same claims but are minted independently, so any
// divergence in the outcome comes from the verification paths and not from the
// fixtures. The comparison is what pins the "JWT and PASETO time boundaries must
// agree" requirement: it is asserted on outcomes, not on implementations.
func verifyBothFamilies(t *testing.T, claims string, validate bool, skew time.Duration) (jwtErr, pasetoErr error) {
	t.Helper()

	jwtToken := signJWT(t, jwt.SigningMethodHS256, []byte(hs256Secret), claims)
	_, jwtErr = tokenverify.Verify(tokenverify.Request{
		Token:          jwtToken,
		Family:         tokenverify.FamilyJWT,
		Algorithm:      "hs256",
		Key:            hs256Secret,
		ValidateClaims: validate,
		ClockSkew:      skew,
	})

	pasetoKey := pasetoLocalKey(t)
	pasetoToken := mintPasetoLocal(t, "v4", pasetoKey, claims)
	_, pasetoErr = tokenverify.Verify(tokenverify.Request{
		Token:          pasetoToken,
		Family:         tokenverify.FamilyPASETO,
		Version:        "v4",
		Purpose:        "local",
		Key:            pasetoKey,
		ValidateClaims: validate,
		ClockSkew:      skew,
	})
	return jwtErr, pasetoErr
}

// TestTimeBoundariesAgreeAcrossFamilies checks that every timing scenario yields
// the same outcome kind on both paths.
func TestTimeBoundariesAgreeAcrossFamilies(t *testing.T) {
	now := time.Now()

	cases := []struct {
		name     string
		claims   string
		skew     time.Duration
		wantKind tokenverify.Kind
	}{
		{
			name:     "expired",
			claims:   fmt.Sprintf(`{"email":"user@example.com","exp":%d}`, now.Add(-time.Minute).Unix()),
			wantKind: tokenverify.KindExpired,
		},
		{
			name:     "not yet valid",
			claims:   fmt.Sprintf(`{"email":"user@example.com","nbf":%d}`, now.Add(time.Hour).Unix()),
			wantKind: tokenverify.KindNotYetValid,
		},
		{
			name: "expired inside the tolerance",
			claims: fmt.Sprintf(`{"email":"user@example.com","exp":%d}`,
				now.Add(-time.Minute).Unix()),
			skew:     5 * time.Minute,
			wantKind: "", // both accept
		},
		{
			name: "not yet valid inside the tolerance",
			claims: fmt.Sprintf(`{"email":"user@example.com","nbf":%d}`,
				now.Add(time.Minute).Unix()),
			skew:     5 * time.Minute,
			wantKind: "", // both accept
		},
		{
			name: "expired outside the tolerance",
			claims: fmt.Sprintf(`{"email":"user@example.com","exp":%d}`,
				now.Add(-time.Hour).Unix()),
			skew:     time.Minute,
			wantKind: tokenverify.KindExpired,
		},
		{
			name: "both bounds given, nbf wins when it is in the future",
			claims: fmt.Sprintf(`{"email":"user@example.com","nbf":%d,"exp":%d}`,
				now.Add(time.Hour).Unix(), now.Add(2*time.Hour).Unix()),
			wantKind: tokenverify.KindNotYetValid,
		},
		{
			name: "both bounds given and satisfied",
			claims: fmt.Sprintf(`{"email":"user@example.com","nbf":%d,"exp":%d}`,
				now.Add(-time.Hour).Unix(), now.Add(time.Hour).Unix()),
			wantKind: "",
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			jwtErr, pasetoErr := verifyBothFamilies(t, tt.claims, true, tt.skew)

			if tt.wantKind == "" {
				requireNoError(t, jwtErr)
				requireNoError(t, pasetoErr)
				return
			}
			assertKind(t, jwtErr, tt.wantKind)
			assertKind(t, pasetoErr, tt.wantKind)
		})
	}
}

// TestIssuedAtDivergesDeliberately pins the one acknowledged difference: a
// future-dated iat is rejected by the JWT path and ignored by the PASETO path.
func TestIssuedAtDivergesDeliberately(t *testing.T) {
	claims := fmt.Sprintf(`{"email":"user@example.com","iat":%d}`, time.Now().Add(time.Hour).Unix())

	jwtErr, pasetoErr := verifyBothFamilies(t, claims, true, 0)
	assertKind(t, jwtErr, tokenverify.KindClaimUnusable)
	requireNoError(t, pasetoErr)
}

// TestNegativeSkewRejectedByBothFamilies checks the negative-tolerance rule is
// enforced before either family's verification runs.
func TestNegativeSkewRejectedByBothFamilies(t *testing.T) {
	claims := `{"email":"user@example.com"}`

	jwtErr, pasetoErr := verifyBothFamilies(t, claims, true, -time.Minute)
	assertKind(t, jwtErr, tokenverify.KindInvalidRequest)
	assertKind(t, pasetoErr, tokenverify.KindInvalidRequest)
}

// TestClaimErrorsAreNeverReportedForUnverifiedTokens is the acceptance-critical
// property: a claim error may only be reported once the signature or
// authentication tag has verified. A token with a wrong signature and an expired
// exp must report a signature failure, not an expiry.
func TestClaimErrorsAreNeverReportedForUnverifiedTokens(t *testing.T) {
	claims := fmt.Sprintf(`{"email":"user@example.com","exp":%d}`, time.Now().Add(-time.Hour).Unix())

	t.Run("JWT", func(t *testing.T) {
		rsaPrivate, _ := rsaKeyPair(t)
		_, otherPublic := rsaKeyPair(t)
		token := signJWT(t, jwt.SigningMethodRS256, rsaPrivate, claims)

		_, err := tokenverify.Verify(tokenverify.Request{
			Token:          token,
			Family:         tokenverify.FamilyJWT,
			Algorithm:      "rs256",
			Key:            pemPublicKey(t, otherPublic),
			ValidateClaims: true,
		})
		assertKind(t, err, tokenverify.KindSignature)
	})

	t.Run("PASETO local", func(t *testing.T) {
		key := pasetoLocalKey(t)
		token := mintPasetoLocal(t, "v4", key, claims)

		_, err := tokenverify.Verify(tokenverify.Request{
			Token:          token,
			Family:         tokenverify.FamilyPASETO,
			Version:        "v4",
			Purpose:        "local",
			Key:            pasetoLocalKey(t),
			ValidateClaims: true,
		})
		assertKind(t, err, tokenverify.KindSignature)
	})

	t.Run("PASETO public", func(t *testing.T) {
		edPrivate, _ := ed25519KeyPair(t)
		_, otherPublic := ed25519KeyPair(t)
		token := mintPasetoPublic(t, "v4", edPrivate, claims)

		_, err := tokenverify.Verify(tokenverify.Request{
			Token:          token,
			Family:         tokenverify.FamilyPASETO,
			Version:        "v4",
			Purpose:        "public",
			Key:            string(otherPublic),
			ValidateClaims: true,
		})
		assertKind(t, err, tokenverify.KindSignature)
	})
}

// TestTamperedTokenIsSignatureError checks that flipping a byte of a verified
// token is reported as a signature failure rather than a claim failure.
func TestTamperedTokenIsSignatureError(t *testing.T) {
	claims := `{"email":"user@example.com"}`

	t.Run("JWT", func(t *testing.T) {
		token := signJWT(t, jwt.SigningMethodHS256, []byte(hs256Secret), claims)
		tampered := tamperSignature(t, token)

		_, err := tokenverify.Verify(tokenverify.Request{
			Token:     tampered,
			Family:    tokenverify.FamilyJWT,
			Algorithm: "hs256",
			Key:       hs256Secret,
		})
		assertKind(t, err, tokenverify.KindSignature)
	})

	t.Run("PASETO", func(t *testing.T) {
		key := pasetoLocalKey(t)
		token := mintPasetoLocal(t, "v4", key, claims)
		tampered := tamperLastByte(token)

		_, err := tokenverify.Verify(tokenverify.Request{
			Token:   tampered,
			Family:  tokenverify.FamilyPASETO,
			Version: "v4",
			Purpose: "local",
			Key:     key,
		})
		assertKind(t, err, tokenverify.KindSignature)
	})
}

// TestZeroTimeClaimAgreesAcrossFamilies checks that an exp of 0 means the epoch -
// hence expired - on both paths, rather than "no expiry" on one and "1970" on the
// other. A caller submitting the same claims to either family must get the same
// verdict.
func TestZeroTimeClaimAgreesAcrossFamilies(t *testing.T) {
	claims := `{"email":"user@example.com","exp":0}`

	jwtErr, pasetoErr := verifyBothFamilies(t, claims, true, 0)
	assertKind(t, jwtErr, tokenverify.KindExpired)
	assertKind(t, pasetoErr, tokenverify.KindExpired)
}

// TestAbsentTimeClaimsAreNotEnforced is the counterpart: a token carrying no time
// claims verifies on both paths.
func TestAbsentTimeClaimsAreNotEnforced(t *testing.T) {
	claims := `{"email":"user@example.com"}`

	jwtErr, pasetoErr := verifyBothFamilies(t, claims, true, 0)
	requireNoError(t, jwtErr)
	requireNoError(t, pasetoErr)
}
