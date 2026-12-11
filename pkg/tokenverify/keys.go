// Package tokenverify verifies JWT and PASETO tokens submitted over HTTP.
//
// It is the library behind the "serve" command, and it exists so the HTTP
// layer never has to know how a particular key encoding maps onto a particular
// verification API. The package keeps three things straight:
//
// Verification is real. Every token is checked with the same primitives the
// jwt-cli decode commands use - golang-jwt for JWT, go-paseto for PASETO -
// against key material supplied per request. Nothing is stubbed, and a token is
// never reported as accepted until its signature or authentication tag has been
// verified.
//
// Failures are classified. Errors are grouped into a small, stable set of kinds
// (signature, key, expired, not yet valid, unusable claim, malformed request)
// so the HTTP layer can emit a machine-readable code without parsing messages.
// Classification happens only after a failed verification has been examined
// through errors.Is: a signature failure is never reported as a claim failure,
// and a claim failure is only ever reported for a token that verified.
//
// Verification is safe to run concurrently. No mutable state is shared between
// calls: key material and options are read from the request, and the underlying
// libraries are used in their stateless form. A key that fails to parse yields
// an error for that request alone.
package tokenverify

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"

	"github.com/golang-jwt/jwt/v5"
	"github.com/sgaunet/jwt-cli/internal/pemkey"
)

// ErrInvalidKeyMaterial indicates that a key supplied with a request could not
// be turned into a usable verification key. It says nothing about the token; the
// request is at fault, not the signature.
var ErrInvalidKeyMaterial = errors.New("key material is unusable")

// maxKeyBytes bounds the key material carried by a request. A PEM-encoded key is
// a few KB at most, and PASETO V3 public keys are 49 raw bytes, so 64 KiB leaves
// generous headroom while keeping a hostile request from forcing a large
// allocation before any parsing runs.
const maxKeyBytes = 64 << 10

// PEM block types understood by the loaders below.
const (
	pemTypePrivateKey   = "PRIVATE KEY"     // PKCS#8
	pemTypePublicKey    = "PUBLIC KEY"      // PKIX
	pemTypeRSAKey       = "RSA PRIVATE KEY" // PKCS#1
	pemTypeRSAKeyLegacy = "RSA PUBLIC KEY"  // PKCS#1 public
	pemTypeECPrivateKey = "EC PRIVATE KEY"  // SEC 1
)

// rsaPublicKey parses an RSA verification key from PEM or from bare bytes.
//
// A public key is preferred, but a private key is accepted too: as with the
// decode commands, an operator may only have the signing key to hand. A
// password-protected key is refused here rather than left to x509, which would
// report the ciphertext as a corrupt ASN.1 structure.
func rsaPublicKey(material []byte) (*rsa.PublicKey, error) {
	if len(material) == 0 {
		return nil, fmt.Errorf("%w: empty key", ErrInvalidKeyMaterial)
	}
	if len(material) > maxKeyBytes {
		return nil, fmt.Errorf("%w: key exceeds %d bytes", ErrInvalidKeyMaterial, maxKeyBytes)
	}
	if err := rejectEncryptedPEM(material); err != nil {
		return nil, err
	}

	if block, _ := pem.Decode(material); block != nil {
		return rsaKeyFromPEMBlock(block)
	}
	// Bare bytes: try PKIX DER, then PKCS#1 DER, then PKCS#8 held as a private
	// key and reduced to its public half.
	return rsaKeyFromDER(material)
}

// rsaKeyFromPEMBlock parses a PEM block holding an RSA key in any encoding
// golang-jwt's own PEM helpers understand.
func rsaKeyFromPEMBlock(block *pem.Block) (*rsa.PublicKey, error) {
	switch block.Type {
	case pemTypePrivateKey:
		key, err := jwt.ParseRSAPrivateKeyFromPEM(pem.EncodeToMemory(block))
		if err != nil {
			return nil, fmt.Errorf("%w: error parsing RSA private key: %w", ErrInvalidKeyMaterial, err)
		}
		return &key.PublicKey, nil
	case pemTypeRSAKey:
		key, err := jwt.ParseRSAPrivateKeyFromPEM(pem.EncodeToMemory(block))
		if err != nil {
			return nil, fmt.Errorf("%w: error parsing RSA private key: %w", ErrInvalidKeyMaterial, err)
		}
		return &key.PublicKey, nil
	case pemTypePublicKey, pemTypeRSAKeyLegacy:
		key, err := jwt.ParseRSAPublicKeyFromPEM(pem.EncodeToMemory(block))
		if err != nil {
			return nil, fmt.Errorf("%w: error parsing RSA public key: %w", ErrInvalidKeyMaterial, err)
		}
		return key, nil
	default:
		return nil, fmt.Errorf("%w: unsupported PEM block type %q", ErrInvalidKeyMaterial, block.Type)
	}
}

