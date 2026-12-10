package server

import (
	"encoding/json"
	"net/http"
	"strings"
)

// orderMutationRoutes reports whether the request targets one of the
// account-scoped order mutation endpoints whose lifecycle the coordinator
// gates and serializes:
//
//	POST   /accounts/{account_id}/orders
//	PUT    /accounts/{account_id}/orders/{order_id}
//	DELETE /accounts/{account_id}/orders/{order_id}
//
// Query strings are ignored (r.URL.Path excludes them). Read-only order
// status/fills endpoints and every other route pass through untouched so
// queries keep returning explicit results during drain.
func isOrderMutationRoute(method, path string) bool {
	// Trim only the leading slash (r.URL.Path is always absolute). A
	// trailing slash therefore yields an extra empty segment and does not
	// match the exact registered route. The segments are:
	//   POST   /accounts/{account_id}/orders        -> [accounts, id, orders] (3)
	//   PUT/DELETE /accounts/{id}/orders/{order_id}  -> [accounts, id, orders, oid] (4)
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(parts) < 3 || parts[0] != "accounts" || parts[2] != "orders" {
		return false
	}
	switch {
	case method == http.MethodPost && len(parts) == 3:
		return strings.TrimSpace(parts[1]) != ""
	case (method == http.MethodPut || method == http.MethodDelete) && len(parts) == 4:
		return strings.TrimSpace(parts[1]) != "" && strings.TrimSpace(parts[3]) != ""
	default:
		return false
	}
}

// orderGateMiddleware tracks order mutations in the drain WaitGroup and
// rejects new mutations with an explicit 503 once shutdown has started. The
// response is written as JSON by the gateway envelope so callers never see a
// bare connection reset: every rejected request gets a definite answer.
func (s *Server) orderGateMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isOrderMutationRoute(r.Method, r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}

		release, accepted := s.orderFlow.Acquire()
		if !accepted {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(Response{
				OK:    false,
				Error: "server is shutting down; new order requests are rejected, retry after the gateway restarts",
			})
			return
		}
		defer release()

		next.ServeHTTP(w, r)
	})
}
