package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/mail"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/mimeparse"
	"github.com/nil-err/letterroost/internal/smtpsend"
	"github.com/nil-err/letterroost/internal/storage"
)

const (
	defaultGetMessageMaxChars = 32768
	maxGetMessageMaxChars     = 131072
	defaultAttachmentMaxBytes = 256 * 1024
	maxAttachmentMaxBytes     = 256 * 1024
	defaultSearchLimit        = 20
	maxSearchLimit            = 100
)

type auditMeta struct {
	AccountID       string
	MessageID       string
	OutcomeOverride string
}

type toolSpec struct {
	Definition    ToolDefinition
	RequiredScope string
}

var toolCatalog = []toolSpec{
	{
		RequiredScope: ScopeRead,
		Definition: ToolDefinition{
			Name:        "list_accounts",
			Description: "[Scope: read] List email accounts authorized for this PAT, including sync health, configured identities, custom-From alias policy, and work-account MCP send lock status.",
			InputSchema: map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"additionalProperties": false,
			},
		},
	},
	{
		RequiredScope: ScopeRead,
		Definition: ToolDefinition{
			Name:        "list_folders",
			Description: "[Scope: read] List unified inbox/system view counts, processing/collection folder tree, and monthly archive statistics scoped strictly to authorized accounts.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"account_id": map[string]any{"type": "string", "description": "Optional authorized account ID to filter folder and monthly statistics."},
				},
				"additionalProperties": false,
			},
		},
	},
	{
		RequiredScope: ScopeRead,
		Definition: ToolDefinition{
			Name:        "search_messages",
			Description: "[Scope: read] Search and filter archived/inbox messages across authorized accounts using FTS5 trigram + multi-dimensional metadata filters, returning compact summaries.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":          map[string]any{"type": "string", "description": "Full-text search query (Chinese/English supported)."},
					"account_id":     map[string]any{"type": "string", "description": "Filter by authorized account ID."},
					"folder_path":    map[string]any{"type": "string", "description": "Filter by processing folder path (e.g. Collect)."},
					"state":          map[string]any{"type": "string", "description": "Filter by archive state (e.g. ARCHIVED_LOCAL, REMOTE_REMOVED)."},
					"is_sent":        map[string]any{"type": "boolean", "description": "Filter by sent flag (true=sent only, false=received only)."},
					"inbox_only":     map[string]any{"type": "boolean", "description": "Only return messages currently active in inbox."},
					"starred_only":   map[string]any{"type": "boolean", "description": "Only return starred messages."},
					"has_attachment": map[string]any{"type": "boolean", "description": "Only return messages with attachments."},
					"from":           map[string]any{"type": "string", "description": "Substring filter on sender."},
					"to":             map[string]any{"type": "string", "description": "Substring filter on recipient."},
					"month":          map[string]any{"type": "string", "description": "UTC month filter YYYY-MM."},
					"after":          map[string]any{"type": "string", "description": "Lower date bound (YYYY-MM-DD or RFC3339)."},
					"before":         map[string]any{"type": "string", "description": "Upper date bound (YYYY-MM-DD or RFC3339)."},
					"limit":          map[string]any{"type": "integer", "minimum": 1, "maximum": maxSearchLimit, "default": defaultSearchLimit},
					"offset":         map[string]any{"type": "integer", "minimum": 0, "default": 0},
				},
				"additionalProperties": false,
			},
		},
	},
	{
		RequiredScope: ScopeRead,
		Definition: ToolDefinition{
			Name:        "get_message",
			Description: "[Scope: read] Read full details of an authorized message including cleaned plain-text body, thread context, attachment metadata, folders, and archive state.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"message_id"},
				"properties": map[string]any{
					"message_id":     map[string]any{"type": "string", "description": "Target message ID."},
					"max_body_chars": map[string]any{"type": "integer", "minimum": 256, "maximum": maxGetMessageMaxChars, "default": defaultGetMessageMaxChars},
				},
				"additionalProperties": false,
			},
		},
	},
	{
		RequiredScope: ScopeRead,
		Definition: ToolDefinition{
			Name:        "get_attachment",
			Description: "[Scope: read] Inspect an attachment on an authorized message. Text attachments return UTF-8 text capped at 256 KiB; binary attachments return metadata and SHA-256 only.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"message_id", "attachment_id"},
				"properties": map[string]any{
					"message_id":    map[string]any{"type": "string", "description": "Message ID owning the attachment."},
					"attachment_id": map[string]any{"type": "string", "description": "Attachment ID from get_message."},
					"max_bytes":     map[string]any{"type": "integer", "minimum": 1024, "maximum": maxAttachmentMaxBytes, "default": defaultAttachmentMaxBytes},
				},
				"additionalProperties": false,
			},
		},
	},
	{
		RequiredScope: ScopeOrganize,
		Definition: ToolDefinition{
			Name:        "copy_to_folder",
			Description: "[Scope: organize] Copy/link an authorized message into Collect or a processing folder without altering the immutable archive original.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"message_id", "folder_path"},
				"properties": map[string]any{
					"message_id":  map[string]any{"type": "string"},
					"folder_path": map[string]any{"type": "string", "description": "Target processing folder path (e.g. Collect or Finance/Invoices)."},
					"note":        map[string]any{"type": "string"},
				},
				"additionalProperties": false,
			},
		},
	},
	{
		RequiredScope: ScopeOrganize,
		Definition: ToolDefinition{
			Name:        "remove_from_folder",
			Description: "[Scope: organize] Remove a message link from a processing folder only; never deletes the archive original.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"message_id", "folder_path"},
				"properties": map[string]any{
					"message_id":  map[string]any{"type": "string"},
					"folder_path": map[string]any{"type": "string"},
				},
				"additionalProperties": false,
			},
		},
	},
	{
		RequiredScope: ScopeOrganize,
		Definition: ToolDefinition{
			Name:        "archive_message",
			Description: "[Scope: organize] Archive an inbox message locally and enqueue verified remote inbox removal (optionally copying to a processing folder first).",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"message_id"},
				"properties": map[string]any{
					"message_id":          map[string]any{"type": "string"},
					"copy_to_folder_path": map[string]any{"type": "string", "description": "Optional processing folder path to copy and verify before archiving."},
					"note":                map[string]any{"type": "string"},
					"idempotency_key":     map[string]any{"type": "string"},
				},
				"additionalProperties": false,
			},
		},
	},
	{
		RequiredScope: ScopeOrganize,
		Definition: ToolDefinition{
			Name:        "mark_message_flags",
			Description: "[Scope: organize] Update read/unread or starred flags on an authorized message.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"message_id"},
				"properties": map[string]any{
					"message_id": map[string]any{"type": "string"},
					"is_read":    map[string]any{"type": "boolean"},
					"is_starred": map[string]any{"type": "boolean"},
				},
				"additionalProperties": false,
			},
		},
	},
	{
		RequiredScope: ScopeDraft,
		Definition: ToolDefinition{
			Name:        "create_draft",
			Description: "[Scope: draft] Create an outbound email draft (Draft-First). Validates From against account identities/Purelymail domain whitelist, runs Smart Reply-From & threading when reply_to_message_id is supplied, and returns a Web UI review link.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"account_id":          map[string]any{"type": "string", "description": "Account ID (optional when reply_to_message_id is provided)."},
					"from_address":        map[string]any{"type": "string", "description": "Optional sender address (validated against identities or allowed_from_domains)."},
					"from_name":           map[string]any{"type": "string"},
					"reply_to":            map[string]any{"type": "string"},
					"reply_to_message_id": map[string]any{"type": "string", "description": "Optional message ID to reply to (triggers Smart Reply-From and RFC 5322 threading)."},
					"mode":                map[string]any{"type": "string", "enum": []string{"compose", "reply", "reply_all", "forward"}},
					"to":                  map[string]any{"type": "array", "items": map[string]any{"anyOf": []map[string]any{{"type": "string"}, {"type": "object"}}}},
					"cc":                  map[string]any{"type": "array", "items": map[string]any{"anyOf": []map[string]any{{"type": "string"}, {"type": "object"}}}},
					"bcc":                 map[string]any{"type": "array", "items": map[string]any{"anyOf": []map[string]any{{"type": "string"}, {"type": "object"}}}},
					"subject":             map[string]any{"type": "string"},
					"text_body":           map[string]any{"type": "string"},
					"html_body":           map[string]any{"type": "string"},
				},
				"additionalProperties": false,
			},
		},
	},
	{
		RequiredScope: ScopeDraft,
		Definition: ToolDefinition{
			Name:        "update_draft",
			Description: "[Scope: draft] Update an existing authorized draft. Any modification automatically invalidates any previously issued MCP send approval token.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"draft_id"},
				"properties": map[string]any{
					"draft_id":            map[string]any{"type": "string"},
					"account_id":          map[string]any{"type": "string"},
					"from_address":        map[string]any{"type": "string"},
					"from_name":           map[string]any{"type": "string"},
					"reply_to":            map[string]any{"type": "string"},
					"reply_to_message_id": map[string]any{"type": "string"},
					"to":                  map[string]any{"type": "array", "items": map[string]any{"anyOf": []map[string]any{{"type": "string"}, {"type": "object"}}}},
					"cc":                  map[string]any{"type": "array", "items": map[string]any{"anyOf": []map[string]any{{"type": "string"}, {"type": "object"}}}},
					"bcc":                 map[string]any{"type": "array", "items": map[string]any{"anyOf": []map[string]any{{"type": "string"}, {"type": "object"}}}},
					"subject":             map[string]any{"type": "string"},
					"text_body":           map[string]any{"type": "string"},
					"html_body":           map[string]any{"type": "string"},
				},
				"additionalProperties": false,
			},
		},
	},
	{
		RequiredScope: ScopeSend,
		Definition: ToolDefinition{
			Name:        "prepare_send_draft",
			Description: "[Scope: send] Run preflight checks on an authorized draft (verifies work-account hard lock, From policy, recipient cap, rate limits, and content digest) and return the Web UI approval link required before calling send_draft.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"draft_id"},
				"properties": map[string]any{
					"draft_id": map[string]any{"type": "string"},
				},
				"additionalProperties": false,
			},
		},
	},
	{
		RequiredScope: ScopeSend,
		Definition: ToolDefinition{
			Name:        "send_draft",
			Description: "[Scope: send] Send an authorized personal-account draft through triple safety gates: (1) work accounts (sensitivity=work) permanently hard-blocked; (2) requires one-time human Web UI approval_token bound to exact draft content digest; (3) enforces recipient cap, hourly/daily rate limits, idempotency_key, and full audit logging.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"draft_id", "approval_token", "idempotency_key"},
				"properties": map[string]any{
					"draft_id":        map[string]any{"type": "string"},
					"approval_token":  map[string]any{"type": "string", "description": "One-time approval token minted by the owner in LetterRoost Web UI (POST /api/drafts/:id/approve-mcp-send)."},
					"idempotency_key": map[string]any{"type": "string", "description": "Unique client idempotency key preventing duplicate SMTP sends."},
				},
				"additionalProperties": false,
			},
		},
	},
}

var toolSpecByName = func() map[string]toolSpec {
	m := make(map[string]toolSpec, len(toolCatalog))
	for _, spec := range toolCatalog {
		m[spec.Definition.Name] = spec
	}
	return m
}()

// AllToolDefinitions returns the complete ordered list of LetterRoost MCP tool definitions.
func AllToolDefinitions() []ToolDefinition {
	out := make([]ToolDefinition, len(toolCatalog))
	for i, s := range toolCatalog {
		out[i] = s.Definition
	}
	return out
}

func (s *Server) dispatchToolCall(ctx context.Context, tc *TokenContext, toolName string, rawArgs json.RawMessage) (*callToolResult, *rpcError) {
	spec, exists := toolSpecByName[toolName]
	if !exists {
		return nil, &rpcError{Code: ErrCodeInvalidParams, Message: fmt.Sprintf("unknown tool %q", toolName)}
	}

	argsSummary := buildAuditArgsSummary(toolName, rawArgs)

	// Enforce capability scope before running tool.
	if !tc.HasScope(spec.RequiredScope) {
		te := deniedErr(
			"scope_denied",
			fmt.Sprintf("PAT %q does not have required capability scope %q for tool %q", tc.Token.Name, spec.RequiredScope, toolName),
			map[string]any{"required_scope": spec.RequiredScope},
		)
		s.recordAudit(ctx, tc, toolName, auditMeta{}, argsSummary, te.Outcome, te.Code)
		return buildToolErrorResult(te), nil
	}

	if len(bytes.TrimSpace(rawArgs)) == 0 {
		rawArgs = json.RawMessage("{}")
	}

	var (
		res  any
		meta auditMeta
		terr *toolError
	)

	switch toolName {
	case "list_accounts":
		res, meta, terr = s.toolListAccounts(ctx, tc)
	case "list_folders":
		res, meta, terr = s.toolListFolders(ctx, tc, rawArgs)
	case "search_messages":
		res, meta, terr = s.toolSearchMessages(ctx, tc, rawArgs)
	case "get_message":
		res, meta, terr = s.toolGetMessage(ctx, tc, rawArgs)
	case "get_attachment":
		res, meta, terr = s.toolGetAttachment(ctx, tc, rawArgs)
	case "copy_to_folder":
		res, meta, terr = s.toolCopyToFolder(ctx, tc, rawArgs)
	case "remove_from_folder":
		res, meta, terr = s.toolRemoveFromFolder(ctx, tc, rawArgs)
	case "archive_message":
		res, meta, terr = s.toolArchiveMessage(ctx, tc, rawArgs)
	case "mark_message_flags":
		res, meta, terr = s.toolMarkMessageFlags(ctx, tc, rawArgs)
	case "create_draft":
		res, meta, terr = s.toolCreateDraft(ctx, tc, rawArgs)
	case "update_draft":
		res, meta, terr = s.toolUpdateDraft(ctx, tc, rawArgs)
	case "prepare_send_draft":
		res, meta, terr = s.toolPrepareSendDraft(ctx, tc, rawArgs)
	case "send_draft":
		res, meta, terr = s.toolSendDraft(ctx, tc, rawArgs)
	default:
		return nil, &rpcError{Code: ErrCodeInvalidParams, Message: fmt.Sprintf("unknown tool %q", toolName)}
	}

	if terr != nil {
		s.recordAudit(ctx, tc, toolName, meta, argsSummary, terr.Outcome, terr.Code)
		return buildToolErrorResult(terr), nil
	}

	outcome := "succeeded"
	if meta.OutcomeOverride != "" {
		outcome = meta.OutcomeOverride
	}
	s.recordAudit(ctx, tc, toolName, meta, argsSummary, outcome, "")
	return buildToolSuccessResult(res), nil
}

