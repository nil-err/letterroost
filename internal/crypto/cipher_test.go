package crypto

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

func TestParseKeyAndNewFromEnv(t *testing.T) {
	rawKey := bytes.Repeat([]byte{0x42}, KeySize)
	b64Key := base64.StdEncoding.EncodeToString(rawKey)
	rawB64Key := base64.RawStdEncoding.EncodeToString(rawKey)
	urlB64Key := base64.URLEncoding.EncodeToString(rawKey)
	hexKey := hex.EncodeToString(rawKey)

	cases := []struct {
		name string
		val  string
	}{
		{name: "base64_std", val: b64Key},
		{name: "base64_raw", val: rawB64Key},
		{name: "base64_url", val: urlB64Key},
		{name: "hex_64", val: hexKey},
		{name: "with_whitespace", val: "  " + b64Key + "\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseKey(tc.val)
			if err != nil {
				t.Fatalf("ParseKey(%s) error: %v", tc.name, err)
			}
			if !bytes.Equal(got, rawKey) {
				t.Fatalf("parsed key mismatch")
			}
		})
	}

	// Invalid keys must fail cleanly.
	for _, bad := range []string{"", "   ", "short", base64.StdEncoding.EncodeToString([]byte("16-byte-key-only")), strings.Repeat("z", 64)} {
		if _, err := ParseKey(bad); err == nil {
			t.Fatalf("expected error for invalid key %q", bad)
		}
	}

	// Load from env.
	t.Setenv("MAILHUB_TEST_KEY", hexKey)
	c, err := NewFromEnv("MAILHUB_TEST_KEY")
	if err != nil {
		t.Fatalf("NewFromEnv valid key failed: %v", err)
	}
	ct, err := c.EncryptString("synthetic-secret-token")
	if err != nil {
		t.Fatalf("EncryptString failed: %v", err)
	}
	pt, err := c.DecryptString(ct)
	if err != nil || pt != "synthetic-secret-token" {
		t.Fatalf("DecryptString got %q, err=%v", pt, err)
	}

	// Unset env fails without leaking values.
	t.Setenv("MAILHUB_TEST_MISSING_KEY", "")
	if _, err := NewFromEnv("MAILHUB_TEST_MISSING_KEY"); !errors.Is(err, ErrEmptyMasterKey) {
		t.Fatalf("expected ErrEmptyMasterKey, got %v", err)
	}

	badSecret := "super-secret-but-invalid-key-value"
	t.Setenv("MAILHUB_TEST_BAD_KEY", badSecret)
	if _, err := NewFromEnv("MAILHUB_TEST_BAD_KEY"); err == nil {
		t.Fatal("expected error for bad env key")
	} else if strings.Contains(err.Error(), badSecret) {
		t.Fatalf("error message leaked raw env value: %v", err)
	}
}

func TestEncryptDecryptRoundTripAndErrors(t *testing.T) {
	k1, err := GenerateKeyBase64()
	if err != nil {
		t.Fatalf("GenerateKeyBase64: %v", err)
	}
	k2, err := GenerateKeyBase64()
	if err != nil {
		t.Fatalf("GenerateKeyBase64: %v", err)
	}
	c1, err := NewFromString(k1)
	if err != nil {
		t.Fatalf("NewFromString k1: %v", err)
	}
	c2, err := NewFromString(k2)
	if err != nil {
		t.Fatalf("NewFromString k2: %v", err)
	}

	for _, sample := range []string{"", "hello", `{"refresh_token":"synth_tok_123","pass":"synth_pw"}`, "中文测试密钥内容"} {
		ct, err := c1.EncryptString(sample)
		if err != nil {
			t.Fatalf("EncryptString(%q): %v", sample, err)
		}
		if !strings.HasPrefix(ct, VersionPrefix) {
			t.Fatalf("ciphertext missing v1 prefix: %q", ct)
		}
		pt, err := c1.DecryptString(ct)
		if err != nil {
			t.Fatalf("DecryptString(%q): %v", sample, err)
		}
		if pt != sample {
			t.Fatalf("roundtrip mismatch: want %q, got %q", sample, pt)
		}

		// Wrong key must fail.
		if _, err := c2.DecryptString(ct); !errors.Is(err, ErrDecryptFailed) {
			t.Fatalf("wrong key expected ErrDecryptFailed, got %v", err)
		}

		// Tampered ciphertext must fail.
		raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(ct, VersionPrefix))
		if err != nil {
			t.Fatalf("decode raw: %v", err)
		}
		raw[len(raw)-1] ^= 0x01
		tampered := VersionPrefix + base64.StdEncoding.EncodeToString(raw)
		if _, err := c1.DecryptString(tampered); !errors.Is(err, ErrDecryptFailed) {
			t.Fatalf("tampered ciphertext expected ErrDecryptFailed, got %v", err)
		}

		// Tampered nonce must also fail.
		raw[len(raw)-1] ^= 0x01
		raw[0] ^= 0x80
		tamperedNonce := VersionPrefix + base64.StdEncoding.EncodeToString(raw)
		if _, err := c1.DecryptString(tamperedNonce); !errors.Is(err, ErrDecryptFailed) {
			t.Fatalf("tampered nonce expected ErrDecryptFailed, got %v", err)
		}
	}

	// Unsupported prefix & malformed payload checks.
	if _, err := c1.Decrypt("v2:AAAA"); !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("expected ErrUnsupportedVersion, got %v", err)
	}
	if _, err := c1.Decrypt("v1:%%%notbase64%%%"); !errors.Is(err, ErrInvalidCiphertext) {
		t.Fatalf("expected ErrInvalidCiphertext, got %v", err)
	}
	if _, err := c1.Decrypt("v1:" + base64.StdEncoding.EncodeToString([]byte("short"))); !errors.Is(err, ErrInvalidCiphertext) {
		t.Fatalf("expected ErrInvalidCiphertext for short payload, got %v", err)
	}
}

func TestEncryptRandomNonceUnique(t *testing.T) {
	k, err := GenerateKeyBase64()
	if err != nil {
		t.Fatalf("GenerateKeyBase64: %v", err)
	}
	c, err := NewFromString(k)
	if err != nil {
		t.Fatalf("NewFromString: %v", err)
	}

	const iterations = 128
	seenNonces := make(map[string]struct{}, iterations)
	seenCiphertexts := make(map[string]struct{}, iterations)

	for i := 0; i < iterations; i++ {
		ct, err := c.EncryptString("same-plaintext-every-time")
		if err != nil {
			t.Fatalf("EncryptString iter %d: %v", i, err)
		}
		if _, dup := seenCiphertexts[ct]; dup {
			t.Fatalf("duplicate ciphertext on iteration %d", i)
		}
		seenCiphertexts[ct] = struct{}{}

		raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(ct, VersionPrefix))
		if err != nil {
			t.Fatalf("decode ciphertext: %v", err)
		}
		nonceHex := hex.EncodeToString(raw[:NonceSize])
		if _, dup := seenNonces[nonceHex]; dup {
			t.Fatalf("duplicate nonce %s on iteration %d", nonceHex, i)
		}
		seenNonces[nonceHex] = struct{}{}
	}
}