// rsaKeyFromDER parses bare DER key material as PKIX, PKCS#1 or PKCS#8.
func rsaKeyFromDER(der []byte) (*rsa.PublicKey, error) {
	if key, err := x509.ParsePKIXPublicKey(der); err == nil {
		if rsaKey, ok := key.(*rsa.PublicKey); ok {
			return rsaKey, nil
		}
		return nil, fmt.Errorf("%w: key is not RSA (got %T)", ErrInvalidKeyMaterial, key)
	}
	if key, err := x509.ParsePKCS1PublicKey(der); err == nil {
		return key, nil
	}
	if key, err := x509.ParsePKCS8PrivateKey(der); err == nil {
		if rsaKey, ok := key.(*rsa.PrivateKey); ok {
			return &rsaKey.PublicKey, nil
		}
		return nil, fmt.Errorf("%w: key is not RSA (got %T)", ErrInvalidKeyMaterial, key)
	}
	if key, err := x509.ParsePKCS1PrivateKey(der); err == nil {
		return &key.PublicKey, nil
	}
	return nil, fmt.Errorf("%w: unrecognised RSA key encoding", ErrInvalidKeyMaterial)
}

// ecdsaPublicKey parses an ECDSA verification key from PEM or bare bytes and
// checks that it lies on the curve the requested algorithm names.
func ecdsaPublicKey(material []byte, curve elliptic.Curve) (*ecdsa.PublicKey, error) {
	if len(material) == 0 {
		return nil, fmt.Errorf("%w: empty key", ErrInvalidKeyMaterial)
	}
	if len(material) > maxKeyBytes {
		return nil, fmt.Errorf("%w: key exceeds %d bytes", ErrInvalidKeyMaterial, maxKeyBytes)
	}
	if err := rejectEncryptedPEM(material); err != nil {
		return nil, err
	}

	key, err := parseECDSAPublic(material)
	if err != nil {
		return nil, err
	}
	if key.Curve != curve {
		return nil, fmt.Errorf("%w: algorithm requires %s, key is %s",
			ErrInvalidKeyMaterial, curve.Params().Name, key.Curve.Params().Name)
	}
	return key, nil
}

// parseECDSAPublic parses an ECDSA public key in PEM (PKIX or SEC 1) or bare DER
// form, accepting a private key and reducing it to its public half.
func parseECDSAPublic(material []byte) (*ecdsa.PublicKey, error) {
	if block, _ := pem.Decode(material); block != nil {
		switch block.Type {
		case pemTypePublicKey:
			key, err := jwt.ParseECPublicKeyFromPEM(pem.EncodeToMemory(block))
			if err != nil {
				return nil, fmt.Errorf("%w: error parsing EC public key: %w", ErrInvalidKeyMaterial, err)
			}
			return key, nil
		case pemTypeECPrivateKey, pemTypePrivateKey:
			key, err := jwt.ParseECPrivateKeyFromPEM(pem.EncodeToMemory(block))
			if err != nil {
				return nil, fmt.Errorf("%w: error parsing EC private key: %w", ErrInvalidKeyMaterial, err)
			}
			return &key.PublicKey, nil
		default:
			return nil, fmt.Errorf("%w: unsupported PEM block type %q", ErrInvalidKeyMaterial, block.Type)
		}
	}
	return parseECDSAPublicDER(material)
}

// parseECDSAPublicDER parses bare DER key material as PKIX, SEC 1 or PKCS#8.
func parseECDSAPublicDER(der []byte) (*ecdsa.PublicKey, error) {
	if key, err := x509.ParsePKIXPublicKey(der); err == nil {
		if ecKey, ok := key.(*ecdsa.PublicKey); ok {
			return ecKey, nil
		}
		return nil, fmt.Errorf("%w: key is not ECDSA (got %T)", ErrInvalidKeyMaterial, key)
	}
	if key, err := x509.ParseECPrivateKey(der); err == nil {
		return &key.PublicKey, nil
	}
	if key, err := x509.ParsePKCS8PrivateKey(der); err == nil {
		if ecKey, ok := key.(*ecdsa.PrivateKey); ok {
			return &ecKey.PublicKey, nil
		}
		return nil, fmt.Errorf("%w: key is not ECDSA (got %T)", ErrInvalidKeyMaterial, key)
	}
	return nil, fmt.Errorf("%w: unrecognised ECDSA key encoding", ErrInvalidKeyMaterial)
}

