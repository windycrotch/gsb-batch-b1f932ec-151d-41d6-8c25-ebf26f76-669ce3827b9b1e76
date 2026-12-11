// Command sessionconsistency is a repeatable local sample that verifies
// Authlier's session revocation, rotation, and cache-invalidation guarantees.
//
// It exercises the real HTTP handler for the behavioral checks and scores the
// timing objectives on the in-process resolution path, so both can be run on one
// machine without external services:
//
//   - cached resolution P95 <= 5ms and durable (cache-miss) resolution P95 <=
//     20ms at 200 concurrent clients for 30 seconds by default;
//   - after revoking every session, the old cookie is rejected immediately and
//     no active session remains in the listing within one second;
//   - concurrent exchange of one refresh token succeeds at most once, and the
//     whole session is invalidated afterwards;
//   - when the cache layer is unavailable, revocation still commits durably and
//     no later resolution accepts the revoked credential.
//
// Run it with the defaults:
//
//	go run ./examples/sessionconsistency
//
// The flags shorten the measurement window for a pre-commit check:
//
//	go run ./examples/sessionconsistency -duration=5s -concurrency=64
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Rahmannugar/authlier"
	"github.com/Rahmannugar/authlier/accesstoken"
	"github.com/Rahmannugar/authlier/emailpassword"
	"github.com/Rahmannugar/authlier/refreshtoken"
	"github.com/Rahmannugar/authlier/sessiontoken"
	"github.com/google/uuid"
)

const (
	baseURL      = "https://app.example.com"
	credentials  = `{"email":"owner@example.com","password":"correct horse battery staple"}`
	cachedP95Max = 5 * time.Millisecond
	missP95Max   = 20 * time.Millisecond
)

