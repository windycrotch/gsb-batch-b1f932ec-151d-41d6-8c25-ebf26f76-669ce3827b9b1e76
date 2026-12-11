package authlier

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Rahmannugar/authlier/sessiontoken"
)

func TestExtendedSessionCookieUsesAbsoluteLifetime(t *testing.T) {
	accounts := &authenticationStore{}
	sessions := newSessionStore(time.Now().UTC())
	auth, err := New(Config{
		AppName: "Acme",
		BaseURL: "https://app.example.com",
		Database: handlerDatabase{stores: Stores{
			EmailPassword: accounts,
			Sessions:      sessions,
		}},
		EmailAndPassword: EmailAndPasswordConfig{Enabled: true},
		Session: SessionConfig{
			Lifetime: 7 * 24 * time.Hour,
			Extension: &sessiontoken.ExtensionConfig{
				ExtendAfter:      24 * time.Hour,
				AbsoluteLifetime: 30 * 24 * time.Hour,
			},
		},
	})
	if err != nil {
		t.Fatalf("create Authlier: %v", err)
	}

	signUp := httptest.NewRecorder()
	auth.Handler().ServeHTTP(signUp, newAuthRequest(
		"/api/auth/sign-up",
		`{"email":"owner@example.com","password":"correct horse battery staple"}`,
	))
	cookies := signUp.Result().Cookies()
	if signUp.Code != http.StatusCreated || len(cookies) != 1 {
		t.Fatalf("sign up: status=%d body=%s", signUp.Code, signUp.Body.String())
	}

	wantCookieExpiry := sessions.record.CreatedAt.Add(30 * 24 * time.Hour).Truncate(time.Second)
	if !cookies[0].Expires.Equal(wantCookieExpiry) {
		t.Fatalf("cookie expiry = %v, want absolute expiry %v", cookies[0].Expires, wantCookieExpiry)
	}
	wantIdleExpiry := sessions.record.CreatedAt.Add(7 * 24 * time.Hour)
	if !sessions.record.ExpiresAt.Equal(wantIdleExpiry) {
		t.Fatalf("durable expiry = %v, want idle expiry %v", sessions.record.ExpiresAt, wantIdleExpiry)
	}
}

func TestSessionRoutesListAndRevokeTheCurrentSessionByID(t *testing.T) {
	accounts := &authenticationStore{}
	sessions := newSessionStore(time.Now().UTC())
	auth, err := New(Config{
		AppName: "Acme",
		BaseURL: "https://app.example.com",
		Database: handlerDatabase{stores: Stores{
			EmailPassword: accounts,
			Sessions:      sessions,
		}},
		EmailAndPassword: EmailAndPasswordConfig{Enabled: true},
		Session:          SessionConfig{Lifetime: time.Hour},
	})
	if err != nil {
		t.Fatalf("create Authlier: %v", err)
	}

	signUp := httptest.NewRecorder()
	auth.Handler().ServeHTTP(signUp, newAuthRequest(
		"/api/auth/sign-up",
		`{"email":"owner@example.com","password":"correct horse battery staple"}`,
	))
	cookies := signUp.Result().Cookies()
	if signUp.Code != http.StatusCreated || len(cookies) != 1 {
		t.Fatalf("sign up: status=%d body=%s", signUp.Code, signUp.Body.String())
	}

	listRequest := httptest.NewRequest(http.MethodGet, "/api/auth/list-sessions", nil)
	listRequest.AddCookie(cookies[0])
	listedResponse := httptest.NewRecorder()
	auth.Handler().ServeHTTP(listedResponse, listRequest)
	var listed sessionsResponse
	if err := json.Unmarshal(listedResponse.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode sessions: %v", err)
	}
	if listedResponse.Code != http.StatusOK || len(listed.Sessions) != 1 ||
		!listed.Sessions[0].Current || listed.Sessions[0].ID == "" {
		t.Fatalf("listed sessions: status=%d response=%+v", listedResponse.Code, listed)
	}

	revokeRequest := newAuthRequest(
		"/api/auth/revoke-session",
		`{"sessionId":"`+listed.Sessions[0].ID+`"}`,
	)
	revokeRequest.AddCookie(cookies[0])
	revokedResponse := httptest.NewRecorder()
	auth.Handler().ServeHTTP(revokedResponse, revokeRequest)
	if revokedResponse.Code != http.StatusNoContent || sessions.record.RevokedAt == nil {
		t.Fatalf("revoke current session: status=%d", revokedResponse.Code)
	}
}

// failingDeleteCache stores entries normally but never deletes them, modeling a
// cache layer whose cleanup path is unavailable while stale hits remain.
type failingDeleteCache struct {
	records map[sessiontoken.TokenHash]sessiontoken.Record
}

