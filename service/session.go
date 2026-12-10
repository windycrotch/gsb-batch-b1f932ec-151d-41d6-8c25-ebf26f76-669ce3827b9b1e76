package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/alcounit/selenosis/v2/pkg/devtools"
	"github.com/alcounit/selenosis/v2/pkg/proxy"
	"github.com/alcounit/selenosis/v2/pkg/selenium"
	"github.com/rs/zerolog"
)

// browserCleanupTimeout bounds how long a failed or cancelled create spends
// deleting its half-baked Browser resource. The cleanup runs on a detached
// context: the request context that triggered it is usually already cancelled
// (client disconnect or server shutdown), and the delete must still happen.
const browserCleanupTimeout = 2 * time.Second

// cleanupBrowser deletes a Browser resource that never reached the client.
// It must only run on failure or cancellation: a successful create hands the
// resource to the client, so its pod is never removed here.
func (s *Service) cleanupBrowser(log zerolog.Logger, name string) {
	if name == "" {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), browserCleanupTimeout)
	defer cancel()

	if err := s.client.Delete(ctx, s.config.Namespace, name); err != nil {
		log.Warn().Err(err).Str("browser", name).Msg("failed to clean up unreserved browser resource")
		return
	}

	log.Info().Str("browser", name).Msg("cleaned up unreserved browser resource")
}

func socketSchemeFor(external *url.URL) string {
	if external == nil {
		return "ws"
	}
	if external.Scheme == "https" {
		return "wss"
	}
	return "ws"
}

// clientWentAway reports whether the client disconnected while the create was
// still waiting for its browser. A client that was already gone before the
// handler ran is treated the same way: the resource is still cleaned up, but
// writing an error response to a closed connection is pointless.
func clientWentAway(req *http.Request, ctxErrAtStart error) bool {
	if req == nil {
		return false
	}
	return req.Context().Err() != nil && ctxErrAtStart == nil
}

// shouldSkipResponse reports whether a wait failure must not be turned into an
// HTTP response because the client disconnected while the create was in flight.
// A context that was already cancelled before the handler ran is not a
// disconnect: the request was rejected by the caller and still gets its normal
// error mapping.
func shouldSkipResponse(req *http.Request, ctxErrAtStart error) bool {
	return clientWentAway(req, ctxErrAtStart)
}

func replaceResponseBody(res *http.Response, body []byte) {
	res.Body = io.NopCloser(bytes.NewReader(body))
	res.ContentLength = int64(len(body))
	res.Header.Set("Content-Length", strconv.Itoa(len(body)))
}

// rewriteSessionCreateResponse rewrites the session identifier the upstream
// browser reports back to the identifier this hub derives from the pod. Without
// this rewrite two concurrent creates can hand the client upstream session ids
// that do not resolve back to their own pod, so follow-up proxy requests land
// on the wrong target. The BiDi / CDP capability URLs are rebased onto the
// external hub address alongside the new session id.
func rewriteSessionCreateResponse(log zerolog.Logger, external *url.URL, sessionID string) proxy.ResponseModifier {
	return func(res *http.Response) error {
		if res == nil || res.Body == nil {
			return nil
		}

		body, err := io.ReadAll(res.Body)
		if err != nil {
			return err
		}
		_ = res.Body.Close()

		replaced, ok := rewriteSessionPayload(body, external, sessionID)
		if !ok {
			replaceResponseBody(res, body)
			return nil
		}

		log.Debug().
			Str("sessionId", sessionID).
			Msg("rewrote upstream session create response")

		replaceResponseBody(res, replaced)
		return nil
	}
}

func rewriteSessionPayload(body []byte, external *url.URL, sessionID string) ([]byte, bool) {
	var payload selenium.Payload
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, false
	}

	oldID, ok := payload.GetSessionId()
	if !ok {
		return nil, false
	}

	payload.UpdateSessionId(sessionID)

	if external != nil {
		scheme := socketSchemeFor(external)
		selenium.UpdateBiDiURL(scheme, external.Host, oldID, sessionID, payload)
		selenium.UpdateChromeCDPURL(scheme, external.Host, oldID, sessionID, payload)
	}

	rewritten, err := json.Marshal(payload)
	if err != nil {
		return nil, false
	}

	return rewritten, true
}

// rewriteMcpInitResponse points the Mcp-Session-Id at the pod-derived session
// identifier so the client can route every follow-up request back to the pod
// that actually serves it. The request modifier also replaces any header the
// upstream emitted, so the sidecar sees the very id the client will replay and
// can keep its upstream-side mapping consistent with the hub.
func rewriteMcpInitResponse(log zerolog.Logger, sessionID string) proxy.ResponseModifier {
	return func(res *http.Response) error {
		if res == nil {
			return nil
		}

		upstream := res.Header.Get(mcpSessionHeader)
		if upstream == "" || upstream == sessionID {
			res.Header.Set(mcpSessionHeader, sessionID)
			return nil
		}

		log.Debug().
			Str("upstream", upstream).
			Str("sessionId", sessionID).
			Msg("rewrote upstream Mcp-Session-Id")

		res.Header.Set(mcpSessionHeader, sessionID)
		return nil
	}
}

// mcpInitRequestModifier forwards the pod-derived session id to the sidecar so
// its MCP session key matches the one the client will replay on follow-up
// requests routed through this hub.
func mcpInitRequestModifier(sessionID string) proxy.RequestModifier {
	return func(r *http.Request) {
		r.Header.Set(mcpSessionHeader, sessionID)
	}
}

// rewriteDevtoolsResponse rebases the debugger / frontend URLs of a DevTools
// discovery response onto the hub address and the pod-derived session id.
func rewriteDevtoolsResponse(log zerolog.Logger, external *url.URL, sessionID, browserPath string) proxy.ResponseModifier {
	return func(res *http.Response) error {
		if res == nil || res.Body == nil {
			return nil
		}

		path := browserPath
		if path == "" || path[0] != '/' {
			path = "/" + path
		}
		if !devtools.RewritesBody(path) {
			return nil
		}
		body, err := io.ReadAll(res.Body)
		if err != nil {
			return err
		}
		_ = res.Body.Close()

		rewritten, err := devtools.Rewrite(body, external, sessionID)
		if err != nil {
			replaceResponseBody(res, body)
			return nil
		}

		log.Debug().
			Str("sessionId", sessionID).
			Str("path", path).
			Msg("rewrote devtools discovery response")

		replaceResponseBody(res, rewritten)
		return nil
	}
}
