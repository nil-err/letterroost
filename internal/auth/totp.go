package auth

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	totpPeriodSeconds = 30
	totpDigits        = 6
	totpSkewSteps     = 1 // accept previous, current, and next 30s step
)

// ErrInvalidTOTPSecret indicates a malformed Base32 TOTP shared secret.
var ErrInvalidTOTPSecret = errors.New("invalid base32 TOTP secret")

// DecodeTOTPSecret normalizes and Base32-decodes an RFC 6238 TOTP shared secret.
func DecodeTOTPSecret(secret string) ([]byte, error) {
	cleaned := strings.ToUpper(strings.TrimSpace(secret))
	cleaned = strings.ReplaceAll(cleaned, " ", "")
	cleaned = strings.ReplaceAll(cleaned, "-", "")
	if cleaned == "" {
		return nil, ErrInvalidTOTPSecret
	}
	if rem := len(cleaned) % 8; rem != 0 {
		cleaned += strings.Repeat("=", 8-rem)
	}
	key, err := base32.StdEncoding.DecodeString(cleaned)
	if err != nil || len(key) == 0 {
		return nil, ErrInvalidTOTPSecret
	}
	return key, nil
}

// GenerateTOTP computes the 6-digit RFC 6238 HMAC-SHA1 TOTP code for secret at timestamp at.
func GenerateTOTP(secret string, at time.Time) (string, error) {
	key, err := DecodeTOTPSecret(secret)
	if err != nil {
		return "", err
	}
	counter := uint64(at.UTC().Unix() / totpPeriodSeconds)
	return hotpSHA1(key, counter), nil
}

// VerifyTOTP validates a 6-digit RFC 6238 TOTP code allowing ±1 time step (±30s) clock skew.
func VerifyTOTP(secret, code string, at time.Time) bool {
	_, ok := MatchTOTP(secret, code, at)
	return ok
}

// MatchTOTP returns the newest matching counter for one-time consumption.
func MatchTOTP(secret, code string, at time.Time) (int64, bool) {
	code = strings.TrimSpace(code)
	code = strings.ReplaceAll(code, " ", "")
	if len(code) != totpDigits {
		return 0, false
	}
	for i := 0; i < len(code); i++ {
		if code[i] < '0' || code[i] > '9' {
			return 0, false
		}
	}
	key, err := DecodeTOTPSecret(secret)
	if err != nil {
		return 0, false
	}
	baseStep := at.UTC().Unix() / totpPeriodSeconds
	matched := int64(-1)
	for delta := int64(-totpSkewSteps); delta <= totpSkewSteps; delta++ {
		step := baseStep + delta
		if step < 0 {
			continue
		}
		cand := hotpSHA1(key, uint64(step))
		if subtle.ConstantTimeCompare([]byte(cand), []byte(code)) == 1 {
			matched = step
		}
	}
	return matched, matched >= 0
}

func hotpSHA1(key []byte, counter uint64) string {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], counter)
	mac := hmac.New(sha1.New, key)
	mac.Write(buf[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	binCode := (uint32(sum[offset])&0x7f)<<24 |
		(uint32(sum[offset+1])&0xff)<<16 |
		(uint32(sum[offset+2])&0xff)<<8 |
		(uint32(sum[offset+3]) & 0xff)
	return fmt.Sprintf("%06d", binCode%1000000)
}
