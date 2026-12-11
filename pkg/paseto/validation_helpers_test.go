package paseto_test

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
)

// ed25519PEMKeyPair writes a fresh Ed25519 key pair to temporary PEM files and
// returns their paths, so a test can exercise the file-based constructors.
func ed25519PEMKeyPair(t *testing.T) (privatePath, publicPath string) {
	t.Helper()

	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("Failed to generate Ed25519 key: %v", err)
	}

	privateDER, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		t.Fatalf("Failed to marshal Ed25519 private key: %v", err)
	}
	publicDER, err := x509.MarshalPKIXPublicKey(publicKey)
	if err != nil {
		t.Fatalf("Failed to marshal Ed25519 public key: %v", err)
	}

	return writePEM(t, "PRIVATE KEY", privateDER), writePEM(t, "PUBLIC KEY", publicDER)
}

// p384Key returns a fresh NIST P-384 private key.
func p384Key(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatalf("Failed to generate P-384 key: %v", err)
	}
	return key
}

// p384PEMKeyPair writes the given P-384 key pair to temporary PEM files and
// returns their paths. The SEC 1 encoding is used for the private key, matching
// the "openssl ecparam -genkey" form the CLI documents; the bool is retained for
// call-site compatibility and has no effect.
func p384PEMKeyPair(t *testing.T, key *ecdsa.PrivateKey, _ bool) (privatePath, publicPath string) {
	t.Helper()

	privateDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("Failed to marshal P-384 private key: %v", err)
	}
	publicDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatalf("Failed to marshal P-384 public key: %v", err)
	}

	return writePEM(t, "EC PRIVATE KEY", privateDER), writePEM(t, "PUBLIC KEY", publicDER)
}

// writePEM encodes der under blockType and writes it to a temporary file,
// returning the path.
func writePEM(t *testing.T, blockType string, der []byte) string {
	t.Helper()

	data := pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der})
	path := filepath.Join(t.TempDir(), "key.pem")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("Failed to write key file: %v", err)
	}
	return path
}
