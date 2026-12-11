package verifyapi

import (
	"encoding/base64"
	"encoding/hex"

	"github.com/sgaunet/jwt-cli/pkg/tokenverify"
)

// decodeHexKey decodes a hex-encoded key into its byte string.
func decodeHexKey(key string) (string, error) {
	decoded, err := hex.DecodeString(key)
	if err != nil {
		return "", tokenverify.NewInvalidRequestError("key is not valid hex: %v", err)
	}
	return string(decoded), nil
}

// decodeBase64Key decodes a base64-encoded key. Both the standard and the
// URL-safe alphabets are accepted, with or without padding, since callers
// generate keys with a variety of tools.
func decodeBase64Key(key string) (string, error) {
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if decoded, err := enc.DecodeString(key); err == nil {
			return string(decoded), nil
		}
	}
	return "", tokenverify.NewInvalidRequestError("key is not valid base64")
}