func (s *Server) recordAudit(ctx context.Context, tc *TokenContext, toolName string, meta auditMeta, argsSummary, outcome, errCode string) {
	if s.store == nil || tc == nil || tc.Token == nil {
		return
	}
	auditErr := ""
	if strings.TrimSpace(errCode) != "" {
		auditErr = canonicalAuditErrorCode(errCode)
	}
	entry := &db.MCPAuditLog{
		TokenID:         tc.Token.ID,
		ToolName:        toolName,
		AccountID:       truncateStringRunes(strings.TrimSpace(meta.AccountID), 120),
		MessageID:       truncateStringRunes(strings.TrimSpace(meta.MessageID), 120),
		ArgsSummaryJSON: argsSummary,
		Outcome:         outcome,
		ErrorMessage:    auditErr,
		CreatedAt:       s.now().UTC(),
	}
	if err := db.InsertMCPAuditLog(ctx, s.store.DB(), entry); err != nil {
		s.logger.Warn("failed to persist mcp audit log", "tool", toolName, "token_id", tc.Token.ID, "error", err)
	}
}

// canonicalAuditErrorCode maps tool error codes onto a strict closed set of canonical uppercase error codes.
// Raw upstream error text is NEVER stored in mcp_audit_logs.
func canonicalAuditErrorCode(code string) string {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "scope_denied":
		return "SCOPE_DENIED"
	case "not_found_or_denied":
		return "NOT_FOUND_OR_DENIED"
	case "work_account_mcp_send_blocked", "forbidden_work_account":
		return "FORBIDDEN_WORK_ACCOUNT"
	case "approval_token_required":
		return "APPROVAL_TOKEN_REQUIRED"
	case "approval_required":
		return "APPROVAL_REQUIRED"
	case "approval_expired":
		return "APPROVAL_EXPIRED"
	case "approval_token_invalid", "invalid_approval_token":
		return "INVALID_APPROVAL_TOKEN"
	case "approval_content_mismatch":
		return "APPROVAL_CONTENT_MISMATCH"
	case "recipient_limit_exceeded":
		return "RECIPIENT_LIMIT_EXCEEDED"
	case "rate_limit_exceeded":
		return "RATE_LIMIT_EXCEEDED"
	case "invalid_arguments", "no_recipients", "idempotency_key_required", "invalid_from_address", "account_disabled", "validation_error":
		return "VALIDATION_ERROR"
	case "idempotency_conflict", "send_in_progress":
		return "IDEMPOTENCY_CONFLICT"
	case "smtp_delivery_failed", "smtp_send_failed":
		return "SMTP_DELIVERY_FAILED"
	case "smtp_delivery_uncertain":
		return "SMTP_DELIVERY_UNCERTAIN"
	case "sent_archive_pending":
		return "SENT_ARCHIVE_PENDING"
	case "service_unavailable":
		return "SERVICE_UNAVAILABLE"
	case "archive_unavailable", "part_not_found", "extract_failed", "archive_read_error":
		return "ARCHIVE_READ_ERROR"
	case "copy_failed", "remove_failed", "archive_failed", "update_failed", "not_found", "reply_context_failed", "operation_failed":
		return "OPERATION_FAILED"
	default:
		return "INTERNAL_ERROR"
	}
}

func buildToolSuccessResult(payload any) *callToolResult {
	b, _ := json.Marshal(payload)
	return &callToolResult{
		Content:           []contentBlock{{Type: "text", Text: string(b)}},
		StructuredContent: payload,
		IsError:           false,
	}
}

func buildToolErrorResult(te *toolError) *callToolResult {
	body := map[string]any{
		"error": te.Message,
		"code":  te.Code,
	}
	for k, v := range te.Details {
		body[k] = v
	}
	b, _ := json.Marshal(body)
	return &callToolResult{
		Content:           []contentBlock{{Type: "text", Text: string(b)}},
		StructuredContent: body,
		IsError:           true,
	}
}

func safeAuditToken(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	return truncateStringRunes(s, 120)
}

func jsonArrayLen(raw json.RawMessage) int {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(trimmed, &arr); err != nil {
		return 0
	}
	return len(arr)
}

// buildAuditArgsSummary constructs a strict per-tool allowlisted JSON summary for mcp_audit_logs.
// It records ONLY structured IDs, account IDs, folder paths, pagination bounds, booleans, and field lengths/counts,
// completely dropping search terms, email subjects/bodies/addresses, notes, secrets, and unknown/nested keys.
func buildAuditArgsSummary(toolName string, raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "{}"
	}
	out := make(map[string]any)

	switch toolName {
	case "list_accounts":
		// No arguments.
	case "list_folders":
		var a struct {
			AccountID string `json:"account_id"`
		}
		if json.Unmarshal(trimmed, &a) != nil {
			return `{"malformed_args":true}`
		}
		if v := safeAuditToken(a.AccountID); v != "" {
			out["account_id"] = v
		}
	case "search_messages":
		var a struct {
			Query         string `json:"query"`
			AccountID     string `json:"account_id"`
			FolderPath    string `json:"folder_path"`
			State         string `json:"state"`
			IsSent        *bool  `json:"is_sent"`
			InboxOnly     bool   `json:"inbox_only"`
			StarredOnly   bool   `json:"starred_only"`
			HasAttachment bool   `json:"has_attachment"`
			From          string `json:"from"`
			To            string `json:"to"`
			Month         string `json:"month"`
			After         string `json:"after"`
			Before        string `json:"before"`
			Limit         int    `json:"limit"`
			Offset        int    `json:"offset"`
		}
		if json.Unmarshal(trimmed, &a) != nil {
			return `{"malformed_args":true}`
		}
		if v := safeAuditToken(a.AccountID); v != "" {
			out["account_id"] = v
		}
		if v := safeAuditToken(a.FolderPath); v != "" {
			out["folder_path"] = v
		}
		if v := safeAuditToken(a.State); v != "" {
			out["state"] = v
		}
		if a.IsSent != nil {
			out["is_sent"] = *a.IsSent
		}
		if a.InboxOnly {
			out["inbox_only"] = true
		}
		if a.StarredOnly {
			out["starred_only"] = true
		}
		if a.HasAttachment {
			out["has_attachment"] = true
		}
		if v := safeAuditToken(a.Month); v != "" {
			out["month"] = v
		}
		if v := safeAuditToken(a.After); v != "" {
			out["after"] = v
		}
		if v := safeAuditToken(a.Before); v != "" {
			out["before"] = v
		}
		if a.Limit != 0 {
			out["limit"] = a.Limit
		}
		if a.Offset != 0 {
			out["offset"] = a.Offset
		}
		if n := utf8.RuneCountInString(strings.TrimSpace(a.Query)); n > 0 {
			out["query_len"] = n
		}
		if n := utf8.RuneCountInString(strings.TrimSpace(a.From)); n > 0 {
			out["from_len"] = n
		}
		if n := utf8.RuneCountInString(strings.TrimSpace(a.To)); n > 0 {
			out["to_len"] = n
		}
	case "get_message":
		var a struct {
			MessageID    string `json:"message_id"`
			MaxBodyChars int    `json:"max_body_chars"`
		}
		if json.Unmarshal(trimmed, &a) != nil {
			return `{"malformed_args":true}`
		}
		if v := safeAuditToken(a.MessageID); v != "" {
			out["message_id"] = v
		}
		if a.MaxBodyChars != 0 {
			out["max_body_chars"] = a.MaxBodyChars
		}
	case "get_attachment":
		var a struct {
			MessageID    string `json:"message_id"`
			AttachmentID string `json:"attachment_id"`
			MaxBytes     int    `json:"max_bytes"`
		}
		if json.Unmarshal(trimmed, &a) != nil {
			return `{"malformed_args":true}`
		}
		if v := safeAuditToken(a.MessageID); v != "" {
			out["message_id"] = v
		}
		if v := safeAuditToken(a.AttachmentID); v != "" {
			out["attachment_id"] = v
		}
		if a.MaxBytes != 0 {
			out["max_bytes"] = a.MaxBytes
		}
	case "copy_to_folder":
		var a struct {
			MessageID  string `json:"message_id"`
			FolderPath string `json:"folder_path"`
			Note       string `json:"note"`
		}
		if json.Unmarshal(trimmed, &a) != nil {
			return `{"malformed_args":true}`
		}
		if v := safeAuditToken(a.MessageID); v != "" {
			out["message_id"] = v
		}
		if v := safeAuditToken(a.FolderPath); v != "" {
			out["folder_path"] = v
		}
		if n := utf8.RuneCountInString(strings.TrimSpace(a.Note)); n > 0 {
			out["note_len"] = n
		}
	case "remove_from_folder":
		var a struct {
			MessageID  string `json:"message_id"`
			FolderPath string `json:"folder_path"`
		}
		if json.Unmarshal(trimmed, &a) != nil {
			return `{"malformed_args":true}`
		}
		if v := safeAuditToken(a.MessageID); v != "" {
			out["message_id"] = v
		}
		if v := safeAuditToken(a.FolderPath); v != "" {
			out["folder_path"] = v
		}
	case "archive_message":
		var a struct {
			MessageID        string `json:"message_id"`
			CopyToFolderPath string `json:"copy_to_folder_path"`
			Note             string `json:"note"`
			IdempotencyKey   string `json:"idempotency_key"`
		}
		if json.Unmarshal(trimmed, &a) != nil {
			return `{"malformed_args":true}`
		}
		if v := safeAuditToken(a.MessageID); v != "" {
			out["message_id"] = v
		}
		if v := safeAuditToken(a.CopyToFolderPath); v != "" {
			out["copy_to_folder_path"] = v
		}
		if n := utf8.RuneCountInString(strings.TrimSpace(a.Note)); n > 0 {
			out["note_len"] = n
		}
		if strings.TrimSpace(a.IdempotencyKey) != "" {
			out["has_idempotency_key"] = true
		}
	case "mark_message_flags":
		var a struct {
			MessageID string `json:"message_id"`
			IsRead    *bool  `json:"is_read"`
			IsStarred *bool  `json:"is_starred"`
		}
		if json.Unmarshal(trimmed, &a) != nil {
			return `{"malformed_args":true}`
		}
		if v := safeAuditToken(a.MessageID); v != "" {
			out["message_id"] = v
		}
		if a.IsRead != nil {
			out["is_read"] = *a.IsRead
		}
		if a.IsStarred != nil {
			out["is_starred"] = *a.IsStarred
		}
	case "create_draft":
		var a struct {
			AccountID        string          `json:"account_id"`
			FromAddress      string          `json:"from_address"`
			FromName         string          `json:"from_name"`
			ReplyTo          string          `json:"reply_to"`
			ReplyToMessageID string          `json:"reply_to_message_id"`
			Mode             string          `json:"mode"`
			To               json.RawMessage `json:"to"`
			CC               json.RawMessage `json:"cc"`
			BCC              json.RawMessage `json:"bcc"`
			Subject          string          `json:"subject"`
			TextBody         string          `json:"text_body"`
			HTMLBody         string          `json:"html_body"`
		}
		if json.Unmarshal(trimmed, &a) != nil {
			return `{"malformed_args":true}`
		}
		if v := safeAuditToken(a.AccountID); v != "" {
			out["account_id"] = v
		}
		if v := safeAuditToken(a.ReplyToMessageID); v != "" {
			out["reply_to_message_id"] = v
		}
		if v := safeAuditToken(a.Mode); v != "" {
			out["mode"] = v
		}
		if strings.TrimSpace(a.FromAddress) != "" {
			out["has_from_address"] = true
		}
		if strings.TrimSpace(a.FromName) != "" {
			out["has_from_name"] = true
		}
		if strings.TrimSpace(a.ReplyTo) != "" {
			out["has_reply_to"] = true
		}
		if n := jsonArrayLen(a.To); n > 0 {
			out["to_count"] = n
		}
		if n := jsonArrayLen(a.CC); n > 0 {
			out["cc_count"] = n
		}
		if n := jsonArrayLen(a.BCC); n > 0 {
			out["bcc_count"] = n
		}
		if n := utf8.RuneCountInString(a.Subject); n > 0 {
			out["subject_len"] = n
		}
		if n := utf8.RuneCountInString(a.TextBody); n > 0 {
			out["text_body_len"] = n
		}
		if n := utf8.RuneCountInString(a.HTMLBody); n > 0 {
			out["html_body_len"] = n
		}
	case "update_draft":
		var a struct {
			DraftID          string           `json:"draft_id"`
			AccountID        *string          `json:"account_id"`
			FromAddress      *string          `json:"from_address"`
			FromName         *string          `json:"from_name"`
			ReplyTo          *string          `json:"reply_to"`
			ReplyToMessageID *string          `json:"reply_to_message_id"`
			To               *json.RawMessage `json:"to"`
			CC               *json.RawMessage `json:"cc"`
			BCC              *json.RawMessage `json:"bcc"`
			Subject          *string          `json:"subject"`
			TextBody         *string          `json:"text_body"`
			HTMLBody         *string          `json:"html_body"`
		}
		if json.Unmarshal(trimmed, &a) != nil {
			return `{"malformed_args":true}`
		}
		if v := safeAuditToken(a.DraftID); v != "" {
			out["draft_id"] = v
		}
		var updatedFields []string
		if a.AccountID != nil {
			updatedFields = append(updatedFields, "account_id")
			if v := safeAuditToken(*a.AccountID); v != "" {
				out["account_id"] = v
			}
		}
		if a.FromAddress != nil {
			updatedFields = append(updatedFields, "from_address")
		}
		if a.FromName != nil {
			updatedFields = append(updatedFields, "from_name")
		}
		if a.ReplyTo != nil {
			updatedFields = append(updatedFields, "reply_to")
		}
		if a.ReplyToMessageID != nil {
			updatedFields = append(updatedFields, "reply_to_message_id")
			if v := safeAuditToken(*a.ReplyToMessageID); v != "" {
				out["reply_to_message_id"] = v
			}
		}
		if a.To != nil {
			updatedFields = append(updatedFields, "to")
			out["to_count"] = jsonArrayLen(*a.To)
		}
		if a.CC != nil {
			updatedFields = append(updatedFields, "cc")
			out["cc_count"] = jsonArrayLen(*a.CC)
		}
		if a.BCC != nil {
			updatedFields = append(updatedFields, "bcc")
			out["bcc_count"] = jsonArrayLen(*a.BCC)
		}
		if a.Subject != nil {
			updatedFields = append(updatedFields, "subject")
			out["subject_len"] = utf8.RuneCountInString(*a.Subject)
		}
		if a.TextBody != nil {
			updatedFields = append(updatedFields, "text_body")
			out["text_body_len"] = utf8.RuneCountInString(*a.TextBody)
		}
		if a.HTMLBody != nil {
			updatedFields = append(updatedFields, "html_body")
			out["html_body_len"] = utf8.RuneCountInString(*a.HTMLBody)
		}
		if len(updatedFields) > 0 {
			sort.Strings(updatedFields)
			out["updated_fields"] = updatedFields
		}
	case "prepare_send_draft":
		var a struct {
			DraftID string `json:"draft_id"`
		}
		if json.Unmarshal(trimmed, &a) != nil {
			return `{"malformed_args":true}`
		}
		if v := safeAuditToken(a.DraftID); v != "" {
			out["draft_id"] = v
		}
	case "send_draft":
		var a struct {
			DraftID        string `json:"draft_id"`
			ApprovalToken  string `json:"approval_token"`
			IdempotencyKey string `json:"idempotency_key"`
		}
		if json.Unmarshal(trimmed, &a) != nil {
			return `{"malformed_args":true}`
		}
		if v := safeAuditToken(a.DraftID); v != "" {
			out["draft_id"] = v
		}
		out["has_approval_token"] = strings.TrimSpace(a.ApprovalToken) != ""
		out["has_idempotency_key"] = strings.TrimSpace(a.IdempotencyKey) != ""
	}

	b, err := json.Marshal(out)
	if err != nil {
		return "{}"
	}
	if len(b) > 2048 {
		return `{"truncated":true}`
	}
	return string(b)
}

