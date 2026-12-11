package verifyapi_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sgaunet/jwt-cli/internal/verifyapi"
)

// post sends body to the handler at path and returns the response.
func post(t *testing.T, server *httptest.Server, path, body string) *http.Response {
	t.Helper()
	resp, err := server.Client().Post(server.URL+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("Failed to POST: %v", err)
	}
	return resp
}

// decodeBody reads and decodes a JSON response body into a generic map.
func decodeBody(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("Failed to read body: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Response is not JSON (%q): %v", data, err)
	}
	return decoded
}

// errorCode extracts the stable code from a failure envelope.
func errorCode(t *testing.T, body map[string]any) string {
	t.Helper()
	if success, ok := body["success"].(bool); !ok || success {
		t.Fatalf("Expected a failure envelope, got: %v", body)
	}
	detail, ok := body["error"].(map[string]any)
	if !ok {
		t.Fatalf("Expected an error object, got: %v", body)
	}
	code, ok := detail["code"].(string)
	if !ok || code == "" {
		t.Fatalf("Expected a non-empty error code, got: %v", detail)
	}
	if _, ok := detail["message"].(string); !ok {
		t.Fatalf("Expected an error message, got: %v", detail)
	}
	return code
}

// TestVerifyEndpointAcceptsValidJWT walks the documented wire format for a JWT.
func TestVerifyEndpointAcceptsValidJWT(t *testing.T) {
	server := newTestServer(t)

	secret := strings.Repeat("k", 32)
	token := signHS256(t, secret, `{"sub":"user-1","email":"user@example.com"}`)

	body := fmt.Sprintf(`{"token":%q,"family":"jwt","algorithm":"hs256","key":%q}`, token, secret)
	resp := post(t, server, "/verify", body)
	decoded := decodeBody(t, resp)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Expected 200, got %d: %v", resp.StatusCode, decoded)
	}
	if success, _ := decoded["success"].(bool); !success {
		t.Fatalf("Expected success, got: %v", decoded)
	}
	claims, ok := decoded["claims"].(map[string]any)
	if !ok {
		t.Fatalf("Expected claims object, got: %v", decoded)
	}
	if claims["sub"] != "user-1" {
		t.Errorf("Expected sub claim, got: %v", claims)
	}
}

// TestValidateAliasPath checks that /validate is accepted as an alias.
func TestValidateAliasPath(t *testing.T) {
	server := newTestServer(t)

	secret := strings.Repeat("k", 32)
	token := signHS256(t, secret, `{"email":"user@example.com"}`)
	body := fmt.Sprintf(`{"token":%q,"algorithm":"hs256","key":%q}`, token, secret)

	resp := post(t, server, "/validate", body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Expected 200 from /validate, got %d", resp.StatusCode)
	}
	_ = resp.Body.Close()
}

// TestVerifyEndpointInfersFamily checks that omitting "family" works: an
// algorithm means JWT, a version and purpose mean PASETO.
func TestVerifyEndpointInfersFamily(t *testing.T) {
	server := newTestServer(t)

	secret := strings.Repeat("k", 32)
	token := signHS256(t, secret, `{"email":"user@example.com"}`)
	body := fmt.Sprintf(`{"token":%q,"algorithm":"hs256","key":%q}`, token, secret)

	resp := post(t, server, "/verify", body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Expected 200 with inferred family, got %d", resp.StatusCode)
	}
	_ = resp.Body.Close()
}

