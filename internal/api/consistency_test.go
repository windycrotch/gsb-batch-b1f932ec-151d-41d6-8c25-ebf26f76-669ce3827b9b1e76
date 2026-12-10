package api

// Consistency proofs for the login handoff, all over real HTTP against a
// real SQLite file: one login mints at most one code, one code redeems at
// most once, and a disabled or deleted connection's unfinished logins stay
// dead — including across re-enable and across a process restart.

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"keyway/internal/connection"
	"keyway/internal/flow"
	"keyway/internal/normalize"
)

// seedPendingLogin fabricates one pending login bound to the seeded SAML
// connection's current epoch, exactly as StartLogin would record it.
func seedPendingLogin(t *testing.T, store flow.Storage, state string) {
	t.Helper()
	req, err := flow.NewAuthRequest(flow.NewAuthRequestParams{TenantID: "acme",
		ConnectionID: "conn-saml", ConnectionEpoch: connectionEpochOf(t, store, "conn-saml"),
		Protocol: connection.ConnectionTypeSAML,
		State:    state, AppState: "app-1", SAMLRequestID: "req-" + state,
		RedirectURI: apiApp, Now: time.Now()})
	if err != nil {
		t.Fatalf("NewAuthRequest: %v", err)
	}
	if err := store.SaveAuthRequest(context.Background(), req); err != nil {
		t.Fatalf("SaveAuthRequest: %v", err)
	}
}

// TestConcurrentDuplicateCallbacks fires a browser's repeated callback
// delivery at one login: exactly one response carries a code, every other
// gets the same 400, and the single code redeems exactly once.
func TestConcurrentDuplicateCallbacks(t *testing.T) {
	server, store, _, idpKey, idpCert := apiStack(t)
	ts, client := apiServe(t, server)

	seedPendingLogin(t, store, "relay-dup")
	response, relay := apiMint(t, idpKey, idpCert, "req-relay-dup", "relay-dup")

	const deliveries = 16
	statuses := make([]int, deliveries)
	codes := make([]string, deliveries)
	var wg sync.WaitGroup
	for i := 0; i < deliveries; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp := apiCallback(client, ts.URL, response, relay)
			defer drain(resp)
			statuses[i] = resp.StatusCode
			if resp.StatusCode == http.StatusFound {
				if location, err := resp.Location(); err == nil {
					codes[i] = location.Query().Get("code")
				}
			}
		}(i)
	}
	wg.Wait()

	redirects, badRequests, code := 0, 0, ""
	for i := 0; i < deliveries; i++ {
		switch statuses[i] {
		case http.StatusFound:
			redirects++
			code = codes[i]
		case http.StatusBadRequest:
			badRequests++
		default:
			t.Errorf("callback status = %d, want 302 or 400", statuses[i])
		}
	}
	if redirects != 1 || badRequests != deliveries-1 {
		t.Fatalf("duplicate callbacks: %d redirects, %d rejections; want 1 and %d",
			redirects, badRequests, deliveries-1)
	}
	if code == "" {
		t.Fatalf("the winning callback carried no code")
	}

	resp := apiToken(client, ts.URL, code)
	drain(resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("redeem winning code: status = %d, want 200", resp.StatusCode)
	}
	resp = apiToken(client, ts.URL, code)
	drain(resp)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("re-redeem: status = %d, want 400", resp.StatusCode)
	}
}

// TestConcurrentRedeemExactlyOnce redeems one code from many concurrent
// requests: exactly one wins the identity.
func TestConcurrentRedeemExactlyOnce(t *testing.T) {
	server, _, _, idpKey, idpCert := apiStack(t)
	ts, client := apiServe(t, server)

	samlResponse, relay := apiStartLogin(t, client, ts.URL, idpKey, idpCert)
	callback := apiCallback(client, ts.URL, samlResponse, relay)
	code := codeFromRedirect(t, callback)
	drain(callback)

	const attempts = 16
	statuses := make([]int, attempts)
	var wg sync.WaitGroup
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp := apiToken(client, ts.URL, code)
			defer drain(resp)
			statuses[i] = resp.StatusCode
		}(i)
	}
	wg.Wait()

	ok, rejected := 0, 0
	for _, status := range statuses {
		switch status {
		case http.StatusOK:
			ok++
		case http.StatusBadRequest:
			rejected++
		default:
			t.Errorf("token status = %d, want 200 or 400", status)
		}
	}
	if ok != 1 || rejected != attempts-1 {
		t.Errorf("concurrent redeem: %d ok, %d rejected; want 1 and %d", ok, rejected, attempts-1)
	}
}

