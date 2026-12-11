package webhook

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// CurrentSecretKeyVersion is the version stamped onto every ciphertext produced
// by this build. A future key rotation introduces a new version and keeps the
// older keys available for decryption.
const CurrentSecretKeyVersion int16 = 1

// keySizeBytes is the only accepted key length: AES-256.
const keySizeBytes = 32

// Errors returned by the cipher. They are sentinel values so callers (and the
// startup guard in Service.EnsureKeyMaterial) can branch with errors.Is.
var (
	// ErrEncryptionKeyInvalid means the configured key is absent of a bad shape.
	ErrEncryptionKeyInvalid = errors.New("invalid webhook secret encryption key")
	// ErrEncryptionKeyMissing means no key is configured but one is required.
	ErrEncryptionKeyMissing = errors.New("webhook secret encryption key is not configured")
	// ErrUnknownKeyVersion means a ciphertext references a key version this build
	// does not know how to use.
	ErrUnknownKeyVersion = errors.New("unknown webhook secret encryption key version")
	// ErrSecretDecrypt means a ciphertext could not be authenticated/decrypted.
	ErrSecretDecrypt = errors.New("failed to decrypt webhook secret")
)

// Cipher encrypts and decrypts webhook signing secrets with AES-256-GCM.
// The on-disk layout of a ciphertext is nonce || ciphertext, where ciphertext
// includes the GCM authentication tag.
type Cipher struct {
	key   []byte
	aead  cipher.AEAD
	nonce int
}

// NewCipher builds a Cipher from a base64-encoded 32-byte key. A blank key is
// legal: it returns a nil Cipher and a nil error so deployments without webhook
// secret encryption configured can start; the service refuses to create or read
// encrypted endpoints in that mode (see EnsureKeyMaterial).
func NewCipher(encoded string) (*Cipher, error) {
	encoded = strings.TrimSpace(encoded)
	if encoded == "" {
		return nil, nil
	}

	key, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("%w: key must be base64 encoded: %v", ErrEncryptionKeyInvalid, err)
	}
	if len(key) != keySizeBytes {
		return nil, fmt.Errorf("%w: key must decode to %d bytes, got %d", ErrEncryptionKeyInvalid, keySizeBytes, len(key))
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrEncryptionKeyInvalid, err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrEncryptionKeyInvalid, err)
	}

	return &Cipher{key: key, aead: aead, nonce: aead.NonceSize()}, nil
}

// Enabled reports whether a usable key is configured. A nil receiver reports
// false, which lets call sites treat "encryption disabled" without a nil check.
func (c *Cipher) Enabled() bool {
	return c != nil && c.aead != nil
}

// Encrypt seals plaintext with a fresh random nonce and returns the
// nonce||ciphertext blob together with the key version used.
func (c *Cipher) Encrypt(plaintext string) ([]byte, int16, error) {
	if !c.Enabled() {
		return nil, 0, ErrEncryptionKeyMissing
	}

	nonce := make([]byte, c.nonce)
	if _, err := rand.Read(nonce); err != nil {
		return nil, 0, fmt.Errorf("failed to generate nonce: %w", err)
	}

	// Seal appends ciphertext+tag to the nonce prefix, producing nonce||ciphertext.
	sealed := c.aead.Seal(nonce, nonce, []byte(plaintext), nil)
	return sealed, CurrentSecretKeyVersion, nil
}

// Decrypt opens a nonce||ciphertext blob produced by Encrypt. The key version is
// checked explicitly so a rotated deployment fails loudly on unknown keys rather
// than attempting a wrong-key decrypt.
func (c *Cipher) Decrypt(ciphertext []byte, keyVersion int16) (string, error) {
	if !c.Enabled() {
		return "", ErrEncryptionKeyMissing
	}
	if keyVersion != CurrentSecretKeyVersion {
		return "", fmt.Errorf("%w: version %d", ErrUnknownKeyVersion, keyVersion)
	}
	if len(ciphertext) < c.nonce {
		return "", fmt.Errorf("%w: ciphertext too short", ErrSecretDecrypt)
	}

	nonce, body := ciphertext[:c.nonce], ciphertext[c.nonce:]
	plaintext, err := c.aead.Open(nil, nonce, body, nil)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrSecretDecrypt, err)
	}
	return string(plaintext), nil
}
