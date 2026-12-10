package httpsign

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// WrapHandler wraps a server's HTTP request handler so that the incoming request is verified
// and the response is signed. Both operations are optional.
// The full response body is buffered in memory for signing. Set MaxBodySize to limit buffering;
// when exceeded, the response is aborted with HTTP 500. WrapHandler is unsuitable for large
// responses (file downloads, streaming).
// When verification is enabled, the request body is fully read (bounded by MaxBodySize) and,
// if a Content-Digest header is covered by the signature or present, validated, before the
// wrapped handler is invoked; a read failure or an over-limit body results in the
// reqNotVerified response (HTTP 401 by default) and the wrapped handler is never called.
// If a ReplayCache is configured (SetReplayCache), a successfully verified signature is
// processed at most once within its validity window; replays are rejected with the
// reqNotVerified response.
// Side effects: when signing, the wrapped handler adds a Signature and a Signature-input header. If the
// Content-Digest header is included in the list of signed components, it is generated and added to the response.
// Note: unlike the standard net.http behavior, for the "Content-Type" header to be signed,
// it should be created explicitly.
func WrapHandler(h http.Handler, config HandlerConfig) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if config.fetchVerifier != nil {
			verified, err := verifyServerRequest(r, config)
			if err != nil {
				config.reqNotVerified(w, r, config.logger, err)
				return
			}
			if config.replayCache != nil {
				if !config.replayCache.CheckAndRecord(verified.replayKey, verified.replayDeadline) {
					config.reqNotVerified(w, r, config.logger, errReplayedRequest)
					return
				}
			}
		}
		wrapped := newWrappedResponseWriter(w, r, config)
		h.ServeHTTP(wrapped, r)
		if wrapped.bodyOverflow {
			sigFailed(wrapped.ResponseWriter, r, config.logger, errResponseBodyExceedsMaxSize)
			return
		}
		if config.fetchSigner != nil {
			err := signServerResponse(wrapped, r, config)
			if err != nil {
				sigFailed(wrapped.ResponseWriter, r, config.logger, err)
				return
			}
		}
		err := finalizeResponseBody(wrapped)
		if err != nil {
			sigFailed(wrapped.ResponseWriter, r, config.logger, err)
			return
		}
	})
}

var errResponseBodyExceedsMaxSize = fmt.Errorf("response body exceeds maximum size")

var errReplayedRequest = fmt.Errorf("replayed request: this signature was already processed")

// This error case is not optional, as it's always a server bug
func sigFailed(w http.ResponseWriter, _ *http.Request, logger *log.Logger, err error) {
	w.WriteHeader(http.StatusInternalServerError)
	if logger != nil { // sanitize error string, just in case
		escapedErr := err.Error()
		escapedErr = strings.ReplaceAll(escapedErr, "\n", "")
		escapedErr = strings.ReplaceAll(escapedErr, "\r", "")
		logger.Printf("Failed to sign response: %v\n", escapedErr)
	}
	_, _ = fmt.Fprintln(w, "Failed to sign response.") // For security reasons, error is not printed
}

func finalizeResponseBody(wrapped *wrappedResponseWriter) error {
	status := wrapped.status
	if status == 0 { // the handler never called Write or WriteHeader
		status = http.StatusOK
	}
	wrapped.ResponseWriter.WriteHeader(status)
	if wrapped.body != nil {
		_, err := wrapped.ResponseWriter.Write(wrapped.body.Bytes())
		return err
	}
	return nil
}

func signServerResponse(wrapped *wrappedResponseWriter, r *http.Request, config HandlerConfig) error {
	if wrapped.Header().Get("Date") == "" {
		wrapped.Header().Set("Date", time.Now().UTC().Format(http.TimeFormat))
	}
	status := wrapped.status
	if status == 0 { // the handler never called Write or WriteHeader; 200 will be sent
		status = http.StatusOK
	}

	response := http.Response{
		Status:           strconv.Itoa(status),
		StatusCode:       status,
		Proto:            r.Proto,
		ProtoMajor:       r.ProtoMajor,
		ProtoMinor:       r.ProtoMinor,
		Header:           wrapped.Header(),
		Body:             nil, // Not required for the signature
		ContentLength:    0,
		TransferEncoding: nil,
		Close:            false,
		Uncompressed:     false,
		Trailer:          nil,
		Request:          r,
		TLS:              nil,
	}
	if config.fetchSigner == nil {
		return fmt.Errorf("could not fetch a Signer")
	}
	sigName, signer := config.fetchSigner(response, r)
	if signer == nil {
		return fmt.Errorf("could not fetch a Signer, check key ID")
	}

	if signer.fields.hasHeader("Content-Digest") && config.computeDigest && wrapped.Header().Get("Content-Digest") == "" {
		// Sign the exact bytes the client will receive; an empty body is a
		// valid (and common) payload and must be digested too.
		var bodyBytes []byte
		if wrapped.body != nil {
			bodyBytes = wrapped.body.Bytes()
		}
		closer := io.NopCloser(bytes.NewReader(bodyBytes))
		digest, err := GenerateContentDigestHeader(&closer, config.digestSchemesSend, NewDigestOptions().SetMaxBodySize(config.maxBodySize))
		if err != nil {
			return err
		}
		wrapped.Header().Add("Content-Digest", digest)
	}

	signatureInput, signature, err := SignResponse(sigName, *signer, &response, r)
	if err != nil {
		return fmt.Errorf("failed to sign the response: %w", err)
	}
	wrapped.Header().Add("Signature-Input", signatureInput)
	wrapped.Header().Add("Signature", signature)
	return nil
}

