// Package localapi is the gateway's HTTP client for postsvc's loopback
// internal API (internal/internalapi). It implements the same small
// method surfaces the gateway needs for idempotent bulk imports and
// reanalysis job management, so the gateway process stays free of any
// direct database or job-store access — all durable state remains owned
// by postsvc.
package localapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	apperrors "Post_Analyzer_Webserver/internal/errors"
	"Post_Analyzer_Webserver/internal/models"
)

// Client talks to postsvc's internal loopback API.
type Client struct {
	baseURL string
	http    *http.Client
}

// NewClient builds a client pointed at e.g. http://127.0.0.1:9010.
func NewClient(baseURL string) *Client {
	transport := &http.Transport{
		MaxIdleConns:        20,
		MaxIdleConnsPerHost: 20,
		IdleConnTimeout:     90 * time.Second,
	}
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		http: &http.Client{
			// 120s: a full 1000-post bulk import over the file backend is
			// a legitimately large synchronous request; the edge's own
			// write timeout is 60s, but internal retries/reconnects get
			// headroom here.
			Timeout:   120 * time.Second,
			Transport: transport,
		},
	}
}

// BulkImport runs an idempotent batch. idempotencyKey may be empty, in
// which case postsvc mints one and echoes it back.
func (c *Client) BulkImport(ctx context.Context, idempotencyKey string, posts []models.CreatePostRequest) (*models.BulkCreateResponse, int, error) {
	body, err := json.Marshal(map[string]interface{}{
		"requestId": idempotencyKey,
		"posts":     posts,
	})
	if err != nil {
		return nil, 0, err
	}

	respBody, status, err := c.do(ctx, http.MethodPost, "/internal/v1/bulk-imports", idempotencyKey, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}

	var envelope struct {
		Data *models.BulkCreateResponse `json:"data"`
	}
	if err := json.Unmarshal(respBody, &envelope); err != nil {
		return nil, 0, fmt.Errorf("decode bulk import response: %w", err)
	}
	if envelope.Data == nil {
		return nil, 0, fmt.Errorf("bulk import response missing data: %s", string(respBody))
	}
	return envelope.Data, status, nil
}

// SubmitReanalysis enqueues a reanalysis job idempotently. The returned
// bool reports whether this was a replay of an existing submission.
func (c *Client) SubmitReanalysis(ctx context.Context, idempotencyKey, requestedBy string) (*models.ReanalysisJob, bool, error) {
	body, err := json.Marshal(map[string]string{
		"requestId":   idempotencyKey,
		"requestedBy": requestedBy,
	})
	if err != nil {
		return nil, false, err
	}

	respBody, status, err := c.do(ctx, http.MethodPost, "/internal/v1/reanalysis/jobs", idempotencyKey, bytes.NewReader(body))
	if err != nil {
		return nil, false, err
	}

	var envelope struct {
		Data     *models.ReanalysisJob `json:"data"`
		Replayed bool                  `json:"replayed"`
	}
	if err := json.Unmarshal(respBody, &envelope); err != nil {
		return nil, false, fmt.Errorf("decode reanalysis response: %w", err)
	}
	if envelope.Data == nil {
		return nil, false, fmt.Errorf("reanalysis response missing data: %s", string(respBody))
	}
	// 200 == replayed existing job, 202 == freshly queued.
	return envelope.Data, status == http.StatusOK || envelope.Replayed, nil
}

// GetReanalysis fetches one job's current state.
func (c *Client) GetReanalysis(ctx context.Context, jobID string) (*models.ReanalysisJob, error) {
	respBody, _, err := c.do(ctx, http.MethodGet, "/internal/v1/reanalysis/jobs/"+jobID, "", nil)
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Data *models.ReanalysisJob `json:"data"`
	}
	if err := json.Unmarshal(respBody, &envelope); err != nil {
		return nil, fmt.Errorf("decode job response: %w", err)
	}
	if envelope.Data == nil {
		return nil, fmt.Errorf("job response missing data: %s", string(respBody))
	}
	return envelope.Data, nil
}

// ListReanalysis returns recent jobs.
func (c *Client) ListReanalysis(ctx context.Context, limit int) ([]models.ReanalysisJob, error) {
	path := "/internal/v1/reanalysis/jobs"
	if limit > 0 {
		path = fmt.Sprintf("%s?limit=%d", path, limit)
	}
	respBody, _, err := c.do(ctx, http.MethodGet, path, "", nil)
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Data []models.ReanalysisJob `json:"data"`
	}
	if err := json.Unmarshal(respBody, &envelope); err != nil {
		return nil, fmt.Errorf("decode job list: %w", err)
	}
	return envelope.Data, nil
}

// Ping checks the internal API is reachable.
func (c *Client) Ping(ctx context.Context) error {
	_, _, err := c.do(ctx, http.MethodGet, "/internal/v1/health", "", nil)
	return err
}

func (c *Client) do(ctx context.Context, method, path, idempotencyKey string, body io.Reader) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("postsvc internal api unreachable: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, err
	}

	if resp.StatusCode >= 400 {
		return raw, resp.StatusCode, decodeAppError(resp.StatusCode, raw)
	}
	return raw, resp.StatusCode, nil
}

// decodeAppError reconstructs the postsvc AppError so the gateway can
// preserve its status code and message instead of flattening to 502.
func decodeAppError(status int, raw []byte) error {
	var envelope struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil || envelope.Error.Message == "" {
		return apperrors.New("INTERNAL_API_ERROR",
			fmt.Sprintf("postsvc internal api returned %d", status), status)
	}
	return apperrors.New(envelope.Error.Code, envelope.Error.Message, status)
}
