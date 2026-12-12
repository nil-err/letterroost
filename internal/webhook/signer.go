package webhook

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/db"
)

const (
	HeaderEventID      = "X-MailHub-Event-Id"
	HeaderEventType    = "X-MailHub-Event-Type"
	HeaderTimestamp    = "X-MailHub-Timestamp"
	HeaderSignature256 = "X-MailHub-Signature-256"

	EventWebhookTest = "webhook.test"
)

// SupportedEvents lists all selectable domain event types for webhook subscriptions.
var SupportedEvents = []string{
	archive.EventMailReceived,
	archive.EventMailArchived,
	archive.EventMailCollected,
	archive.EventMailSent,
	archive.EventAccountAuthError,
}

var allowedEventSet = map[string]struct{}{
	archive.EventMailReceived:     {},
	archive.EventMailArchived:     {},
	archive.EventMailCollected:    {},
	archive.EventMailSent:         {},
	archive.EventAccountAuthError: {},
	"*":                           {},
}

// GenerateSecret produces a high-entropy webhook signing secret ("whsec_<64 hex chars>").
func GenerateSecret() (string, error) {
	buf := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return "", fmt.Errorf("generate webhook secret: %w", err)
	}
	return "whsec_" + hex.EncodeToString(buf), nil
}

// SignPayload computes the canonical MailHub HMAC-SHA256 webhook signature header value:
//
//	sha256=<hex(HMAC-SHA256(secret, "<unix_seconds>." + rawBody))>
func SignPayload(secret string, timestamp int64, rawBody []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(timestamp, 10)))
	mac.Write([]byte("."))
	mac.Write(rawBody)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifySignature verifies an incoming X-MailHub-Signature-256 header using constant-time comparison.
func VerifySignature(secret string, timestamp int64, rawBody []byte, headerVal string) bool {
	expected := SignPayload(secret, timestamp, rawBody)
	return hmac.Equal([]byte(expected), []byte(strings.TrimSpace(headerVal)))
}

// ValidateEvents validates and deduplicates subscription event types.
func ValidateEvents(events []string) ([]string, error) {
	if len(events) == 0 {
		return []string{archive.EventMailReceived}, nil
	}
	seen := make(map[string]struct{}, len(events))
	out := make([]string, 0, len(events))
	for _, raw := range events {
		ev := strings.TrimSpace(raw)
		if ev == "" {
			continue
		}
		if _, ok := allowedEventSet[ev]; !ok {
			return nil, fmt.Errorf("unsupported webhook event type %q", ev)
		}
		if _, dup := seen[ev]; dup {
			continue
		}
		seen[ev] = struct{}{}
		out = append(out, ev)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("at least one webhook event type is required")
	}
	return out, nil
}

// ValidateBodyMode validates a webhook body redaction level (defaults to snippet_200 when empty).
func ValidateBodyMode(mode string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(mode))
	if m == "" {
		return db.WebhookBodyModeSnippet200, nil
	}
	switch m {
	case db.WebhookBodyModeFull, db.WebhookBodyModeSnippet200, db.WebhookBodyModeMetadataOnly:
		return m, nil
	default:
		return "", fmt.Errorf("invalid body_mode %q (expected full, snippet_200, or metadata_only)", mode)
	}
}

// ValidateWorkBodyMode validates the work-account redaction mode (defaults to metadata_only when empty).
func ValidateWorkBodyMode(mode string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(mode))
	if m == "" {
		return db.WebhookBodyModeMetadataOnly, nil
	}
	switch m {
	case db.WebhookBodyModeFull, db.WebhookBodyModeSnippet200, db.WebhookBodyModeMetadataOnly:
		return m, nil
	default:
		return "", fmt.Errorf("invalid work_body_mode %q (expected full, snippet_200, or metadata_only)", mode)
	}
}
