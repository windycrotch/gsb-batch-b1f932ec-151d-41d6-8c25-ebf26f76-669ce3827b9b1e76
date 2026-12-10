package server

import (
	"net/http"
	"testing"
)

func TestIsOrderMutationRoute(t *testing.T) {
	t.Parallel()

	cases := []struct {
		method string
		path   string
		want   bool
	}{
		{http.MethodPost, "/accounts/acc-1/orders", true},
		{http.MethodPost, "/accounts/acc-1/orders/", false}, // trailing slash is a different mux pattern
		{http.MethodPut, "/accounts/acc-1/orders/LAB-000001", true},
		{http.MethodDelete, "/accounts/acc-1/orders/LAB-000001", true},
		{http.MethodGet, "/accounts/acc-1/orders/LAB-000001", false},
		{http.MethodGet, "/accounts/acc-1/orders/LAB-000001/fills", false},
		{http.MethodGet, "/accounts/acc-1/orders", false},
		{http.MethodGet, "/health", false},
		{http.MethodPost, "/accounts/acc-1/balance", false},
		{http.MethodPost, "/accounts/acc-1/orders/LAB-000001", false}, // POST to an order id is not a registered route
		{http.MethodPut, "/accounts//orders/LAB-1", false},            // empty account
		{http.MethodDelete, "/accounts/acc-1/orders/", false},
	}
	for _, tc := range cases {
		name := tc.method + " " + tc.path
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := isOrderMutationRoute(tc.method, tc.path); got != tc.want {
				t.Fatalf("isOrderMutationRoute(%q, %q) = %v, want %v", tc.method, tc.path, got, tc.want)
			}
		})
	}
}