// TestDisableAndReenableRetiresPendingLogin walks the operator incident:
// disable mid-login kills the pending login, re-enable does not resurrect
// it, and the connection serves fresh logins afterwards.
func TestDisableAndReenableRetiresPendingLogin(t *testing.T) {
	server, store, _, idpKey, idpCert := apiStack(t)
	ts, client := apiServe(t, server)

	seedPendingLogin(t, store, "relay-disabled")
	samlResponse, relay := apiMint(t, idpKey, idpCert, "req-relay-disabled", "relay-disabled")

	resp, err := client.Post(ts.URL+"/admin/connections/conn-saml/disable", "application/json", nil)
	if err != nil {
		t.Fatalf("disable: %v", err)
	}
	drain(resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("disable status = %d, want 200", resp.StatusCode)
	}

	callback := apiCallback(client, ts.URL, samlResponse, relay)
	drain(callback)
	if callback.StatusCode != http.StatusBadRequest {
		t.Errorf("callback after disable: status = %d, want 400", callback.StatusCode)
	}

	resp, err = client.Post(ts.URL+"/admin/connections/conn-saml/activate", "application/json", nil)
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	drain(resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("activate status = %d, want 200", resp.StatusCode)
	}

	// The old login must stay dead even though the connection is back.
	callback = apiCallback(client, ts.URL, samlResponse, relay)
	drain(callback)
	if callback.StatusCode != http.StatusBadRequest {
		t.Errorf("old callback after re-enable: status = %d, want 400", callback.StatusCode)
	}

	// And a fresh login through the same connection must still work.
	freshResponse, freshRelay := apiStartLogin(t, client, ts.URL, idpKey, idpCert)
	callback = apiCallback(client, ts.URL, freshResponse, freshRelay)
	code := codeFromRedirect(t, callback)
	drain(callback)
	token := apiToken(client, ts.URL, code)
	drain(token)
	if token.StatusCode != http.StatusOK {
		t.Errorf("fresh login after re-enable: token status = %d, want 200", token.StatusCode)
	}
}

// TestDeleteRetiresPendingLogin removes the connection mid-login: the old
// callback can never complete.
func TestDeleteRetiresPendingLogin(t *testing.T) {
	server, store, _, idpKey, idpCert := apiStack(t)
	ts, client := apiServe(t, server)

	seedPendingLogin(t, store, "relay-deleted")
	samlResponse, relay := apiMint(t, idpKey, idpCert, "req-relay-deleted", "relay-deleted")

	req, err := http.NewRequest(http.MethodDelete, ts.URL+"/admin/connections/conn-saml", nil)
	if err != nil {
		t.Fatalf("build delete: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	drain(resp)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete status = %d, want 204", resp.StatusCode)
	}

	callback := apiCallback(client, ts.URL, samlResponse, relay)
	drain(callback)
	if callback.StatusCode != http.StatusBadRequest {
		t.Errorf("callback after delete: status = %d, want 400", callback.StatusCode)
	}
}

