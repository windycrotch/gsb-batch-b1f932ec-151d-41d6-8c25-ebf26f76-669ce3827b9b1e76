package burrow

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"golang.org/x/oauth2"
)

// parallelTabs models several tabs in one real browser: every tab shares the
// same browser/session cookies but maintains its own page-level login request.
func parallelTabs(b *Server, shared *browser, n int) []*browser {
	tabs := make([]*browser, 0, n)
	for i := 0; i < n; i++ {
		tab := newBrowser(b)
		for name, cookie := range shared.cookies {
			tab.cookies[name] = cookie
		}
		tab.csrf = shared.csrf
		tabs = append(tabs, tab)
	}
	return tabs
}

func newBearerRequest(token string) *http.Request {
	r := httptest.NewRequest("GET", "/oidc/userinfo", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	return r
}

func authorizePath(t *testing.T, app Application) string {
	t.Helper()
	verifier := oauth2.GenerateVerifier()
	q := url.Values{"client_id": {app.ClientID}, "redirect_uri": {app.RedirectURLs[0]}, "response_type": {"code"}, "scope": {"openid profile email"}, "state": {"s"}, "nonce": {"n"}, "code_challenge": {oauth2.S256ChallengeFromVerifier(verifier)}, "code_challenge_method": {"S256"}}
	return "/oidc/authorize?" + q.Encode()
}

// TestFiftyConcurrentAuthorizationsStayIndependent reproduces the production
// concurrency target: a single browser opening many applications at once must
// yield one independent authorization transaction per request, none swallowed.
func TestFiftyConcurrentAuthorizationsStayIndependent(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			b, c, _ := testServer(t, driver)
			app := testApp(t, b, "spa")
			const n = 50
			tabs := parallelTabs(b, c, n)
			ids := make([]string, n)
			var wg sync.WaitGroup
			errs := make(chan error, n)
			for i := 0; i < n; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					w := tabs[i].request("GET", authorizePath(t, app), nil, false)
					if w.Code != http.StatusFound {
						errs <- fmt.Errorf("request %d status %d: %s", i, w.Code, w.Body.String())
						return
					}
					loc := w.Header().Get("Location")
					if !strings.HasPrefix(loc, "/oidc/login?requestId=") {
						errs <- fmt.Errorf("request %d unexpected redirect %q", i, loc)
						return
					}
					ids[i] = strings.TrimPrefix(loc, "/oidc/login?requestId=")
				}(i)
			}
			wg.Wait()
			close(errs)
			for e := range errs {
				t.Fatal(e)
			}
			seen := map[string]bool{}
			for _, id := range ids {
				if id == "" || seen[id] {
					t.Fatalf("authorization transactions must be unique, got duplicate/empty %q", id)
				}
				seen[id] = true
			}
			var count int64
			b.DB.Model(&AuthTransaction{}).Where("browser_hash = ?", hash(c.cookies["burrow_browser"].Value)).Count(&count)
			if count != n {
				t.Fatalf("expected %d independent transactions, found %d", n, count)
			}
		})
	}
}

// TestThirtyConcurrentTokenExchangesAllSucceed covers the token-endpoint
// concurrency target with independent single-use codes: every exchange must
// complete and each code must be consumed exactly once.
func TestThirtyConcurrentTokenExchangesAllSucceed(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			b, c, _ := testServer(t, driver)
			app := testApp(t, b, "spa")
			const n = 30
			type grant struct{ code, verifier string }
			grants := make([]grant, n)
			for i := 0; i < n; i++ {
				code, verifier := authorize(t, c, app, nil)
				grants[i] = grant{code, verifier}
			}
			results := make(chan int, n)
			var wg sync.WaitGroup
			for i := 0; i < n; i++ {
				wg.Add(1)
				go func(g grant) {
					defer wg.Done()
					results <- exchange(newBrowser(b), app, g.code, g.verifier).Code
				}(grants[i])
			}
			wg.Wait()
			close(results)
			ok := 0
			for status := range results {
				if status == http.StatusOK {
					ok++
				}
			}
			if ok != n {
				t.Fatalf("only %d of %d concurrent exchanges succeeded", ok, n)
			}
		})
	}
}