// ---------- 1. list_accounts ----------

func (s *Server) toolListAccounts(ctx context.Context, tc *TokenContext) (any, auditMeta, *toolError) {
	accounts, err := db.ListAccounts(ctx, s.store.DB())
	if err != nil {
		return nil, auditMeta{}, execErr("internal_error", "failed to list accounts")
	}
	idnsByAcc, _ := db.ListAllIdentitiesByAccounts(ctx, s.store.DB())
	counts, _ := db.ListAccountCounts(ctx, s.store.DB())

	type idnItem struct {
		ID          string `json:"id"`
		Email       string `json:"email"`
		DisplayName string `json:"display_name,omitempty"`
		ReplyTo     string `json:"reply_to,omitempty"`
		IsDefault   bool   `json:"is_default"`
	}
	type accItem struct {
		ID                 string     `json:"id"`
		Name               string     `json:"name"`
		Email              string     `json:"email"`
		ProviderType       string     `json:"provider_type"`
		Sensitivity        string     `json:"sensitivity"`
		SyncStatus         string     `json:"sync_status"`
		LastSyncAt         *time.Time `json:"last_sync_at,omitempty"`
		LastError          string     `json:"last_error,omitempty"`
		ArchiveTrigger     string     `json:"archive_trigger"`
		RemoteRemoveMode   string     `json:"remote_remove_mode"`
		AllowCustomFrom    bool       `json:"allow_custom_from"`
		AllowedFromDomains []string   `json:"allowed_from_domains"`
		MCPSendBlocked     bool       `json:"mcp_send_blocked"`
		InboxCount         int        `json:"inbox_count"`
		UnreadCount        int        `json:"unread_count"`
		TotalCount         int        `json:"total_count"`
		Identities         []idnItem  `json:"identities"`
	}

	items := make([]accItem, 0, len(accounts))
	for _, a := range accounts {
		if !tc.AllowsAccount(a.ID) {
			continue
		}
		domains := smtpsend.ParseAllowedDomainsJSON(a.AllowedFromDomainsJSON)
		if domains == nil {
			domains = []string{}
		}
		idns := make([]idnItem, 0, len(idnsByAcc[a.ID]))
		for _, idn := range idnsByAcc[a.ID] {
			idns = append(idns, idnItem{
				ID:          idn.ID,
				Email:       idn.Email,
				DisplayName: idn.DisplayName,
				ReplyTo:     idn.ReplyTo,
				IsDefault:   idn.IsDefault,
			})
		}
		item := accItem{
			ID:                 a.ID,
			Name:               a.Name,
			Email:              a.Email,
			ProviderType:       a.ProviderType,
			Sensitivity:        a.Sensitivity,
			SyncStatus:         a.SyncStatus,
			LastSyncAt:         a.LastSyncAt,
			LastError:          a.LastError,
			ArchiveTrigger:     a.ArchiveTrigger,
			RemoteRemoveMode:   a.RemoteRemoveMode,
			AllowCustomFrom:    a.AllowCustomFrom,
			AllowedFromDomains: domains,
			MCPSendBlocked:     s.workAccountsBlockMCPSend && a.Sensitivity == db.SensitivityWork,
			Identities:         idns,
		}
		if c, ok := counts[a.ID]; ok {
			item.InboxCount = c.InboxCount
			item.UnreadCount = c.UnreadCount
			item.TotalCount = c.TotalCount
		}
		items = append(items, item)
	}

	return map[string]any{
		"accounts":                     items,
		"work_accounts_block_mcp_send": s.workAccountsBlockMCPSend,
	}, auditMeta{}, nil
}

// ---------- 2. list_folders ----------

func (s *Server) toolListFolders(ctx context.Context, tc *TokenContext, rawArgs json.RawMessage) (any, auditMeta, *toolError) {
	var args struct {
		AccountID string `json:"account_id"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, auditMeta{}, execErr("invalid_arguments", "invalid json arguments")
	}

	scopedAccountIDs := tc.AccountScopes
	meta := auditMeta{}
	if reqAccID := strings.TrimSpace(args.AccountID); reqAccID != "" {
		meta.AccountID = reqAccID
		if !tc.AllowsAccount(reqAccID) {
			return nil, meta, deniedErr("not_found_or_denied", "account not found or access denied", nil)
		}
		if _, err := db.GetAccountByID(ctx, s.store.DB(), reqAccID); err != nil {
			if errors.Is(err, db.ErrNotFound) {
				return nil, meta, deniedErr("not_found_or_denied", "account not found or access denied", nil)
			}
			return nil, meta, execErr("internal_error", "failed to load account")
		}
		scopedAccountIDs = []string{reqAccID}
	}

	unified, err := db.GetUnifiedNavCountsScoped(ctx, s.store.DB(), scopedAccountIDs)
	if err != nil {
		return nil, meta, execErr("internal_error", "failed to load system view counts")
	}
	folders, err := db.ListFoldersWithCountsScoped(ctx, s.store.DB(), scopedAccountIDs)
	if err != nil {
		return nil, meta, execErr("internal_error", "failed to load folders")
	}
	monthCounts, err := db.ListAccountMonthCountsScoped(ctx, s.store.DB(), scopedAccountIDs)
	if err != nil {
		return nil, meta, execErr("internal_error", "failed to load monthly archive stats")
	}
	accounts, err := db.ListAccounts(ctx, s.store.DB())
	if err != nil {
		return nil, meta, execErr("internal_error", "failed to load accounts")
	}

	type folderOut struct {
		ID           string `json:"id"`
		Path         string `json:"path"`
		Name         string `json:"name"`
		ParentPath   string `json:"parent_path"`
		Kind         string `json:"kind"`
		MessageCount int    `json:"message_count"`
	}
	folderList := make([]folderOut, 0, len(folders))
	for _, fl := range folders {
		folderList = append(folderList, folderOut{
			ID:           fl.ID,
			Path:         fl.Path,
			Name:         path.Base(fl.Path),
			ParentPath:   fl.ParentPath,
			Kind:         fl.Kind,
			MessageCount: fl.MessageCount,
		})
	}

	type monthOut struct {
		YM    string `json:"ym"`
		Count int    `json:"count"`
	}
	monthsByAcc := make(map[string][]monthOut)
	for _, mc := range monthCounts {
		monthsByAcc[mc.AccountID] = append(monthsByAcc[mc.AccountID], monthOut{YM: mc.YearMonth, Count: mc.Count})
	}

	allowedSet := make(map[string]bool, len(scopedAccountIDs))
	for _, id := range scopedAccountIDs {
		allowedSet[id] = true
	}

	type accArchiveOut struct {
		AccountID   string     `json:"account_id"`
		AccountName string     `json:"account_name"`
		Sensitivity string     `json:"sensitivity"`
		Months      []monthOut `json:"months"`
	}
	accArchives := make([]accArchiveOut, 0)
	for _, a := range accounts {
		if len(allowedSet) > 0 && !allowedSet[a.ID] {
			continue
		}
		if !tc.AllowsAccount(a.ID) {
			continue
		}
		ms := monthsByAcc[a.ID]
		if ms == nil {
			ms = []monthOut{}
		}
		accArchives = append(accArchives, accArchiveOut{
			AccountID:   a.ID,
			AccountName: a.Name,
			Sensitivity: a.Sensitivity,
			Months:      ms,
		})
	}

	return map[string]any{
		"system_views":     unified,
		"folders":          folderList,
		"account_archives": accArchives,
	}, meta, nil
}

// ---------- 3. search_messages ----------

func (s *Server) toolSearchMessages(ctx context.Context, tc *TokenContext, rawArgs json.RawMessage) (any, auditMeta, *toolError) {
	var args struct {
		Query         string `json:"query"`
		AccountID     string `json:"account_id"`
		FolderPath    string `json:"folder_path"`
		State         string `json:"state"`
		IsSent        *bool  `json:"is_sent"`
		InboxOnly     bool   `json:"inbox_only"`
		StarredOnly   bool   `json:"starred_only"`
		HasAttachment bool   `json:"has_attachment"`
		From          string `json:"from"`
		To            string `json:"to"`
		Month         string `json:"month"`
		After         string `json:"after"`
		Before        string `json:"before"`
		Limit         int    `json:"limit"`
		Offset        int    `json:"offset"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, auditMeta{}, execErr("invalid_arguments", "invalid json arguments")
	}

	meta := auditMeta{AccountID: strings.TrimSpace(args.AccountID)}
	if meta.AccountID != "" && !tc.AllowsAccount(meta.AccountID) {
		return nil, meta, deniedErr("not_found_or_denied", "account not found or access denied", nil)
	}

	limit := args.Limit
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	if limit > maxSearchLimit {
		limit = maxSearchLimit
	}
	offset := args.Offset
	if offset < 0 {
		offset = 0
	}

	filter := db.SearchFilter{
		Query:             strings.TrimSpace(args.Query),
		AccountID:         meta.AccountID,
		AllowedAccountIDs: tc.AccountScopes,
		From:              strings.TrimSpace(args.From),
		To:                strings.TrimSpace(args.To),
		FolderPath:        strings.TrimSpace(args.FolderPath),
		State:             strings.ToUpper(strings.TrimSpace(args.State)),
		InboxOnly:         args.InboxOnly,
		StarredOnly:       args.StarredOnly,
		IsSent:            args.IsSent,
		HasAttachment:     args.HasAttachment,
		Month:             strings.TrimSpace(args.Month),
		Limit:             limit,
		Offset:            offset,
	}
	if t, ok := parseFlexibleDate(args.After); ok {
		filter.After = &t
	}
	if t, ok := parseFlexibleDate(args.Before); ok {
		filter.Before = &t
	}

	total, err := db.CountSearchMessages(ctx, s.store.DB(), filter)
	if err != nil {
		return nil, meta, execErr("internal_error", "failed to count messages")
	}
	msgs, err := db.SearchMessages(ctx, s.store.DB(), filter)
	if err != nil {
		return nil, meta, execErr("internal_error", "failed to search messages")
	}

	accounts, _ := db.ListAccounts(ctx, s.store.DB())
	accMap := make(map[string]*db.Account, len(accounts))
	for _, a := range accounts {
		accMap[a.ID] = a
	}

	msgIDs := make([]string, len(msgs))
	for i, m := range msgs {
		msgIDs[i] = m.ID
	}
	attCounts, _ := db.CountAttachmentsByMessageIDs(ctx, s.store.DB(), msgIDs)
	folderMap, _ := db.ListFoldersByMessageIDs(ctx, s.store.DB(), msgIDs)

	type msgSummary struct {
		ID                 string    `json:"id"`
		AccountID          string    `json:"account_id"`
		AccountName        string    `json:"account_name"`
		AccountSensitivity string    `json:"account_sensitivity"`
		ThreadID           string    `json:"thread_id,omitempty"`
		From               string    `json:"from"`
		To                 string    `json:"to"`
		Subject            string    `json:"subject"`
		Snippet            string    `json:"snippet"`
		DateUTC            time.Time `json:"date_utc"`
		IsSent             bool      `json:"is_sent"`
		IsRead             bool      `json:"is_read"`
		IsStarred          bool      `json:"is_starred"`
		State              string    `json:"state"`
		InboxActive        bool      `json:"inbox_active"`
		HasAttachments     bool      `json:"has_attachments"`
		AttachmentCount    int       `json:"attachment_count"`
		Folders            []string  `json:"folders"`
	}

	items := make([]msgSummary, 0, len(msgs))
	for _, m := range msgs {
		accName, accSens := "", ""
		if a, ok := accMap[m.AccountID]; ok {
			accName = a.Name
			accSens = a.Sensitivity
		}
		flPaths := make([]string, 0, len(folderMap[m.ID]))
		for _, fl := range folderMap[m.ID] {
			flPaths = append(flPaths, fl.Path)
		}
		attCnt := attCounts[m.ID]
		items = append(items, msgSummary{
			ID:                 m.ID,
			AccountID:          m.AccountID,
			AccountName:        accName,
			AccountSensitivity: accSens,
			ThreadID:           m.ThreadID,
			From:               m.FromText,
			To:                 m.ToText,
			Subject:            m.Subject,
			Snippet:            truncateStringRunes(m.Snippet, 240),
			DateUTC:            m.DateUTC,
			IsSent:             m.IsSent,
			IsRead:             m.IsRead,
			IsStarred:          m.IsStarred,
			State:              m.State,
			InboxActive:        m.InboxActive,
			HasAttachments:     attCnt > 0,
			AttachmentCount:    attCnt,
			Folders:            flPaths,
		})
	}

	return map[string]any{
		"items":  items,
		"total":  total,
		"limit":  limit,
		"offset": offset,
	}, meta, nil
}

