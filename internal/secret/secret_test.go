package secret

import (
	"bytes"
	"crypto/rand"
	"testing"
)

func testBox(t *testing.T) *Box {
	t.Helper()
	key := make([]byte, KeyLength)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("generate key: %v", err)
	}
	box, err := NewBox(key)
	if err != nil {
		t.Fatalf("NewBox: %v", err)
	}
	return box
}

func TestSealUnsealRoundTrip(t *testing.T) {
	box := testBox(t)
	secret := []byte("super-secret-client-value")
	sealed, err := box.Seal(secret)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if bytes.Contains(sealed, secret) {
		t.Errorf("ciphertext contains plaintext")
	}
	again, err := box.Seal(secret)
	if err != nil {
		t.Fatalf("Seal again: %v", err)
	}
	if bytes.Equal(sealed, again) {
		t.Errorf("two Seals of one value produced identical ciphertext")
	}
	plain, err := box.Unseal(sealed)
	if err != nil {
		t.Fatalf("Unseal: %v", err)
	}
	if !bytes.Equal(plain, secret) {
		t.Errorf("round trip = %q, want %q", plain, secret)
	}
}

func TestUnsealRejectsWrongKeyAndTampering(t *testing.T) {
	box := testBox(t)
	sealed, err := box.Seal([]byte("value"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if _, err := testBox(t).Unseal(sealed); err == nil {
		t.Errorf("wrong key: expected rejection, got nil error")
	}
	tampered := append([]byte(nil), sealed...)
	tampered[len(tampered)-1] ^= 0xff
	if _, err := box.Unseal(tampered); err == nil {
		t.Errorf("tampered ciphertext: expected rejection, got nil error")
	}
	if _, err := box.Unseal(sealed[:nonceLength-1]); err == nil {
		t.Errorf("truncated blob: expected rejection, got nil error")
	}
}

func TestNewBoxRequiresKeyLength(t *testing.T) {
	for _, length := range []int{0, 16, 31, 33, 64} {
		if _, err := NewBox(make([]byte, length)); err == nil {
			t.Errorf("key length %d: expected rejection, got nil error", length)
		}
	}
}
