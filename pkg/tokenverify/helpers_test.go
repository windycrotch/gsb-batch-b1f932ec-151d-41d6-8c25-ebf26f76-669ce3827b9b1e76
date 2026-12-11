package tokenverify_test

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"strings"
	"testing"
	"time"

	gopaseto "aidanwoods.dev/go-paseto"
	"github.com/golang-jwt/jwt/v5"
	"github.com/sgaunet/jwt-cli/pkg/tokenverify"
)

// errUnknownVersion is returned by the helpers for a version they do not mint.
var errUnknownVersion = errors.New("unknown PASETO version")

// Symmetric secrets of exactly the length RFC 7518 requires for each HMAC
// algorithm, so a test failure cannot be blamed on a weak-secret check.
const (
	hs256Secret = "0123456789abcdef0123456789abcdef"
	hs384Secret = "0123456789abcdef0123456789abcdef0123456789abcdef"
	hs512Secret = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

// decodeAnyClaims parses a JSON object into a generic claim map.
func decodeAnyClaims(payload string) (map[string]any, error) {
	var data map[string]any
	if err := json.Unmarshal([]byte(payload), &data); err != nil {
		return nil, err
	}
	return data, nil
}

// signJWTClaims signs payload with method and key, returning the encoded token.
// It is free of testing.T so concurrent tests can use it.
func signJWTClaims(method jwt.SigningMethod, key any, payload string) (string, error) {
	claims, err := decodeAnyClaims(payload)
	if err != nil {
		return "", err
	}
	return jwt.NewWithClaims(method, jwt.MapClaims(claims)).SignedString(key)
}

// signJWT is signJWTClaims for a test that expects signing to succeed.
func signJWT(t *testing.T, method jwt.SigningMethod, key any, payload string) string {
	t.Helper()
	token, err := signJWTClaims(method, key, payload)
	if err != nil {
		t.Fatalf("Failed to sign JWT: %v", err)
	}
	return token
}

// rsaKeyPair returns a fresh 2048-bit RSA key pair. 2048 is the floor the CLI
// enforces for production keys, so the service is exercised against a realistic
// modulus.
func rsaKeyPair(t *testing.T) (*rsa.PrivateKey, *rsa.PublicKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("Failed to generate RSA key: %v", err)
	}
	return key, &key.PublicKey
}

// ecdsaKeyPair returns a fresh ECDSA key pair on curve.
func ecdsaKeyPair(t *testing.T, curve elliptic.Curve) (*ecdsa.PrivateKey, *ecdsa.PublicKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatalf("Failed to generate ECDSA key: %v", err)
	}
	return key, &key.PublicKey
}

