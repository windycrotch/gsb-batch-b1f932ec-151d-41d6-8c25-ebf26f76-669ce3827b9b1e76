// Package secret holds the master-key AEAD cipher every credential-at-rest
// goes through: channel configs, merchant credentials, TOTP secrets, OAuth
// state tickets and sensitive system settings.
//
// The stored form is "<version>.<base64(nonce|ciphertext)>" so a future key
// rotation can introduce "v2" without a flag day, and every Encrypt call
// takes additional authenticated data (the owning row or setting key) so a
// ciphertext copied to another context fails to open instead of silently
// decrypting to somebody else's secret.
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// KeyVersion is the version stamped into every ciphertext produced today.
// Decrypt accepts any "v<digits>" prefix it knows how to open; right now that
// is only v1 (AES-256-GCM).
const KeyVersion = "v1"

// keySize is the raw master key length: AES-256.
const keySize = 32

// ErrKeyLength reports a master key that is neither 32 raw bytes nor the
// base64 encoding of 32 bytes.
var ErrKeyLength = errors.New("master key must contain 32 raw bytes or their base64 encoding")

// ErrMalformed reports a ciphertext that does not have the
// "<version>.<payload>" shape Encrypt produces.
var ErrMalformed = errors.New("ciphertext is malformed")

// Cipher encrypts and decrypts small secrets with the master key.
type Cipher struct {
	aead    cipher.AEAD
	version string
}

// NewCipher builds a cipher from a raw 32-byte master key. The version is
// stamped into every ciphertext and returned by Decrypt so callers can tell
// which key generation opened a value.
func NewCipher(key []byte, version string) (*Cipher, error) {
	if len(key) != keySize {
		return nil, ErrKeyLength
	}
	version = strings.TrimSpace(version)
	if version == "" {
		return nil, errors.New("key version is empty")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Cipher{aead: aead, version: version}, nil
}

// LoadKeyFile reads the master key file. The content is either 32 raw bytes
// or their base64 encoding (what `head -c 32 /dev/urandom | base64` writes);
// surrounding whitespace is ignored.
func LoadKeyFile(path string) ([]byte, error) {
	raw, err := os.ReadFile(strings.TrimSpace(path))
	if err != nil {
		return nil, fmt.Errorf("read master key: %w", err)
	}
	content := strings.TrimSpace(string(raw))
	if len(content) == keySize {
		return []byte(content), nil
	}
	if decoded, decodeErr := base64.StdEncoding.DecodeString(content); decodeErr == nil && len(decoded) == keySize {
		return decoded, nil
	}
	return nil, ErrKeyLength
}

// Encrypt seals plain with the AAD bound to it and returns the stored form
// "<version>.<base64(nonce|ciphertext)>".
func (c *Cipher) Encrypt(plain, aad []byte) (string, error) {
	if c == nil {
		return "", errors.New("master key is not configured")
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := c.aead.Seal(nonce, nonce, plain, aad)
	return c.version + "." + base64.StdEncoding.EncodeToString(sealed), nil
}

// Decrypt opens a ciphertext produced by Encrypt. The AAD must match the one
// used at encryption time. It returns the plaintext and the version the
// ciphertext was sealed with.
func (c *Cipher) Decrypt(encrypted string, aad []byte) ([]byte, string, error) {
	if c == nil {
		return nil, "", errors.New("master key is not configured")
	}
	version, payload, found := strings.Cut(strings.TrimSpace(encrypted), ".")
	if !found || payload == "" || version == "" {
		return nil, "", ErrMalformed
	}
	raw, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return nil, "", ErrMalformed
	}
	if len(raw) < c.aead.NonceSize() {
		return nil, "", ErrMalformed
	}
	nonce := raw[:c.aead.NonceSize()]
	sealed := raw[c.aead.NonceSize():]
	plain, err := c.aead.Open(nil, nonce, sealed, aad)
	if err != nil {
		return nil, "", err
	}
	return plain, version, nil
}
