package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

const (
	// VersionPrefix marks ciphertexts produced by v1 AES-256-GCM.
	VersionPrefix = "v1:"
	// KeySize is the required 256-bit key length in bytes.
	KeySize = 32
	// NonceSize is the standard 96-bit GCM nonce length in bytes.
	NonceSize = 12
	// PrimaryMasterKeyEnv is the preferred environment variable holding the master key.
	PrimaryMasterKeyEnv = "LETTERROOST_MASTER_KEY"
	// DefaultMasterKeyEnv is the legacy environment variable holding the master key (fallback).
	DefaultMasterKeyEnv = "MAILHUB_MASTER_KEY"
)

var (
	ErrEmptyMasterKey     = errors.New("master key is empty")
	ErrInvalidMasterKey   = errors.New("master key must decode to 32 bytes (base64 or 64-char hex)")
	ErrUnsupportedVersion = errors.New("ciphertext missing supported version prefix")
	ErrInvalidCiphertext  = errors.New("ciphertext is malformed")
	ErrDecryptFailed      = errors.New("ciphertext authentication failed")
)

// Cipher performs authenticated AES-256-GCM encryption for stored credentials.
type Cipher struct {
	aead cipher.AEAD
	rand io.Reader
	key  []byte
}

// ParseKey decodes a 32-byte AES-256 master key from hex (64 chars) or base64.
func ParseKey(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, ErrEmptyMasterKey
	}

	// 32-byte hex is strictly 64 chars (whereas 32-byte base64 is 43 or 44 chars).
	if len(s) == KeySize*2 {
		if b, err := hex.DecodeString(s); err == nil && len(b) == KeySize {
			return b, nil
		}
	}

	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	for _, enc := range encodings {
		if b, err := enc.DecodeString(s); err == nil && len(b) == KeySize {
			return b, nil
		}
	}

	return nil, ErrInvalidMasterKey
}

// GenerateKeyBase64 creates a fresh cryptographically random 32-byte master key encoded in base64.
func GenerateKeyBase64() (string, error) {
	key := make([]byte, KeySize)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return "", fmt.Errorf("generate master key: %w", err)
	}
	return base64.StdEncoding.EncodeToString(key), nil
}

// New constructs a Cipher from a raw 32-byte key.
func New(key []byte) (*Cipher, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("%w: got %d bytes", ErrInvalidMasterKey, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("init aes cipher: %w", err)
	}
	aead, err := cipher.NewGCMWithNonceSize(block, NonceSize)
	if err != nil {
		return nil, fmt.Errorf("init aes-gcm: %w", err)
	}
	return &Cipher{
		aead: aead,
		rand: rand.Reader,
		key:  append([]byte(nil), key...),
	}, nil
}

// NewFromString parses a base64 or hex 32-byte key and constructs a Cipher.
func NewFromString(raw string) (*Cipher, error) {
	key, err := ParseKey(raw)
	if err != nil {
		return nil, err
	}
	return New(key)
}

// NewFromEnv loads and validates the master key from the specified environment variable
// (or LETTERROOST_MASTER_KEY with fallback to MAILHUB_MASTER_KEY when envVar is empty).
// Never echoes the key value in errors.
func NewFromEnv(envVar string) (*Cipher, error) {
	if strings.TrimSpace(envVar) != "" {
		val, ok := os.LookupEnv(envVar)
		if !ok || strings.TrimSpace(val) == "" {
			return nil, fmt.Errorf("env %s: %w", envVar, ErrEmptyMasterKey)
		}
		c, err := NewFromString(val)
		if err != nil {
			return nil, fmt.Errorf("env %s: %w", envVar, err)
		}
		return c, nil
	}
	if val, ok := os.LookupEnv(PrimaryMasterKeyEnv); ok && strings.TrimSpace(val) != "" {
		c, err := NewFromString(val)
		if err != nil {
			return nil, fmt.Errorf("env %s: %w", PrimaryMasterKeyEnv, err)
		}
		return c, nil
	}
	val, ok := os.LookupEnv(DefaultMasterKeyEnv)
	if !ok || strings.TrimSpace(val) == "" {
		return nil, fmt.Errorf("env %s: %w", DefaultMasterKeyEnv, ErrEmptyMasterKey)
	}
	c, err := NewFromString(val)
	if err != nil {
		return nil, fmt.Errorf("env %s: %w", DefaultMasterKeyEnv, err)
	}
	return c, nil
}

// Encrypt encrypts plaintext using a fresh random 12-byte nonce and returns "v1:<base64(nonce||ct||tag)>".
func (c *Cipher) Encrypt(plaintext []byte) (string, error) {
	return c.EncryptBound(plaintext, nil)
}

// DeriveKey returns a 32-byte key bound to purpose under the master key.
// It lets callers derive independent subkeys without exposing the master key.
func (c *Cipher) DeriveKey(purpose string) []byte {
	mac := hmac.New(sha256.New, c.key)
	mac.Write([]byte("letterroost.derive.v1\x00"))
	mac.Write([]byte(purpose))
	return mac.Sum(nil)
}

// AuthenticatorPurpose separates TOTP data from mail credentials and other administrators.
func AuthenticatorPurpose(user string) []byte {
	return []byte("letterroost.totp.v1/web/" + user)
}

// EncryptBound authenticates a purpose alongside the encrypted data.
func (c *Cipher) EncryptBound(plaintext, purpose []byte) (string, error) {
	nonce := make([]byte, NonceSize)
	if _, err := io.ReadFull(c.rand, nonce); err != nil {
		return "", fmt.Errorf("generate nonce: %w", err)
	}
	combined := c.aead.Seal(nonce, nonce, plaintext, purpose)
	return VersionPrefix + base64.StdEncoding.EncodeToString(combined), nil
}

// EncryptString encrypts a UTF-8 string and returns its versioned ciphertext representation.
func (c *Cipher) EncryptString(plaintext string) (string, error) {
	return c.Encrypt([]byte(plaintext))
}

// Decrypt verifies and decrypts a versioned ciphertext string produced by Encrypt.
func (c *Cipher) Decrypt(encoded string) ([]byte, error) {
	return c.DecryptBound(encoded, nil)
}

func (c *Cipher) DecryptBound(encoded string, purpose []byte) ([]byte, error) {
	if !strings.HasPrefix(encoded, VersionPrefix) {
		return nil, ErrUnsupportedVersion
	}
	payload := strings.TrimPrefix(encoded, VersionPrefix)
	raw, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid base64", ErrInvalidCiphertext)
	}
	minLen := NonceSize + c.aead.Overhead()
	if len(raw) < minLen {
		return nil, fmt.Errorf("%w: too short", ErrInvalidCiphertext)
	}
	nonce := raw[:NonceSize]
	ct := raw[NonceSize:]
	plaintext, err := c.aead.Open(nil, nonce, ct, purpose)
	if err != nil {
		return nil, ErrDecryptFailed
	}
	if plaintext == nil {
		return []byte{}, nil
	}
	return plaintext, nil
}

// DecryptString verifies and decrypts a versioned ciphertext string into a Go string.
func (c *Cipher) DecryptString(encoded string) (string, error) {
	b, err := c.Decrypt(encoded)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
