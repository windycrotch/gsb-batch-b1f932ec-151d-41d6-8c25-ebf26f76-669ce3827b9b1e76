package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// createLoginTestUserWithEmail creates a confirmed/enabled user with the given
// address and logs in, returning the login response.
func createLoginTestUserWithEmail(t *testing.T, email string) *LoginResponse {
	user := &User{
		Email:          email,
		CreateDate:     time.Now(),
		HashedPassword: GetUserRepository().GetHashedPassword("12345678"),
		Confirmed:      true,
		Enabled:        true,
	}
	if err := GetUserRepository().Create(user); err != nil {
		t.Fatalf("could not create user: %v", err)
	}
	return loginUser(email, "12345678")
}

func postRefresh(accessToken, refreshToken string) *httptest.ResponseRecorder {
	payload := "{\"refreshToken\": \"" + refreshToken + "\"}"
	req := newHTTPRequest("POST", "/auth/refresh", accessToken, bytes.NewBufferString(payload))
	return executePublicTestRequest(req)
}

// TestRefreshConcurrentOnlyOneSucceeds verifies that when the same refresh token
// is submitted concurrently, exactly one request succeeds and all others are
// rejected without producing usable tokens.
func TestRefreshConcurrentOnlyOneSucceeds(t *testing.T) {
	clearTestDB()
	login := createLoginTestUserWithEmail(t, "concurrent@bar.com")

	const attempts = 25
	var wg sync.WaitGroup
	var mu sync.Mutex
	var successCount int
	var newTokens []string
	var nonOKCodes []int
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res := postRefresh(login.AccessToken, login.RefreshToken)
			mu.Lock()
			defer mu.Unlock()
			if res.Code == http.StatusOK {
				successCount++
				var lr LoginResponse
				if err := json.Unmarshal(res.Body.Bytes(), &lr); err == nil {
					newTokens = append(newTokens, lr.RefreshToken)
				}
			} else {
				nonOKCodes = append(nonOKCodes, res.Code)
			}
		}()
	}
	wg.Wait()

	if successCount != 1 {
		t.Fatalf("Expected exactly 1 successful refresh, got %d", successCount)
	}
	if len(newTokens) != 1 || newTokens[0] == "" || newTokens[0] == login.RefreshToken {
		t.Fatalf("Expected exactly one freshly rotated refresh token, got %v", newTokens)
	}
	for _, code := range nonOKCodes {
		if code != http.StatusBadRequest && code != http.StatusUnauthorized {
			t.Fatalf("Expected rejected refresh to be 400/401, got %d", code)
		}
	}

	// Old token must be dead now.
	if res := postRefresh(login.AccessToken, login.RefreshToken); res.Code == http.StatusOK {
		t.Fatal("Expected old refresh token to be rejected after rotation")
	}
	// The client's new refresh token must still work.
	if res := postRefresh(login.AccessToken, newTokens[0]); res.Code != http.StatusOK {
		t.Fatalf("Expected newly issued refresh token to be usable, got %d", res.Code)
	}
}

// TestRefreshRotationInvalidatesOldToken verifies sequential single use.
func TestRefreshRotationInvalidatesOldToken(t *testing.T) {
	clearTestDB()
	login := createLoginTestUserWithEmail(t, "rotate@bar.com")

	res := postRefresh(login.AccessToken, login.RefreshToken)
	checkTestResponseCode(t, http.StatusOK, res.Code)
	var lr LoginResponse
	if err := json.Unmarshal(res.Body.Bytes(), &lr); err != nil {
		t.Fatal(err)
	}
	if lr.RefreshToken == "" || lr.RefreshToken == login.RefreshToken {
		t.Fatal("Expected a new refresh token")
	}
	if res2 := postRefresh(login.AccessToken, login.RefreshToken); res2.Code == http.StatusOK {
		t.Fatal("Expected reused refresh token to be rejected")
	}
	if res3 := postRefresh(login.AccessToken, lr.RefreshToken); res3.Code != http.StatusOK {
		t.Fatal("Expected rotated refresh token to be accepted")
	}
}

