package permits

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/gin-gonic/gin"
)

/*
advancingClock returns a strictly increasing time on every call. The host's timer can have a
coarse resolution (notably Windows, where consecutive time.Now calls may be identical), which
would make an immediate renewal compute the same expiry and fail the "next must be later"
rule. HTTP tests therefore advance time themselves rather than depend on the wall clock.
*/
func advancingClock() func() time.Time {
	var ticks atomic.Int64
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	return func() time.Time { return base.Add(time.Duration(ticks.Add(1)) * time.Second) }
}

func newTestRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)

	log := slog.New(slog.NewJSONHandler(io.Discard, nil))
	svc := NewPermitService(NewMemoryRepository(), testPolicies).(*permitService)
	svc.now = advancingClock()
	router := gin.New()
	PermitRoutes(router.Group("/api/v1"), NewPermitHandler(svc, log))

	return router
}

/* A router whose service and repository are exposed, so a test can drive a lease sweep over HTTP */
func newTestRouterWithRepo() (*gin.Engine, PermitRepository, PermitService) {
	gin.SetMode(gin.TestMode)

	log := slog.New(slog.NewJSONHandler(io.Discard, nil))
	repo := NewMemoryRepository()
	svc := NewPermitService(repo, testPolicies).(*permitService)
	svc.now = advancingClock()
	router := gin.New()
	PermitRoutes(router.Group("/api/v1"), NewPermitHandler(svc, log))

	return router, repo, svc
}

func doRequest(router *gin.Engine, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)

	return rec
}

/* The /:id routes over real HTTP: the permit ID from the URL must bind and reach the service */
func TestPermitRoutes(t *testing.T) {
	router := newTestRouter()
	body := `{"tenant_id":"` + uuid.New().String() + `","product_id":"` + uuid.New().String() + `","resource":"pdf-parsing","idempotency_key":"op-1"}`

	rec := doRequest(router, http.MethodPost, "/api/v1/permits/acquire", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("acquire: want 201, got %d %s", rec.Code, rec.Body)
	}
	var granted AcquireResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &granted)
	if granted.Decision != DecisionAllow || granted.ID == "" {
		t.Fatalf("acquire: want decision ALLOW with a permit, got %s", rec.Body)
	}
	permit := granted.Permit

	/* Unknown resource: REJECT, not retryable */
	unknown := strings.Replace(body, "pdf-parsing", "no-such-resource", 1)
	rec = doRequest(router, http.MethodPost, "/api/v1/permits/acquire", unknown)
	var rejected AcquireRejectedResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &rejected)
	if rec.Code != http.StatusNotFound || rejected.Decision != DecisionReject || rejected.Retryable || rejected.Error.Code != "NOT_FOUND" {
		t.Errorf("acquire unknown resource: want 404 REJECT not retryable, got %d %s", rec.Code, rec.Body)
	}

	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/api/v1/permits/" + permit.ID, http.StatusOK},
		{http.MethodPost, "/api/v1/permits/" + permit.ID + "/renew", http.StatusOK},
		{http.MethodGet, "/api/v1/permits?tenant_id=" + permit.TenantID, http.StatusOK},
		{http.MethodPost, "/api/v1/permits/" + permit.ID + "/release", http.StatusOK},
		{http.MethodPost, "/api/v1/permits/" + permit.ID + "/renew", http.StatusConflict},
		{http.MethodGet, "/api/v1/permits/not-a-uuid", http.StatusBadRequest},
		{http.MethodGet, "/api/v1/permits?status=bogus", http.StatusBadRequest},
		{http.MethodGet, "/api/v1/permits?cursor=abc", http.StatusBadRequest},
	} {
		if rec := doRequest(router, tc.method, tc.path, ""); rec.Code != tc.want {
			t.Errorf("%s %s: want %d, got %d %s", tc.method, tc.path, tc.want, rec.Code, rec.Body)
		}
	}
}

/* The expired state is visible through the real HTTP entry: get and the status-filtered list agree */
func TestExpiredPermitOverHTTP(t *testing.T) {
	router, repo, _ := newTestRouterWithRepo()
	ctx := context.Background()
	body := `{"tenant_id":"` + uuid.New().String() + `","product_id":"` + uuid.New().String() +
		`","resource":"pdf-parsing","idempotency_key":"op-expiry"}`

	rec := doRequest(router, http.MethodPost, "/api/v1/permits/acquire", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("acquire: want 201, got %d %s", rec.Code, rec.Body)
	}
	var granted AcquireResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &granted)
	permit := granted.Permit

	/* Simulate the lease reaper reclaiming the permit after its lease runs out */
	if n, err := repo.removeExpiredPermits(ctx, permit.ExpiresAt.Add(time.Millisecond)); err != nil || n != 1 {
		t.Fatalf("sweep: want 1 reclaimed, got %d (err %v)", n, err)
	}

	/* GET reports expired */
	rec = doRequest(router, http.MethodGet, "/api/v1/permits/"+permit.ID, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("get: want 200, got %d %s", rec.Code, rec.Body)
	}
	var got Permit
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got.Status != PermitStatusExpired {
		t.Errorf("get status: want %s, got %s", PermitStatusExpired, got.Status)
	}

	/* The expired list filter returns it, the active filter does not */
	rec = doRequest(router, http.MethodGet, "/api/v1/permits?status=expired", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), permit.ID) {
		t.Errorf("expired list missing permit: %d %s", rec.Code, rec.Body)
	}
	rec = doRequest(router, http.MethodGet, "/api/v1/permits?status=active", "")
	if strings.Contains(rec.Body.String(), permit.ID) {
		t.Errorf("active list must not contain the expired permit: %s", rec.Body)
	}

	/* Releasing an expired permit stays idempotent: 200 with the expired state, no second capacity change */
	rec = doRequest(router, http.MethodPost, "/api/v1/permits/"+permit.ID+"/release", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("release expired: want 200, got %d %s", rec.Code, rec.Body)
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got.Status != PermitStatusExpired {
		t.Errorf("release must not rewrite expired to released, got %s", got.Status)
	}

	/* An expired permit cannot be renewed over HTTP */
	rec = doRequest(router, http.MethodPost, "/api/v1/permits/"+permit.ID+"/renew", "")
	if rec.Code != http.StatusConflict {
		t.Errorf("renew expired: want 409, got %d %s", rec.Code, rec.Body)
	}
}