// ---------- 4. get_message ----------

func (s *Server) loadAuthorizedMessage(ctx context.Context, tc *TokenContext, msgID string) (*db.Message, *toolError) {
	msgID = strings.TrimSpace(msgID)
	if msgID == "" {
		return nil, execErr("invalid_arguments", "message_id is required")
	}
	msg, err := db.GetMessageByID(ctx, s.store.DB(), msgID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil, deniedErr("not_found_or_denied", "message not found or access denied", nil)
		}
		return nil, execErr("internal_error", "failed to load message")
	}
	// Uniform error message so unauthorized accounts never leak message existence.
	if !tc.AllowsAccount(msg.AccountID) {
		return nil, deniedErr("not_found_or_denied", "message not found or access denied", nil)
	}
	return msg, nil
}

func (s *Server) toolGetMessage(ctx context.Context, tc *TokenContext, rawArgs json.RawMessage) (any, auditMeta, *toolError) {
	var args struct {
		MessageID    string `json:"message_id"`
		MaxBodyChars int    `json:"max_body_chars"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, auditMeta{}, execErr("invalid_arguments", "invalid json arguments")
	}

	msg, terr := s.loadAuthorizedMessage(ctx, tc, args.MessageID)
	if terr != nil {
		return nil, auditMeta{MessageID: strings.TrimSpace(args.MessageID)}, terr
	}
	meta := auditMeta{AccountID: msg.AccountID, MessageID: msg.ID}

	maxChars := args.MaxBodyChars
	if maxChars <= 0 {
		maxChars = defaultGetMessageMaxChars
	}
	if maxChars > maxGetMessageMaxChars {
		maxChars = maxGetMessageMaxChars
	}

	acc, _ := db.GetAccountByID(ctx, s.store.DB(), msg.AccountID)
	atts, _ := db.ListAttachmentsByMessage(ctx, s.store.DB(), msg.ID)
	folders, _ := db.ListFoldersForMessage(ctx, s.store.DB(), msg.ID)
	threadMsgs, _ := db.ListMessagesByThread(ctx, s.store.DB(), msg.ThreadID)

	var plainBody string
	if msg.TextBodyDerived || strings.TrimSpace(msg.TextBody) == "" {
		rawHTML := s.loadMessageHTML(msg)
		if strings.TrimSpace(rawHTML) != "" {
			plainBody = mimeparse.HTMLToPlainText(rawHTML)
		}
	}
	if plainBody == "" {
		plainBody = strings.TrimSpace(msg.TextBody)
	}
	truncated := false
	if utf8.RuneCountInString(plainBody) > maxChars {
		plainBody = string([]rune(plainBody)[:maxChars])
		truncated = true
	}

	type attMeta struct {
		ID          string `json:"id"`
		PartID      string `json:"part_id"`
		Filename    string `json:"filename"`
		ContentType string `json:"content_type"`
		Size        int64  `json:"size"`
		IsInline    bool   `json:"is_inline"`
		IsText      bool   `json:"is_text"`
	}
	attOut := make([]attMeta, 0, len(atts))
	for _, a := range atts {
		attOut = append(attOut, attMeta{
			ID:          a.ID,
			PartID:      a.PartID,
			Filename:    a.Filename,
			ContentType: a.ContentType,
			Size:        a.Size,
			IsInline:    a.IsInline,
			IsText:      isTextAttachment(a.ContentType, a.Filename),
		})
	}

	folderPaths := make([]string, 0, len(folders))
	for _, fl := range folders {
		folderPaths = append(folderPaths, fl.Path)
	}

	type threadOut struct {
		ID        string    `json:"id"`
		From      string    `json:"from"`
		Subject   string    `json:"subject"`
		Snippet   string    `json:"snippet"`
		DateUTC   time.Time `json:"date_utc"`
		IsSent    bool      `json:"is_sent"`
		IsCurrent bool      `json:"is_current"`
	}
	threadList := make([]threadOut, 0, len(threadMsgs))
	for _, tm := range threadMsgs {
		if !tc.AllowsAccount(tm.AccountID) {
			continue
		}
		threadList = append(threadList, threadOut{
			ID:        tm.ID,
			From:      tm.FromText,
			Subject:   tm.Subject,
			Snippet:   truncateStringRunes(tm.Snippet, 160),
			DateUTC:   tm.DateUTC,
			IsSent:    tm.IsSent,
			IsCurrent: tm.ID == msg.ID,
		})
	}

	accName, accEmail, accSens := "", "", ""
	if acc != nil {
		accName = acc.Name
		accEmail = acc.Email
		accSens = acc.Sensitivity
	}

	return map[string]any{
		"id":                  msg.ID,
		"account_id":          msg.AccountID,
		"account_name":        accName,
		"account_email":       accEmail,
		"account_sensitivity": accSens,
		"message_id_header":   msg.MessageIDHeader,
		"thread_id":           msg.ThreadID,
		"in_reply_to":         msg.InReplyTo,
		"delivered_to":        msg.DeliveredTo,
		"from":                parseAddrListJSON(msg.FromJSON),
		"from_text":           msg.FromText,
		"to":                  parseAddrListJSON(msg.ToJSON),
		"to_text":             msg.ToText,
		"cc":                  parseAddrListJSON(msg.CCJSON),
		"subject":             msg.Subject,
		"date_utc":            msg.DateUTC,
		"received_at":         msg.ReceivedAt,
		"is_sent":             msg.IsSent,
		"is_read":             msg.IsRead,
		"is_starred":          msg.IsStarred,
		"state":               msg.State,
		"inbox_active":        msg.InboxActive,
		"archive_rel_path":    msg.ArchiveRelPath,
		"raw_size":            msg.RawSize,
		"text_body":           plainBody,
		"body_truncated":      truncated,
		"attachments":         attOut,
		"folders":             folderPaths,
		"thread":              threadList,
	}, meta, nil
}

// ---------- 5. get_attachment ----------

type limitedCaptureWriter struct {
	limit     int
	buf       bytes.Buffer
	total     int64
	truncated bool
}

func (w *limitedCaptureWriter) Write(p []byte) (int, error) {
	w.total += int64(len(p))
	if w.limit > 0 {
		rem := w.limit - w.buf.Len()
		if rem > 0 {
			if len(p) <= rem {
				w.buf.Write(p)
			} else {
				w.buf.Write(p[:rem])
				w.truncated = true
			}
		} else if len(p) > 0 {
			w.truncated = true
		}
	}
	return len(p), nil
}

func (s *Server) toolGetAttachment(ctx context.Context, tc *TokenContext, rawArgs json.RawMessage) (any, auditMeta, *toolError) {
	var args struct {
		MessageID    string `json:"message_id"`
		AttachmentID string `json:"attachment_id"`
		MaxBytes     int    `json:"max_bytes"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, auditMeta{}, execErr("invalid_arguments", "invalid json arguments")
	}
	msg, terr := s.loadAuthorizedMessage(ctx, tc, args.MessageID)
	if terr != nil {
		return nil, auditMeta{MessageID: strings.TrimSpace(args.MessageID)}, terr
	}
	meta := auditMeta{AccountID: msg.AccountID, MessageID: msg.ID}

	attID := strings.TrimSpace(args.AttachmentID)
	if attID == "" {
		return nil, meta, execErr("invalid_arguments", "attachment_id is required")
	}
	att, err := db.GetAttachmentByID(ctx, s.store.DB(), msg.ID, attID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil, meta, deniedErr("not_found_or_denied", "attachment not found or access denied", nil)
		}
		return nil, meta, execErr("internal_error", "failed to load attachment")
	}

	maxBytes := args.MaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultAttachmentMaxBytes
	}
	if maxBytes > maxAttachmentMaxBytes {
		maxBytes = maxAttachmentMaxBytes
	}

	textCandidate := isTextAttachment(att.ContentType, att.Filename)
	captureLimit := 0
	if textCandidate {
		captureLimit = maxBytes
	}

	f, err := s.storage.OpenArchive(msg.ArchiveRelPath)
	if err != nil {
		return nil, meta, execErr("archive_unavailable", "archived .eml file unavailable")
	}
	defer f.Close()

	hasher := sha256.New()
	capW := &limitedCaptureWriter{limit: captureLimit}
	mw := io.MultiWriter(hasher, capW)
	if _, err := mimeparse.ExtractPart(f, att.PartID, mw); err != nil {
		if errors.Is(err, mimeparse.ErrPartNotFound) {
			return nil, meta, execErr("part_not_found", "attachment mime part not found in archived .eml")
		}
		return nil, meta, execErr("extract_failed", "failed to extract attachment from archived .eml")
	}

	sumHex := hex.EncodeToString(hasher.Sum(nil))
	result := map[string]any{
		"message_id":    msg.ID,
		"attachment_id": att.ID,
		"filename":      att.Filename,
		"content_type":  att.ContentType,
		"size":          capW.total,
		"sha256":        sumHex,
		"is_inline":     att.IsInline,
	}

	if textCandidate {
		rawBytes := capW.buf.Bytes()
		// Trim up to 3 trailing bytes if truncation landed mid-UTF-8 rune.
		if capW.truncated {
			for i := 0; i < 3 && len(rawBytes) > 0 && !utf8.Valid(rawBytes); i++ {
				rawBytes = rawBytes[:len(rawBytes)-1]
			}
		}
		if utf8.Valid(rawBytes) && !bytes.ContainsRune(rawBytes, 0) {
			result["is_text"] = true
			result["returned_bytes"] = len(rawBytes)
			result["truncated"] = capW.truncated
			result["content"] = string(rawBytes)
			if capW.truncated {
				result["truncation_notice"] = fmt.Sprintf("Attachment exceeded %d bytes limit; returning first %d bytes of %d total bytes.", maxBytes, len(rawBytes), capW.total)
			}
			return result, meta, nil
		}
	}

	// Binary or non-UTF8 attachment: return metadata + SHA-256 only (never dump MB-scale base64).
	result["is_text"] = false
	result["truncated"] = false
	result["note"] = "Binary attachment content is omitted to protect agent context size; metadata and SHA-256 are returned."
	return result, meta, nil
}

// ---------- 6. copy_to_folder ----------

func (s *Server) toolCopyToFolder(ctx context.Context, tc *TokenContext, rawArgs json.RawMessage) (any, auditMeta, *toolError) {
	var args struct {
		MessageID  string `json:"message_id"`
		FolderPath string `json:"folder_path"`
		Note       string `json:"note"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, auditMeta{}, execErr("invalid_arguments", "invalid json arguments")
	}
	msg, terr := s.loadAuthorizedMessage(ctx, tc, args.MessageID)
	if terr != nil {
		return nil, auditMeta{MessageID: strings.TrimSpace(args.MessageID)}, terr
	}
	meta := auditMeta{AccountID: msg.AccountID, MessageID: msg.ID}

	fp := strings.TrimSpace(args.FolderPath)
	if fp == "" {
		return nil, meta, execErr("invalid_arguments", "folder_path is required")
	}
	item, err := s.archive.CopyToFolder(ctx, msg.ID, fp, strings.TrimSpace(args.Note))
	if err != nil {
		return nil, meta, execErr("copy_failed", err.Error())
	}
	folder, _ := db.GetFolderByID(ctx, s.store.DB(), item.FolderID)
	cleanPath := fp
	if folder != nil {
		cleanPath = folder.Path
	}
	return map[string]any{
		"message_id":          msg.ID,
		"folder_id":           item.FolderID,
		"folder_path":         cleanPath,
		"collection_rel_path": item.CollectionRelPath,
		"copied_at":           item.CopiedAt,
	}, meta, nil
}

// ---------- 7. remove_from_folder ----------

func (s *Server) toolRemoveFromFolder(ctx context.Context, tc *TokenContext, rawArgs json.RawMessage) (any, auditMeta, *toolError) {
	var args struct {
		MessageID  string `json:"message_id"`
		FolderPath string `json:"folder_path"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, auditMeta{}, execErr("invalid_arguments", "invalid json arguments")
	}
	msg, terr := s.loadAuthorizedMessage(ctx, tc, args.MessageID)
	if terr != nil {
		return nil, auditMeta{MessageID: strings.TrimSpace(args.MessageID)}, terr
	}
	meta := auditMeta{AccountID: msg.AccountID, MessageID: msg.ID}

	fp := strings.TrimSpace(args.FolderPath)
	if fp == "" {
		return nil, meta, execErr("invalid_arguments", "folder_path is required")
	}
	if err := s.archive.RemoveFromFolder(ctx, msg.ID, fp); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil, meta, execErr("not_found", "folder or message link not found")
		}
		return nil, meta, execErr("remove_failed", err.Error())
	}
	return map[string]any{
		"removed":     true,
		"message_id":  msg.ID,
		"folder_path": fp,
	}, meta, nil
}

// ---------- 8. archive_message ----------

