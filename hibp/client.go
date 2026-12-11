package hibp

import (
	"context"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/turbot/steampipe-plugin-hibp/constants"
	"github.com/turbot/steampipe-plugin-hibp/hibp/upstream"
	"github.com/turbot/steampipe-plugin-sdk/v6/plugin"
)

// Environment variables used to point the plugin at a local/mock upstream and
// to tune the resilience layer. They are documented in README and the
// acceptance runner under cmd/acceptance.
const (
	envBaseURL         = "HIBP_BASE_URL"
	envAPIBaseURL      = "HIBP_API_BASE_URL"
	envPasswordBaseURL = "HIBP_PWD_BASE_URL"
	envCacheCapacity   = "HIBP_CACHE_CAPACITY"
	envRetryAttempts   = "HIBP_RETRY_MAX_ATTEMPTS"
)

// getUpstreamClient returns the connection-scoped resilient upstream client.
//
// The client is cached in the plugin connection cache so that all queries on
// the same connection share one bounded LRU and one singleflight registry.
// This is what makes repeated/concurrent requests for the same account or hash
// prefix reuse results and coalesce into a single upstream call.
func getUpstreamClient(ctx context.Context, d *plugin.QueryData) (*upstream.Client, error) {
	if d != nil && d.ConnectionCache != nil {
		if cached, ok := d.ConnectionCache.Get(ctx, constants.CacheKeyHibpUpstreamClient); ok {
			if client, ok := cached.(*upstream.Client); ok && client != nil {
				return client, nil
			}
		}
	}

	apiKey, err := getKeysFromConfig(d)
	if err != nil {
		return nil, err
	}

	cfg := upstream.Config{
		APIBaseURL:      resolveAPIBaseURL(GetConfig(d.Connection)),
		PasswordBaseURL: resolvePasswordBaseURL(GetConfig(d.Connection)),
		APIKey:          apiKey,
		UserAgent:       "Turbot Steampipe (+https://steampipe.io)",
		CacheCapacity:   envInt(envCacheCapacity, upstream.DefaultCacheCapacity),
		RequestTimeout:  3 * time.Second,
		Retry:           upstream.DefaultRetryPolicy(),
	}
	if n := envInt(envRetryAttempts, 0); n > 0 {
		cfg.Retry.MaxAttempts = n
	}

	client := upstream.New(cfg)

	if d != nil && d.ConnectionCache != nil {
		// Cache the client for the connection lifetime (the connection cache
		// applies its own TTL; the client's internal LRU remains bounded by
		// capacity regardless).
		_ = d.ConnectionCache.Set(ctx, constants.CacheKeyHibpUpstreamClient, client)
	}

	return client, nil
}

// getKeysFromConfig fetches the API key from the connection config, falling
// back to the HIBP_API_KEY environment variable. The key is optional: the
// breach and password tables work anonymously.
func getKeysFromConfig(d *plugin.QueryData) (string, error) {
	config := GetConfig(d.Connection)

	apiKey := os.Getenv(constants.EnvKeyApiKey)
	if config.ApiKey != nil {
		apiKey = *config.ApiKey
	}

	return strings.TrimSpace(apiKey), nil
}

// resolveAPIBaseURL resolves the v3 API root with precedence:
// connection config base_url > HIBP_API_BASE_URL > HIBP_BASE_URL > public HIBP.
func resolveAPIBaseURL(cfg HibpConfig) string {
	if v := strings.TrimSpace(deref(cfg.BaseURL)); v != "" {
		return strings.TrimRight(v, "/")
	}
	if v := strings.TrimSpace(os.Getenv(envAPIBaseURL)); v != "" {
		return strings.TrimRight(v, "/")
	}
	if v := strings.TrimSpace(os.Getenv(envBaseURL)); v != "" {
		return strings.TrimRight(v, "/")
	}
	return upstream.DefaultAPIBaseURL
}

// resolvePasswordBaseURL resolves the Pwned Passwords range root. A config
// base_url or HIBP_BASE_URL is assumed to be a single mock root serving all
// endpoints; HIBP_PWD_BASE_URL overrides only the password endpoint.
func resolvePasswordBaseURL(cfg HibpConfig) string {
	if v := strings.TrimSpace(deref(cfg.BaseURL)); v != "" {
		return strings.TrimRight(v, "/")
	}
	if v := strings.TrimSpace(os.Getenv(envPasswordBaseURL)); v != "" {
		return strings.TrimRight(v, "/")
	}
	if v := strings.TrimSpace(os.Getenv(envBaseURL)); v != "" {
		return strings.TrimRight(v, "/")
	}
	return upstream.DefaultPasswordBaseURL
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func envInt(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}