// TestVerifyEndpointErrorCodes walks each failure path and asserts the exact
// code, so the wire contract cannot drift.
func TestVerifyEndpointErrorCodes(t *testing.T) {
	server := newTestServer(t)
	secret := strings.Repeat("k", 32)
	validToken := signHS256(t, secret, `{"email":"user@example.com"}`)

	cases := []struct {
		name       string
		body       string
		wantStatus int
		wantCode   string
	}{
		{
			name:       "empty body",
			body:       ``,
			wantStatus: http.StatusBadRequest,
			wantCode:   "invalid_request",
		},
		{
			name:       "not JSON",
			body:       `{`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "invalid_request",
		},
		{
			name:       "missing token",
			body:       fmt.Sprintf(`{"algorithm":"hs256","key":%q}`, secret),
			wantStatus: http.StatusBadRequest,
			wantCode:   "invalid_request",
		},
		{
			name:       "ambiguous family",
			body:       fmt.Sprintf(`{"token":%q,"key":%q}`, validToken, secret),
			wantStatus: http.StatusBadRequest,
			wantCode:   "invalid_request",
		},
		{
			name:       "unknown family",
			body:       fmt.Sprintf(`{"token":%q,"family":"opaque","key":%q}`, validToken, secret),
			wantStatus: http.StatusBadRequest,
			wantCode:   "invalid_request",
		},
		{
			name:       "unsupported algorithm",
			body:       fmt.Sprintf(`{"token":%q,"algorithm":"none","key":%q}`, validToken, secret),
			wantStatus: http.StatusBadRequest,
			wantCode:   "unsupported_algorithm",
		},
		{
			name:       "unsupported paseto version",
			body:       fmt.Sprintf(`{"token":%q,"version":"v9","purpose":"local","key":%q}`, validToken, secret),
			wantStatus: http.StatusBadRequest,
			wantCode:   "unsupported_algorithm",
		},
		{
			name:       "unusable key",
			body:       fmt.Sprintf(`{"token":%q,"algorithm":"rs256","key":"not a key"}`, validToken),
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   "key_unusable",
		},
		{
			name:       "wrong secret",
			body:       fmt.Sprintf(`{"token":%q,"algorithm":"hs256","key":%q}`, validToken, strings.Repeat("x", 32)),
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   "signature_invalid",
		},
		{
			name:       "malformed token",
			body:       fmt.Sprintf(`{"token":"hello","algorithm":"hs256","key":%q}`, secret),
			wantStatus: http.StatusBadRequest,
			wantCode:   "token_malformed",
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			resp := post(t, server, "/verify", tt.body)
			body := decodeBody(t, resp)

			if resp.StatusCode != tt.wantStatus {
				t.Errorf("Expected status %d, got %d: %v", tt.wantStatus, resp.StatusCode, body)
			}
			if got := errorCode(t, body); got != tt.wantCode {
				t.Errorf("Expected code %q, got %q", tt.wantCode, got)
			}
		})
	}
}

// TestVerifyEndpointClaimErrorCodes checks the claim-error codes, which are only
// produced for a token whose signature verified.
func TestVerifyEndpointClaimErrorCodes(t *testing.T) {
	server := newTestServer(t)
	secret := strings.Repeat("k", 32)

	cases := []struct {
		name     string
		claims   string
		wantCode string
	}{
		{
			name:     "expired",
			claims:   fmt.Sprintf(`{"email":"user@example.com","exp":%d}`, pastUnix()),
			wantCode: "claim_expired",
		},
		{
			name:     "not yet valid",
			claims:   fmt.Sprintf(`{"email":"user@example.com","nbf":%d}`, futureUnix()),
			wantCode: "claim_not_yet_valid",
		},
		{
			name:     "issued in the future",
			claims:   fmt.Sprintf(`{"email":"user@example.com","iat":%d}`, futureUnix()),
			wantCode: "claim_unusable",
		},
		{
			name:     "unusable time claim",
			claims:   `{"email":"user@example.com","exp":"yesterday"}`,
			wantCode: "claim_unusable",
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			token := signHS256(t, secret, tt.claims)
			body := fmt.Sprintf(
				`{"token":%q,"algorithm":"hs256","key":%q,"validate_claims":true}`,
				token, secret)
			resp := post(t, server, "/verify", body)
			decoded := decodeBody(t, resp)

			if resp.StatusCode != http.StatusUnprocessableEntity {
				t.Errorf("Expected 422, got %d: %v", resp.StatusCode, decoded)
			}
			if got := errorCode(t, decoded); got != tt.wantCode {
				t.Errorf("Expected code %q, got %q", tt.wantCode, got)
			}
		})
	}
}

// TestVerifyEndpointNegativeToleranceRejected checks that a negative tolerance is
// refused as an invalid request rather than narrowing the window.
func TestVerifyEndpointNegativeToleranceRejected(t *testing.T) {
	server := newTestServer(t)
	secret := strings.Repeat("k", 32)
	token := signHS256(t, secret, `{"email":"user@example.com"}`)

	body := fmt.Sprintf(
		`{"token":%q,"algorithm":"hs256","key":%q,"validate_claims":true,"clock_tolerance_seconds":-30}`,
		token, secret)
	resp := post(t, server, "/verify", body)
	decoded := decodeBody(t, resp)

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("Expected 400 for a negative tolerance, got %d: %v", resp.StatusCode, decoded)
	}
	if got := errorCode(t, decoded); got != "invalid_request" {
		t.Errorf("Expected invalid_request, got %q", got)
	}
}

