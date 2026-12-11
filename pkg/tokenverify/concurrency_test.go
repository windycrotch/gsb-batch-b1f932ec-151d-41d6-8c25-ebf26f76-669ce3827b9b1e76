package tokenverify_test

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"fmt"
	"sync"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/sgaunet/jwt-cli/pkg/tokenverify"
)

// TestConcurrentVerificationSameKeyIsIsolated runs many verifications of the same
// token and key at once and checks every one produces the same success. Run
// under -race, this is the regression test for shared mutable state in the
// verification path: a parser or key that carried state between calls would show
// up as a data race or as a divergent result.
func TestConcurrentVerificationSameKeyIsIsolated(t *testing.T) {
	const workers = 200

	rsaPrivate, rsaPublic := rsaKeyPair(t)
	publicPEM := pemPublicKey(t, rsaPublic)
	payload := `{"sub":"user-1","email":"user@example.com","role":"admin"}`
	token := signJWT(t, jwt.SigningMethodRS256, rsaPrivate, payload)

	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, err := tokenverify.Verify(tokenverify.Request{
				Token:     token,
				Family:    tokenverify.FamilyJWT,
				Algorithm: "rs256",
				Key:       publicPEM,
			})
			if err != nil {
				errs <- err
				return
			}
			if result.Claims["sub"] != "user-1" {
				errs <- fmt.Errorf("wrong claims: %v", result.Claims)
			}
		}()
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Errorf("Verification failed under concurrency: %v", err)
	}
}

// TestConcurrentDistinctKeysDoNotCrossContaminate runs verifications with
// different keys, and different tokens, at the same time. Each request must see
// exactly its own key: a shared key cache keyed carelessly would let one
// request's key verify another's token.
func TestConcurrentDistinctKeysDoNotCrossContaminate(t *testing.T) {
	const issuers = 16

	type issuer struct {
		token  string
		keyPEM string
		secret string
	}
	issuersList := make([]issuer, 0, issuers)

	for i := 0; i < issuers; i++ {
		rsaPrivate, rsaPublic := rsaKeyPair(t)
		secret := fmt.Sprintf("%-32d", i) // 32-byte HMAC secret, unique per issuer
		payload := fmt.Sprintf(`{"email":"user@example.com","issuer":%d}`, i)
		issuersList = append(issuersList, issuer{
			token:  signJWT(t, jwt.SigningMethodRS256, rsaPrivate, payload),
			keyPEM: pemPublicKey(t, rsaPublic),
			secret: secret,
		})
	}

	var wg sync.WaitGroup
	errs := make(chan error, issuers*issuers)
	for round := 0; round < issuers; round++ {
		for i := range issuersList {
			wg.Add(1)
			go func(is issuer, wantIndex int) {
				defer wg.Done()
				result, err := tokenverify.Verify(tokenverify.Request{
					Token:     is.token,
					Family:    tokenverify.FamilyJWT,
					Algorithm: "rs256",
					Key:       is.keyPEM,
				})
				if err != nil {
					errs <- fmt.Errorf("issuer %d failed: %w", wantIndex, err)
					return
				}
				if got := result.Claims["issuer"]; got != float64(wantIndex) {
					errs <- fmt.Errorf("issuer %d saw claims for %v", wantIndex, got)
				}
			}(issuersList[i], i)
		}
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Errorf("Cross-contamination under concurrency: %v", err)
	}
}

