package crypto

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"testing"

	brainrot "rizzbase/engine/encoding"
)

func TestEnvelope(t *testing.T) {
	plain := []byte(`{"private":"secret payload"}`)
	sealed, err := Seal(plain, "test-only passphrase")
	if err != nil {
		t.Fatal(err)
	}
	if formatVersion, err := Inspect(sealed); err != nil || formatVersion != 1 {
		t.Fatalf("inspect envelope: version=%d err=%v", formatVersion, err)
	}
	got, err := Open(sealed, "test-only passphrase")
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("decrypt: %v", err)
	}
	other, err := Seal(plain, "test-only passphrase")
	if err != nil || bytes.Equal(sealed, other) {
		t.Fatal("salt/nonce were reused")
	}
	if _, err := Open(sealed, "wrong passphrase"); !errors.Is(err, ErrAuthentication) {
		t.Fatalf("wrong passphrase: %v", err)
	}
	for _, index := range []int{8, 24, len(sealed) - 1} {
		corrupt := bytes.Clone(sealed)
		corrupt[index] ^= 1
		if _, err := Open(corrupt, "test-only passphrase"); !errors.Is(err, ErrAuthentication) {
			t.Fatalf("tamper at %d: %v", index, err)
		}
	}
}

func TestInspectReportsUnsupportedEnvelopeVersion(t *testing.T) {
	sealed, err := Seal([]byte("payload"), "test-only passphrase")
	if err != nil {
		t.Fatal(err)
	}
	sealed[4] = 2
	version, err := Inspect(sealed)
	if err != nil || version != 2 {
		t.Fatalf("inspect future format: version=%d err=%v", version, err)
	}
	if _, err := Open(sealed, "test-only passphrase"); !errors.Is(err, ErrFormat) {
		t.Fatalf("Open accepted unsupported project format: %v", err)
	}
}

func TestInvalidEnvelope(t *testing.T) {
	for _, input := range [][]byte{nil, []byte("not an envelope"), make([]byte, 60)} {
		if _, err := Open(input, "test"); !errors.Is(err, ErrFormat) {
			t.Fatal("accepted invalid format")
		}
	}
	if _, err := Seal([]byte("data"), ""); err == nil {
		t.Fatal("accepted empty passphrase")
	}
}

func TestPublishedFormatVector(t *testing.T) {
	var vector struct {
		Passphrase    string `json:"passphrase"`
		SaltHex       string `json:"saltHex"`
		NonceHex      string `json:"nonceHex"`
		PlaintextUTF8 string `json:"plaintextUtf8"`
		EnvelopeHex   string `json:"envelopeHex"`
		BrainrotText  string `json:"brainrotText"`
	}
	data, err := os.ReadFile("../../conformance/format-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &vector); err != nil {
		t.Fatal(err)
	}
	expectedEnvelope, err := hex.DecodeString(vector.EnvelopeHex)
	if err != nil {
		t.Fatal(err)
	}
	if len(expectedEnvelope) < headerSize+16 {
		t.Fatal("format vector envelope is too short")
	}
	encodedEnvelope, err := brainrot.Decode(vector.BrainrotText)
	if err != nil || !bytes.Equal(encodedEnvelope, expectedEnvelope) {
		t.Fatalf("format vector Brainrot encoding mismatch: %v", err)
	}
	if hex.EncodeToString(expectedEnvelope[8:24]) != vector.SaltHex ||
		hex.EncodeToString(expectedEnvelope[24:36]) != vector.NonceHex {
		t.Fatal("format vector salt or nonce mismatch")
	}
	plaintext, err := Open(expectedEnvelope, vector.Passphrase)
	if err != nil || !bytes.Equal(plaintext, []byte(vector.PlaintextUTF8)) {
		t.Fatalf("format vector did not authenticate and decrypt: %v", err)
	}
}

func FuzzInspectEnvelope(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte("not an envelope"))
	f.Add(make([]byte, 60))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<20 {
			t.Skip()
		}
		_, _ = Inspect(data)
	})
}

func FuzzOpenEnvelope(f *testing.F) {
	valid, err := Seal([]byte(`{"fuzz":true}`), "fuzz-passphrase")
	if err != nil {
		f.Fatal(err)
	}
	f.Add(valid)
	f.Add([]byte("not an envelope"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<20 {
			t.Skip()
		}
		_, _ = Open(data, "fuzz-passphrase")
	})
}