// TestVerifyEndpointToleranceWidensWindow checks a positive tolerance is honoured.
func TestVerifyEndpointToleranceWidensWindow(t *testing.T) {
	server := newTestServer(t)
	secret := strings.Repeat("k", 32)
	token := signHS256(t, secret, fmt.Sprintf(`{"email":"user@example.com","exp":%d}`, pastUnix()))

	// The token expired an hour ago; two hours of tolerance clears it with
	// margin, so the assertion is about the window widening and not about
	// landing on its exact boundary.
	body := fmt.Sprintf(
		`{"token":%q,"algorithm":"hs256","key":%q,"validate_claims":true,"clock_tolerance_seconds":7200}`,
		token, secret)
	resp := post(t, server, "/verify", body)
	if resp.StatusCode != http.StatusOK {
		decoded := decodeBody(t, resp)
		t.Fatalf("Expected the tolerance to accept the token, got %d: %v", resp.StatusCode, decoded)
	}
	_ = resp.Body.Close()
}

// TestVerifyEndpointMethodNotAllowed checks the method guard.
func TestVerifyEndpointMethodNotAllowed(t *testing.T) {
	server := newTestServer(t)

	resp, err := server.Client().Get(server.URL + "/verify")
	if err != nil {
		t.Fatalf("Failed to GET: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("Expected 405, got %d", resp.StatusCode)
	}
	if allow := resp.Header.Get("Allow"); allow != http.MethodPost {
		t.Errorf("Expected Allow: POST, got %q", allow)
	}
}

// TestVerifyEndpointOversizedBody checks the body bound.
func TestVerifyEndpointOversizedBody(t *testing.T) {
	server := newTestServer(t)

	huge := `{"token":"` + strings.Repeat("a", verifyapi.DefaultMaxBodyBytes+1024) + `"}`
	resp := post(t, server, "/verify", huge)
	decoded := decodeBody(t, resp)

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("Expected 400 for an oversized body, got %d", resp.StatusCode)
	}
	if got := errorCode(t, decoded); got != "invalid_request" {
		t.Errorf("Expected invalid_request, got %q", got)
	}
	if !strings.Contains(decoded["error"].(map[string]any)["message"].(string), "limit") {
		t.Errorf("Expected the message to name the limit, got: %v", decoded)
	}
}

// TestVerifyEndpointRejectsUnknownFields checks that a misspelled field is
// reported instead of being silently ignored, so a caller cannot believe
// validation was requested when it was not.
func TestVerifyEndpointRejectsUnknownFields(t *testing.T) {
	server := newTestServer(t)
	secret := strings.Repeat("k", 32)
	token := signHS256(t, secret, `{"email":"user@example.com"}`)

	body := fmt.Sprintf(`{"token":%q,"algorithm":"hs256","key":%q,"validate_claim":true}`, token, secret)
	resp := post(t, server, "/verify", body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("Expected 400 for an unknown field, got %d", resp.StatusCode)
	}
	_ = resp.Body.Close()
}

// TestVerifyEndpointRejectsTrailingJSON checks that a second JSON value is
// refused.
func TestVerifyEndpointRejectsTrailingJSON(t *testing.T) {
	server := newTestServer(t)
	secret := strings.Repeat("k", 32)
	token := signHS256(t, secret, `{"email":"user@example.com"}`)

	body := fmt.Sprintf(`{"token":%q,"algorithm":"hs256","key":%q} {"extra":true}`, token, secret)
	resp := post(t, server, "/verify", body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("Expected 400 for trailing JSON, got %d", resp.StatusCode)
	}
	_ = resp.Body.Close()
}