// TestParallelAuthorizationsKeepIndependentTransactions verifies the reported
// incident: several applications starting authorization in one browser must
// each own an auth transaction and never consume one another's.
func TestParallelAuthorizationsKeepIndependentTransactions(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			b, c, _ := testServer(t, driver)
			apps := make([]Application, 3)
			for i := range apps {
				apps[i] = testApp(t, b, "spa")
			}
			tabs := parallelTabs(b, c, len(apps))
			requestIDs := make([]string, len(apps))
			var wg sync.WaitGroup
			errs := make(chan error, len(apps))
			for i, app := range apps {
				wg.Add(1)
				go func(i int, app Application) {
					defer wg.Done()
					verifier := oauth2.GenerateVerifier()
					q := url.Values{"client_id": {app.ClientID}, "redirect_uri": {app.RedirectURLs[0]}, "response_type": {"code"}, "scope": {"openid profile email"}, "state": {"s"}, "nonce": {"n"}, "code_challenge": {oauth2.S256ChallengeFromVerifier(verifier)}, "code_challenge_method": {"S256"}}
					w := tabs[i].request("GET", "/oidc/authorize?"+q.Encode(), nil, false)
					if w.Code != 302 {
						errs <- fmt.Errorf("tab %d authorize status %d: %s", i, w.Code, w.Body.String())
						return
					}
					loc := w.Header().Get("Location")
					if !strings.HasPrefix(loc, "/oidc/login?requestId=") {
						errs <- fmt.Errorf("tab %d unexpected redirect %q", i, loc)
						return
					}
					requestIDs[i] = strings.TrimPrefix(loc, "/oidc/login?requestId=")
				}(i, app)
			}
			wg.Wait()
			close(errs)
			for e := range errs {
				t.Fatal(e)
			}
			seen := map[string]bool{}
			for _, id := range requestIDs {
				if id == "" || seen[id] {
					t.Fatalf("authorization transactions must be unique per tab, got %v", requestIDs)
				}
				seen[id] = true
			}
			var count int64
			b.DB.Model(&AuthTransaction{}).Where("browser_hash = ?", hash(c.cookies["burrow_browser"].Value)).Count(&count)
			if count != int64(len(apps)) {
				t.Fatalf("expected %d independent auth transactions, found %d", len(apps), count)
			}
		})
	}
}

// TestConcurrentRestrictedLoginsDoNotInteract verifies that two tabs entering
// passwords at the same time each receive and can resolve their own restricted
// login transaction instead of the later login deleting the earlier one.
func TestConcurrentRestrictedLoginsDoNotInteract(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			b, admin, _ := testServer(t, driver)
			app1 := testApp(t, b, "spa")
			app2 := testApp(t, b, "spa")
			tabs := parallelTabs(b, admin, 2)
			tab1, tab2 := tabs[0], tabs[1]
			start := func(tab *browser, app Application) string {
				t.Helper()
				verifier := oauth2.GenerateVerifier()
				q := url.Values{"client_id": {app.ClientID}, "redirect_uri": {app.RedirectURLs[0]}, "response_type": {"code"}, "scope": {"openid profile email"}, "state": {"s"}, "nonce": {"n"}, "code_challenge": {oauth2.S256ChallengeFromVerifier(verifier)}, "code_challenge_method": {"S256"}}
				w := tab.request("GET", "/oidc/authorize?"+q.Encode(), nil, false)
				loc := w.Header().Get("Location")
				if !strings.HasPrefix(loc, "/oidc/login?requestId=") {
					t.Fatalf("expected login redirect, got %q body=%s", loc, w.Body.String())
				}
				return strings.TrimPrefix(loc, "/oidc/login?requestId=")
			}
			id1 := start(tab1, app1)
			id2 := start(tab2, app2)
			if id1 == id2 {
				t.Fatal("tabs share an auth transaction")
			}
			var wg sync.WaitGroup
			results := make(chan int, 2)
			login := func(tab *browser, id string) {
				defer wg.Done()
				w := tab.request("POST", "/api/v1/auth/login", map[string]string{"username": "admin", "password": testPassword + "-changed", "requestId": id}, true)
				results <- w.Code
			}
			wg.Add(2)
			go login(tab1, id1)
			go login(tab2, id2)
			wg.Wait()
			close(results)
			for status := range results {
				if status != http.StatusOK {
					t.Fatalf("parallel restricted login failed with %d", status)
				}
			}
			var rows int64
			b.DB.Model(&LoginTransaction{}).Where("browser_hash = ?", hash(admin.cookies["burrow_browser"].Value)).Count(&rows)
			if rows != 2 {
				t.Fatalf("one tab consumed the other's restricted transaction: %d rows remain", rows)
			}
			for _, id := range []string{id1, id2} {
				var n int64
				b.DB.Model(&LoginTransaction{}).Where("browser_hash = ? AND request_id = ?", hash(admin.cookies["burrow_browser"].Value), id).Count(&n)
				if n != 1 {
					t.Fatalf("request %s missing its restricted transaction", id)
				}
			}
		})
	}
}

