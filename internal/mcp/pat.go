package mcp

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nil-err/letterroost/internal/db"
)

const (
	PATPrefix           = "mh_pat_"
	PATDisplayPrefixLen = len(PATPrefix) + 8 // e.g. "mh_pat_a1b2c3d4"
	ApprovalTokenPrefix = "mh_apv_"

	ScopeRead     = "read"
	ScopeOrganize = "organize"
	ScopeDraft    = "draft"
	ScopeSend     = "send"

	DefaultRateLimitPerHour        = 20
	DefaultRateLimitPerDay         = 50
	DefaultMaxRecipientsPerMessage = 20
	DefaultApprovalTTL             = 15 * time.Minute
	MaxApprovalTTL                 = 60 * time.Minute
)

// DefaultScopes is the least-privilege default scope set for new PATs (deliberately excludes "send").
var DefaultScopes = []string{ScopeRead, ScopeOrganize, ScopeDraft}

// AllScopes lists every valid capability scope in canonical order.
var AllScopes = []string{ScopeRead, ScopeOrganize, ScopeDraft, ScopeSend}

var validScopeSet = map[string]struct{}{
	ScopeRead:     {},
	ScopeOrganize: {},
	ScopeDraft:    {},
	ScopeSend:     {},
}

// GeneratePAT creates a cryptographically random Scoped PAT ("mh_pat_<64 hex chars>"),
// returning its one-time plaintext, its SHA-256 hex hash (stored in SQLite), and a safe non-secret prefix.
func GeneratePAT() (plaintext, hashHex, displayPrefix string, err error) {
	buf := make([]byte, 32)
	if _, err = io.ReadFull(rand.Reader, buf); err != nil {
		return "", "", "", fmt.Errorf("generate pat entropy: %w", err)
	}
	plaintext = PATPrefix + hex.EncodeToString(buf)
	hashHex = HashToken(plaintext)
	displayPrefix = plaintext[:PATDisplayPrefixLen] // e.g. "mh_pat_a1b2c3d4"
	return plaintext, hashHex, displayPrefix, nil
}

// ExtractPATPrefix extracts the non-secret lookup prefix ("mh_pat_<8 chars>") from a raw PAT.
func ExtractPATPrefix(raw string) (string, bool) {
	if !strings.HasPrefix(raw, PATPrefix) || len(raw) < PATDisplayPrefixLen {
		return "", false
	}
	return raw[:PATDisplayPrefixLen], true
}

// GenerateApprovalToken creates a high-entropy one-time draft send approval token ("mh_apv_<64 hex chars>").
func GenerateApprovalToken() (plaintext, hashHex string, err error) {
	buf := make([]byte, 32)
	if _, err = io.ReadFull(rand.Reader, buf); err != nil {
		return "", "", fmt.Errorf("generate approval token entropy: %w", err)
	}
	plaintext = ApprovalTokenPrefix + hex.EncodeToString(buf)
	return plaintext, HashToken(plaintext), nil
}