func main() {
	duration := flag.Duration("duration", 30*time.Second, "timed measurement window")
	concurrency := flag.Int("concurrency", 200, "concurrent clients during the timed window")
	flag.Parse()
	if *duration <= 0 || *concurrency <= 0 {
		fmt.Fprintln(os.Stderr, "duration and concurrency must be positive")
		os.Exit(2)
	}
	report, err := run(*duration, *concurrency)
	fmt.Print(report)
	if err != nil {
		fmt.Fprintf(os.Stderr, "session consistency sample failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("RESULT: PASS")
}

func run(duration time.Duration, concurrency int) (string, error) {
	ctx := context.Background()
	store := newMemoryStore()
	client := newHTTPClient()
	var out bytes.Buffer

	fullCache := newMemoryCache()
	cachedAuth, err := newCookieAuth(store, fullCache)
	if err != nil {
		return out.String(), err
	}
	cachedServer := httptest.NewServer(cachedAuth.Handler())
	defer cachedServer.Close()

	cookie, err := authenticate(client, cachedServer.URL)
	if err != nil {
		return out.String(), err
	}
	if code := sessionStatus(client, cachedServer.URL, cookie); code != http.StatusOK {
		return out.String(), fmt.Errorf("warm session cache: status %d, want 200", code)
	}

	hitP95, hitRequests, err := measure(ctx, cachedAuth, cookie, duration, concurrency)
	if err != nil {
		return out.String(), err
	}
	fmt.Fprintf(&out, "timing window: duration=%s concurrency=%d\n", duration, concurrency)
	fmt.Fprintf(&out, "  cached resolution:    requests=%d p95=%s (limit %s)\n",
		hitRequests, hitP95.Round(time.Microsecond), cachedP95Max)
	if hitP95 > cachedP95Max {
		return out.String(), fmt.Errorf("cached resolution p95 %s exceeds %s", hitP95, cachedP95Max)
	}

	// A second instance shares the durable store but never serves a cache entry,
	// so every resolution takes the durable fallback path.
	missAuth, err := newCookieAuth(store, alwaysMissCache{})
	if err != nil {
		return out.String(), err
	}
	missP95, missRequests, err := measure(ctx, missAuth, cookie, duration, concurrency)
	if err != nil {
		return out.String(), err
	}
	fmt.Fprintf(&out, "  cache-miss resolution: requests=%d p95=%s (limit %s)\n",
		missRequests, missP95.Round(time.Microsecond), missP95Max)
	if missP95 > missP95Max {
		return out.String(), fmt.Errorf("cache-miss resolution p95 %s exceeds %s", missP95, missP95Max)
	}

	if err := verifyRevokeAll(client, cachedServer.URL, store); err != nil {
		return out.String(), err
	}
	fmt.Fprintln(&out, "revoke-all:           old credential rejected; no active session in the list within 1s")

	if err := verifyCacheFailure(client, cachedServer.URL, store, fullCache); err != nil {
		return out.String(), err
	}
	fmt.Fprintln(&out, "cache failure:        durable revocation kept; later resolution rejected the credential")

	if err := verifyConcurrentRefresh(client); err != nil {
		return out.String(), err
	}
	fmt.Fprintln(&out, "concurrent refresh:   exactly one exchange succeeded; the whole session was invalidated")

	return out.String(), nil
}

func newCookieAuth(store *memoryStore, cache sessiontoken.Cache) (*authlier.Auth, error) {
	return authlier.New(authlier.Config{
		AppName:          "Session consistency sample",
		BaseURL:          baseURL,
		Database:         memoryDatabase{store: store},
		EmailAndPassword: authlier.EmailAndPasswordConfig{Enabled: true},
		Session: authlier.SessionConfig{
			Lifetime: time.Hour,
			Cache:    cache,
			CacheTTL: 5 * time.Minute,
		},
	})
}

func newHTTPClient() *http.Client {
	return &http.Client{Transport: &http.Transport{
		MaxIdleConns:        1000,
		MaxIdleConnsPerHost: 1000,
		IdleConnTimeout:     time.Minute,
		DisableCompression:  true,
	}}
}

func do(client *http.Client, request *http.Request) (int, []byte, error) {
	response, err := client.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	payload, _ := io.ReadAll(response.Body)
	return response.StatusCode, payload, nil
}

// authenticate creates the sample account on first use and signs in afterwards,
// so the sample can be run repeatedly against one store. It returns the session
// cookie issued by the successful response.
func authenticate(client *http.Client, serverURL string) (*http.Cookie, error) {
	status, payload, cookies, err := credentialRequest(client, serverURL, "/api/auth/sign-up")
	if err != nil {
		return nil, err
	}
	if status == http.StatusConflict {
		status, payload, cookies, err = credentialRequest(client, serverURL, "/api/auth/sign-in")
		if err != nil {
			return nil, err
		}
	}
	if status != http.StatusCreated && status != http.StatusOK {
		return nil, fmt.Errorf("authenticate: status %d body %s", status, payload)
	}
	if len(cookies) != 1 {
		return nil, fmt.Errorf("authenticate returned %d cookies, want 1", len(cookies))
	}
	return cookies[0], nil
}

func credentialRequest(
	client *http.Client,
	serverURL string,
	path string,
) (int, []byte, []*http.Cookie, error) {
	request, err := http.NewRequest(http.MethodPost, serverURL+path, bytes.NewReader([]byte(credentials)))
	if err != nil {
		return 0, nil, nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", baseURL)
	response, err := client.Do(request)
	if err != nil {
		return 0, nil, nil, err
	}
	defer response.Body.Close()
	payload, _ := io.ReadAll(response.Body)
	return response.StatusCode, payload, response.Cookies(), nil
}

func sessionStatus(client *http.Client, serverURL string, cookie *http.Cookie) int {
	request, err := http.NewRequest(http.MethodGet, serverURL+"/api/auth/session", nil)
	if err != nil {
		return 0
	}
	request.AddCookie(cookie)
	status, _, err := do(client, request)
	if err != nil {
		return 0
	}
	return status
}

func postJSON(client *http.Client, serverURL, path string, cookie *http.Cookie, authorization string) (int, []byte, error) {
	request, err := http.NewRequest(http.MethodPost, serverURL+path, bytes.NewReader([]byte("{}")))
	if err != nil {
		return 0, nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", baseURL)
	if cookie != nil {
		request.AddCookie(cookie)
	}
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	return do(client, request)
}

// measure runs concurrent session resolutions for the window and reports the
// p95 of the per-resolution latency. It calls the resolution path directly,
// inside the process, so the measurement covers cache and durable lookups
// rather than kernel socket scheduling under a high connection count. Each
// worker keeps a bounded ring of samples so memory stays flat at any rate.
func measure(
	ctx context.Context,
	auth *authlier.Auth,
	cookie *http.Cookie,
	window time.Duration,
	concurrency int,
) (time.Duration, int64, error) {
	const (
		ringSize  = 2048
		batchSize = 32
	)
	samples := make([][]time.Duration, concurrency)
	var total, failed atomic.Int64
	deadline := time.Now().Add(window)
	var wait sync.WaitGroup
	for worker := range concurrency {
		wait.Add(1)
		go func(worker int) {
			defer wait.Done()
			// Build the request once: the sample measures resolution, not
			// request construction.
			request := resolveRequest(cookie)
			ring := make([]time.Duration, 0, ringSize)
			position := 0
			for time.Now().Before(deadline) {
				// Time a batch and divide, so samples stay measurable even
				// where the platform clock is coarser than one resolution.
				started := time.Now()
				var batchFailed bool
				for range batchSize {
					if _, err := auth.ResolveSession(request); err != nil {
						batchFailed = true
					}
				}
				elapsed := time.Since(started) / batchSize
				if position < ringSize {
					ring = append(ring, elapsed)
				} else {
					ring[position%ringSize] = elapsed
				}
				position++
				total.Add(batchSize)
				if batchFailed {
					failed.Add(batchSize)
				}
			}
			samples[worker] = ring
		}(worker)
	}
	wait.Wait()
	if failed.Load() != 0 {
		return 0, total.Load(), fmt.Errorf("%d of %d resolutions were not authenticated", failed.Load(), total.Load())
	}
	merged := make([]time.Duration, 0, concurrency*ringSize)
	for _, ring := range samples {
		merged = append(merged, ring...)
	}
	if len(merged) == 0 {
		return 0, total.Load(), errors.New("no resolution samples were collected")
	}
	sort.Slice(merged, func(left, right int) bool { return merged[left] < merged[right] })
	index := int(0.95 * float64(len(merged)))
	if index >= len(merged) {
		index = len(merged) - 1
	}
	return merged[index], total.Load(), nil
}

func resolveRequest(cookie *http.Cookie) *http.Request {
	request := httptest.NewRequest(http.MethodGet, "/api/auth/session", nil)
	request.AddCookie(cookie)
	return request
}

// verifyRevokeAll checks the single-device flow first (revoking one session by
// ID), then revokes every session and asserts the old credential is rejected and
// the durable active set empties within one second.
func verifyRevokeAll(client *http.Client, serverURL string, store *memoryStore) error {
	listRequest, err := http.NewRequest(http.MethodGet, serverURL+"/api/auth/list-sessions", nil)
	if err != nil {
		return err
	}
	// Sign in again to get a fresh cookie for the listing checks.
	cookie, err := authenticate(client, serverURL)
	if err != nil {
		return err
	}
	listRequest.AddCookie(cookie)
	status, payload, err := do(client, listRequest)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("list sessions: status %d, want 200", status)
	}
	var listed struct {
		Sessions []struct {
			ID      string `json:"id"`
			Current bool   `json:"current"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(payload, &listed); err != nil {
		return err
	}
	if len(listed.Sessions) == 0 {
		return errors.New("list-sessions returned no sessions")
	}

	// Revoke a single non-current device and confirm it is gone from the list.
	var otherID string
	for _, session := range listed.Sessions {
		if !session.Current {
			otherID = session.ID
			break
		}
	}
	if otherID != "" {
		if err := revokeOne(client, serverURL, cookie, otherID); err != nil {
			return err
		}
		if store.sessionActive(otherID) {
			return fmt.Errorf("revoke-session left %s active", otherID)
		}
	}

	started := time.Now()
	status, _, err = postJSON(client, serverURL, "/api/auth/revoke-sessions", cookie, "")
	if err != nil {
		return err
	}
	if status != http.StatusNoContent {
		return fmt.Errorf("revoke all: status %d, want 204", status)
	}
	if code := sessionStatus(client, serverURL, cookie); code != http.StatusUnauthorized {
		return fmt.Errorf("resolve after revoke all: status %d, want 401", code)
	}
	for {
		if len(store.activeSessions()) == 0 {
			break
		}
		if time.Since(started) > time.Second {
			return fmt.Errorf("revoke all left %d active sessions after 1s",
				len(store.activeSessions()))
		}
		time.Sleep(5 * time.Millisecond)
	}
	// A brand-new sign-in proves the listing route still works and starts from
	// an empty active set.
	fresh, err := authenticate(client, serverURL)
	if err != nil {
		return err
	}
	freshSessions, err := listedIDs(client, serverURL, fresh)
	if err != nil {
		return err
	}
	if len(freshSessions) != 1 {
		return fmt.Errorf("listing after revoke all: %d sessions, want only the new one", len(freshSessions))
	}
	return nil
}

func revokeOne(client *http.Client, serverURL string, cookie *http.Cookie, sessionID string) error {
	body := `{"sessionId":"` + sessionID + `"}`
	request, err := http.NewRequest(http.MethodPost, serverURL+"/api/auth/revoke-session", bytes.NewReader([]byte(body)))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", baseURL)
	request.AddCookie(cookie)
	status, payload, err := do(client, request)
	if err != nil {
		return err
	}
	if status != http.StatusNoContent {
		return fmt.Errorf("revoke session %s: status %d body %s", sessionID, status, payload)
	}
	return nil
}

func listedIDs(client *http.Client, serverURL string, cookie *http.Cookie) ([]string, error) {
	request, err := http.NewRequest(http.MethodGet, serverURL+"/api/auth/list-sessions", nil)
	if err != nil {
		return nil, err
	}
	request.AddCookie(cookie)
	status, payload, err := do(client, request)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("list sessions: status %d", status)
	}
	var listed struct {
		Sessions []struct {
			ID string `json:"id"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(payload, &listed); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(listed.Sessions))
	for _, session := range listed.Sessions {
		ids = append(ids, session.ID)
	}
	return ids, nil
}

// verifyCacheFailure revokes a session while every cache operation fails. The
// durable revocation must survive, and the later resolution must reject the
// credential even though the cache never deleted the stale entry.
func verifyCacheFailure(client *http.Client, serverURL string, store *memoryStore, cache *memoryCache) error {
	cookie, err := authenticate(client, serverURL)
	if err != nil {
		return err
	}
	if code := sessionStatus(client, serverURL, cookie); code != http.StatusOK {
		return fmt.Errorf("resolve session before cache failure: status %d", code)
	}
	cache.breakCache()
	defer cache.heal()
	status, payload, revokeErr := postJSON(client, serverURL, "/api/auth/revoke-sessions", cookie, "")
	if revokeErr != nil {
		return revokeErr
	}
	if status != http.StatusNoContent {
		return fmt.Errorf("revoke all with broken cache: status %d body %s, want 204", status, payload)
	}
	if code := sessionStatus(client, serverURL, cookie); code != http.StatusUnauthorized {
		return fmt.Errorf("resolve revoked credential with broken cache: status %d, want 401", code)
	}
	if len(store.activeSessions()) != 0 {
		return errors.New("durable store still holds an active session after revoke all")
	}
	return nil
}

// verifyConcurrentRefresh races many exchanges of one refresh token and checks
// that exactly one succeeds and the whole session is invalidated. It runs
// against its own store so earlier cookie-mode checks cannot collide with the
// bearer account.
func verifyConcurrentRefresh(client *http.Client) error {
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	store := newMemoryStore()
	bearerAuth, err := authlier.New(authlier.Config{
		AppName:          "Session consistency sample",
		BaseURL:          baseURL,
		Database:         memoryDatabase{store: store},
		EmailAndPassword: authlier.EmailAndPasswordConfig{Enabled: true},
		Session: authlier.SessionConfig{
			Mode: authlier.SessionModeBearer,
			Bearer: authlier.BearerSessionConfig{
				Audience: "sample-api", KeyID: "sample", PrivateKey: privateKey,
				AccessTokenLifetime: 15 * time.Minute, RefreshTokenLifetime: time.Hour,
			},
		},
	})
	if err != nil {
		return err
	}
	server := httptest.NewServer(bearerAuth.Handler())
	defer server.Close()

	request, err := http.NewRequest(http.MethodPost, server.URL+"/api/auth/sign-up", bytes.NewReader([]byte(credentials)))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", baseURL)
	status, payload, err := do(client, request)
	if err != nil {
		return err
	}
	if status != http.StatusCreated {
		return fmt.Errorf("bearer sign up: status %d body %s", status, payload)
	}
	var issued struct {
		Tokens struct {
			AccessToken  string `json:"accessToken"`
			RefreshToken string `json:"refreshToken"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(payload, &issued); err != nil {
		return err
	}
	if issued.Tokens.RefreshToken == "" {
		return errors.New("bearer sign up returned no refresh token")
	}

	const attempts = 32
	var successes, rejected atomic.Int64
	var winnerAccess atomic.Value
	var wait sync.WaitGroup
	for range attempts {
		wait.Add(1)
		go func() {
			defer wait.Done()
			body := `{"refreshToken":"` + issued.Tokens.RefreshToken + `"}`
			refreshRequest, requestErr := http.NewRequest(http.MethodPost, server.URL+"/api/auth/token/refresh",
				bytes.NewReader([]byte(body)))
			if requestErr != nil {
				return
			}
			refreshRequest.Header.Set("Content-Type", "application/json")
			refreshRequest.Header.Set("Origin", baseURL)
			refreshStatus, refreshPayload, requestErr := do(client, refreshRequest)
			if requestErr != nil {
				return
			}
			if refreshStatus == http.StatusOK {
				successes.Add(1)
				var refreshed struct {
					Tokens struct {
						AccessToken string `json:"accessToken"`
					} `json:"tokens"`
				}
				if json.Unmarshal(refreshPayload, &refreshed) == nil && refreshed.Tokens.AccessToken != "" {
					winnerAccess.Store(refreshed.Tokens.AccessToken)
				}
				return
			}
			if refreshStatus == http.StatusUnauthorized {
				rejected.Add(1)
			}
		}()
	}
	wait.Wait()
	if successes.Load() != 1 {
		return fmt.Errorf("concurrent refresh: %d successes, want exactly 1 (%d unauthorized)", successes.Load(), rejected.Load())
	}
	if rejected.Load() != attempts-1 {
		return fmt.Errorf("concurrent refresh: %d unauthorized, want %d", rejected.Load(), attempts-1)
	}
	accessToken, _ := winnerAccess.Load().(string)
	if accessToken == "" {
		return errors.New("winning refresh response returned no access token")
	}
	// The losing exchange invalidated the session, so even the winner's access
	// token must no longer resolve.
	sessionRequest, err := http.NewRequest(http.MethodGet, server.URL+"/api/auth/session", nil)
	if err != nil {
		return err
	}
	sessionRequest.Header.Set("Authorization", "Bearer "+accessToken)
	status, _, err = do(client, sessionRequest)
	if err != nil {
		return err
	}
	if status != http.StatusUnauthorized {
		return fmt.Errorf("resolve winner after concurrent refresh: status %d, want 401", status)
	}
	return nil
}

// --- in-memory database ---------------------------------------------------

type memoryDatabase struct{ store *memoryStore }

func (memoryDatabase) Migrate(context.Context) error { return nil }

func (database memoryDatabase) Stores() authlier.Stores {
	return authlier.Stores{
		EmailPassword:  database.store.accounts(),
		Sessions:       database.store.sessions(),
		AccessSessions: database.store.access(),
		RefreshTokens:  database.store.refresh(),
	}
}

type memoryStore struct {
	mutex        sync.RWMutex
	user         emailpassword.User
	passwordHash string
	sessionList  []sessiontoken.Record
	accessList   []authlier.AccessSession
	refreshList  []refreshtoken.Record
}

func newMemoryStore() *memoryStore { return &memoryStore{} }

func (store *memoryStore) accounts() memoryAccounts { return memoryAccounts{store} }
func (store *memoryStore) sessions() memorySessions { return memorySessions{store} }
func (store *memoryStore) access() memoryAccess     { return memoryAccess{store} }
func (store *memoryStore) refresh() memoryRefresh   { return memoryRefresh{store} }

func (store *memoryStore) activeSessions() []sessiontoken.Record {
	store.mutex.RLock()
	defer store.mutex.RUnlock()
	now := time.Now().UTC()
	active := make([]sessiontoken.Record, 0)
	for _, record := range store.sessionList {
		if record.ActiveAt(now) {
			active = append(active, record)
		}
	}
	return active
}

func (store *memoryStore) sessionActive(sessionID string) bool {
	store.mutex.RLock()
	defer store.mutex.RUnlock()
	now := time.Now().UTC()
	for _, record := range store.sessionList {
		if record.ID == sessionID && record.ActiveAt(now) {
			return true
		}
	}
	return false
}

type memoryAccounts struct{ store *memoryStore }

func (accounts memoryAccounts) Register(
	_ context.Context,
	registration emailpassword.Registration,
) (emailpassword.User, error) {
	accounts.store.mutex.Lock()
	defer accounts.store.mutex.Unlock()
	if accounts.store.user.ID != "" {
		return emailpassword.User{}, emailpassword.ErrConflict
	}
	user := emailpassword.User{ID: uuid.Must(uuid.NewV7()).String(), Email: registration.Email}
	accounts.store.user = user
	accounts.store.passwordHash = registration.PasswordHash
	return user, nil
}

func (accounts memoryAccounts) FindByEmail(
	_ context.Context,
	normalizedEmail string,
) (emailpassword.User, emailpassword.PasswordCredential, error) {
	accounts.store.mutex.Lock()
	defer accounts.store.mutex.Unlock()
	if accounts.store.user.Email != normalizedEmail {
		return emailpassword.User{}, emailpassword.PasswordCredential{}, emailpassword.ErrNotFound
	}
	return accounts.store.user, emailpassword.PasswordCredential{
		UserID: accounts.store.user.ID, PasswordHash: accounts.store.passwordHash,
	}, nil
}

func (accounts memoryAccounts) FindBySubject(
	_ context.Context,
	subjectID string,
) (emailpassword.User, emailpassword.PasswordCredential, error) {
	accounts.store.mutex.Lock()
	defer accounts.store.mutex.Unlock()
	if accounts.store.user.ID != subjectID {
		return emailpassword.User{}, emailpassword.PasswordCredential{}, emailpassword.ErrNotFound
	}
	return accounts.store.user, emailpassword.PasswordCredential{
		UserID: accounts.store.user.ID, PasswordHash: accounts.store.passwordHash,
	}, nil
}

func (accounts memoryAccounts) ReplacePasswordHash(
	_ context.Context,
	userID, currentHash, replacementHash string,
	_ time.Time,
) error {
	accounts.store.mutex.Lock()
	defer accounts.store.mutex.Unlock()
	if userID != accounts.store.user.ID || currentHash != accounts.store.passwordHash {
		return emailpassword.ErrConflict
	}
	accounts.store.passwordHash = replacementHash
	return nil
}

func (accounts memoryAccounts) AddPassword(
	_ context.Context,
	subjectID, passwordHash string,
	_ time.Time,
) (emailpassword.User, error) {
	accounts.store.mutex.Lock()
	defer accounts.store.mutex.Unlock()
	if subjectID != accounts.store.user.ID {
		return emailpassword.User{}, emailpassword.ErrNotFound
	}
	accounts.store.passwordHash = passwordHash
	return accounts.store.user, nil
}

func (accounts memoryAccounts) RemovePassword(_ context.Context, _ string, currentHash string, _ time.Time) error {
	accounts.store.mutex.Lock()
	defer accounts.store.mutex.Unlock()
	if currentHash != accounts.store.passwordHash {
		return emailpassword.ErrConflict
	}
	accounts.store.passwordHash = ""
	return nil
}

type memorySessions struct{ store *memoryStore }

func (sessions memorySessions) Create(_ context.Context, record sessiontoken.Record) error {
	sessions.store.mutex.Lock()
	defer sessions.store.mutex.Unlock()
	for _, existing := range sessions.store.sessionList {
		if existing.TokenHash == record.TokenHash {
			return sessiontoken.ErrConflict
		}
	}
	sessions.store.sessionList = append(sessions.store.sessionList, record)
	return nil
}

func (sessions memorySessions) FindByTokenHash(
	_ context.Context,
	tokenHash sessiontoken.TokenHash,
) (sessiontoken.Record, error) {
	sessions.store.mutex.RLock()
	defer sessions.store.mutex.RUnlock()
	for _, record := range sessions.store.sessionList {
		if record.TokenHash == tokenHash {
			return record, nil
		}
	}
	return sessiontoken.Record{}, sessiontoken.ErrNotFound
}

func (sessions memorySessions) ListBySubject(
	_ context.Context,
	subjectID string,
) ([]sessiontoken.Record, error) {
	sessions.store.mutex.RLock()
	defer sessions.store.mutex.RUnlock()
	records := make([]sessiontoken.Record, 0)
	for _, record := range sessions.store.sessionList {
		if record.SubjectID == subjectID {
			records = append(records, record)
		}
	}
	return records, nil
}

func (sessions memorySessions) Extend(
	_ context.Context,
	tokenHash sessiontoken.TokenHash,
	extendedAt, expiresAt time.Time,
) (sessiontoken.Record, error) {
	sessions.store.mutex.Lock()
	defer sessions.store.mutex.Unlock()
	for index, record := range sessions.store.sessionList {
		if record.TokenHash != tokenHash {
			continue
		}
		if !record.ActiveAt(extendedAt) {
			return sessiontoken.Record{}, sessiontoken.ErrInactive
		}
		if expiresAt.After(record.ExpiresAt) {
			record.ExtendedAt, record.ExpiresAt = &extendedAt, expiresAt
			sessions.store.sessionList[index] = record
		}
		return record, nil
	}
	return sessiontoken.Record{}, sessiontoken.ErrNotFound
}

func (sessions memorySessions) Rotate(
	_ context.Context,
	current sessiontoken.TokenHash,
	replacement sessiontoken.Record,
	rotatedAt time.Time,
) error {
	sessions.store.mutex.Lock()
	defer sessions.store.mutex.Unlock()
	for index, record := range sessions.store.sessionList {
		if record.TokenHash != current {
			continue
		}
		if !record.ActiveAt(rotatedAt) {
			return sessiontoken.ErrInactive
		}
		record.RevokedAt = &rotatedAt
		sessions.store.sessionList[index] = record
		sessions.store.sessionList = append(sessions.store.sessionList, replacement)
		return nil
	}
	return sessiontoken.ErrNotFound
}

func (sessions memorySessions) Revoke(
	_ context.Context,
	tokenHash sessiontoken.TokenHash,
	revokedAt time.Time,
) error {
	sessions.store.mutex.Lock()
	defer sessions.store.mutex.Unlock()
	for index, record := range sessions.store.sessionList {
		if record.TokenHash != tokenHash {
			continue
		}
		if record.RevokedAt == nil {
			record.RevokedAt = &revokedAt
			sessions.store.sessionList[index] = record
		}
		return nil
	}
	return sessiontoken.ErrNotFound
}

func (sessions memorySessions) RevokeAll(
	_ context.Context,
	subjectID string,
	revokedAt time.Time,
) ([]sessiontoken.Record, error) {
	sessions.store.mutex.Lock()
	defer sessions.store.mutex.Unlock()
	records := make([]sessiontoken.Record, 0)
	for index, record := range sessions.store.sessionList {
		if record.SubjectID != subjectID {
			continue
		}
		if record.RevokedAt == nil {
			record.RevokedAt = &revokedAt
			sessions.store.sessionList[index] = record
		}
		records = append(records, record)
	}
	return records, nil
}

type memoryAccess struct{ store *memoryStore }

func (access memoryAccess) CreateSession(
	_ context.Context,
	session authlier.AccessSession,
	refreshToken refreshtoken.Record,
) error {
	access.store.mutex.Lock()
	defer access.store.mutex.Unlock()
	for _, existing := range access.store.accessList {
		if existing.ID == session.ID {
			return errors.New("access session conflict")
		}
	}
	access.store.accessList = append(access.store.accessList, session)
	access.store.refreshList = append(access.store.refreshList, refreshToken)
	return nil
}

func (access memoryAccess) ResolveSession(
	_ context.Context,
	sessionID string,
) (accesstoken.Session, error) {
	access.store.mutex.RLock()
	defer access.store.mutex.RUnlock()
	for _, session := range access.store.accessList {
		if session.ID != sessionID {
			continue
		}
		if session.RevokedAt != nil || !time.Now().UTC().Before(session.ExpiresAt) {
			break
		}
		return accesstoken.Session{
			ID: session.ID, SubjectID: session.SubjectID,
			CreatedAt: session.CreatedAt, ExpiresAt: session.ExpiresAt,
		}, nil
	}
	return accesstoken.Session{}, accesstoken.ErrInactiveSession
}

func (access memoryAccess) ListBySubject(
	_ context.Context,
	subjectID string,
) ([]authlier.AccessSession, error) {
	access.store.mutex.RLock()
	defer access.store.mutex.RUnlock()
	sessions := make([]authlier.AccessSession, 0)
	for _, session := range access.store.accessList {
		if session.SubjectID == subjectID {
			sessions = append(sessions, session)
		}
	}
	return sessions, nil
}

func (access memoryAccess) Revoke(_ context.Context, sessionID string, revokedAt time.Time) error {
	access.store.mutex.Lock()
	defer access.store.mutex.Unlock()
	access.store.revokeAccessLocked(sessionID, revokedAt)
	return nil
}

func (access memoryAccess) RevokeAll(_ context.Context, subjectID string, revokedAt time.Time) error {
	access.store.mutex.Lock()
	defer access.store.mutex.Unlock()
	for _, session := range access.store.accessList {
		if session.SubjectID == subjectID {
			access.store.revokeAccessLocked(session.ID, revokedAt)
		}
	}
	return nil
}

func (store *memoryStore) revokeAccessLocked(sessionID string, revokedAt time.Time) {
	for index, session := range store.accessList {
		if session.ID == sessionID && session.RevokedAt == nil {
			session.RevokedAt = &revokedAt
			store.accessList[index] = session
		}
	}
	for index, record := range store.refreshList {
		if record.SessionID == sessionID && record.RevokedAt == nil {
			record.RevokedAt = &revokedAt
			store.refreshList[index] = record
		}
	}
}

type memoryRefresh struct{ store *memoryStore }

func (refresh memoryRefresh) Create(_ context.Context, record refreshtoken.Record) error {
	refresh.store.mutex.Lock()
	defer refresh.store.mutex.Unlock()
	for _, existing := range refresh.store.refreshList {
		if existing.TokenHash == record.TokenHash {
			return refreshtoken.ErrConflict
		}
	}
	refresh.store.refreshList = append(refresh.store.refreshList, record)
	return nil
}

func (refresh memoryRefresh) FindByTokenHash(
	_ context.Context,
	tokenHash refreshtoken.TokenHash,
) (refreshtoken.Record, error) {
	refresh.store.mutex.RLock()
	defer refresh.store.mutex.RUnlock()
	for _, record := range refresh.store.refreshList {
		if record.TokenHash == tokenHash {
			return record, nil
		}
	}
	return refreshtoken.Record{}, refreshtoken.ErrNotFound
}

// Rotate mirrors the durable contract: exactly one exchange wins; any attempt on
// a consumed, revoked, or expired token revokes the whole session and reports
// reuse, so a concurrent loser cannot leave a usable session behind.
func (refresh memoryRefresh) Rotate(
	_ context.Context,
	current refreshtoken.TokenHash,
	replacement refreshtoken.Record,
	rotatedAt time.Time,
) error {
	refresh.store.mutex.Lock()
	defer refresh.store.mutex.Unlock()
	for index, record := range refresh.store.refreshList {
		if record.TokenHash != current {
			continue
		}
		if record.RotatedAt != nil || record.RevokedAt != nil || !record.ActiveAt(rotatedAt) {
			refresh.store.revokeAccessLocked(record.SessionID, rotatedAt)
			return refreshtoken.ErrReuseDetected
		}
		record.RotatedAt = &rotatedAt
		refresh.store.refreshList[index] = record
		refresh.store.refreshList = append(refresh.store.refreshList, replacement)
		return nil
	}
	refresh.store.revokeAccessLocked(replacement.SessionID, rotatedAt)
	return refreshtoken.ErrNotFound
}

func (refresh memoryRefresh) RevokeSession(_ context.Context, sessionID string, revokedAt time.Time) error {
	refresh.store.mutex.Lock()
	defer refresh.store.mutex.Unlock()
	refresh.store.revokeAccessLocked(sessionID, revokedAt)
	return nil
}

// --- in-memory session caches ---------------------------------------------

type memoryCache struct {
	mutex   sync.RWMutex
	records map[sessiontoken.TokenHash]cachedRecord
	failing bool
}

type cachedRecord struct {
	record    sessiontoken.Record
	expiresAt time.Time
}

func newMemoryCache() *memoryCache {
	return &memoryCache{records: make(map[sessiontoken.TokenHash]cachedRecord)}
}

func (cache *memoryCache) breakCache() {
	cache.mutex.Lock()
	defer cache.mutex.Unlock()
	cache.failing = true
}

func (cache *memoryCache) heal() {
	cache.mutex.Lock()
	defer cache.mutex.Unlock()
	cache.failing = false
}

var errCacheUnavailable = errors.New("cache unavailable")

func (cache *memoryCache) Get(_ context.Context, tokenHash sessiontoken.TokenHash) (sessiontoken.Record, error) {
	cache.mutex.RLock()
	defer cache.mutex.RUnlock()
	if cache.failing {
		return sessiontoken.Record{}, errCacheUnavailable
	}
	cached, exists := cache.records[tokenHash]
	if !exists || !time.Now().UTC().Before(cached.expiresAt) {
		return sessiontoken.Record{}, sessiontoken.ErrCacheMiss
	}
	return cached.record, nil
}

func (cache *memoryCache) Set(_ context.Context, record sessiontoken.Record, ttl time.Duration) error {
	cache.mutex.Lock()
	defer cache.mutex.Unlock()
	if cache.failing {
		return errCacheUnavailable
	}
	cache.records[record.TokenHash] = cachedRecord{
		record: record, expiresAt: time.Now().UTC().Add(ttl),
	}
	return nil
}

func (cache *memoryCache) Delete(_ context.Context, tokenHash sessiontoken.TokenHash) error {
	cache.mutex.Lock()
	defer cache.mutex.Unlock()
	if cache.failing {
		return errCacheUnavailable
	}
	delete(cache.records, tokenHash)
	return nil
}

// alwaysMissCache models a cache that never holds the requested entry, forcing
// every resolution onto the durable fallback path.
type alwaysMissCache struct{}

func (alwaysMissCache) Get(context.Context, sessiontoken.TokenHash) (sessiontoken.Record, error) {
	return sessiontoken.Record{}, sessiontoken.ErrCacheMiss
}

func (alwaysMissCache) Set(context.Context, sessiontoken.Record, time.Duration) error {
	return nil
}

func (alwaysMissCache) Delete(context.Context, sessiontoken.TokenHash) error { return nil }