func newFailingDeleteCache() *failingDeleteCache {
	return &failingDeleteCache{records: make(map[sessiontoken.TokenHash]sessiontoken.Record)}
}

func (cache *failingDeleteCache) Get(_ context.Context, tokenHash sessiontoken.TokenHash) (sessiontoken.Record, error) {
	record, exists := cache.records[tokenHash]
	if !exists {
		return sessiontoken.Record{}, sessiontoken.ErrCacheMiss
	}
	return record, nil
}

func (cache *failingDeleteCache) Set(_ context.Context, record sessiontoken.Record, _ time.Duration) error {
	cache.records[record.TokenHash] = record
	return nil
}

func (cache *failingDeleteCache) Delete(context.Context, sessiontoken.TokenHash) error {
	return errors.New("cache unavailable")
}

// TestRevokeAllSucceedsAndRevokedCookiesFailWhenCacheDeleteFails proves that a
// failed cache cleanup does not roll back the durable revocation: the route
// still reports success, the old cookie returns 401, and the listing no longer
// includes the revoked session.
func TestRevokeAllSucceedsAndRevokedCookiesFailWhenCacheDeleteFails(t *testing.T) {
	now := time.Now().UTC()
	accounts := &authenticationStore{}
	sessions := newSessionStore(now)
	cache := newFailingDeleteCache()
	auth, err := New(Config{
		AppName: "Acme",
		BaseURL: "https://app.example.com",
		Database: handlerDatabase{stores: Stores{
			EmailPassword: accounts,
			Sessions:      sessions,
		}},
		EmailAndPassword: EmailAndPasswordConfig{Enabled: true},
		Session: SessionConfig{
			Lifetime: time.Hour,
			Cache:    cache,
			CacheTTL: time.Minute,
		},
	})
	if err != nil {
		t.Fatalf("create Authlier: %v", err)
	}

	signUp := httptest.NewRecorder()
	auth.Handler().ServeHTTP(signUp, newAuthRequest(
		"/api/auth/sign-up",
		`{"email":"owner@example.com","password":"correct horse battery staple"}`,
	))
	cookies := signUp.Result().Cookies()
	if signUp.Code != http.StatusCreated || len(cookies) != 1 {
		t.Fatalf("sign up: status=%d body=%s", signUp.Code, signUp.Body.String())
	}

	revokeRequest := newAuthRequest("/api/auth/revoke-sessions", "")
	revokeRequest.AddCookie(cookies[0])
	revokedResponse := httptest.NewRecorder()
	auth.Handler().ServeHTTP(revokedResponse, revokeRequest)
	if revokedResponse.Code != http.StatusNoContent {
		t.Fatalf("revoke all with broken cache: status=%d body=%s",
			revokedResponse.Code, revokedResponse.Body.String())
	}
	if sessions.record.RevokedAt == nil {
		t.Fatal("durable session was not revoked")
	}
	revokedID := sessions.record.ID

	sessionRequest := httptest.NewRequest(http.MethodGet, "/api/auth/session", nil)
	sessionRequest.AddCookie(cookies[0])
	sessionResponse := httptest.NewRecorder()
	auth.Handler().ServeHTTP(sessionResponse, sessionRequest)
	if sessionResponse.Code != http.StatusUnauthorized {
		t.Fatalf("resolve revoked cookie with stale cache entry: status=%d, want 401",
			sessionResponse.Code)
	}

	signedInCookies := auth.signInCookie(t)
	listRequest := httptest.NewRequest(http.MethodGet, "/api/auth/list-sessions", nil)
	listRequest.AddCookie(signedInCookies)
	listResponse := httptest.NewRecorder()
	auth.Handler().ServeHTTP(listResponse, listRequest)
	var listed sessionsResponse
	if err := json.Unmarshal(listResponse.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode sessions: %v", err)
	}
	for _, session := range listed.Sessions {
		if session.ID == revokedID {
			t.Fatal("revoked session still listed after revoke all")
		}
	}
}

func (auth *Auth) signInCookie(t *testing.T) *http.Cookie {
	t.Helper()
	response := httptest.NewRecorder()
	auth.Handler().ServeHTTP(response, newAuthRequest(
		"/api/auth/sign-in",
		`{"email":"owner@example.com","password":"correct horse battery staple"}`,
	))
	if response.Code != http.StatusOK {
		t.Fatalf("sign in: status=%d body=%s", response.Code, response.Body.String())
	}
	cookies := response.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("sign in returned %d cookies, want 1", len(cookies))
	}
	return cookies[0]
}
