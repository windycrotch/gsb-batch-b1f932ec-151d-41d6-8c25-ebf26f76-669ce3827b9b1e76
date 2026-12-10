// Package secret seals small values (OIDC client secrets) for storage at
// rest.
//
// WHY this package exists: the database file must never hold plaintext
// IdP credentials, so the storage boundary encrypts through exactly one
// construction — AES-256-GCM with a fresh random nonce per Seal, stored as
// nonce|ciphertext. A wrong key or a single flipped bit fails Unseal
// loudly; it never returns partial or garbled plaintext.
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"fmt"
)

// KeyLength is the required master-key size in bytes (AES-256).
const KeyLength = 32

// nonceLength is the standard GCM nonce size; 96 bits random per message
// keeps nonce-reuse probability negligible at Keyway's write volumes.
const nonceLength = 12

// Box seals and unseals values under one 32-byte master key.
//
// WHY a concrete type instead of passing the key around: construction
// validates the key length once, so no call site can accidentally seal
// under a short or empty key.
type Box struct {
	aead cipher.AEAD
}

// NewBox builds a Box from a raw 32-byte master key. Any other length is
// rejected here, at process setup, instead of mid-operation.
func NewBox(key []byte) (*Box, error) {
	if len(key) != KeyLength {
		return nil, fmt.Errorf("secret: new box: key must be %d bytes, got %d", KeyLength, len(key))
	}
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	return &Box{aead: aead}, nil
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("secret: new box: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("secret: new box: %w", err)
	}
	return aead, nil
}

// Seal encrypts plaintext, returning nonce|ciphertext. A fresh random
// nonce per call means the same secret seals differently every time, so
// ciphertexts in the database reveal nothing about equality.
func (b *Box) Seal(plaintext []byte) ([]byte, error) {
	nonce := make([]byte, nonceLength)
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("secret: seal: %w", err)
	}
	return b.aead.Seal(nonce, nonce, plaintext, nil), nil
}

// Unseal decrypts a nonce|ciphertext blob produced by Seal. Authentication
// failure (wrong key, tampered bytes, truncated blob) is an error, never
// data.
func (b *Box) Unseal(sealed []byte) ([]byte, error) {
	if len(sealed) < nonceLength {
		return nil, fmt.Errorf("secret: unseal: blob too short")
	}
	plain, err := b.aead.Open(nil, sealed[:nonceLength], sealed[nonceLength:], nil)
	if err != nil {
		return nil, fmt.Errorf("secret: unseal: %w", err)
	}
	return plain, nil
}