func (s *Server) toolArchiveMessage(ctx context.Context, tc *TokenContext, rawArgs json.RawMessage) (any, auditMeta, *toolError) {
	var args struct {
		MessageID        string `json:"message_id"`
		CopyToFolderPath string `json:"copy_to_folder_path"`
		Note             string `json:"note"`
		IdempotencyKey   string `json:"idempotency_key"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, auditMeta{}, execErr("invalid_arguments", "invalid json arguments")
	}
	msg, terr := s.loadAuthorizedMessage(ctx, tc, args.MessageID)
	if terr != nil {
		return nil, auditMeta{MessageID: strings.TrimSpace(args.MessageID)}, terr
	}
	meta := auditMeta{AccountID: msg.AccountID, MessageID: msg.ID}

	updated, err := s.archive.RequestArchive(ctx, archive.ArchiveRequest{
		MessageID:    msg.ID,
		CopyToFolder: strings.TrimSpace(args.CopyToFolderPath),
		Note:         strings.TrimSpace(args.Note),
	})
	if err != nil {
		return nil, meta, execErr("archive_failed", err.Error())
	}
	if s.removalTrigger != nil {
		s.removalTrigger.TriggerRemoteRemoval()
	}
	return map[string]any{
		"message_id":          updated.ID,
		"state":               updated.State,
		"inbox_active":        updated.InboxActive,
		"copied_to_folder":    strings.TrimSpace(args.CopyToFolderPath),
		"idempotency_key":     strings.TrimSpace(args.IdempotencyKey),
		"archive_original_ok": true,
	}, meta, nil
}

// ---------- 9. mark_message_flags ----------

func (s *Server) toolMarkMessageFlags(ctx context.Context, tc *TokenContext, rawArgs json.RawMessage) (any, auditMeta, *toolError) {
	var args struct {
		MessageID string `json:"message_id"`
		IsRead    *bool  `json:"is_read"`
		IsStarred *bool  `json:"is_starred"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, auditMeta{}, execErr("invalid_arguments", "invalid json arguments")
	}
	if args.IsRead == nil && args.IsStarred == nil {
		return nil, auditMeta{MessageID: strings.TrimSpace(args.MessageID)}, execErr("invalid_arguments", "at least one of is_read or is_starred must be provided")
	}
	msg, terr := s.loadAuthorizedMessage(ctx, tc, args.MessageID)
	if terr != nil {
		return nil, auditMeta{MessageID: strings.TrimSpace(args.MessageID)}, terr
	}
	meta := auditMeta{AccountID: msg.AccountID, MessageID: msg.ID}

	isRead := msg.IsRead
	isStarred := msg.IsStarred
	if args.IsRead != nil {
		isRead = *args.IsRead
	}
	if args.IsStarred != nil {
		isStarred = *args.IsStarred
	}
	if err := db.UpdateMessageFlags(ctx, s.store.DB(), msg.ID, isRead, isStarred); err != nil {
		return nil, meta, execErr("update_failed", "failed to update message flags")
	}
	return map[string]any{
		"message_id": msg.ID,
		"is_read":    isRead,
		"is_starred": isStarred,
	}, meta, nil
}

// ---------- 10. create_draft / update_draft / prepare_send_draft ----------

type flexibleAddressList []mimeparse.Address

func (a *flexibleAddressList) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*a = nil
		return nil
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal(data, &rawItems); err != nil {
		return err
	}
	out := make([]mimeparse.Address, 0, len(rawItems))
	for _, item := range rawItems {
		s := strings.TrimSpace(string(item))
		if strings.HasPrefix(s, `"`) {
			var str string
			if err := json.Unmarshal(item, &str); err != nil {
				return err
			}
			str = strings.TrimSpace(str)
			if str == "" {
				continue
			}
			if err := smtpsend.CheckNoCRLF("address", str); err != nil {
				return err
			}
			if parsed, err := mail.ParseAddress(str); err == nil && parsed != nil {
				out = append(out, mimeparse.Address{Name: strings.TrimSpace(parsed.Name), Address: strings.TrimSpace(parsed.Address)})
			} else {
				out = append(out, mimeparse.Address{Address: str})
			}
			continue
		}
		var obj mimeparse.Address
		if err := json.Unmarshal(item, &obj); err != nil {
			return err
		}
		if strings.TrimSpace(obj.Address) == "" {
			continue
		}
		out = append(out, mimeparse.Address{
			Name:    strings.TrimSpace(obj.Name),
			Address: strings.TrimSpace(obj.Address),
		})
	}
	*a = out
	return nil
}

func validateRecipientList(field string, addrs []mimeparse.Address) ([]mimeparse.Address, error) {
	out := make([]mimeparse.Address, 0, len(addrs))
	for _, a := range addrs {
		if err := smtpsend.CheckNoCRLF(field+".name", a.Name); err != nil {
			return nil, err
		}
		cleanAddr, _, err := smtpsend.ValidateEmailAddress(a.Address)
		if err != nil {
			return nil, fmt.Errorf("invalid %s address %q: %w", field, a.Address, err)
		}
		out = append(out, mimeparse.Address{Name: strings.TrimSpace(a.Name), Address: cleanAddr})
	}
	return out, nil
}

func (s *Server) toolCreateDraft(ctx context.Context, tc *TokenContext, rawArgs json.RawMessage) (any, auditMeta, *toolError) {
	var args struct {
		AccountID        string              `json:"account_id"`
		FromAddress      string              `json:"from_address"`
		FromName         string              `json:"from_name"`
		ReplyTo          string              `json:"reply_to"`
		ReplyToMessageID string              `json:"reply_to_message_id"`
		Mode             string              `json:"mode"`
		To               flexibleAddressList `json:"to"`
		CC               flexibleAddressList `json:"cc"`
		BCC              flexibleAddressList `json:"bcc"`
		Subject          string              `json:"subject"`
		TextBody         string              `json:"text_body"`
		HTMLBody         string              `json:"html_body"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, auditMeta{}, execErr("invalid_arguments", "invalid json arguments: "+err.Error())
	}

	for _, pair := range [][2]string{
		{"from_address", args.FromAddress},
		{"from_name", args.FromName},
		{"reply_to", args.ReplyTo},
		{"subject", args.Subject},
	} {
		if err := smtpsend.CheckNoCRLF(pair[0], pair[1]); err != nil {
			return nil, auditMeta{}, execErr("invalid_arguments", err.Error())
		}
	}

	replyMsgID := strings.TrimSpace(args.ReplyToMessageID)
	accountID := strings.TrimSpace(args.AccountID)
	mode := strings.ToLower(strings.TrimSpace(args.Mode))

	var composeCtx *smtpsend.ComposeContext
	var smartMatchSource string

	if replyMsgID != "" {
		// P0-5: Replying to an existing message reads its subject/addresses/thread context, so
		// enforce BOTH ScopeRead AND account scope with a uniform error that never leaks existence.
		if !tc.HasScope(ScopeRead) {
			return nil, auditMeta{MessageID: replyMsgID}, deniedErr("not_found_or_denied", "message not found or access denied", nil)
		}
		srcMsg, terr := s.loadAuthorizedMessage(ctx, tc, replyMsgID)
		if terr != nil {
			return nil, auditMeta{MessageID: replyMsgID}, terr
		}
		if accountID == "" {
			accountID = srcMsg.AccountID
		} else if !tc.AllowsAccount(accountID) {
			return nil, auditMeta{AccountID: accountID}, deniedErr("not_found_or_denied", "account not found or access denied", nil)
		}
		ctxMode := mode
		if ctxMode == "" || ctxMode == db.DraftModeCompose {
			ctxMode = db.DraftModeReply
		}
		var err error
		composeCtx, err = smtpsend.BuildComposeContextWithHTMLCache(ctx, s.store, s.storage, srcMsg.ID, ctxMode, s.htmlCache)
		if err != nil {
			return nil, auditMeta{AccountID: accountID, MessageID: srcMsg.ID}, execErr("reply_context_failed", err.Error())
		}
		mode = composeCtx.Mode
		smartMatchSource = composeCtx.SuggestedFrom.MatchSource
	}

	if accountID == "" {
		return nil, auditMeta{}, execErr("invalid_arguments", "account_id is required (or supply reply_to_message_id)")
	}
	meta := auditMeta{AccountID: accountID}
	if !tc.AllowsAccount(accountID) {
		return nil, meta, deniedErr("not_found_or_denied", "account not found or access denied", nil)
	}

	account, err := db.GetAccountByID(ctx, s.store.DB(), accountID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil, meta, deniedErr("not_found_or_denied", "account not found or access denied", nil)
		}
		return nil, meta, execErr("internal_error", "failed to load account")
	}
	identities, err := db.ListIdentitiesByAccount(ctx, s.store.DB(), account.ID)
	if err != nil {
		return nil, meta, execErr("internal_error", "failed to load account identities")
	}

	reqFromAddr := strings.TrimSpace(args.FromAddress)
	reqFromName := strings.TrimSpace(args.FromName)
	reqReplyTo := strings.TrimSpace(args.ReplyTo)
	if reqFromAddr == "" && composeCtx != nil && composeCtx.AccountID == account.ID {
		reqFromAddr = composeCtx.SuggestedFrom.Address
		if reqFromName == "" {
			reqFromName = composeCtx.SuggestedFrom.DisplayName
		}
		if reqReplyTo == "" {
			reqReplyTo = composeCtx.SuggestedFrom.ReplyTo
		}
	}

	// Strictly enforce M2 Identity + Purelymail allowed_from_domains whitelist.
	resolvedFrom, err := smtpsend.ResolveFrom(account, identities, reqFromAddr, reqFromName, reqReplyTo)
	if err != nil {
		return nil, meta, execErr("invalid_from_address", err.Error())
	}

	toList, err := validateRecipientList("to", args.To)
	if err != nil {
		return nil, meta, execErr("invalid_arguments", err.Error())
	}
	ccList, err := validateRecipientList("cc", args.CC)
	if err != nil {
		return nil, meta, execErr("invalid_arguments", err.Error())
	}
	bccList, err := validateRecipientList("bcc", args.BCC)
	if err != nil {
		return nil, meta, execErr("invalid_arguments", err.Error())
	}

	subject := args.Subject
	inReplyTo := ""
	var references []string
	if composeCtx != nil {
		if len(toList) == 0 && len(composeCtx.To) > 0 {
			toList = composeCtx.To
		}
		if len(ccList) == 0 && mode == db.DraftModeReplyAll && len(composeCtx.CC) > 0 {
			ccList = composeCtx.CC
		}
		if strings.TrimSpace(subject) == "" {
			subject = composeCtx.Subject
		}
		inReplyTo = composeCtx.InReplyTo
		references = composeCtx.References
	}
	if mode == "" {
		mode = db.DraftModeCompose
	}

	draft := &db.Draft{
		AccountID:        account.ID,
		FromAddress:      resolvedFrom.Address,
		FromName:         resolvedFrom.DisplayName,
		ReplyTo:          resolvedFrom.ReplyTo,
		Mode:             mode,
		ToJSON:           mimeparse.FormatAddressesJSON(toList),
		CCJSON:           mimeparse.FormatAddressesJSON(ccList),
		BCCJSON:          mimeparse.FormatAddressesJSON(bccList),
		Subject:          subject,
		TextBody:         args.TextBody,
		HTMLBody:         args.HTMLBody,
		ReplyToMessageID: replyMsgID,
		InReplyTo:        inReplyTo,
		ReferencesJSON:   mimeparse.FormatStringsJSON(references),
		CreatedBy:        tc.ActorLabel(),
	}
	if err := db.CreateDraft(ctx, s.store.DB(), draft); err != nil {
		return nil, meta, execErr("internal_error", "failed to persist draft")
	}
	meta.MessageID = draft.ID

	digest := db.ComputeDraftContentDigest(draft, nil)
	workBlocked := s.workAccountsBlockMCPSend && account.Sensitivity == db.SensitivityWork
	nextStep := "Review and send this draft in LetterRoost Web UI at review_url."
	if !workBlocked && tc.HasScope(ScopeSend) {
		nextStep = "Review the draft at review_url. You may send directly in Web UI, or call prepare_send_draft for preflight verification and approve via Web UI (POST /api/drafts/" + draft.ID + "/approve-mcp-send) to obtain a one-time approval_token for send_draft."
	}

	return map[string]any{
		"draft_id":                      draft.ID,
		"account_id":                    account.ID,
		"account_name":                  account.Name,
		"account_sensitivity":           account.Sensitivity,
		"from_address":                  draft.FromAddress,
		"from_name":                     draft.FromName,
		"reply_to":                      draft.ReplyTo,
		"is_custom_from":                resolvedFrom.IsCustom,
		"smart_reply_match_source":      smartMatchSource,
		"to":                            toList,
		"cc":                            ccList,
		"bcc":                           bccList,
		"subject":                       draft.Subject,
		"in_reply_to":                   draft.InReplyTo,
		"references":                    parseStrSliceJSON(draft.ReferencesJSON),
		"created_by":                    draft.CreatedBy,
		"review_url":                    s.DraftReviewURL(draft.ID),
		"content_digest":                digest,
		"work_account_mcp_send_blocked": workBlocked,
		"can_request_mcp_send":          !workBlocked && tc.HasScope(ScopeSend),
		"next_step":                     nextStep,
	}, meta, nil
}

func (s *Server) toolUpdateDraft(ctx context.Context, tc *TokenContext, rawArgs json.RawMessage) (any, auditMeta, *toolError) {
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(rawArgs, &rawMap); err != nil {
		return nil, auditMeta{}, execErr("invalid_arguments", "invalid json arguments")
	}
	var args struct {
		DraftID          string               `json:"draft_id"`
		AccountID        *string              `json:"account_id"`
		FromAddress      *string              `json:"from_address"`
		FromName         *string              `json:"from_name"`
		ReplyTo          *string              `json:"reply_to"`
		ReplyToMessageID *string              `json:"reply_to_message_id"`
		To               *flexibleAddressList `json:"to"`
		CC               *flexibleAddressList `json:"cc"`
		BCC              *flexibleAddressList `json:"bcc"`
		Subject          *string              `json:"subject"`
		TextBody         *string              `json:"text_body"`
		HTMLBody         *string              `json:"html_body"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, auditMeta{}, execErr("invalid_arguments", "invalid json arguments: "+err.Error())
	}

	draftID := strings.TrimSpace(args.DraftID)
	if draftID == "" {
		return nil, auditMeta{}, execErr("invalid_arguments", "draft_id is required")
	}
	existing, err := db.GetDraftByID(ctx, s.store.DB(), draftID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil, auditMeta{MessageID: draftID}, deniedErr("not_found_or_denied", "draft not found or access denied", nil)
		}
		return nil, auditMeta{MessageID: draftID}, execErr("internal_error", "failed to load draft")
	}
	if !tc.AllowsAccount(existing.AccountID) {
		return nil, auditMeta{MessageID: draftID}, deniedErr("not_found_or_denied", "draft not found or access denied", nil)
	}

	hadApproval := existing.ApprovalTokenHash != ""

	nextAccountID := existing.AccountID
	if args.AccountID != nil && strings.TrimSpace(*args.AccountID) != "" {
		nextAccountID = strings.TrimSpace(*args.AccountID)
		if !tc.AllowsAccount(nextAccountID) {
			return nil, auditMeta{AccountID: nextAccountID, MessageID: draftID}, deniedErr("not_found_or_denied", "account not found or access denied", nil)
		}
	}
	meta := auditMeta{AccountID: nextAccountID, MessageID: draftID}

	account, err := db.GetAccountByID(ctx, s.store.DB(), nextAccountID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil, meta, deniedErr("not_found_or_denied", "account not found or access denied", nil)
		}
		return nil, meta, execErr("internal_error", "failed to load account")
	}
	identities, err := db.ListIdentitiesByAccount(ctx, s.store.DB(), account.ID)
	if err != nil {
		return nil, meta, execErr("internal_error", "failed to load account identities")
	}

	existing.AccountID = account.ID
	if args.FromAddress != nil {
		if err := smtpsend.CheckNoCRLF("from_address", *args.FromAddress); err != nil {
			return nil, meta, execErr("invalid_arguments", err.Error())
		}
		existing.FromAddress = strings.TrimSpace(*args.FromAddress)
	}
	if args.FromName != nil {
		if err := smtpsend.CheckNoCRLF("from_name", *args.FromName); err != nil {
			return nil, meta, execErr("invalid_arguments", err.Error())
		}
		existing.FromName = strings.TrimSpace(*args.FromName)
	}
	if args.ReplyTo != nil {
		if err := smtpsend.CheckNoCRLF("reply_to", *args.ReplyTo); err != nil {
			return nil, meta, execErr("invalid_arguments", err.Error())
		}
		existing.ReplyTo = strings.TrimSpace(*args.ReplyTo)
	}
	if args.ReplyToMessageID != nil {
		rmid := strings.TrimSpace(*args.ReplyToMessageID)
		if rmid != "" {
			// P0-5: Binding a draft to reply_to_message_id reads original message metadata/thread headers,
			// so require BOTH ScopeRead AND account scope with a uniform error.
			if !tc.HasScope(ScopeRead) {
				return nil, meta, deniedErr("not_found_or_denied", "message not found or access denied", nil)
			}
			srcMsg, terr := s.loadAuthorizedMessage(ctx, tc, rmid)
			if terr != nil {
				return nil, meta, terr
			}
			cc, cerr := smtpsend.BuildComposeContextWithHTMLCache(ctx, s.store, s.storage, srcMsg.ID, db.DraftModeReply, s.htmlCache)
			if cerr != nil {
				return nil, meta, execErr("reply_context_failed", cerr.Error())
			}
			existing.ReplyToMessageID = srcMsg.ID
			existing.InReplyTo = cc.InReplyTo
			existing.ReferencesJSON = mimeparse.FormatStringsJSON(cc.References)
			if args.FromAddress == nil && existing.FromAddress == "" && cc.AccountID == account.ID {
				existing.FromAddress = cc.SuggestedFrom.Address
			}
		} else {
			existing.ReplyToMessageID = ""
		}
	}

	resolvedFrom, err := smtpsend.ResolveFrom(account, identities, existing.FromAddress, existing.FromName, existing.ReplyTo)
	if err != nil {
		return nil, meta, execErr("invalid_from_address", err.Error())
	}
	existing.FromAddress = resolvedFrom.Address
	existing.FromName = resolvedFrom.DisplayName
	existing.ReplyTo = resolvedFrom.ReplyTo

	if args.To != nil {
		cleanTo, verr := validateRecipientList("to", *args.To)
		if verr != nil {
			return nil, meta, execErr("invalid_arguments", verr.Error())
		}
		existing.ToJSON = mimeparse.FormatAddressesJSON(cleanTo)
	}
	if args.CC != nil {
		cleanCC, verr := validateRecipientList("cc", *args.CC)
		if verr != nil {
			return nil, meta, execErr("invalid_arguments", verr.Error())
		}
		existing.CCJSON = mimeparse.FormatAddressesJSON(cleanCC)
	}
	if args.BCC != nil {
		cleanBCC, verr := validateRecipientList("bcc", *args.BCC)
		if verr != nil {
			return nil, meta, execErr("invalid_arguments", verr.Error())
		}
		existing.BCCJSON = mimeparse.FormatAddressesJSON(cleanBCC)
	}
	if args.Subject != nil {
		if err := smtpsend.CheckNoCRLF("subject", *args.Subject); err != nil {
			return nil, meta, execErr("invalid_arguments", err.Error())
		}
		existing.Subject = *args.Subject
	}
	if args.TextBody != nil {
		existing.TextBody = *args.TextBody
	}
	if args.HTMLBody != nil {
		existing.HTMLBody = *args.HTMLBody
	}

	// db.UpdateDraft atomically clears any existing approval_token_hash / approval_content_digest!
	if err := db.UpdateDraft(ctx, s.store.DB(), existing); err != nil {
		return nil, meta, execErr("internal_error", "failed to update draft")
	}
	atts, _ := db.ListDraftAttachments(ctx, s.store.DB(), existing.ID)
	digest := db.ComputeDraftContentDigest(existing, atts)

	return map[string]any{
		"draft_id":             existing.ID,
		"account_id":           account.ID,
		"account_name":         account.Name,
		"account_sensitivity":  account.Sensitivity,
		"from_address":         existing.FromAddress,
		"from_name":            existing.FromName,
		"subject":              existing.Subject,
		"to":                   parseAddrListJSON(existing.ToJSON),
		"cc":                   parseAddrListJSON(existing.CCJSON),
		"bcc":                  parseAddrListJSON(existing.BCCJSON),
		"approval_invalidated": hadApproval,
		"review_url":           s.DraftReviewURL(existing.ID),
		"content_digest":       digest,
		"updated_at":           existing.UpdatedAt,
	}, meta, nil
}

