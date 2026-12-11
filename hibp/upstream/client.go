package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

// Default upstream endpoints. They are overridden by Config for local
// simulation (mock servers) or alternative deployments.
const (
	DefaultAPIBaseURL      = "https://haveibeenpwned.com/api/v3"
	DefaultPasswordBaseURL = "https://api.pwnedpasswords.com"

	// DefaultUserAgent is sent on every request.
	DefaultUserAgent = "Turbot Steampipe (+https://steampipe.io)"

	// DefaultRequestTimeout bounds a single HTTP attempt.
	DefaultRequestTimeout = 3 * time.Second

	// maxResponseBody guards against unbounded reads.
	maxResponseBody = 64 << 20 // 64 MiB
)

// Config configures a Client.
type Config struct {
	// APIBaseURL is the root of the HIBP v3 API (breaches, accounts, pastes),
	// e.g. "https://haveibeenpwned.com/api/v3".
	APIBaseURL string
	// PasswordBaseURL is the root of the Pwned Passwords range API,
	// e.g. "https://api.pwnedpasswords.com". When pointing at a local mock
	// that serves every endpoint under one root, set this equal to APIBaseURL.
	PasswordBaseURL string
	// APIKey is the optional HIBP API key sent as the hibp-api-key header.
	APIKey string
	// UserAgent overrides the default User-Agent.
	UserAgent string

	// CacheCapacity is the maximum number of query keys kept in the LRU.
	CacheCapacity int
	// CacheTTL optionally expires cache entries after the given duration.
	// Zero means entries live until evicted by capacity.
	CacheTTL time.Duration

	// Retry controls bounded backoff retries for 429/5xx/transport errors.
	Retry RetryPolicy
	// RequestTimeout bounds each individual HTTP attempt.
	RequestTimeout time.Duration

	// HTTPClient optionally injects a custom http.Client (mainly for tests).
	// When nil a client with sane transport defaults is constructed.
	HTTPClient *http.Client
}

// DefaultConfig returns the production configuration.
func DefaultConfig() Config {
	return Config{
		APIBaseURL:      DefaultAPIBaseURL,
		PasswordBaseURL: DefaultPasswordBaseURL,
		UserAgent:       DefaultUserAgent,
		CacheCapacity:   DefaultCacheCapacity,
		Retry:           DefaultRetryPolicy(),
		RequestTimeout:  DefaultRequestTimeout,
	}
}

// Stats is a point-in-time snapshot of client counters.
type Stats struct {
	CacheHits          int64
	CacheMisses        int64
	CacheEvictions     int64
	HTTPRequests       int64 // actual HTTP attempts (including retries)
	RetryAttempts      int64
	RateLimitResponses int64
}

// Client is the resilient HIBP upstream client. All methods are safe for
// concurrent use.
type Client struct {
	cfg     Config
	http    *http.Client
	cache   *LRUCache
	flights *singleFlight
	started time.Time

	cacheHits          atomic.Int64
	cacheMisses        atomic.Int64
	httpRequests       atomic.Int64
	retryAttempts      atomic.Int64
	rateLimitResponses atomic.Int64
}

// New creates a Client from cfg, applying defaults for empty fields.
func New(cfg Config) *Client {
	d := DefaultConfig()
	if strings.TrimSpace(cfg.APIBaseURL) == "" {
		cfg.APIBaseURL = d.APIBaseURL
	} else {
		cfg.APIBaseURL = strings.TrimRight(cfg.APIBaseURL, "/")
	}
	if strings.TrimSpace(cfg.PasswordBaseURL) == "" {
		cfg.PasswordBaseURL = d.PasswordBaseURL
	} else {
		cfg.PasswordBaseURL = strings.TrimRight(cfg.PasswordBaseURL, "/")
	}
	if strings.TrimSpace(cfg.UserAgent) == "" {
		cfg.UserAgent = d.UserAgent
	}
	if cfg.CacheCapacity <= 0 {
		cfg.CacheCapacity = d.CacheCapacity
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = d.RequestTimeout
	}
	cfg.Retry = cfg.Retry.withDefaults()

	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{
			Transport: &http.Transport{
				Proxy: http.ProxyFromEnvironment,
			},
		}
	}

	return &Client{
		cfg:     cfg,
		http:    hc,
		cache:   NewLRUCache(cfg.CacheCapacity, cfg.CacheTTL),
		flights: newSingleFlight(),
		started: time.Now(),
	}
}

// Cache exposes the underlying LRU (diagnostics/tests).
func (c *Client) Cache() *LRUCache { return c.cache }

// Stats returns a consistent-ish snapshot of the counters.
func (c *Client) Stats() Stats {
	return Stats{
		CacheHits:          c.cacheHits.Load(),
		CacheMisses:        c.cacheMisses.Load(),
		CacheEvictions:     c.cache.Evictions(),
		HTTPRequests:       c.httpRequests.Load(),
		RetryAttempts:      c.retryAttempts.Load(),
		RateLimitResponses: c.rateLimitResponses.Load(),
	}
}

// ResetStats zeroes the atomic counters (useful in benchmarks).
func (c *Client) ResetStats() {
	c.cacheHits.Store(0)
	c.cacheMisses.Store(0)
	c.httpRequests.Store(0)
	c.retryAttempts.Store(0)
	c.rateLimitResponses.Store(0)
}

