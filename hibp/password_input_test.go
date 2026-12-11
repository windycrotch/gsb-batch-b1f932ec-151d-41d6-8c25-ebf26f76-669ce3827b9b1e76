package hibp

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/turbot/steampipe-plugin-hibp/hibp/upstream"
)

func TestResolvePasswordSearch(t *testing.T) {
	// SHA-1 of "password" is the well-known value below.
	const sha1Password = "5baa61e4c9b93f3f0682250b6cf8331b7ee68fd8"

	tests := []struct {
		name       string
		plaintext  string
		hashQual   string
		prefixQual string
		wantFull   string
		wantPrefix string
		wantErr    string
	}{
		{
			name:       "plaintext derives full sha1 and 5-char prefix",
			plaintext:  "password",
			wantFull:   sha1Password,
			wantPrefix: "5baa6",
		},
		{
			name:       "uppercase full hash is normalized to lowercase",
			hashQual:   strings.ToUpper(sha1Password),
			wantFull:   sha1Password,
			wantPrefix: "5baa6",
		},
		{
			name:       "lowercase 5-char prefix",
			prefixQual: "abcde",
			wantFull:   "abcde",
			wantPrefix: "abcde",
		},
		{
			name:       "uppercase prefix normalized",
			prefixQual: "ABCDE",
			wantFull:   "abcde",
			wantPrefix: "abcde",
		},
		{
			name:       "longer prefix kept as filter, first 5 sent upstream",
			prefixQual: "abcde12345",
			wantFull:   "abcde12345",
			wantPrefix: "abcde",
		},
		{
			name:       "hash with surrounding whitespace trimmed",
			hashQual:   "  " + sha1Password + "\n",
			wantFull:   sha1Password,
			wantPrefix: "5baa6",
		},
		{
			name:     "hash wrong length",
			hashQual: "abc",
			wantErr:  "exactly 40 characters",
		},
		{
			name:     "hash non-hex",
			hashQual: "z" + strings.Repeat("0", 39),
			wantErr:  "not a valid SHA-1 hash",
		},
		{
			name:       "prefix too short",
			prefixQual: "ab",
			wantErr:    "at least 5 characters",
		},
		{
			name:       "prefix non-hex",
			prefixQual: "zzzzz",
			wantErr:    "not a valid SHA-1 hash prefix",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			full, prefix, err := ResolvePasswordSearch(tc.plaintext, tc.hashQual, tc.prefixQual)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil (full=%q prefix=%q)", tc.wantErr, full, prefix)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if full != tc.wantFull {
				t.Errorf("fullSearch = %q, want %q", full, tc.wantFull)
			}
			if prefix != tc.wantPrefix {
				t.Errorf("prefix5 = %q, want %q", prefix, tc.wantPrefix)
			}
		})
	}
}

func TestIgnore404ErrorClassification(t *testing.T) {
	mock := upstream.NewMockUpstream(func(w http.ResponseWriter, r *http.Request) {
		upstream.WriteString(w, 404, "text/plain", "404 Not Found", nil)
	})
	defer mock.Close()

	client := upstream.New(upstream.Config{
		APIBaseURL:      mock.URL(),
		PasswordBaseURL: mock.URL(),
		Retry:           upstream.DefaultRetryPolicy(),
	})
	_, err := client.BreachedAccount(context.Background(), "nobody@example.com", upstream.DefaultBreachQuery())
	if err == nil {
		t.Fatal("expected upstream 404 error")
	}
	if !ignore404Error(context.Background(), nil, nil, err) {
		t.Fatal("typed upstream 404 must be ignored by IgnoreConfig")
	}

	// Legacy string-based errors (e.g. wrapped third-party clients) still match.
	legacy := errors.New("API responded with non HTTP-200: 404 Not Found - body")
	if !ignore404Error(context.Background(), nil, nil, legacy) {
		t.Fatal("legacy '404 Not Found' string error must be ignored")
	}

	// Rate-limit exhaustion must surface, never be ignored as empty.
	rl := &upstream.RateLimitError{LastStatus: 429, Attempts: 4}
	if ignore404Error(context.Background(), nil, nil, rl) {
		t.Fatal("rate-limit exhaustion must NOT be ignored")
	}

	if ignore404Error(context.Background(), nil, nil, nil) {
		t.Fatal("nil error must not be ignored")
	}
}