func (s *Server) toolPrepareSendDraft(ctx context.Context, tc *TokenContext, rawArgs json.RawMessage) (any, auditMeta, *toolError) {
	var args struct {
		DraftID string `json:"draft_id"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, auditMeta{}, execErr("invalid_arguments", "invalid json arguments")
	}
	draftID := strings.TrimSpace(args.DraftID)
	if draftID == "" {
		return nil, auditMeta{}, execErr("invalid_arguments", "draft_id is required")
	}

	draft, err := db.GetDraftByID(ctx, s.store.DB(), draftID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil, auditMeta{MessageID: draftID}, deniedErr("not_found_or_denied", "draft not found or access denied", nil)
		}
		return nil, auditMeta{MessageID: draftID}, execErr("internal_error", "failed to load draft")
	}
	if !tc.AllowsAccount(draft.AccountID) {
		return nil, auditMeta{MessageID: draftID}, deniedErr("not_found_or_denied", "draft not found or access denied", nil)
	}
	meta := auditMeta{AccountID: draft.AccountID, MessageID: draft.ID}

	account, err := db.GetAccountByID(ctx, s.store.DB(), draft.AccountID)
	if err != nil {
		return nil, meta, execErr("internal_error", "failed to load account")
	}

	// Gate 1 (Hard Lock): sensitivity=work accounts are permanently blocked from MCP sending.
	if s.workAccountsBlockMCPSend && account.Sensitivity == db.SensitivityWork {
		return nil, meta, deniedErr(
			"work_account_mcp_send_blocked",
			ErrWorkAccountMCPSendBlocked.Error(),
			map[string]any{
				"account_id":   account.ID,
				"account_name": account.Name,
				"review_url":   s.DraftReviewURL(draft.ID),
			},
		)
	}

	toList := parseAddrListJSON(draft.ToJSON)
	ccList := parseAddrListJSON(draft.CCJSON)
	bccList := parseAddrListJSON(draft.BCCJSON)
	totalRecipients := len(toList) + len(ccList) + len(bccList)
	if totalRecipients == 0 {
		return nil, meta, execErr("no_recipients", "draft has no recipients (To, Cc, or Bcc)")
	}
	maxRcpt := tc.Token.MaxRecipientsPerMessage
	if maxRcpt <= 0 {
		maxRcpt = DefaultMaxRecipientsPerMessage
	}
	if totalRecipients > maxRcpt {
		return nil, meta, deniedErr(
			"recipient_limit_exceeded",
			fmt.Sprintf("draft has %d recipients, exceeding token limit of %d per message", totalRecipients, maxRcpt),
			map[string]any{"recipient_count": totalRecipients, "max_recipients_per_message": maxRcpt},
		)
	}

	identities, _ := db.ListIdentitiesByAccount(ctx, s.store.DB(), account.ID)
	resolvedFrom, err := smtpsend.ResolveFrom(account, identities, draft.FromAddress, draft.FromName, draft.ReplyTo)
	if err != nil {
		return nil, meta, execErr("invalid_from_address", err.Error())
	}

	now := s.now().UTC()
	hourlyCount, dailyCount, limitErr := s.checkSendRateLimits(ctx, tc, now)
	if limitErr != nil {
		return nil, meta, limitErr
	}

	atts, err := db.ListDraftAttachments(ctx, s.store.DB(), draft.ID)
	if err != nil {
		return nil, meta, execErr("internal_error", "failed to load draft attachments")
	}
	// P0-5: Verify any referenced forwarded source message/attachments belong to authorized accounts.
	if _, aterr := s.validateAndLoadDraftAttachments(ctx, s.store.DB(), tc, draft, atts, false); aterr != nil {
		return nil, meta, aterr
	}

	digest := db.ComputeDraftContentDigest(draft, atts)
	approvalActive := draft.ApprovalTokenHash != "" &&
		draft.ApprovalExpiresAt != nil &&
		now.Before(*draft.ApprovalExpiresAt) &&
		subtle.ConstantTimeCompare([]byte(digest), []byte(draft.ApprovalContentDigest)) == 1

	return map[string]any{
		"draft_id":                   draft.ID,
		"account_id":                 account.ID,
		"account_name":               account.Name,
		"account_sensitivity":        account.Sensitivity,
		"from_address":               resolvedFrom.Address,
		"to":                         toList,
		"cc":                         ccList,
		"bcc_count":                  len(bccList),
		"recipient_count":            totalRecipients,
		"max_recipients_per_message": maxRcpt,
		"subject":                    draft.Subject,
		"content_digest":             digest,
		"requires_web_ui_approval":   true,
		"approval_active":            approvalActive,
		"approval_expires_at":        draft.ApprovalExpiresAt,
		"review_url":                 s.DraftReviewURL(draft.ID),
		"approval_endpoint":          fmt.Sprintf("POST /api/drafts/%s/approve-mcp-send", draft.ID),
		"rate_limit_status": map[string]any{
			"hourly_used":  hourlyCount,
			"hourly_limit": effectiveHourlyLimit(tc.Token),
			"daily_used":   dailyCount,
			"daily_limit":  effectiveDailyLimit(tc.Token),
		},
		"instructions": "Ask the owner to review the draft at review_url and approve it via LetterRoost Web UI to mint a one-time approval_token, then invoke send_draft with draft_id, approval_token, and a unique idempotency_key.",
	}, meta, nil
}

// ---------- 11. send_draft (TRIPLE SAFETY GATES + IMMUTABLE SNAPSHOT) ----------

var errSendNeedsIdemRecovery = errors.New("send_draft needs idempotency recovery")

// validateAndLoadDraftAttachments enforces P0-5 two-dimensional authorization on every forwarded source message
// and attachment referenced by draft. When loadBytes is true, it also pre-reads all uploaded and forwarded
// attachments into content-locked ImmutableAttachment payloads prior to approval consumption.
func (s *Server) validateAndLoadDraftAttachments(
	ctx context.Context,
	q db.DBTX,
	tc *TokenContext,
	draft *db.Draft,
	draftAtts []*db.DraftAttachment,
	loadBytes bool,
) ([]smtpsend.ImmutableAttachment, *toolError) {
	uniformDenied := deniedErr("not_found_or_denied", "draft not found or access denied", nil)

	if fwdSrcID := strings.TrimSpace(draft.ForwardSourceMessageID); fwdSrcID != "" {
		if !tc.HasScope(ScopeRead) {
			return nil, uniformDenied
		}
		fwdMsg, err := db.GetMessageByID(ctx, q, fwdSrcID)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				return nil, uniformDenied
			}
			return nil, execErr("internal_error", "failed to verify forwarded source message")
		}
		if !tc.AllowsAccount(fwdMsg.AccountID) {
			return nil, uniformDenied
		}
	}

	out := make([]smtpsend.ImmutableAttachment, 0, len(draftAtts))
	for _, da := range draftAtts {
		if da == nil {
			continue
		}
		srcMsgID := strings.TrimSpace(da.SourceMessageID)
		srcAttID := strings.TrimSpace(da.SourceAttachmentID)
		relPath := strings.TrimSpace(da.StorageRelPath)

		if srcMsgID != "" || srcAttID != "" {
			if srcMsgID == "" || srcAttID == "" || !tc.HasScope(ScopeRead) {
				return nil, uniformDenied
			}
			srcMsg, err := db.GetMessageByID(ctx, q, srcMsgID)
			if err != nil {
				if errors.Is(err, db.ErrNotFound) {
					return nil, uniformDenied
				}
				return nil, execErr("internal_error", "failed to verify forwarded attachment source message")
			}
			if !tc.AllowsAccount(srcMsg.AccountID) {
				return nil, uniformDenied
			}
			srcAtt, err := db.GetAttachmentByID(ctx, q, srcMsgID, srcAttID)
			if err != nil {
				if errors.Is(err, db.ErrNotFound) {
					return nil, uniformDenied
				}
				return nil, execErr("internal_error", "failed to verify forwarded attachment metadata")
			}
			if !loadBytes {
				continue
			}
			if s.storage == nil {
				return nil, execErr("service_unavailable", "storage manager is not configured")
			}
			f, err := s.storage.OpenArchive(srcMsg.ArchiveRelPath)
			if err != nil {
				return nil, execErr("archive_unavailable", "archived .eml file unavailable for forwarded attachment")
			}
			var buf bytes.Buffer
			_, exErr := mimeparse.ExtractPart(f, srcAtt.PartID, &buf)
			_ = f.Close()
			if exErr != nil {
				return nil, execErr("extract_failed", "failed to extract forwarded attachment from archive")
			}
			filename := strings.TrimSpace(srcAtt.Filename)
			if filename == "" {
				filename = fmt.Sprintf("attachment-%s.bin", srcAtt.ID)
			}
			if err := smtpsend.CheckNoCRLF("forward_attachment.filename", filename); err != nil {
				return nil, execErr("invalid_arguments", "invalid forwarded attachment filename")
			}
			ct := strings.TrimSpace(srcAtt.ContentType)
			if ct == "" {
				ct = "application/octet-stream"
			}
			data := buf.Bytes()
			sum := sha256.Sum256(data)
			out = append(out, smtpsend.ImmutableAttachment{
				Filename:      filename,
				ContentType:   ct,
				Data:          data,
				ContentSHA256: hex.EncodeToString(sum[:]),
				SourcePath:    srcMsg.ArchiveRelPath,
			})
			continue
		}

		if relPath != "" && loadBytes {
			if s.storage == nil {
				return nil, execErr("service_unavailable", "storage manager is not configured")
			}
			f, err := s.storage.OpenDraftAttachment(relPath)
			if err != nil {
				return nil, execErr("archive_unavailable", "uploaded draft attachment is unavailable")
			}
			limit := storage.DefaultMaxDraftAttachmentBytes
			if da.Size > limit {
				limit = da.Size
			}
			data, rerr := io.ReadAll(io.LimitReader(f, limit+1))
			_ = f.Close()
			if rerr != nil {
				return nil, execErr("archive_unavailable", "failed to read uploaded draft attachment")
			}
			if int64(len(data)) != da.Size {
				return nil, deniedErr(
					"approval_content_mismatch",
					"draft attachment size changed after approval; owner must re-review in Web UI",
					map[string]any{"review_url": s.DraftReviewURL(draft.ID)},
				)
			}
			sum := sha256.Sum256(data)
			sumHex := hex.EncodeToString(sum[:])
			if wantHash := strings.TrimSpace(da.ContentSHA256); wantHash != "" {
				if subtle.ConstantTimeCompare([]byte(sumHex), []byte(strings.ToLower(wantHash))) != 1 {
					return nil, deniedErr(
						"approval_content_mismatch",
						"draft attachment content changed after approval; owner must re-review in Web UI",
						map[string]any{"review_url": s.DraftReviewURL(draft.ID)},
					)
				}
			}
			filename := strings.TrimSpace(da.Filename)
			if filename == "" {
				filename = "attachment.bin"
			}
			ct := strings.TrimSpace(da.ContentType)
			if ct == "" {
				ct = "application/octet-stream"
			}
			out = append(out, smtpsend.ImmutableAttachment{
				Filename:      filename,
				ContentType:   ct,
				Data:          data,
				ContentSHA256: sumHex,
				SourcePath:    relPath,
			})
		}
	}

	return out, nil
}

// recoverExistingMCPSend handles idempotent retries for an already-submitted scopedIdemKey
// ('sent', 'delivered_pending_archive', 'delivery_uncertain', 'sending') WITHOUT ever dialing SMTP
// and without requiring an unconsumed approval token.
func (s *Server) recoverExistingMCPSend(
	ctx context.Context,
	tc *TokenContext,
	draftID string,
	scopedIdemKey string,
) (resPayload any, meta auditMeta, handled bool, terr *toolError) {
	meta = auditMeta{MessageID: draftID}
	existing, err := db.GetSendIdempotency(ctx, s.store.DB(), scopedIdemKey)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil, meta, false, nil
		}
		return nil, meta, true, execErr("internal_error", "failed to inspect send idempotency state")
	}
	if existing.Status == db.SendIdempotencyFailed {
		// Definitive pre-DATA failure may proceed to a fresh approval-gated send attempt.
		return nil, meta, false, nil
	}
	if existing.DraftID != draftID {
		return nil, meta, true, deniedErr("idempotency_conflict", "idempotency_key is already bound to a different draft", nil)
	}
	if !tc.AllowsAccount(existing.AccountID) {
		return nil, meta, true, deniedErr("not_found_or_denied", "draft not found or access denied", nil)
	}
	acc, aerr := db.GetAccountByID(ctx, s.store.DB(), existing.AccountID)
	if aerr != nil {
		if errors.Is(aerr, db.ErrNotFound) {
			return nil, meta, true, deniedErr("not_found_or_denied", "draft not found or access denied", nil)
		}
		return nil, meta, true, execErr("internal_error", "failed to load account")
	}
	meta.AccountID = acc.ID
	if s.workAccountsBlockMCPSend && acc.Sensitivity == db.SensitivityWork {
		return nil, meta, true, deniedErr(
			"work_account_mcp_send_blocked",
			ErrWorkAccountMCPSendBlocked.Error(),
			map[string]any{
				"account_id":   acc.ID,
				"account_name": acc.Name,
				"review_url":   s.DraftReviewURL(draftID),
			},
		)
	}

	wasPendingArchive := existing.Status == db.SendIdempotencyDeliveredPendingArchive
	res, recHandled, rerr := s.sender.RecoverSendByIdempotency(ctx, scopedIdemKey, acc.ID, draftID)
	if !recHandled {
		return nil, meta, false, nil
	}
	if rerr != nil {
		switch {
		case errors.Is(rerr, smtpsend.ErrSMTPDeliveryAmbiguous):
			_ = db.CommitMCPSendQuota(ctx, s.store.DB(), scopedIdemKey, s.now().UTC())
			return nil, meta, true, execErr("smtp_delivery_uncertain", "previous SMTP delivery outcome is uncertain after DATA; verify Sent folder before taking action and do not re-send automatically")
		case errors.Is(rerr, smtpsend.ErrSentArchivePending):
			_ = db.CommitMCPSendQuota(ctx, s.store.DB(), scopedIdemKey, s.now().UTC())
			return nil, meta, true, execErr("sent_archive_pending", "email was delivered via SMTP but local Sent archival is still pending; retry with the same idempotency_key")
		case errors.Is(rerr, smtpsend.ErrSendInProgress):
			return nil, meta, true, execErr("send_in_progress", "a send with this idempotency_key is already in progress")
		default:
			return nil, meta, true, execErr("smtp_delivery_failed", "failed to recover previous send state")
		}
	}
	if res == nil || res.Message == nil {
		return nil, meta, true, execErr("send_in_progress", "send state is still settling")
	}

	_ = db.CommitMCPSendQuota(ctx, s.store.DB(), scopedIdemKey, s.now().UTC())
	meta.MessageID = res.Message.ID
	meta.OutcomeOverride = "deduplicated"
	return map[string]any{
		"sent":              true,
		"deduplicated":      true,
		"recovered":         wasPendingArchive,
		"message_id":        res.Message.ID,
		"account_id":        acc.ID,
		"from_address":      res.FromAddress,
		"message_id_header": res.MessageIDHeader,
	}, meta, true, nil
}

// loadMessageHTML resolves the raw HTML body on demand from the immutable .eml archive using
// a bounded LRU cache, falling back gracefully to legacy stored msg.HTMLBody or empty string.
func (s *Server) loadMessageHTML(msg *db.Message) string {
	if msg == nil {
		return ""
	}
	if s.storage != nil && strings.TrimSpace(msg.ArchiveRelPath) != "" {
		cacheKey := mimeparse.ArchiveCacheKey(msg.ArchiveRelPath, msg.ContentSHA256)
		htmlStr, err := s.htmlCache.GetOrLoad(cacheKey, func() (string, error) {
			f, oerr := s.storage.OpenArchive(msg.ArchiveRelPath)
			if oerr != nil {
				return "", oerr
			}
			defer f.Close()
			return mimeparse.ParseHTMLBody(f), nil
		})
		if err == nil {
			return htmlStr
		}
	}
	return msg.HTMLBody
}

func draftAttachmentsSnapshotMatch(a, b []*db.DraftAttachment) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] == nil || b[i] == nil {
			if a[i] != b[i] {
				return false
			}
			continue
		}
		if a[i].ID != b[i].ID ||
			a[i].Filename != b[i].Filename ||
			a[i].ContentType != b[i].ContentType ||
			a[i].Size != b[i].Size ||
			a[i].StorageRelPath != b[i].StorageRelPath ||
			a[i].SourceMessageID != b[i].SourceMessageID ||
			a[i].SourceAttachmentID != b[i].SourceAttachmentID ||
			a[i].ContentSHA256 != b[i].ContentSHA256 {
			return false
		}
	}
	return true
}

func (s *Server) toolSendDraft(ctx context.Context, tc *TokenContext, rawArgs json.RawMessage) (any, auditMeta, *toolError) {
	var args struct {
		DraftID        string `json:"draft_id"`
		ApprovalToken  string `json:"approval_token"`
		IdempotencyKey string `json:"idempotency_key"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, auditMeta{}, execErr("invalid_arguments", "invalid json arguments")
	}

	draftID := strings.TrimSpace(args.DraftID)
	approvalToken := strings.TrimSpace(args.ApprovalToken)
	idemKey := strings.TrimSpace(args.IdempotencyKey)
	meta := auditMeta{MessageID: draftID}

	if draftID == "" {
		return nil, meta, execErr("invalid_arguments", "draft_id is required")
	}
	if idemKey == "" {
		return nil, meta, execErr("idempotency_key_required", "idempotency_key is required for send_draft")
	}
	if s.sender == nil {
		return nil, meta, execErr("service_unavailable", "smtp send service is not configured")
	}

	scopedIdemKey := "mcp:" + tc.Token.ID + ":" + idemKey

	// P1-2: Check existing non-failed send_idempotency BEFORE requiring an unconsumed approval_token
	// so 'sent', 'delivered_pending_archive', and 'delivery_uncertain' recover/report cleanly
	// WITHOUT ever re-dialing SMTP even when the draft still exists and approval was already consumed.
	if recPayload, recMeta, handled, recErr := s.recoverExistingMCPSend(ctx, tc, draftID, scopedIdemKey); handled {
		return recPayload, recMeta, recErr
	}

	if approvalToken == "" {
		return nil, meta, deniedErr(
			"approval_token_required",
			"send_draft requires a one-time human approval_token issued via LetterRoost Web UI (POST /api/drafts/:id/approve-mcp-send); bare draft_id sending is forbidden",
			map[string]any{"review_url": s.DraftReviewURL(draftID)},
		)
	}

	// LR-07: Pre-read and SHA-256 verify all draft attachments from disk BEFORE opening the SQLite
	// write transaction so holding the single DB connection never blocks on up to 25 MiB of disk I/O.
	preDraft, err := db.GetDraftByID(ctx, s.store.DB(), draftID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil, meta, deniedErr("not_found_or_denied", "draft not found or access denied", nil)
		}
		return nil, meta, execErr("internal_error", "failed to load draft")
	}
	if !tc.AllowsAccount(preDraft.AccountID) {
		return nil, meta, deniedErr("not_found_or_denied", "draft not found or access denied", nil)
	}
	meta.AccountID = preDraft.AccountID

	preAccount, err := db.GetAccountByID(ctx, s.store.DB(), preDraft.AccountID)
	if err != nil {
		return nil, meta, execErr("internal_error", "failed to load account")
	}
	if s.workAccountsBlockMCPSend && preAccount.Sensitivity == db.SensitivityWork {
		return nil, meta, deniedErr(
			"work_account_mcp_send_blocked",
			ErrWorkAccountMCPSendBlocked.Error(),
			map[string]any{
				"account_id":   preAccount.ID,
				"account_name": preAccount.Name,
				"review_url":   s.DraftReviewURL(preDraft.ID),
			},
		)
	}
	if strings.EqualFold(strings.TrimSpace(preAccount.SyncStatus), "disabled") {
		return nil, meta, execErr("account_disabled", "sending account is disabled")
	}

	preDraftAtts, err := db.ListDraftAttachments(ctx, s.store.DB(), preDraft.ID)
	if err != nil {
		return nil, meta, execErr("internal_error", "failed to load draft attachments")
	}
	preDigest := db.ComputeDraftContentDigest(preDraft, preDraftAtts)
	preloadedAtts, attErr := s.validateAndLoadDraftAttachments(ctx, s.store.DB(), tc, preDraft, preDraftAtts, true)
	if attErr != nil {
		return nil, meta, attErr
	}

	// P0-1 + P0-5 + P1-1: Validate every security gate, verify pre-loaded content digest matches
	// current DB state (zero disk I/O inside tx), atomically reserve persistent hourly/daily quota,
	// atomically consume the one-time approval token, and freeze an ImmutableSendSnapshot inside ONE tx.
	var (
		snapshot        smtpsend.ImmutableSendSnapshot
		totalRecipients int
		txToolErr       *toolError
	)

	txErr := s.store.WithTx(ctx, func(tx *sql.Tx) error {
		// Re-check idempotency inside the serialized transaction to close any race with a concurrent retry.
		if existingIdem, ierr := db.GetSendIdempotency(ctx, tx, scopedIdemKey); ierr == nil && existingIdem.Status != db.SendIdempotencyFailed {
			return errSendNeedsIdemRecovery
		} else if ierr != nil && !errors.Is(ierr, db.ErrNotFound) {
			txToolErr = execErr("internal_error", "failed to inspect send idempotency state")
			return errors.New("tx aborted")
		}

		draft, err := db.GetDraftByID(ctx, tx, draftID)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				txToolErr = deniedErr("not_found_or_denied", "draft not found or access denied", nil)
				return errors.New("tx aborted")
			}
			txToolErr = execErr("internal_error", "failed to load draft")
			return errors.New("tx aborted")
		}
		if !tc.AllowsAccount(draft.AccountID) {
			txToolErr = deniedErr("not_found_or_denied", "draft not found or access denied", nil)
			return errors.New("tx aborted")
		}
		meta.AccountID = draft.AccountID

		account, err := db.GetAccountByID(ctx, tx, draft.AccountID)
		if err != nil {
			txToolErr = execErr("internal_error", "failed to load account")
			return errors.New("tx aborted")
		}

		// ===== GATE 1: sensitivity=work Hard Lock =====
		if s.workAccountsBlockMCPSend && account.Sensitivity == db.SensitivityWork {
			txToolErr = deniedErr(
				"work_account_mcp_send_blocked",
				ErrWorkAccountMCPSendBlocked.Error(),
				map[string]any{
					"account_id":   account.ID,
					"account_name": account.Name,
					"review_url":   s.DraftReviewURL(draft.ID),
				},
			)
			return errors.New("tx aborted")
		}
		if strings.EqualFold(strings.TrimSpace(account.SyncStatus), "disabled") {
			txToolErr = execErr("account_disabled", "sending account is disabled")
			return errors.New("tx aborted")
		}

		// ===== GATE 3a: Recipient Cap & Sender Identity Validation =====
		toList := parseAddrListJSON(draft.ToJSON)
		ccList := parseAddrListJSON(draft.CCJSON)
		bccList := parseAddrListJSON(draft.BCCJSON)
		totalRecipients = len(toList) + len(ccList) + len(bccList)
		if totalRecipients == 0 {
			txToolErr = execErr("no_recipients", "draft has no recipients (To, Cc, or Bcc)")
			return errors.New("tx aborted")
		}
		maxRcpt := tc.Token.MaxRecipientsPerMessage
		if maxRcpt <= 0 {
			maxRcpt = DefaultMaxRecipientsPerMessage
		}
		if totalRecipients > maxRcpt {
			txToolErr = deniedErr(
				"recipient_limit_exceeded",
				fmt.Sprintf("draft has %d recipients, exceeding token limit of %d per message", totalRecipients, maxRcpt),
				map[string]any{"recipient_count": totalRecipients, "max_recipients_per_message": maxRcpt},
			)
			return errors.New("tx aborted")
		}

		identities, err := db.ListIdentitiesByAccount(ctx, tx, account.ID)
		if err != nil {
			txToolErr = execErr("internal_error", "failed to load account identities")
			return errors.New("tx aborted")
		}
		if _, err := smtpsend.ResolveFrom(account, identities, draft.FromAddress, draft.FromName, draft.ReplyTo); err != nil {
			txToolErr = execErr("invalid_from_address", err.Error())
			return errors.New("tx aborted")
		}

		// ===== P0-5 + LR-07: Re-verify forwarded-attachment 2D auth metadata (NO disk I/O in tx) =====
		draftAtts, err := db.ListDraftAttachments(ctx, tx, draft.ID)
		if err != nil {
			txToolErr = execErr("internal_error", "failed to load draft attachments")
			return errors.New("tx aborted")
		}
		if _, attMetaErr := s.validateAndLoadDraftAttachments(ctx, tx, tc, draft, draftAtts, false); attMetaErr != nil {
			txToolErr = attMetaErr
			return errors.New("tx aborted")
		}

		// ===== GATE 2: Draft-First + Explicit Human Approval Token + Content Digest Binding =====
		now := s.now().UTC()
		if strings.TrimSpace(draft.ApprovalTokenHash) == "" {
			txToolErr = deniedErr(
				"approval_required",
				"draft has no active MCP send approval (or approval was invalidated after draft modification); owner must re-approve in Web UI",
				map[string]any{"review_url": s.DraftReviewURL(draft.ID)},
			)
			return errors.New("tx aborted")
		}
		if draft.ApprovalExpiresAt == nil || !now.Before(*draft.ApprovalExpiresAt) {
			txToolErr = deniedErr(
				"approval_expired",
				"approval_token has expired; owner must re-approve the draft in Web UI",
				map[string]any{"review_url": s.DraftReviewURL(draft.ID)},
			)
			return errors.New("tx aborted")
		}
		providedHash := HashToken(approvalToken)
		if subtle.ConstantTimeCompare([]byte(providedHash), []byte(draft.ApprovalTokenHash)) != 1 {
			txToolErr = deniedErr(
				"approval_token_invalid",
				"invalid approval_token for this draft",
				map[string]any{"review_url": s.DraftReviewURL(draft.ID)},
			)
			return errors.New("tx aborted")
		}

		currentDigest := db.ComputeDraftContentDigest(draft, draftAtts)
		if strings.TrimSpace(draft.ApprovalContentDigest) == "" ||
			subtle.ConstantTimeCompare([]byte(currentDigest), []byte(draft.ApprovalContentDigest)) != 1 ||
			subtle.ConstantTimeCompare([]byte(currentDigest), []byte(preDigest)) != 1 ||
			!draftAttachmentsSnapshotMatch(preDraftAtts, draftAtts) {
			txToolErr = deniedErr(
				"approval_content_mismatch",
				"draft content changed after approval; approval_token is no longer valid and owner must re-review in Web UI",
				map[string]any{"review_url": s.DraftReviewURL(draft.ID)},
			)
			return errors.New("tx aborted")
		}

		// ===== P1-1: Atomically verify & reserve persistent hourly/daily quota inside the same tx =====
		hourLimit := effectiveHourlyLimit(tc.Token)
		dayLimit := effectiveDailyLimit(tc.Token)
		if _, _, qerr := db.ReserveMCPSendQuotaTx(ctx, tx, scopedIdemKey, tc.Token.ID, draft.ID, account.ID, hourLimit, dayLimit, now); qerr != nil {
			var quotaErr *db.MCPSendQuotaExceededError
			if errors.As(qerr, &quotaErr) {
				periodName, windowLabel := "hourly", "last hour"
				if quotaErr.Window == "day" {
					periodName, windowLabel = "daily", "last 24 hours"
				}
				txToolErr = deniedErr(
					"rate_limit_exceeded",
					fmt.Sprintf("%s MCP send rate limit reached (%d/%d sends in %s)", periodName, quotaErr.Used, quotaErr.Limit, windowLabel),
					map[string]any{"window": quotaErr.Window, "used": quotaErr.Used, "limit": quotaErr.Limit},
				)
				return errors.New("tx aborted")
			}
			txToolErr = execErr("internal_error", "failed to reserve send quota")
			return errors.New("tx aborted")
		}

		// Atomically single-use consume the approval token via CAS inside the same tx.
		consumed, err := db.ConsumeDraftApproval(ctx, tx, draft.ID, providedHash, currentDigest, now)
		if err != nil {
			txToolErr = execErr("internal_error", "failed to consume draft approval")
			return errors.New("tx aborted")
		}
		if !consumed {
			txToolErr = deniedErr(
				"approval_token_invalid",
				"approval_token could not be verified or was already consumed",
				map[string]any{"review_url": s.DraftReviewURL(draft.ID)},
			)
			return errors.New("tx aborted")
		}

		// Freeze immutable snapshot of everything approved (deep copies so post-tx DB changes cannot touch it).
		clonedIdns := make([]*db.AccountIdentity, 0, len(identities))
		for _, idn := range identities {
			if idn == nil {
				continue
			}
			cp := *idn
			clonedIdns = append(clonedIdns, &cp)
		}
		snapshot = smtpsend.ImmutableSendSnapshot{
			DraftID:          draft.ID,
			Account:          *account,
			Identities:       clonedIdns,
			FromAddress:      draft.FromAddress,
			FromName:         draft.FromName,
			ReplyTo:          draft.ReplyTo,
			To:               append([]mimeparse.Address(nil), toList...),
			Cc:               append([]mimeparse.Address(nil), ccList...),
			Bcc:              append([]mimeparse.Address(nil), bccList...),
			Subject:          draft.Subject,
			TextBody:         draft.TextBody,
			HTMLBody:         draft.HTMLBody,
			ReplyToMessageID: draft.ReplyToMessageID,
			InReplyTo:        draft.InReplyTo,
			References:       parseStrSliceJSON(draft.ReferencesJSON),
			Attachments:      preloadedAtts,
			IdempotencyKey:   scopedIdemKey,
		}
		return nil
	})

	if errors.Is(txErr, errSendNeedsIdemRecovery) {
		if recPayload, recMeta, handled, recErr := s.recoverExistingMCPSend(ctx, tc, draftID, scopedIdemKey); handled {
			return recPayload, recMeta, recErr
		}
		return nil, meta, execErr("send_in_progress", "a send with this idempotency_key is already in progress")
	}
	if txToolErr != nil {
		return nil, meta, txToolErr
	}
	if txErr != nil {
		return nil, meta, execErr("internal_error", "failed to prepare send snapshot")
	}

	// ===== GATE 3b: Deliver ONLY the frozen ImmutableSendSnapshot (NEVER re-reads draft/account from DB!) =====
	res, err := s.sender.SendImmutableSnapshot(ctx, snapshot)
	if err != nil {
		switch {
		case errors.Is(err, smtpsend.ErrSentArchivePending):
			// SMTP already delivered 250 OK -> quota stays permanently committed!
			_ = db.CommitMCPSendQuota(ctx, s.store.DB(), scopedIdemKey, s.now().UTC())
			return nil, meta, execErr("sent_archive_pending", "email was delivered via SMTP but local Sent archival is pending; retry with the same idempotency_key")
		case errors.Is(err, smtpsend.ErrSMTPDeliveryAmbiguous):
			// Post-DATA outcome uncertain -> quota stays permanently committed!
			_ = db.CommitMCPSendQuota(ctx, s.store.DB(), scopedIdemKey, s.now().UTC())
			return nil, meta, execErr("smtp_delivery_uncertain", "SMTP delivery outcome is uncertain after DATA; verify Sent folder and do not automatically re-send")
		case errors.Is(err, smtpsend.ErrSendInProgress):
			return nil, meta, execErr("send_in_progress", "a send with this idempotency_key is already in progress")
		default:
			// Definitive pre-DATA failure -> release reserved quota slot!
			_ = db.ReleaseMCPSendQuota(ctx, s.store.DB(), scopedIdemKey, s.now().UTC())
			return nil, meta, execErr("smtp_delivery_failed", "SMTP delivery failed prior to completion")
		}
	}

	_ = db.CommitMCPSendQuota(ctx, s.store.DB(), scopedIdemKey, s.now().UTC())
	meta.MessageID = res.Message.ID

	return map[string]any{
		"sent":              true,
		"deduplicated":      res.Deduplicated,
		"message_id":        res.Message.ID,
		"account_id":        snapshot.Account.ID,
		"from_address":      res.FromAddress,
		"message_id_header": res.MessageIDHeader,
		"recipient_count":   totalRecipients,
	}, meta, nil
}