// ed25519PublicKey parses an Ed25519 verification key from PEM (PKIX or PKCS#8)
// or from bare bytes. Bare bytes may be either the 32-byte public key or the
// 64-byte private key, of which the trailing 32 bytes are the public half.
func ed25519PublicKey(material []byte) (ed25519.PublicKey, error) {
	if len(material) == 0 {
		return nil, fmt.Errorf("%w: empty key", ErrInvalidKeyMaterial)
	}
	if len(material) > maxKeyBytes {
		return nil, fmt.Errorf("%w: key exceeds %d bytes", ErrInvalidKeyMaterial, maxKeyBytes)
	}
	if err := rejectEncryptedPEM(material); err != nil {
		return nil, err
	}

	if block, _ := pem.Decode(material); block != nil {
		return ed25519PublicKeyFromPEMBlock(block)
	}
	switch len(material) {
	case ed25519.PublicKeySize:
		return ed25519.PublicKey(material), nil
	case ed25519.PrivateKeySize:
		return ed25519.PrivateKey(material).Public().(ed25519.PublicKey), nil
	default:
		return nil, fmt.Errorf("%w: Ed25519 key must be %d or %d bytes, got %d",
			ErrInvalidKeyMaterial, ed25519.PublicKeySize, ed25519.PrivateKeySize, len(material))
	}
}

// ed25519PublicKeyFromPEMBlock parses a PKIX public key or a PKCS#8 private key.
func ed25519PublicKeyFromPEMBlock(block *pem.Block) (ed25519.PublicKey, error) {
	switch block.Type {
	case pemTypePublicKey:
		parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidKeyMaterial, err)
		}
		key, ok := parsed.(ed25519.PublicKey)
		if !ok {
			return nil, fmt.Errorf("%w: key is not Ed25519 (got %T)", ErrInvalidKeyMaterial, parsed)
		}
		return key, nil
	case pemTypePrivateKey:
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidKeyMaterial, err)
		}
		key, ok := parsed.(ed25519.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("%w: key is not Ed25519 (got %T)", ErrInvalidKeyMaterial, parsed)
		}
		return key.Public().(ed25519.PublicKey), nil
	default:
		return nil, fmt.Errorf("%w: unsupported PEM block type %q", ErrInvalidKeyMaterial, block.Type)
	}
}

// p384PublicKey parses a NIST P-384 public key from the forms a PASETO V3
// issuer is likely to export: PEM (PKIX or SEC 1), bare DER, or the 49-byte
// compressed-point encoding PASETO V3 specifies on the wire.
func p384PublicKey(material []byte) (*ecdsa.PublicKey, error) {
	if len(material) == 0 {
		return nil, fmt.Errorf("%w: empty key", ErrInvalidKeyMaterial)
	}
	if len(material) > maxKeyBytes {
		return nil, fmt.Errorf("%w: key exceeds %d bytes", ErrInvalidKeyMaterial, maxKeyBytes)
	}

	// The compressed form is not valid DER, so it has to be recognised before the
	// generic parser is asked to interpret the bytes.
	if block, _ := pem.Decode(material); block == nil && len(material) == p384CompressedSize {
		x, y := elliptic.UnmarshalCompressed(elliptic.P384(), material)
		if x == nil {
			return nil, fmt.Errorf("%w: compressed P-384 point is invalid", ErrInvalidKeyMaterial)
		}
		return &ecdsa.PublicKey{Curve: elliptic.P384(), X: x, Y: y}, nil
	}
	return ecdsaPublicKey(material, elliptic.P384())
}

// p384CompressedSize is the length of a compressed P-384 public key: the
// x-coordinate plus one prefix byte.
const p384CompressedSize = 49

// p384CompressedBytes returns the PASETO V3 public-key encoding of key.
func p384CompressedBytes(key *ecdsa.PublicKey) []byte {
	return elliptic.MarshalCompressed(elliptic.P384(), key.X, key.Y)
}

// symmetricKey decodes a hex-encoded symmetric key and checks its length.
//
// PASETO local keys are 32 bytes; the caller passes the length its version
// requires. Hex is the form the CLI documents, so it is the form the service
// accepts, and an odd-length or non-hex string is reported as unusable material
// rather than as a token failure.
func symmetricKey(material string, want int) ([]byte, error) {
	key, err := hex.DecodeString(material)
	if err != nil {
		return nil, fmt.Errorf("%w: symmetric key must be hex: %w", ErrInvalidKeyMaterial, err)
	}
	if len(key) != want {
		return nil, fmt.Errorf("%w: symmetric key must be %d bytes, got %d",
			ErrInvalidKeyMaterial, want, len(key))
	}
	return key, nil
}

// rejectEncryptedPEM refuses a password-protected private key before any parser
// sees it. An encrypted key is a well-formed PEM block whose payload is
// ciphertext, which x509 reports as a corrupt ASN.1 structure - a misleading
// diagnosis for a key that simply needs decrypting first. The detection is
// shared with the CLI, so a key the decode commands reject with "decrypt it
// first" is rejected here with the same explanation.
func rejectEncryptedPEM(material []byte) error {
	if err := pemkey.Check(material); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidKeyMaterial, err)
	}
	return nil
}
