// Package verifyapi exposes token verification over HTTP.
//
// The service accepts a POST carrying a token, the algorithm or PASETO version
// and purpose that identify its family, the key material, and the time-claim
// options. It replies with the token's claims on success, or with a stable error
// envelope that classifies the failure.
//
// # Wire contract
//
// POST /verify (also accepted at /validate):
//
//	{
//	  "token": "eyJhbGci...",
//	  "family": "jwt",                  // optional; inferred from the fields below
//	  "algorithm": "hs256",             // JWT only
//	  "version": "v4",                  // PASETO only
//	  "purpose": "local",               // PASETO only
//	  "key": "correct horse battery...",// PEM, hex or base64 per key_encoding
//	  "key_encoding": "pem",            // optional: pem (default), hex, base64
//	  "validate_claims": true,          // optional, default false
//	  "clock_tolerance_seconds": 30     // optional, default 0; negative refused
//	}
//
// A token that verifies yields HTTP 200 with {"success":true,"claims":{...}}
// and, for a PASETO token carrying one, an additional "footer" field.
//
// A rejected token yields the matching 4xx status with:
//
//	{"success":false,"error":{"code":"signature_invalid","message":"..."}}
//
// The code is one of the tokenverify.Kind values and is the part callers should
// branch on; the message is for humans. A failure is only ever reported as a
// claim error after the token's signature or authentication tag has verified.
package verifyapi

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"time"

	"github.com/sgaunet/jwt-cli/pkg/tokenverify"
)

// DefaultMaxBodyBytes bounds a request body. Tokens and keys are kilobytes at
// most, so 1 MiB is generous while keeping a hostile request from forcing an
// unbounded allocation. It is also what keeps resident memory bounded when many
// requests arrive at once.
const DefaultMaxBodyBytes = 1 << 20

// payload is the JSON body a caller submits.
//
// clock_tolerance_seconds is a pointer so an omitted field can be told apart
// from an explicit 0, and so a negative value is caught before it is turned into
// a duration.
type payload struct {
	Token                 string   `json:"token"`
	Family                string   `json:"family"`
	Algorithm             string   `json:"algorithm"`
	Version               string   `json:"version"`
	Purpose               string   `json:"purpose"`
	Key                   string   `json:"key"`
	KeyEncoding           string   `json:"key_encoding"`
	ValidateClaims        bool     `json:"validate_claims"`
	ClockToleranceSeconds *float64 `json:"clock_tolerance_seconds"`
}

// successResponse is the body of a 200 reply.
type successResponse struct {
	Success bool           `json:"success"`
	Claims  map[string]any `json:"claims"`
	Footer  string         `json:"footer,omitempty"`
}

// errorResponse is the body of a rejected request.
type errorResponse struct {
	Success bool        `json:"success"`
	Error   errorDetail `json:"error"`
}

// errorDetail is the stable, parseable part of a rejection.
type errorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Handler serves token verification.
//
// It holds no mutable state: every request is verified from the values in its
// own body, so two requests sharing a key cannot affect each other and one
// request's unusable key cannot poison another's verification.
type Handler struct {
	// maxBodyBytes bounds the request body. Zero means DefaultMaxBodyBytes.
	maxBodyBytes int64
}

// NewHandler returns a Handler ready to be mounted on an http.ServeMux.
func NewHandler() *Handler {
	return &Handler{maxBodyBytes: DefaultMaxBodyBytes}
}

// Register mounts the handler on mux at the documented paths.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.Handle("/verify", h)
	mux.Handle("/validate", h)
	mux.HandleFunc("/healthz", healthHandler)
}

// healthHandler reports liveness. It performs no verification and touches no
// key material, so a probe cannot be slowed by a verification in flight.
func healthHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, string(tokenverify.KindInvalidRequest), "method not allowed")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `{"status":"ok"}`)
}