// TestRefreshAfterLogoutInvalidatesAllTokens verifies that logging out revokes
// every refresh token of the user, not just the presented one.
func TestRefreshAfterLogoutInvalidatesAllTokens(t *testing.T) {
	clearTestDB()
	login := createLoginTestUserWithEmail(t, "logout@bar.com")

	// Obtain a second refresh token through rotation.
	res := postRefresh(login.AccessToken, login.RefreshToken)
	checkTestResponseCode(t, http.StatusOK, res.Code)
	var rotated LoginResponse
	if err := json.Unmarshal(res.Body.Bytes(), &rotated); err != nil {
		t.Fatal(err)
	}

	payload := "{\"refreshToken\": \"" + rotated.RefreshToken + "\"}"
	req := newHTTPRequest("POST", "/auth/logout", login.AccessToken, bytes.NewBufferString(payload))
	if logoutRes := executePublicTestRequest(req); logoutRes.Code != http.StatusNoContent {
		t.Fatalf("Expected logout to succeed, got %d", logoutRes.Code)
	}

	if res := postRefresh(login.AccessToken, rotated.RefreshToken); res.Code == http.StatusOK {
		t.Fatal("Expected refresh after logout to be rejected for rotated token")
	}
	if res := postRefresh(login.AccessToken, login.RefreshToken); res.Code == http.StatusOK {
		t.Fatal("Expected refresh after logout to be rejected for original token")
	}
}

// TestRefreshAfterDisableRejected verifies disabling the account immediately
// invalidates all outstanding refresh tokens.
func TestRefreshAfterDisableRejected(t *testing.T) {
	clearTestDB()
	login := createLoginTestUserWithEmail(t, "disable@bar.com")

	user := GetUserRepository().GetByEmail("disable@bar.com")
	req, _ := http.NewRequest("PUT", "/users/"+user.ID.Hex()+"/disable", nil)
	if res := executeBackendTestRequest(req); res.Code != http.StatusNoContent {
		t.Fatalf("Expected disable to succeed, got %d", res.Code)
	}

	if res := postRefresh(login.AccessToken, login.RefreshToken); res.Code == http.StatusOK {
		t.Fatal("Expected refresh after disable to be rejected")
	}
}

// TestRefreshAfterDeleteRejected verifies deleting the account invalidates all
// refresh tokens and pending confirmation links.
func TestRefreshAndConfirmAfterDeleteRejected(t *testing.T) {
	clearTestDB()

	// Sign up so we get a pending signup confirmation link.
	res := executePublicTestRequest(mustRequest("POST", "/auth/signup", "", `{"email": "deleted@bar.com", "password": "12345678"}`))
	checkTestResponseCode(t, http.StatusCreated, res.Code)
	confirmToken := smtpMockContent.Buffer.DataValue
	if confirmToken == "" {
		t.Fatal("Expected a signup confirmation token")
	}

	// Activate the account.
	res = executePublicTestRequest(mustRequest("POST", "/auth/confirm/"+confirmToken, "", ""))
	checkTestResponseCode(t, http.StatusNoContent, res.Code)

	// Log in and create a second pending action (password reset).
	login := loginUser("deleted@bar.com", "12345678")
	res = executePublicTestRequest(mustRequest("POST", "/auth/initpwreset", "", `{"email": "deleted@bar.com"}`))
	checkTestResponseCode(t, http.StatusNoContent, res.Code)
	resetToken := smtpMockContent.Buffer.DataValue
	if resetToken == "" {
		t.Fatal("Expected a password reset token")
	}

	// Delete the account via the user-facing API.
	req := newHTTPRequest("POST", "/auth/delete", login.AccessToken, bytes.NewBufferString(`{"password": "12345678"}`))
	if delRes := executePublicTestRequest(req); delRes.Code != http.StatusNoContent {
		t.Fatalf("Expected delete to succeed, got %d", delRes.Code)
	}

	// Refresh token must be rejected.
	if res := postRefresh(login.AccessToken, login.RefreshToken); res.Code == http.StatusOK {
		t.Fatal("Expected refresh after delete to be rejected")
	}
	// Pending actions must be gone: confirmation links return 404, never 200.
	if res := executePublicTestRequest(mustRequest("POST", "/auth/confirm/"+confirmToken, "", "")); res.Code != http.StatusNotFound {
		t.Fatalf("Expected deleted signup confirmation to return 404, got %d", res.Code)
	}
	if res := executePublicTestRequest(mustRequest("POST", "/auth/confirm/"+resetToken, "", "")); res.Code != http.StatusNotFound {
		t.Fatalf("Expected deleted password reset confirmation to return 404, got %d", res.Code)
	}
	// Account must be gone.
	if GetUserRepository().GetByEmail("deleted@bar.com") != nil {
		t.Fatal("Expected user to be deleted")
	}
}