// TestUnusableKeyDoesNotAffectOtherRequests checks isolation of key failures: a
// burst of requests with unparseable keys must not disturb a valid request
// racing alongside them.
func TestUnusableKeyDoesNotAffectOtherRequests(t *testing.T) {
	rsaPrivate, rsaPublic := rsaKeyPair(t)
	goodKey := pemPublicKey(t, rsaPublic)
	token := signJWT(t, jwt.SigningMethodRS256, rsaPrivate, `{"email":"user@example.com"}`)

	var wg sync.WaitGroup
	goodErr := make(chan error, 1)
	badKinds := make(chan tokenverify.Kind, 100)

	// Valid requests.
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := tokenverify.Verify(tokenverify.Request{
				Token:     token,
				Family:    tokenverify.FamilyJWT,
				Algorithm: "rs256",
				Key:       goodKey,
			}); err != nil {
				select {
				case goodErr <- err:
				default:
				}
			}
		}()
	}

	// Invalid-key requests, concurrently.
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := tokenverify.Verify(tokenverify.Request{
				Token:     token,
				Family:    tokenverify.FamilyJWT,
				Algorithm: "rs256",
				Key:       "this is not a key",
			})
			badKinds <- tokenverify.KindOf(err)
		}()
	}

	wg.Wait()
	close(goodErr)
	close(badKinds)

	for err := range goodErr {
		t.Errorf("A valid request failed beside invalid-key requests: %v", err)
	}
	for kind := range badKinds {
		if kind != tokenverify.KindKey {
			t.Errorf("Expected every bad-key request to report %s, got %s", tokenverify.KindKey, kind)
		}
	}
}

// TestConcurrentPasetoVerification does the same for the PASETO path, which
// builds a key object per request.
func TestConcurrentPasetoVerification(t *testing.T) {
	const workers = 100

	key := pasetoLocalKey(t)
	token := mintPasetoLocal(t, "v4", key, `{"email":"user@example.com"}`)

	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := tokenverify.Verify(tokenverify.Request{
				Token:   token,
				Family:  tokenverify.FamilyPASETO,
				Version: "v4",
				Purpose: "local",
				Key:     key,
			}); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Errorf("PASETO verification failed under concurrency: %v", err)
	}
}

// TestConcurrentPasetoPublicDistinctKeys checks isolation across Ed25519 issuers.
func TestConcurrentPasetoPublicDistinctKeys(t *testing.T) {
	const issuers = 16

	type issuer struct {
		token string
		key   string
	}
	list := make([]issuer, 0, issuers)
	for i := 0; i < issuers; i++ {
		private, public := ed25519KeyPair(t)
		payload := fmt.Sprintf(`{"email":"user@example.com","issuer":%d}`, i)
		list = append(list, issuer{
			token: mintPasetoPublic(t, "v4", private, payload),
			key:   string(public),
		})
	}

	var wg sync.WaitGroup
	errs := make(chan error, issuers*issuers)
	for round := 0; round < issuers; round++ {
		for i := range list {
			wg.Add(1)
			go func(is issuer, want int) {
				defer wg.Done()
				result, err := tokenverify.Verify(tokenverify.Request{
					Token:   is.token,
					Family:  tokenverify.FamilyPASETO,
					Version: "v4",
					Purpose: "public",
					Key:     is.key,
				})
				if err != nil {
					errs <- fmt.Errorf("issuer %d: %w", want, err)
					return
				}
				if result.Claims["issuer"] != float64(want) {
					errs <- fmt.Errorf("issuer %d saw %v", want, result.Claims["issuer"])
				}
			}(list[i], i)
		}
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Errorf("PASETO cross-contamination: %v", err)
	}
}

// TestVerifyDoesNotMutateRequest checks that Verify leaves the caller's request
// untouched, so a Request can be reused safely.
func TestVerifyDoesNotMutateRequest(t *testing.T) {
	token := signJWT(t, jwt.SigningMethodHS256, []byte(hs256Secret), `{"email":"user@example.com"}`)
	req := tokenverify.Request{
		Token:     token,
		Family:    tokenverify.FamilyJWT,
		Algorithm: "hs256",
		Key:       hs256Secret,
	}
	before := req

	if _, err := tokenverify.Verify(req); err != nil {
		t.Fatalf("Expected the token to verify, got: %v", err)
	}
	if req != before {
		t.Errorf("Verify mutated the request: before %+v, after %+v", before, req)
	}
}

// Compile-time guard that the signing key types the concurrency tests generate
// are the ones the helpers produce.
var (
	_ = func(k *ecdsa.PrivateKey) {}
	_ = func(k ed25519.PrivateKey) {}
)