func effectiveHourlyLimit(tok *db.MCPToken) int {
	if tok != nil && tok.RateLimitPerHour > 0 {
		return tok.RateLimitPerHour
	}
	return DefaultRateLimitPerHour
}

func effectiveDailyLimit(tok *db.MCPToken) int {
	if tok != nil && tok.RateLimitPerDay > 0 {
		return tok.RateLimitPerDay
	}
	return DefaultRateLimitPerDay
}

func (s *Server) checkSendRateLimits(ctx context.Context, tc *TokenContext, now time.Time) (hourly int, daily int, terr *toolError) {
	hourLimit := effectiveHourlyLimit(tc.Token)
	dayLimit := effectiveDailyLimit(tc.Token)

	var err error
	hourly, daily, err = db.CountMCPSendQuotaUsage(ctx, s.store.DB(), tc.Token.ID, now)
	if err != nil {
		return 0, 0, execErr("internal_error", "failed to evaluate send rate limit quota")
	}
	if hourly >= hourLimit {
		return hourly, daily, deniedErr(
			"rate_limit_exceeded",
			fmt.Sprintf("hourly MCP send rate limit reached (%d/%d sends in last hour)", hourly, hourLimit),
			map[string]any{"window": "hour", "used": hourly, "limit": hourLimit},
		)
	}
	if daily >= dayLimit {
		return hourly, daily, deniedErr(
			"rate_limit_exceeded",
			fmt.Sprintf("daily MCP send rate limit reached (%d/%d sends in last 24 hours)", daily, dayLimit),
			map[string]any{"window": "day", "used": daily, "limit": dayLimit},
		)
	}
	return hourly, daily, nil
}

