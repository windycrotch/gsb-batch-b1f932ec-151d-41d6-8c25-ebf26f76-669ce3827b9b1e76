package upstream

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/wneessen/go-hibp"
)

// BreachQuery holds the optional filters shared by the breaches-list and
// breached-account endpoints. The zero value is NOT the HIBP default; use
// DefaultBreachQuery to get truncateResponse=true / includeUnverified=true.
type BreachQuery struct {
	// TruncateResponse maps to the truncateResponse query parameter.
	TruncateResponse bool
	// IncludeUnverified maps to the includeUnverified query parameter.
	IncludeUnverified bool
	// Domain maps to the optional domain filter.
	Domain string
}

// DefaultBreachQuery returns the query parameters the plugin used historically
// (the go-hibp defaults plus WithoutTruncate on the account/list calls, which
// the table layer applies explicitly).
func DefaultBreachQuery() BreachQuery {
	return BreachQuery{
		TruncateResponse:  true,
		IncludeUnverified: true,
	}
}

// WithoutTruncate requests full breach records (truncateResponse=false).
func (q BreachQuery) WithoutTruncate() BreachQuery {
	q.TruncateResponse = false
	return q
}

// WithoutUnverified excludes unverified breaches (includeUnverified=false).
func (q BreachQuery) WithoutUnverified() BreachQuery {
	q.IncludeUnverified = false
	return q
}

// WithDomain sets the domain filter.
func (q BreachQuery) WithDomain(domain string) BreachQuery {
	q.Domain = domain
	return q
}

func (q BreachQuery) values() url.Values {
	v := url.Values{}
	v.Set("truncateResponse", strconv.FormatBool(q.TruncateResponse))
	v.Set("includeUnverified", strconv.FormatBool(q.IncludeUnverified))
	if q.Domain != "" {
		v.Set("domain", q.Domain)
	}
	return v
}

// canonical returns a stable cache-key fragment for the query.
func (q BreachQuery) canonical() string {
	return fmt.Sprintf("tr=%t,iu=%t,domain=%s", q.TruncateResponse, q.IncludeUnverified, q.Domain)
}

// ListBreaches calls GET /breaches and returns all breaches.
// Corresponds to go-hibp BreachAPI.Breaches.
func (c *Client) ListBreaches(ctx context.Context, q BreachQuery) ([]*hibp.Breach, error) {
	key := "v1:breaches:" + q.canonical()
	return Fetch[[]*hibp.Breach](c, ctx, key, func(loadCtx context.Context) ([]*hibp.Breach, error) {
		rawURL, err := buildURL(c.cfg.APIBaseURL, "/breaches", q.values())
		if err != nil {
			return nil, err
		}
		body, err := c.Do(loadCtx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, err
		}
		var breaches []*hibp.Breach
		if err := json.Unmarshal(body, &breaches); err != nil {
			return nil, fmt.Errorf("decode hibp breaches response: %w", err)
		}
		return breaches, nil
	})
}

// GetBreach calls GET /breach/{name} and returns a single breach.
// Corresponds to go-hibp BreachAPI.BreachByName.
func (c *Client) GetBreach(ctx context.Context, name string) (*hibp.Breach, error) {
	if strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("no breach name given")
	}
	key := "v1:breach:" + name
	return Fetch[*hibp.Breach](c, ctx, key, func(loadCtx context.Context) (*hibp.Breach, error) {
		rawURL, err := buildURL(c.cfg.APIBaseURL, "/breach/"+url.PathEscape(name), nil)
		if err != nil {
			return nil, err
		}
		body, err := c.Do(loadCtx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, err
		}
		var breach hibp.Breach
		if err := json.Unmarshal(body, &breach); err != nil {
			return nil, fmt.Errorf("decode hibp breach %q response: %w", name, err)
		}
		return &breach, nil
	})
}