// TestRestartKeepsRules closes the store and opens a fresh stack on the
// same database file: live pending logins and unredeemed codes keep their
// rules, consumed codes and expired records stay dead, and the expiry
// sweep leaves nothing redeemable behind.
func TestRestartKeepsRules(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "keyway.db")
	idpKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate IdP key: %v", err)
	}
	idpCert := apiCert(t, idpKey, "api-idp")

	server1, store1, _ := apiOpen(t, dbPath)
	apiSeed(t, store1, idpCert)
	ts1, client1 := apiServe(t, server1)

	// One pending login still waiting for its callback at shutdown.
	seedPendingLogin(t, store1, "relay-restart")
	restartResponse, restartRelay := apiMint(t, idpKey, idpCert, "req-relay-restart", "relay-restart")

	// One expired pending login that must never come back.
	expiredReq, err := flow.NewAuthRequest(flow.NewAuthRequestParams{TenantID: "acme",
		ConnectionID: "conn-saml", ConnectionEpoch: connectionEpochOf(t, store1, "conn-saml"),
		Protocol: connection.ConnectionTypeSAML,
		State:    "relay-expired", SAMLRequestID: "req-relay-expired",
		RedirectURI: apiApp, Now: time.Now().Add(-2 * flow.RequestTTL)})
	if err != nil {
		t.Fatalf("NewAuthRequest: %v", err)
	}
	if err := store1.SaveAuthRequest(context.Background(), expiredReq); err != nil {
		t.Fatalf("SaveAuthRequest: %v", err)
	}
	expiredResponse, expiredRelay := apiMint(t, idpKey, idpCert, "req-relay-expired", "relay-expired")

	// One completed login whose code is never redeemed before shutdown.
	samlResponse, relay := apiStartLogin(t, client1, ts1.URL, idpKey, idpCert)
	callback := apiCallback(client1, ts1.URL, samlResponse, relay)
	unredeemed := codeFromRedirect(t, callback)
	drain(callback)

	// One completed login redeemed before shutdown.
	samlResponse, relay = apiStartLogin(t, client1, ts1.URL, idpKey, idpCert)
	callback = apiCallback(client1, ts1.URL, samlResponse, relay)
	spent := codeFromRedirect(t, callback)
	drain(callback)
	token := apiToken(client1, ts1.URL, spent)
	drain(token)
	if token.StatusCode != http.StatusOK {
		t.Fatalf("pre-restart redeem: status = %d, want 200", token.StatusCode)
	}

	// One already-expired code, written directly as sweep-worthy residue.
	past := time.Now().Add(-time.Hour)
	if err := store1.IssueCode(context.Background(), flow.AuthCode{
		Code: "expired-code", TenantID: "acme",
		Identity:    normalize.Identity{Email: "ada@example.com"},
		RedirectURI: apiApp, ExpiresAt: past, CreatedAt: past,
	}); err != nil {
		t.Fatalf("IssueCode: %v", err)
	}

	// Restart: close everything, open a fresh stack on the same file.
	ts1.Close()
	if err := store1.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	server2, store2, _ := apiOpen(t, dbPath)
	ts2, client2 := apiServe(t, server2)

	// The pending login completes under the original rules.
	callback = apiCallback(client2, ts2.URL, restartResponse, restartRelay)
	restarted := codeFromRedirect(t, callback)
	drain(callback)
	token = apiToken(client2, ts2.URL, restarted)
	drain(token)
	if token.StatusCode != http.StatusOK {
		t.Errorf("pending login across restart: token status = %d, want 200", token.StatusCode)
	}

	// The unredeemed code still redeems, exactly once.
	token = apiToken(client2, ts2.URL, unredeemed)
	drain(token)
	if token.StatusCode != http.StatusOK {
		t.Errorf("unredeemed code across restart: status = %d, want 200", token.StatusCode)
	}
	token = apiToken(client2, ts2.URL, unredeemed)
	drain(token)
	if token.StatusCode != http.StatusBadRequest {
		t.Errorf("re-redeem after restart: status = %d, want 400", token.StatusCode)
	}

	// The consumed code stays consumed.
	token = apiToken(client2, ts2.URL, spent)
	drain(token)
	if token.StatusCode != http.StatusBadRequest {
		t.Errorf("consumed code after restart: status = %d, want 400", token.StatusCode)
	}

	// The expired code and the expired login stay dead.
	token = apiToken(client2, ts2.URL, "expired-code")
	drain(token)
	if token.StatusCode != http.StatusBadRequest {
		t.Errorf("expired code after restart: status = %d, want 400", token.StatusCode)
	}
	callback = apiCallback(client2, ts2.URL, expiredResponse, expiredRelay)
	drain(callback)
	if callback.StatusCode != http.StatusBadRequest {
		t.Errorf("expired login after restart: status = %d, want 400", callback.StatusCode)
	}

	// The sweep physically removes expired residue; nothing redeemable
	// remains afterwards.
	removed, err := store2.DeleteExpired(context.Background(), time.Now().Unix())
	if err != nil {
		t.Fatalf("DeleteExpired: %v", err)
	}
	if removed < 2 {
		t.Errorf("DeleteExpired removed %d, want at least the expired login and code", removed)
	}
	if _, err := store2.GetAuthRequest(context.Background(), expiredReq.ID); err != flow.ErrNotFound {
		t.Errorf("expired login after sweep: want ErrNotFound, got %v", err)
	}
	if _, err := store2.ConsumeCode(context.Background(), "expired-code", time.Now().Unix()); err != flow.ErrNotFound {
		t.Errorf("expired code after sweep: want ErrNotFound, got %v", err)
	}
}