// pemPublicKey encodes a public key in PKIX PEM form, the shape an operator
// hands to the service.
func pemPublicKey(t *testing.T, key any) string {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(key)
	if err != nil {
		t.Fatalf("Failed to marshal public key: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

// pemPrivateKey encodes a private key in PKCS#8 PEM form.
func pemPrivateKey(t *testing.T, key any) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("Failed to marshal private key: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// ed25519KeyPair returns a fresh Ed25519 key pair for PASETO v2/v4 public
// tokens.
func ed25519KeyPair(t *testing.T) (ed25519.PrivateKey, ed25519.PublicKey) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("Failed to generate Ed25519 key: %v", err)
	}
	return private, public
}

// pasetoLocalKey returns a fresh hex-encoded 32-byte symmetric key.
func pasetoLocalKey(t *testing.T) string {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("Failed to generate symmetric key: %v", err)
	}
	return hex.EncodeToString(key)
}

// mintPasetoLocalErr encodes payload into a PASETO local token of the given
// version, using go-paseto directly so the service is verified against the raw
// library rather than against jwt-cli's own encoder.
func mintPasetoLocalErr(version, keyHex, payload string) (string, error) {
	keyBytes, err := hex.DecodeString(keyHex)
	if err != nil {
		return "", err
	}
	raw, err := rawPasetoToken(payload)
	if err != nil {
		return "", err
	}
	switch version {
	case "v4":
		key, err := gopaseto.V4SymmetricKeyFromBytes(keyBytes)
		if err != nil {
			return "", err
		}
		return raw.V4Encrypt(key, nil), nil
	case "v3":
		key, err := gopaseto.V3SymmetricKeyFromBytes(keyBytes)
		if err != nil {
			return "", err
		}
		return raw.V3Encrypt(key, nil), nil
	case "v2":
		key, err := gopaseto.V2SymmetricKeyFromBytes(keyBytes)
		if err != nil {
			return "", err
		}
		return raw.V2Encrypt(key), nil
	default:
		return "", errUnknownVersion
	}
}

// mintPasetoLocal is mintPasetoLocalErr for a test that expects success.
func mintPasetoLocal(t *testing.T, version, keyHex, payload string) string {
	t.Helper()
	token, err := mintPasetoLocalErr(version, keyHex, payload)
	if err != nil {
		t.Fatalf("Failed to mint %s.local token: %v", version, err)
	}
	return token
}

// mintPasetoPublicErr encodes payload into a PASETO public token of the given
// version, using go-paseto directly.
func mintPasetoPublicErr(version string, privateKey any, payload string) (string, error) {
	raw, err := rawPasetoToken(payload)
	if err != nil {
		return "", err
	}
	switch version {
	case "v4":
		key, err := gopaseto.NewV4AsymmetricSecretKeyFromEd25519(privateKey.(ed25519.PrivateKey))
		if err != nil {
			return "", err
		}
		return raw.V4Sign(key, nil), nil
	case "v3":
		key, err := gopaseto.NewV3AsymmetricSecretKeyFromEcdsa(*privateKey.(*ecdsa.PrivateKey))
		if err != nil {
			return "", err
		}
		return raw.V3Sign(key, nil), nil
	case "v2":
		key, err := gopaseto.NewV2AsymmetricSecretKeyFromEd25519(privateKey.(ed25519.PrivateKey))
		if err != nil {
			return "", err
		}
		return raw.V2Sign(key), nil
	default:
		return "", errUnknownVersion
	}
}

// mintPasetoPublic is mintPasetoPublicErr for a test that expects success.
func mintPasetoPublic(t *testing.T, version string, privateKey any, payload string) string {
	t.Helper()
	token, err := mintPasetoPublicErr(version, privateKey, payload)
	if err != nil {
		t.Fatalf("Failed to mint %s.public token: %v", version, err)
	}
	return token
}

// rawPasetoToken builds a go-paseto token from a JSON payload, routing time
// claims through the token's own setters so they are stored in the RFC 3339 form
// PASETO requires - exactly as a real issuer would.
func rawPasetoToken(payload string) (gopaseto.Token, error) {
	data, err := decodeAnyClaims(payload)
	if err != nil {
		return gopaseto.Token{}, err
	}
	raw := gopaseto.NewToken()
	for name, value := range data {
		if name == "exp" || name == "nbf" || name == "iat" {
			if seconds, ok := value.(float64); ok {
				setPasetoTime(&raw, name, time.Unix(int64(seconds), 0).UTC())
				continue
			}
		}
		if err := raw.Set(name, value); err != nil {
			return gopaseto.Token{}, err
		}
	}
	return raw, nil
}

// setPasetoTime stores a time claim on a go-paseto token.
func setPasetoTime(token *gopaseto.Token, name string, at time.Time) {
	switch name {
	case "exp":
		token.SetExpiration(at)
	case "nbf":
		token.SetNotBefore(at)
	case "iat":
		token.SetIssuedAt(at)
	}
}

// assertKind checks that err carries the expected failure kind.
func assertKind(t *testing.T, err error, want tokenverify.Kind) {
	t.Helper()
	if err == nil {
		t.Fatalf("Expected a %s error, got nil", want)
	}
	if got := tokenverify.KindOf(err); got != want {
		t.Errorf("Expected kind %s, got %s (%v)", want, got, err)
	}
}

// requireVerified checks that err is nil and the claims carry email.
func requireVerified(t *testing.T, result *tokenverify.Result, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("Expected the token to verify, got: %v", err)
	}
	if result == nil {
		t.Fatal("Expected a result, got nil")
	}
	if result.Claims["email"] != "user@example.com" {
		t.Errorf("Expected the claims to carry email, got: %v", result.Claims)
	}
}

// requireNoError fails the test if err is non-nil.
func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("Expected the token to verify, got: %v", err)
	}
}

// curveP256 and ellipticP384 name the curves the ECDSA tests use, without
// importing crypto/elliptic into every test file.
func curveP256() elliptic.Curve { return elliptic.P256() }

// ellipticP384 returns the NIST P-384 curve.
func ellipticP384() elliptic.Curve { return elliptic.P384() }

// ellipticMarshalCompressed encodes an ECDSA public key in the 49-byte form.
func ellipticMarshalCompressed(key *ecdsa.PublicKey) []byte {
	return elliptic.MarshalCompressed(elliptic.P384(), key.X, key.Y)
}

// tamperSignature flips one byte of a JWT's signature segment.
func tamperSignature(t *testing.T, token string) string {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("Expected a three-part token, got %d parts", len(parts))
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("Failed to decode signature: %v", err)
	}
	if len(sig) == 0 {
		t.Fatal("Expected a non-empty signature")
	}
	sig[0] ^= 0xff
	parts[2] = base64.RawURLEncoding.EncodeToString(sig)
	return strings.Join(parts, ".")
}

// tamperLastByte flips one byte near the end of a PASETO token, which lands in
// the authentication tag or signature.
func tamperLastByte(token string) string {
	last := token[len(token)-1]
	replacement := byte('A')
	if last == 'A' {
		replacement = 'B'
	}
	return token[:len(token)-1] + string(replacement)
}