type wrappedResponseWriter struct {
	http.ResponseWriter
	status       int
	body         *bytes.Buffer
	config       HandlerConfig
	wroteHeader  bool
	r            *http.Request
	bodyOverflow bool
}

func newWrappedResponseWriter(w http.ResponseWriter, r *http.Request, config HandlerConfig) *wrappedResponseWriter {
	return &wrappedResponseWriter{ResponseWriter: w, r: r, config: config}
}

func (w *wrappedResponseWriter) Write(p []byte) (n int, err error) {
	if !w.wroteHeader {
		w.status = http.StatusOK
	}
	w.wroteHeader = true
	if w.body == nil {
		w.body = new(bytes.Buffer)
	}
	if w.config.maxBodySize > 0 && int64(w.body.Len())+int64(len(p)) > w.config.maxBodySize {
		w.bodyOverflow = true
		return 0, errResponseBodyExceedsMaxSize
	}
	return w.body.Write(p)
}

// WriteHeader records the status code. As in net/http, only the first call
// takes effect; the response is signed with the status actually sent.
func (w *wrappedResponseWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.status = code
	w.wroteHeader = true
}

// ReadFrom buffers data copied into the response (e.g. via io.Copy). Without
// this override the embedded ResponseWriter's ReadFrom would be promoted and
// io.Copy would stream the body straight to the client, bypassing the buffer —
// the client would then receive bytes that do not match the signature.
func (w *wrappedResponseWriter) ReadFrom(reader io.Reader) (int64, error) {
	return io.Copy(writerOnly{w}, reader)
}

// writerOnly hides the ReadFrom method so io.Copy uses Write.
type writerOnly struct {
	io.Writer
}

// Flush is a no-op until the response is finalized: the body is buffered for
// signing, so nothing may be sent to the client before the signature headers
// have been computed. This prevents a flushing handler from emitting unsigned
// content ahead of the signature.
func (w *wrappedResponseWriter) Flush() {}

// verifiedRequest carries the replay-detection identity of a successfully
// verified request.
type verifiedRequest struct {
	replayKey      string
	replayDeadline time.Time
}

func verifyServerRequest(r *http.Request, config HandlerConfig) (*verifiedRequest, error) {
	if config.fetchVerifier == nil {
		return nil, fmt.Errorf("could not fetch a Verifier")
	}
	sigName, verifier := config.fetchVerifier(r)
	if verifier == nil {
		return nil, fmt.Errorf("could not fetch a Verifier, check key ID")
	}
	details, err := RequestDetails(sigName, r)
	if err != nil {
		return nil, err
	}
	digestCovered := details.Fields.hasHeader("Content-Digest")
	digestPresent := len(r.Header.Values("Content-Digest")) > 0
	if config.computeDigest && (digestCovered || digestPresent) {
		receivedContentDigest := r.Header.Values("Content-Digest")
		if r.Body == nil && len(receivedContentDigest) > 0 {
			return nil, fmt.Errorf("found Content-Digest but no message body")
		}
		err := ValidateContentDigestHeader(receivedContentDigest, &r.Body, config.digestSchemesRecv, NewDigestOptions().SetMaxBodySize(config.maxBodySize))
		if err != nil {
			return nil, err
		}
	}
	// Verify the signature. Only a fully verified request may proceed to the
	// replay check and to the business handler.
	msgConfig := NewMessageConfig().WithRequest(r)
	if s := resolvedScheme(verifier.config.schemeFromRequest, r); s != "" {
		msgConfig = msgConfig.WithScheme(s)
	}
	msg, err := NewMessage(msgConfig)
	if err != nil {
		return nil, err
	}
	_, psiSig, err := verifyDebug(sigName, *verifier, msg)
	if err != nil {
		return nil, err
	}
	// The request body must be fully consumed (bounded by MaxBodySize) before
	// the business handler runs, so that a truncated or slowly streamed body
	// can never leave half-processed side effects behind. When the digest was
	// validated above the body is already buffered and this is cheap.
	if err := drainRequestBody(r, config.maxBodySize); err != nil {
		return nil, err
	}
	replayKey, replayDeadline := replayIdentity(sigName, psiSig, rawSignatureValue(sigName, r), verifier.config, time.Now())
	return &verifiedRequest{replayKey: replayKey, replayDeadline: replayDeadline}, nil
}

// drainRequestBody reads the request body to completion and replaces it with
// an in-memory buffer for the downstream handler. It fails if the body
// exceeds maxBodySize (when positive), cannot be read, or the request context
// is canceled (e.g. during server shutdown) while reading.
func drainRequestBody(r *http.Request, maxBodySize int64) error {
	if r.Body == nil {
		return nil
	}
	ctx := r.Context()
	if ctx.Done() == nil {
		_, err := duplicateBody(&r.Body, maxBodySize)
		return err
	}
	// Close the body if the request is canceled (e.g. server shutdown) so a
	// blocked read unblocks instead of hanging.
	body := r.Body
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = body.Close()
		case <-done:
		}
	}()
	if _, err := duplicateBody(&r.Body, maxBodySize); err != nil {
		select {
		case <-ctx.Done():
			return fmt.Errorf("request canceled while reading body: %w", ctx.Err())
		default:
		}
		return err
	}
	return nil
}