// BreachedAccount calls GET /breachedaccount/{account} and returns the
// breaches associated with an account (email or phone).
// Corresponds to go-hibp BreachAPI.BreachedAccount. A 404 is returned as
// *APIError so the table's IgnoreConfig can turn it into an empty result.
func (c *Client) BreachedAccount(ctx context.Context, account string, q BreachQuery) ([]*hibp.Breach, error) {
	if strings.TrimSpace(account) == "" {
		return nil, fmt.Errorf("no account id given")
	}
	key := "v1:breachedaccount:" + account + ":" + q.canonical()
	return Fetch[[]*hibp.Breach](c, ctx, key, func(loadCtx context.Context) ([]*hibp.Breach, error) {
		rawURL, err := buildURL(c.cfg.APIBaseURL, "/breachedaccount/"+url.PathEscape(account), q.values())
		if err != nil {
			return nil, err
		}
		body, err := c.Do(loadCtx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, err
		}
		var breaches []*hibp.Breach
		if err := json.Unmarshal(body, &breaches); err != nil {
			return nil, fmt.Errorf("decode hibp breached-account response for %q: %w", account, err)
		}
		return breaches, nil
	})
}

// ListPastes calls GET /pasteaccount/{account} and returns pastes containing
// the account. Corresponds to go-hibp PasteAPI.PastedAccount.
func (c *Client) ListPastes(ctx context.Context, account string) ([]*hibp.Paste, error) {
	if strings.TrimSpace(account) == "" {
		return nil, fmt.Errorf("no account id given")
	}
	key := "v1:pasteaccount:" + account
	return Fetch[[]*hibp.Paste](c, ctx, key, func(loadCtx context.Context) ([]*hibp.Paste, error) {
		rawURL, err := buildURL(c.cfg.APIBaseURL, "/pasteaccount/"+url.PathEscape(account), nil)
		if err != nil {
			return nil, err
		}
		body, err := c.Do(loadCtx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, err
		}
		var pastes []*hibp.Paste
		if err := json.Unmarshal(body, &pastes); err != nil {
			return nil, fmt.Errorf("decode hibp paste response for %q: %w", account, err)
		}
		return pastes, nil
	})
}

// ListPasswordHashes calls GET /range/{prefix5} on the Pwned Passwords API and
// returns the matching hash/count pairs. The prefix is normalized to lowercase
// and must be exactly 5 hex characters; response lines are parsed with the
// same rules as go-hibp (lowercased full hashes, zero counts and malformed
// lines skipped).
func (c *Client) ListPasswordHashes(ctx context.Context, prefix5 string) ([]hibp.Match, error) {
	prefix := strings.ToLower(strings.TrimSpace(prefix5))
	if len(prefix) != 5 || !isHex(prefix) {
		return nil, fmt.Errorf("password hash prefix must be exactly 5 hexadecimal characters, got %q", prefix5)
	}
	key := "v1:range:" + prefix
	return Fetch[[]hibp.Match](c, ctx, key, func(loadCtx context.Context) ([]hibp.Match, error) {
		rawURL, err := buildURL(c.cfg.PasswordBaseURL, "/range/"+prefix, nil)
		if err != nil {
			return nil, err
		}
		body, err := c.Do(loadCtx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, err
		}

		var matches []hibp.Match
		scanner := bufio.NewScanner(strings.NewReader(string(body)))
		// Range lines are short; raise the default token limit defensively.
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			line := scanner.Text()
			parts := strings.SplitN(line, ":", 2)
			if len(parts) != 2 {
				continue
			}
			suffix := strings.ToLower(parts[0])
			count, err := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
			if err != nil || count == 0 {
				continue
			}
			matches = append(matches, hibp.Match{
				Hash:  prefix + suffix,
				Count: count,
			})
		}
		if err := scanner.Err(); err != nil {
			return nil, fmt.Errorf("parse hibp password range response: %w", err)
		}
		return matches, nil
	})
}

// isHex reports whether s consists only of hexadecimal digits (any length,
// including odd lengths such as the 5-char range prefix).
func isHex(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
		case r >= 'a' && r <= 'f':
		case r >= 'A' && r <= 'F':
		default:
			return false
		}
	}
	return true
}