// HashToken computes the lowercase SHA-256 hex digest of a raw secret token.
func HashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// ValidateScopes normalizes, validates, and deduplicates capability scopes.
// Empty input defaults to DefaultScopes (["read","organize","draft"] — never auto-grants "send").
func ValidateScopes(scopes []string) ([]string, error) {
	if len(scopes) == 0 {
		return append([]string(nil), DefaultScopes...), nil
	}
	seen := make(map[string]struct{}, len(scopes))
	out := make([]string, 0, len(scopes))
	for _, raw := range scopes {
		s := strings.ToLower(strings.TrimSpace(raw))
		if s == "" {
			continue
		}
		if _, ok := validScopeSet[s]; !ok {
			return nil, fmt.Errorf("invalid mcp scope %q (allowed: read, organize, draft, send)", raw)
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("at least one mcp scope is required")
	}
	return out, nil
}

// ParseStringListJSON parses a JSON string array cleanly into a deduplicated trimmed slice.
func ParseStringListJSON(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	var list []string
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return []string{}
	}
	seen := make(map[string]struct{}, len(list))
	out := make([]string, 0, len(list))
	for _, item := range list {
		v := strings.TrimSpace(item)
		if v == "" {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

// TokenContext represents a verified, active Scoped PAT and its two-dimensional permissions.
type TokenContext struct {
	Token           *db.MCPToken
	Scopes          map[string]bool
	AccountScopes   []string
	AccountScopeSet map[string]bool
}

func newTokenContext(tok *db.MCPToken) *TokenContext {
	scopes := make(map[string]bool)
	for _, s := range ParseStringListJSON(tok.ScopesJSON) {
		scopes[strings.ToLower(s)] = true
	}
	accScopes := ParseStringListJSON(tok.AccountScopesJSON)
	sort.Strings(accScopes)
	accSet := make(map[string]bool, len(accScopes))
	for _, id := range accScopes {
		accSet[id] = true
	}
	return &TokenContext{
		Token:           tok,
		Scopes:          scopes,
		AccountScopes:   accScopes,
		AccountScopeSet: accSet,
	}
}

// HasScope returns true if the PAT was explicitly granted the requested capability scope.
func (tc *TokenContext) HasScope(scope string) bool {
	if tc == nil {
		return false
	}
	return tc.Scopes[strings.ToLower(scope)]
}

// AllowsAccount returns true if the PAT has unrestricted account scope (empty allowlist)
// or if accountID is explicitly in the PAT's account allowlist.
func (tc *TokenContext) AllowsAccount(accountID string) bool {
	if tc == nil {
		return false
	}
	if len(tc.AccountScopeSet) == 0 {
		return true
	}
	return tc.AccountScopeSet[strings.TrimSpace(accountID)]
}

// ActorLabel formats the human-readable draft created_by attribution string ("mcp:<name>").
func (tc *TokenContext) ActorLabel() string {
	if tc == nil || tc.Token == nil {
		return "mcp"
	}
	name := strings.TrimSpace(tc.Token.Name)
	name = strings.ReplaceAll(name, "\r", "")
	name = strings.ReplaceAll(name, "\n", "")
	if name == "" {
		return "mcp:" + tc.Token.ID
	}
	label := "mcp:" + name
	if utf8.RuneCountInString(label) > 64 {
		return string([]rune(label)[:64])
	}
	return label
}

type canonicalDraftAttachment struct {
	ID                 string `json:"id"`
	Filename           string `json:"filename"`
	ContentType        string `json:"content_type"`
	Size               int64  `json:"size"`
	StorageRelPath     string `json:"storage_rel_path"`
	SourceMessageID    string `json:"source_message_id"`
	SourceAttachmentID string `json:"source_attachment_id"`
	ContentSHA256      string `json:"content_sha256,omitempty"`
}

type canonicalDraftSnapshot struct {
	AccountID              string                     `json:"account_id"`
	FromAddress            string                     `json:"from_address"`
	FromName               string                     `json:"from_name"`
	ReplyTo                string                     `json:"reply_to"`
	ToJSON                 string                     `json:"to_json"`
	CCJSON                 string                     `json:"cc_json"`
	BCCJSON                string                     `json:"bcc_json"`
	Subject                string                     `json:"subject"`
	TextBody               string                     `json:"text_body"`
	HTMLBody               string                     `json:"html_body"`
	ReplyToMessageID       string                     `json:"reply_to_message_id"`
	InReplyTo              string                     `json:"in_reply_to"`
	ReferencesJSON         string                     `json:"references_json"`
	ForwardSourceMessageID string                     `json:"forward_source_message_id"`
	Attachments            []canonicalDraftAttachment `json:"attachments"`
}

// ComputeDraftContentDigest calculates a deterministic SHA-256 hex digest over all outbound-significant
// fields and attachments of a draft, binding human approval tokens strictly to the exact reviewed content.
func ComputeDraftContentDigest(d *db.Draft, atts []*db.DraftAttachment) string {
	if d == nil {
		return ""
	}
	cAtts := make([]canonicalDraftAttachment, 0, len(atts))
	for _, a := range atts {
		if a == nil {
			continue
		}
		cAtts = append(cAtts, canonicalDraftAttachment{
			ID:                 a.ID,
			Filename:           a.Filename,
			ContentType:        a.ContentType,
			Size:               a.Size,
			StorageRelPath:     a.StorageRelPath,
			SourceMessageID:    a.SourceMessageID,
			SourceAttachmentID: a.SourceAttachmentID,
			ContentSHA256:      a.ContentSHA256,
		})
	}
	sort.Slice(cAtts, func(i, j int) bool {
		if cAtts[i].ID != cAtts[j].ID {
			return cAtts[i].ID < cAtts[j].ID
		}
		return cAtts[i].Filename < cAtts[j].Filename
	})

	snap := canonicalDraftSnapshot{
		AccountID:              d.AccountID,
		FromAddress:            d.FromAddress,
		FromName:               d.FromName,
		ReplyTo:                d.ReplyTo,
		ToJSON:                 d.ToJSON,
		CCJSON:                 d.CCJSON,
		BCCJSON:                d.BCCJSON,
		Subject:                d.Subject,
		TextBody:               d.TextBody,
		HTMLBody:               d.HTMLBody,
		ReplyToMessageID:       d.ReplyToMessageID,
		InReplyTo:              d.InReplyTo,
		ReferencesJSON:         d.ReferencesJSON,
		ForwardSourceMessageID: d.ForwardSourceMessageID,
		Attachments:            cAtts,
	}
	raw, _ := json.Marshal(snap)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