// ServeHTTP verifies the submitted token.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, string(tokenverify.KindInvalidRequest),
			"method not allowed; submit the token with POST")
		return
	}

	// A panic in a decoder must not take the whole service down, nor affect
	// requests on other connections. It is reported as an internal failure and
	// the connection is otherwise left intact.
	defer func() {
		if recovered := recover(); recovered != nil {
			writeError(w, http.StatusInternalServerError, "internal_error",
				"verification failed unexpectedly")
		}
	}()

	req, err := h.decodeRequest(w, r)
	if err != nil {
		writeKindError(w, err)
		return
	}

	result, err := tokenverify.Verify(*req)
	if err != nil {
		writeKindError(w, err)
		return
	}

	resp := successResponse{Success: true, Claims: result.Claims}
	if len(result.Footer) > 0 {
		resp.Footer = string(result.Footer)
	}
	writeJSON(w, http.StatusOK, resp)
}

// decodeRequest reads and validates the JSON body, producing a tokenverify
// Request. Body-level problems are returned as invalid-request errors.
func (h *Handler) decodeRequest(w http.ResponseWriter, r *http.Request) (*tokenverify.Request, error) {
	limit := h.maxBodyBytes
	if limit <= 0 {
		limit = DefaultMaxBodyBytes
	}

	body := http.MaxBytesReader(w, r.Body, limit)
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()

	var p payload
	if err := decoder.Decode(&p); err != nil {
		return nil, bodyError(err, limit)
	}
	// A second JSON value in the body means the caller sent something other than
	// one request; refuse it rather than silently using the first.
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, tokenverify.NewInvalidRequestError("request body must contain a single JSON object")
	}

	req, err := p.toRequest()
	if err != nil {
		return nil, err
	}
	// Validate here too, so a malformed request is rejected while decoding and
	// never reaches Verify's crypto path. Verify validates again as a public API
	// guarantee for callers that build a Request directly; the double call is a
	// few comparisons and keeps both entry points correct on their own.
	if err := req.Validate(); err != nil {
		return nil, err
	}
	return req, nil
}

// bodyError classifies a JSON decoding failure. An oversized body is reported as
// its own message so a caller can tell truncation from bad syntax.
func bodyError(err error, limit int64) error {
	var maxBytes *http.MaxBytesError
	switch {
	case errors.As(err, &maxBytes):
		return tokenverify.NewInvalidRequestError("request body exceeds the %d byte limit", limit)
	case errors.Is(err, io.EOF):
		return tokenverify.NewInvalidRequestError("request body is empty")
	default:
		return tokenverify.NewInvalidRequestError("request body is not valid JSON: %v", err)
	}
}

// toRequest converts the wire payload into a tokenverify.Request.
//
// The family may be omitted and is then inferred: an algorithm selects JWT,
// while a version or purpose selects PASETO. Naming a family explicitly is
// still checked against the fields supplied, so a request cannot smuggle JWT
// fields into a PASETO verification.
func (p *payload) toRequest() (*tokenverify.Request, error) {
	family, err := p.resolveFamily()
	if err != nil {
		return nil, err
	}

	req := &tokenverify.Request{
		Token:          p.Token,
		Family:         family,
		Algorithm:      normalizeAlgorithm(p.Algorithm),
		Version:        p.Version,
		Purpose:        p.Purpose,
		ValidateClaims: p.ValidateClaims,
	}

	key, err := decodeKey(p.Key, p.KeyEncoding)
	if err != nil {
		return nil, err
	}
	req.Key = key

	if p.ClockToleranceSeconds != nil {
		if *p.ClockToleranceSeconds < 0 {
			return nil, tokenverify.NewInvalidRequestError(
				"clock_tolerance_seconds must not be negative: got %v", *p.ClockToleranceSeconds)
		}
		skew, err := secondsToDuration(*p.ClockToleranceSeconds)
		if err != nil {
			return nil, err
		}
		req.ClockSkew = skew
	}

	if family == tokenverify.FamilyJWT && p.Version != "" && p.Purpose != "" {
		return nil, tokenverify.NewInvalidRequestError(
			"version and purpose belong to PASETO tokens, not JWT")
	}
	if family == tokenverify.FamilyPASETO && p.Algorithm != "" {
		return nil, tokenverify.NewInvalidRequestError(
			"algorithm belongs to JWT tokens, not PASETO")
	}
	return req, nil
}

