package permits

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"uuid"

	"github.com/gin-gonic/gin"
)

func newTestRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)

	log := slog.New(slog.NewJSONHandler(io.Discard, nil))
	router := gin.New()
	PermitRoutes(router.Group("/api/v1"), NewPermitHandler(NewPermitService(NewMemoryRepository(), testPolicies), log))

	return router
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
