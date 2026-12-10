package snowflake

import (
	"context"
	"errors"
	"strings"

	gosnowflake "github.com/snowflakedb/gosnowflake"
)

// snowflakeAuthErrorCodes are Snowflake/GS error numbers that mean the
// credential or server-side session is no longer usable and a fresh token /
// session is required. 390111 is the driver's ErrSessionGone; 390113 is the
// commonly observed "token is invalid/expired" code for OAuth access tokens;
// the neighboring codes cover session/token invalidation variants.
var snowflakeAuthErrorCodes = map[int]struct{}{
	gosnowflake.ErrSessionGone: {}, // 390111: session already closed/gone
	390112:                     {}, // session not found / invalid session
	390113:                     {}, // token invalid or expired
	390114:                     {}, // token/session related rejection
	390115:                     {}, // token/session related rejection
}

// snowflakeAuthErrorMarkers match the text of driver/HTTP errors when the
// numeric code is unavailable (e.g. wrapped transport errors or a fake
// driver in tests).
var snowflakeAuthErrorMarkers = []string{
	"token is invalid",
	"invalid token",
	"invalid access token",
	"access token expired",
	"access token has expired",
	"token expired",
	"expired token",
	"oauth",
	"unauthorized",
	"http 401",
	"status code: 401",
	"401 unauthorized",
	"session has expired",
	"session expired",
	"session is not found",
	"session gone",
	"failed to auth",
	"authentication failed",
	"failed to authenticate",
	"invalid credentials",
}

// classifySnowflakeAuthError decides whether a query error indicates an
// expired/revoked OAuth access token or a gone Snowflake session, in which
// case the session manager should perform its coalesced refresh + rebuild and
// retry once.
//
// Cancellation and deadline errors are never classified as auth failures: a
// user-canceled or timed-out query must not trigger a token refresh.
func classifySnowflakeAuthError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}

	var snowflakeErr *gosnowflake.SnowflakeError
	if errors.As(err, &snowflakeErr) {
		if _, ok := snowflakeAuthErrorCodes[snowflakeErr.Number]; ok {
			return true
		}
	}

	msg := strings.ToLower(err.Error())
	for _, marker := range snowflakeAuthErrorMarkers {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}