// Fetch returns the cached value for key, loading it once via load. Concurrent
// callers with the same key are coalesced by singleflight. Successful loads
// are stored in the bounded LRU; errors are never cached, so a failed query
// (rate-limit exhaustion, cancellation, 404, ...) can be retried and will
// reach the upstream again.
//
// Fetch is generic so endpoint methods keep their concrete result types.
func Fetch[T any](c *Client, ctx context.Context, key string, load func(context.Context) (T, error)) (T, error) {
	var zero T
	if ctx == nil {
		ctx = context.Background()
	}

	if v, ok := c.cache.Get(key); ok {
		c.cacheHits.Add(1)
		if typed, ok := v.(T); ok {
			return typed, nil
		}
		// Should never happen: keys are namespaced by endpoint and only one
		// type is stored per key. Treat a type mismatch as a miss.
	}
	c.cacheMisses.Add(1)

	res, err := c.flights.Do(ctx, key, func(leaderCtx context.Context) (any, error) {
		// Double-check: a concurrent leader may have populated the cache.
		if v, ok := c.cache.Get(key); ok {
			if typed, ok := v.(T); ok {
				return typed, nil
			}
		}
		v, err := load(leaderCtx)
		if err != nil {
			return nil, err
		}
		c.cache.Set(key, v)
		return v, nil
	})
	if err != nil {
		return zero, err
	}
	typed, ok := res.(T)
	if !ok {
		return zero, fmt.Errorf("upstream cache value for key %q has unexpected type %T", key, res)
	}
	return typed, nil
}

// buildURL joins a base root, a path and optional query values.
func buildURL(base, path string, query url.Values) (string, error) {
	u, err := url.Parse(strings.TrimRight(base, "/") + path)
	if err != nil {
		return "", err
	}
	if query != nil {
		u.RawQuery = query.Encode()
	}
	return u.String(), nil
}

// doOnce performs a single HTTP request and returns the full body. It does
// not retry or interpret status codes.
func (c *Client) doOnce(ctx context.Context, method, rawURL string, headers http.Header) ([]byte, *http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.cfg.UserAgent)
	if c.cfg.APIKey != "" {
		req.Header.Set("hibp-api-key", c.cfg.APIKey)
	}
	for k, vs := range headers {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}

	c.httpRequests.Add(1)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, resp, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
	if err != nil {
		return nil, resp, err
	}
	return body, resp, nil
}

// Do executes an upstream GET with bounded, context-aware retries for 429 and
// 5xx (and transient transport errors). It returns the response body for any
// 2xx status; all other outcomes are returned as typed errors.
func (c *Client) Do(ctx context.Context, method, rawURL string, headers http.Header) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	policy := c.cfg.Retry
	start := time.Now()
	var deadline time.Time
	if policy.MaxElapsed > 0 {
		deadline = start.Add(policy.MaxElapsed)
	}

	for attempt := 1; ; attempt++ {
		// Honor caller cancellation before issuing a request or retry.
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		attemptCtx := ctx
		var cancelAttempt context.CancelFunc
		if c.cfg.RequestTimeout > 0 {
			attemptCtx, cancelAttempt = context.WithTimeout(ctx, c.cfg.RequestTimeout)
		}
		body, resp, err := c.doOnce(attemptCtx, method, rawURL, headers)
		if cancelAttempt != nil {
			cancelAttempt()
		}

		if err == nil {
			if resp.StatusCode == http.StatusTooManyRequests {
				c.rateLimitResponses.Add(1)
			}

			if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
				if !c.shouldRetry(attempt, policy, deadline) {
					return nil, c.finalStatusError(rawURL, attempt, resp, body, policy, deadline, start)
				}
				c.retryAttempts.Add(1)
				ra := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
				wait := policy.waitDelay(attempt, ra, deadline)
				if !sleepContext(ctx, wait) {
					return nil, ctx.Err()
				}
				continue
			}

			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				// Non-retryable client error (e.g. 404, 400).
				return nil, &APIError{
					Method:     method,
					URL:        rawURL,
					StatusCode: resp.StatusCode,
					Status:     resp.Status,
					Body:       string(body),
					Attempts:   attempt,
				}
			}
			return body, nil
		}

		// A canceled/timed-out context is not a retryable upstream failure.
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}

		if !c.shouldRetry(attempt, policy, deadline) {
			return nil, fmt.Errorf("hibp upstream %s %s failed after %d attempts: %w", method, rawURL, attempt, err)
		}
		c.retryAttempts.Add(1)
		wait := policy.waitDelay(attempt, 0, deadline)
		if !sleepContext(ctx, wait) {
			return nil, ctx.Err()
		}
	}
}

// shouldRetry reports whether another attempt is allowed.
func (c *Client) shouldRetry(attempt int, p RetryPolicy, deadline time.Time) bool {
	if attempt >= p.MaxAttempts {
		return false
	}
	if !deadline.IsZero() && time.Now().After(deadline) {
		return false
	}
	return true
}

// finalStatusError builds the recognizable error for a persistently failing
// status response (429 -> *RateLimitError, 5xx -> *APIError).
func (c *Client) finalStatusError(rawURL string, attempt int, resp *http.Response, body []byte, p RetryPolicy, deadline time.Time, start time.Time) error {
	reason := "max_attempts"
	if attempt >= p.MaxAttempts {
		reason = "max_attempts"
	} else if !deadline.IsZero() && time.Now().After(deadline) {
		reason = "time_budget"
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		return &RateLimitError{
			URL:        rawURL,
			Attempts:   attempt,
			LastStatus: resp.StatusCode,
			RetryAfter: resp.Header.Get("Retry-After"),
			Body:       string(body),
			Reason:     reason,
			Waited:     time.Since(start),
		}
	}
	return &APIError{
		Method:     http.MethodGet,
		URL:        rawURL,
		StatusCode: resp.StatusCode,
		Status:     resp.Status,
		Body:       string(body),
		Attempts:   attempt,
		Exhausted:  true,
	}
}