// TestVerifyEndpointRejectsMixedFamilyFields checks that JWT fields cannot be
// smuggled into a PASETO verification and vice versa.
func TestVerifyEndpointRejectsMixedFamilyFields(t *testing.T) {
	server := newTestServer(t)
	secret := strings.Repeat("k", 32)
	token := signHS256(t, secret, `{"email":"user@example.com"}`)

	bodies := []string{
		fmt.Sprintf(`{"token":%q,"family":"jwt","version":"v4","purpose":"local","key":%q}`, token, secret),
		fmt.Sprintf(`{"token":%q,"family":"paseto","algorithm":"hs256","key":%q}`, token, secret),
	}
	for _, body := range bodies {
		resp := post(t, server, "/verify", body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("Expected 400 for mixed family fields, got %d", resp.StatusCode)
		}
		_ = resp.Body.Close()
	}
}

// TestVerifyEndpointKeyEncodings checks the hex and base64 key encodings against
// the same token.
func TestVerifyEndpointKeyEncodings(t *testing.T) {
	server := newTestServer(t)

	// A raw secret whose bytes round-trip through hex and base64.
	secret := "0123456789abcdef0123456789abcdef"
	token := signHS256(t, secret, `{"email":"user@example.com"}`)

	cases := map[string]string{
		"hex": fmt.Sprintf(`{"token":%q,"algorithm":"hs256","key":%q,"key_encoding":"hex"}`,
			token, hexEncode(secret)),
		"base64": fmt.Sprintf(`{"token":%q,"algorithm":"hs256","key":%q,"key_encoding":"base64"}`,
			token, base64Encode(secret)),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			resp := post(t, server, "/verify", body)
			if resp.StatusCode != http.StatusOK {
				decoded := decodeBody(t, resp)
				t.Fatalf("Expected 200 with %s key encoding, got %d: %v", name, resp.StatusCode, decoded)
			}
			_ = resp.Body.Close()
		})
	}
}

// TestVerifyEndpointHealth checks the liveness probe.
func TestVerifyEndpointHealth(t *testing.T) {
	server := newTestServer(t)

	resp, err := server.Client().Get(server.URL + "/healthz")
	if err != nil {
		t.Fatalf("Failed to GET /healthz: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("Expected 200 from /healthz, got %d", resp.StatusCode)
	}
}

// TestVerifyEndpointContentType checks that every response is JSON.
func TestVerifyEndpointContentType(t *testing.T) {
	server := newTestServer(t)

	resp := post(t, server, "/verify", `{}`)
	defer func() { _ = resp.Body.Close() }()

	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Expected application/json, got %q", ct)
	}
}

// TestVerifyEndpointDoesNotEchoSecrets checks that neither the key nor the token
// appears in a rejection, so a log of the response cannot leak credentials.
func TestVerifyEndpointDoesNotEchoSecrets(t *testing.T) {
	server := newTestServer(t)

	secret := strings.Repeat("s", 32)
	token := signHS256(t, secret, `{"email":"user@example.com"}`)

	resp := post(t, server, "/verify", fmt.Sprintf(
		`{"token":%q,"algorithm":"hs256","key":%q}`, token, strings.Repeat("w", 32)))
	body := decodeBody(t, resp)

	message := body["error"].(map[string]any)["message"].(string)
	if strings.Contains(message, token) {
		t.Errorf("The rejection echoed the token: %q", message)
	}
	if strings.Contains(message, strings.Repeat("w", 32)) {
		t.Errorf("The rejection echoed the key: %q", message)
	}
}

// TestVerifyEndpointConcurrentRequests drives the handler with many simultaneous
// requests over real HTTP, which is the shape the concurrency requirement is
// stated in.
func TestVerifyEndpointConcurrentRequests(t *testing.T) {
	server := newTestServer(t)
	secret := strings.Repeat("k", 32)
	token := signHS256(t, secret, `{"email":"user@example.com"}`)
	body := fmt.Sprintf(`{"token":%q,"algorithm":"hs256","key":%q}`, token, secret)

	const workers = 200
	type outcome struct {
		status int
		err    error
	}
	results := make(chan outcome, workers)

	for i := 0; i < workers; i++ {
		go func() {
			resp, err := server.Client().Post(server.URL+"/verify", "application/json", bytes.NewBufferString(body))
			if err != nil {
				results <- outcome{err: err}
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			results <- outcome{status: resp.StatusCode}
		}()
	}

	for i := 0; i < workers; i++ {
		res := <-results
		if res.err != nil {
			t.Errorf("Request failed: %v", res.err)
			continue
		}
		if res.status != http.StatusOK {
			t.Errorf("Expected 200, got %d", res.status)
		}
	}
}