// resolveFamily determines which verification path applies.
func (p *payload) resolveFamily() (tokenverify.Family, error) {
	switch p.Family {
	case string(tokenverify.FamilyJWT):
		return tokenverify.FamilyJWT, nil
	case string(tokenverify.FamilyPASETO):
		return tokenverify.FamilyPASETO, nil
	case "":
		return inferFamily(p)
	default:
		return "", tokenverify.NewInvalidRequestError(
			"unknown family %q; expected %q or %q", p.Family, tokenverify.FamilyJWT, tokenverify.FamilyPASETO)
	}
}

// inferFamily picks a family from the algorithm and version fields.
func inferFamily(p *payload) (tokenverify.Family, error) {
	switch {
	case p.Algorithm != "" && (p.Version != "" || p.Purpose != ""):
		return "", tokenverify.NewInvalidRequestError(
			"cannot infer token family: algorithm and version/purpose are both set")
	case p.Algorithm != "":
		return tokenverify.FamilyJWT, nil
	case p.Version != "" || p.Purpose != "":
		return tokenverify.FamilyPASETO, nil
	default:
		return "", tokenverify.NewInvalidRequestError(
			"token family is ambiguous: set family, or algorithm for JWT, or version and purpose for PASETO")
	}
}

// normalizeAlgorithm lower-cases a JWT algorithm name, so "HS256" and "hs256"
// name the same algorithm.
func normalizeAlgorithm(name string) string {
	upperToLower := make([]byte, len(name))
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		upperToLower[i] = c
	}
	return string(upperToLower)
}

// decodeKey turns the declared key encoding into the string tokenverify expects.
//
// Hex and base64 keys are decoded to their bytes and handed on as a string,
// which preserves the exact byte sequence; PEM and bare text are passed through
// unchanged. PASETO local keys are always hex - that is the form the CLI
// documents - so an explicit key_encoding of base64 is honoured there too.
func decodeKey(key, encoding string) (string, error) {
	switch encoding {
	case "", "text", "pem":
		return key, nil
	case "hex":
		decoded, err := decodeHexKey(key)
		if err != nil {
			return "", err
		}
		return decoded, nil
	case "base64":
		decoded, err := decodeBase64Key(key)
		if err != nil {
			return "", err
		}
		return decoded, nil
	default:
		return "", tokenverify.NewInvalidRequestError(
			"unknown key_encoding %q; expected pem, hex or base64", encoding)
	}
}

// writeKindError turns a verification failure into its HTTP status and envelope.
func writeKindError(w http.ResponseWriter, err error) {
	kind := tokenverify.KindOf(err)
	writeError(w, statusForKind(kind), string(kind), err.Error())
}

// statusForKind maps a failure kind onto an HTTP status.
//
// Every failure is a client-visible outcome: 400 when the request itself is
// malformed, 422 when it is well-formed but the token cannot be accepted. The
// machine-readable code, not the status, is the contract.
func statusForKind(kind tokenverify.Kind) int {
	switch kind {
	case tokenverify.KindInvalidRequest, tokenverify.KindMalformed, tokenverify.KindUnsupportedAlgorithm:
		return http.StatusBadRequest
	default:
		return http.StatusUnprocessableEntity
	}
}

// writeError emits a failure envelope.
func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, errorResponse{
		Success: false,
		Error:   errorDetail{Code: code, Message: message},
	})
}

// writeJSON encodes v as the response body.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// The value is built from decoded JSON and strings, so encoding cannot fail
	// in practice; a failure here has already sent the status line and can only
	// truncate the body.
	_ = json.NewEncoder(w).Encode(v)
}

// maxToleranceSeconds is the largest fractional second count that still converts
// exactly to a time.Duration. Beyond it the multiplication overflows int64 and
// the result is implementation-defined - a huge positive tolerance could arrive
// as a negative one and be read as "narrow the window", the exact opposite of
// what was asked. The value is a little over 292 years.
const maxToleranceSeconds = float64(math.MaxInt64) / float64(time.Second)

// secondsToDuration converts a fractional second count into a duration, refusing
// a value that cannot be represented rather than letting it wrap.
func secondsToDuration(seconds float64) (time.Duration, error) {
	if math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds > maxToleranceSeconds {
		return 0, tokenverify.NewInvalidRequestError(
			"clock_tolerance_seconds is too large to represent: got %v", seconds)
	}
	return time.Duration(seconds * float64(time.Second)), nil
}