// TestUserinfoSeparatesInvalidSessionFromPermission proves callers can tell a
// revoked session/token (401) apart from a live identity lacking the
// application grant or facing a disabled application (403) when using a
// previously issued token.
func TestUserinfoSeparatesInvalidSessionFromPermission(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			b, _, _ := testServer(t, driver)
			app := testApp(t, b, "spa")
			// A non-admin user whose only access is the app login permission.
			u := User{ID: random(18), Username: "member-" + random(6), Enabled: true}
			u.PasswordHash, _ = passwordHash(testPassword)
			if err := b.DB.Create(&u).Error; err != nil {
				t.Fatal(err)
			}
			role := Role{ID: random(18), Name: "app-access"}
			b.DB.Create(&role)
			b.DB.Create(&RolePermission{RoleID: role.ID, PermissionID: "app:" + app.ID + ":login"})
			b.DB.Create(&UserRole{UserID: u.ID, RoleID: role.ID})
			c := newBrowser(b)
			c.login(t, u.Username, testPassword)
			code, verifier := authorize(t, c, app, nil)
			w := exchange(c, app, code, verifier)
			if w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			var tokens map[string]any
			json.Unmarshal(w.Body.Bytes(), &tokens)
			token := tokens["access_token"].(string)
			userinfo := func() *httptest.ResponseRecorder {
				r := newBearerRequest(token)
				out := httptest.NewRecorder()
				b.ServeHTTP(out, r)
				return out
			}
			if out := userinfo(); out.Code != 200 {
				t.Fatalf("valid token userinfo: %d %s", out.Code, out.Body.String())
			}
			// Revoking the application grant keeps the session live but removes
			// the permission: a distinct 403 category.
			b.DB.Where("role_id = ?", role.ID).Delete(&RolePermission{})
			out := userinfo()
			if out.Code != http.StatusForbidden || !strings.Contains(out.Body.String(), "insufficient_permission") {
				t.Fatalf("permission revocation must return 403 insufficient_permission, got %d %s", out.Code, out.Body.String())
			}
			// Re-establish the grant, then disable the application: still an
			// authorization failure (403), not a dead-session (401).
			b.DB.Create(&RolePermission{RoleID: role.ID, PermissionID: "app:" + app.ID + ":login"})
			b.DB.Model(&Application{}).Where("id = ?", app.ID).Update("enabled", false)
			out = userinfo()
			if out.Code != http.StatusForbidden || !strings.Contains(out.Body.String(), "insufficient_permission") {
				t.Fatalf("disabled application must return 403 insufficient_permission, got %d %s", out.Code, out.Body.String())
			}
			b.DB.Model(&Application{}).Where("id = ?", app.ID).Update("enabled", true)
			// Now revoke the session: distinct 401 session_invalid.
			b.DB.Model(&Session{}).Where("credential_hash = ?", hash(c.cookies["burrow_session"].Value)).Update("revoked", true)
			out = userinfo()
			if out.Code != http.StatusUnauthorized || !strings.Contains(out.Body.String(), "session_invalid") {
				t.Fatalf("revoked session must return 401 session_invalid, got %d %s", out.Code, out.Body.String())
			}
			// A revoked/unknown token is an invalid_token 401.
			b.DB.Model(&TokenRecord{}).Where("id IS NOT NULL").Update("revoked", true)
			out = userinfo()
			if out.Code != http.StatusUnauthorized || !strings.Contains(out.Body.String(), "invalid_token") {
				t.Fatalf("revoked token must return 401 invalid_token, got %d %s", out.Code, out.Body.String())
			}
		})
	}
}
