package hibp

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/turbot/steampipe-plugin-sdk/v6/grpc/proto"
	"github.com/turbot/steampipe-plugin-sdk/v6/plugin"
	"github.com/turbot/steampipe-plugin-sdk/v6/plugin/transform"
	"github.com/wneessen/go-hibp"
)

type psswrdRow struct {
	hibp.Match
	HashPrefix string
}

func tableHIBPPassword() *plugin.Table {
	return &plugin.Table{
		Name:        "hibp_password",
		Description: "Password (hashes) tracked by HIBP.",
		List: &plugin.ListConfig{
			KeyColumns: plugin.AnyColumn([]string{"plaintext", "hash", "hash_prefix"}),
			Hydrate:    listPasswords,
		},
		Columns: []*plugin.Column{
			{Name: "plaintext", Type: proto.ColumnType_STRING, Transform: transform.FromQual("plaintext").NullIfZero(), Description: "The plain-text of the compromised password (sent as a hash to the API)."},
			{Name: "hash", Type: proto.ColumnType_STRING, Description: "The hash of the compromised password."},
			{Name: "hash_prefix", Type: proto.ColumnType_STRING, Description: "The first 5-char prefix of the hash of the compromised password."},
			{Name: "count", Type: proto.ColumnType_INT, Description: "The total number of times this password has been found compromised."},
		},
	}
}

// ResolvePasswordSearch validates the password key columns and returns:
//   - fullSearch: the normalized (lowercase) hash to filter returned rows
//     against. For a plaintext input or a full 40-char hash this is the full
//     SHA-1; for a hash_prefix it is the supplied prefix (at least 5 chars).
//   - prefix5: the exactly-5-character lowercase prefix sent to the range API.
//
// Validation happens BEFORE any upstream call so illegal hash input produces
// a clear error and never touches the network.
func ResolvePasswordSearch(plaintext, hashQual, prefixQual string) (fullSearch, prefix5 string, err error) {
	switch {
	case strings.TrimSpace(hashQual) != "":
		h := strings.ToLower(strings.TrimSpace(hashQual))
		if len(h) != 40 {
			return "", "", fmt.Errorf("'hash' must be exactly 40 characters hexadecimal (got %d characters)", len(strings.TrimSpace(hashQual)))
		}
		if !isHexString(h) {
			return "", "", fmt.Errorf("'hash' is not a valid SHA-1 hash: must contain only hexadecimal characters")
		}
		return h, h[:5], nil

	case strings.TrimSpace(prefixQual) != "":
		p := strings.ToLower(strings.TrimSpace(prefixQual))
		if len(p) < 5 {
			return "", "", fmt.Errorf("'hash_prefix' must be at least 5 characters (got %d)", len(p))
		}
		if !isHexString(p) {
			return "", "", fmt.Errorf("'hash_prefix' is not a valid SHA-1 hash prefix: must contain only hexadecimal characters")
		}
		return p, p[:5], nil

	default:
		sum := sha1.Sum([]byte(plaintext))
		full := hex.EncodeToString(sum[:])
		return full, full[:5], nil
	}
}

// isHexString reports whether s contains only hexadecimal digits. It accepts
// odd lengths (the 5-character range prefix is odd).
func isHexString(s string) bool {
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

func listPasswords(ctx context.Context, d *plugin.QueryData, h *plugin.HydrateData) (interface{}, error) {
	// Validate and normalize the query input first; invalid input is a clear,
	// local error with no upstream request.
	fullSearch, prefix5, err := ResolvePasswordSearch(
		d.EqualsQualString("plaintext"),
		d.EqualsQualString("hash"),
		d.EqualsQualString("hash_prefix"),
	)
	if err != nil {
		return nil, err
	}

	client, err := getUpstreamClient(ctx, d)
	if err != nil {
		return nil, err
	}

	matches, err := client.ListPasswordHashes(ctx, prefix5)
	if err != nil {
		return nil, err
	}

	for _, match := range matches {
		if match.Count > 0 && strings.HasPrefix(match.Hash, fullSearch) {
			row := &psswrdRow{
				Match:      match,
				HashPrefix: match.Hash[:len(fullSearch)],
			}

			if err := ctx.Err(); err != nil {
				return nil, err
			}
			d.StreamListItem(ctx, row)
			// Context can be cancelled due to manual cancellation or the limit has been hit
			if d.RowsRemaining(ctx) < 1 {
				return nil, nil
			}
		}
	}

	return nil, nil
}