// ---------- Helpers ----------

func parseAddrListJSON(raw string) []mimeparse.Address {
	if strings.TrimSpace(raw) == "" {
		return []mimeparse.Address{}
	}
	var out []mimeparse.Address
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		return []mimeparse.Address{}
	}
	return out
}

func parseStrSliceJSON(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		return []string{}
	}
	return out
}

func parseFlexibleDate(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func truncateStringRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max])
}

func isTextAttachment(contentType, filename string) bool {
	ct := strings.ToLower(strings.TrimSpace(contentType))
	if semi := strings.IndexByte(ct, ';'); semi >= 0 {
		ct = strings.TrimSpace(ct[:semi])
	}
	if strings.HasPrefix(ct, "text/") {
		return true
	}
	switch ct {
	case "application/json",
		"application/ld+json",
		"application/xml",
		"application/xhtml+xml",
		"application/yaml",
		"application/x-yaml",
		"application/toml",
		"application/javascript",
		"application/sql",
		"application/x-sh":
		return true
	}
	if strings.HasSuffix(ct, "+json") || strings.HasSuffix(ct, "+xml") {
		return true
	}
	if ct == "" || ct == "application/octet-stream" {
		switch strings.ToLower(filepath.Ext(strings.TrimSpace(filename))) {
		case ".txt", ".md", ".markdown", ".csv", ".tsv", ".json", ".xml", ".yaml", ".yml", ".toml", ".ini", ".log", ".conf", ".sql":
			return true
		}
	}
	return false
}