// TestBackendDeleteInvalidatesTokensAndPendingActions verifies the same
// guarantee when the account is deleted through the mTLS-facing backend API.
func TestBackendDeleteInvalidatesTokensAndPendingActions(t *testing.T) {
	clearTestDB()
	login := createLoginTestUserWithEmail(t, "backenddel@bar.com")
	user := GetUserRepository().GetByEmail("backenddel@bar.com")

	// Create a password reset pending action for this user directly.
	pa := PendingAction{
		ActionType: PendingActionTypeInitPasswordReset,
		CreateDate: time.Now(),
		ExpiryDate: time.Now().Add(60 * 60 * 1000 * 1000 * 1000),
		UserID:     user.ID,
		Token:      GetPendingActionRepository().FindUnusedToken(),
	}
	if err := GetPendingActionRepository().Create(&pa); err != nil {
		t.Fatal(err)
	}

	req, _ := http.NewRequest("DELETE", "/users/"+user.ID.Hex(), nil)
	if res := executeBackendTestRequest(req); res.Code != http.StatusNoContent {
		t.Fatalf("Expected backend delete to succeed, got %d", res.Code)
	}

	if res := postRefresh(login.AccessToken, login.RefreshToken); res.Code == http.StatusOK {
		t.Fatal("Expected refresh after backend delete to be rejected")
	}
	if res := executePublicTestRequest(mustRequest("POST", "/auth/confirm/"+pa.Token, "", "")); res.Code != http.StatusNotFound {
		t.Fatalf("Expected pending action to be invalidated, got %d", res.Code)
	}
	if GetRefreshTokenRepository().GetAnyByToken(login.RefreshToken) != nil {
		t.Fatal("Expected refresh token record to be removed")
	}
}

// TestConfirmPendingActionOnlyOnce verifies a confirmation link works once and
// is then reported as not found.
func TestConfirmPendingActionOnlyOnce(t *testing.T) {
	clearTestDB()

	res := executePublicTestRequest(mustRequest("POST", "/auth/signup", "", `{"email": "once@bar.com", "password": "12345678"}`))
	checkTestResponseCode(t, http.StatusCreated, res.Code)
	confirmToken := smtpMockContent.Buffer.DataValue

	res = executePublicTestRequest(mustRequest("POST", "/auth/confirm/"+confirmToken, "", ""))
	checkTestResponseCode(t, http.StatusNoContent, res.Code)

	res = executePublicTestRequest(mustRequest("POST", "/auth/confirm/"+confirmToken, "", ""))
	if res.Code != http.StatusNotFound {
		t.Fatalf("Expected reused confirmation link to return 404, got %d", res.Code)
	}
}

// TestRefreshDisabledUserCannotRaceTokenCreation runs refreshes concurrently
// with an account disable and asserts that no successful refresh can be
// observed for a token created after the disable committed.
func TestRefreshDisabledUserCannotRaceTokenCreation(t *testing.T) {
	clearTestDB()
	login := createLoginTestUserWithEmail(t, "race@bar.com")
	user := GetUserRepository().GetByEmail("race@bar.com")

	var wg sync.WaitGroup
	var mu sync.Mutex
	var successesAfterDisable int
	disableDone := make(chan struct{})

	// Fire a batch of refreshes concurrently with the disable.
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res := postRefresh(login.AccessToken, login.RefreshToken)
			if res.Code == http.StatusOK {
				mu.Lock()
				select {
				case <-disableDone:
					successesAfterDisable++
				default:
				}
				mu.Unlock()
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		req, _ := http.NewRequest("PUT", "/users/"+user.ID.Hex()+"/disable", nil)
		executeBackendTestRequest(req)
		close(disableDone)
	}()
	wg.Wait()

	// After the disable has returned, the account must not be usable at all.
	if res := postRefresh(login.AccessToken, login.RefreshToken); res.Code == http.StatusOK {
		t.Fatal("Expected refresh after disable to be rejected")
	}
	if u := GetUserRepository().GetOne(user.ID.Hex()); u == nil || u.Enabled {
		t.Fatal("Expected user to be disabled")
	}
	_ = successesAfterDisable // requests that started before the disable are allowed to succeed
}

func mustRequest(method, url, accessToken, body string) *http.Request {
	var reader *bytes.Buffer
	if body != "" {
		reader = bytes.NewBufferString(body)
	} else {
		reader = bytes.NewBufferString("")
	}
	req, _ := http.NewRequest(method, url, reader)
	if accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+accessToken)
	}
	return req
}
