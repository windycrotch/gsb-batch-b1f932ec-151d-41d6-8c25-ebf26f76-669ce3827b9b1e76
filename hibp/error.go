package hibp

import (
	"context"
	"errors"
	"strings"

	"github.com/turbot/steampipe-plugin-hibp/hibp/upstream"
	"github.com/turbot/steampipe-plugin-sdk/v6/plugin"
)

// ignore404Error decides whether an upstream error should be treated as an
// empty result by the Steampipe SDK.
//
// An HTTP 404 from /breachedaccount/{account} or /pasteaccount/{account} means
// the account has no records in HIBP, which is a normal empty result rather
// than a query failure. Rate-limit exhaustion and other upstream errors must
// NOT be ignored: they surface as recognizable errors to the caller.
//
// In addition to the typed *upstream.APIError check, the legacy string match
// on "404 Not Found" is retained so wrapping/third-party errors keep working.
func ignore404Error(_ context.Context, _ *plugin.QueryData, _ *plugin.HydrateData, err error) bool {
	if err == nil {
		return false
	}
	if upstream.IsNotFound(err) {
		return true
	}
	var rateLimitErr *upstream.RateLimitError
	if errors.As(err, &rateLimitErr) {
		return false
	}
	return strings.Contains(err.Error(), "404 Not Found")
}
