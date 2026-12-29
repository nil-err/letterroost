package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/mcp"
	"github.com/nil-err/letterroost/internal/mimeparse"
)

type integrationAttachmentDTO struct {
	ID          string `json:"id"`
	PartID      string `json:"part_id"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	ContentID   string `json:"content_id,omitempty"`
	IsInline    bool   `json:"is_inline"`
	SHA256      string `json:"sha256,omitempty"`
}

type integrationMessageDTO struct {
	ID                 string                     `json:"id"`
	AccountID          string                     `json:"account_id"`
	AccountName        string                     `json:"account_name,omitempty"`
	AccountEmail       string                     `json:"account_email,omitempty"`
	AccountSensitivity string                     `json:"account_sensitivity,omitempty"`
	MessageIDHeader    string                     `json:"message_id_header,omitempty"`
	ThreadID           string                     `json:"thread_id,omitempty"`
	DeliveredTo        string                     `json:"delivered_to,omitempty"`
	FromText           string                     `json:"from_text"`
	From               []mimeparse.Address        `json:"from"`
	ToText             string                     `json:"to_text"`
	To                 []mimeparse.Address        `json:"to"`
	CC                 []mimeparse.Address        `json:"cc"`
	Subject            string                     `json:"subject"`
	Snippet            string                     `json:"snippet,omitempty"`
	TextBody           string                     `json:"text_body,omitempty"`
	SanitizedHTML      string                     `json:"sanitized_html,omitempty"`
	ParseWarning       string                     `json:"parse_warning,omitempty"`
	BodyRedacted       bool                       `json:"body_redacted,omitempty"`
	DateUTC            time.Time                  `json:"date_utc"`
	ReceivedAt         time.Time                  `json:"received_at"`
	IsSent             bool                       `json:"is_sent"`
	IsRead             bool                       `json:"is_read"`
	IsStarred          bool                       `json:"is_starred"`
	State              string                     `json:"state"`
	ArchiveRelPath     string                     `json:"archive_rel_path"`
	ContentSHA256      string                     `json:"content_sha256"`
	RawSize            int64                      `json:"raw_size"`
	HasAttachments     bool                       `json:"has_attachments"`
	AttachmentCount    int                        `json:"attachment_count"`
	Attachments        []integrationAttachmentDTO `json:"attachments"`
	Folders            []string                   `json:"folders"`
}

func (s *Server) authenticateIntegrationPAT(w http.ResponseWriter, r *http.Request) (*mcp.TokenContext, bool) {
	if s.mcpServer == nil {
		writeError(w, http.StatusServiceUnavailable, "integration auth is not configured")
		return nil, false
	}
	tc, ok := s.mcpServer.AuthenticatePAT(r)
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="letterroost-integration"`)
		writeError(w, http.StatusUnauthorized, "unauthorized: valid Bearer mh_pat_* token required")
		return nil, false
	}
	return tc, true
}

// handleIntegrationGetMessage serves GET /api/integration/messages/{id} strictly over Scoped PAT (read scope).
// Enforces allowed_accounts, work-account isolation/redaction, and records every call in mcp_audit_logs.
func (s *Server) handleIntegrationGetMessage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tc, ok := s.authenticateIntegrationPAT(w, r)
	if !ok {
		return
	}
	msgID := strings.TrimSpace(r.PathValue("id"))
	audit := func(accountID, outcome, errCode string) {
		s.mcpServer.RecordIntegrationAudit(ctx, tc, "integration_get_message", accountID, msgID, fmt.Sprintf(`{"message_id":%q}`, msgID), outcome, errCode)
	}

	if !tc.HasScope(mcp.ScopeRead) {
		audit("", "denied", "missing read scope")
		writeError(w, http.StatusForbidden, "token missing required scope: read")
		return
	}

	msg, err := db.GetMessageByID(ctx, s.store.DB(), msgID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			audit("", "denied", "message not found")
			writeError(w, http.StatusNotFound, "message not found or access denied")
			return
		}
		audit("", "error", "load message failed")
		writeError(w, http.StatusInternalServerError, "failed to load message")
		return
	}
	if !tc.AllowsAccount(msg.AccountID) {
		audit(msg.AccountID, "denied", "account outside PAT scope")
		writeError(w, http.StatusNotFound, "message not found or access denied")
		return
	}

	acc, err := db.GetAccountByID(ctx, s.store.DB(), msg.AccountID)
	if err != nil {
		audit(msg.AccountID, "error", "load account failed")
		writeError(w, http.StatusInternalServerError, "failed to load account")
		return
	}

	// Strict work-account isolation on integration API:
	//   - Unrestricted PATs (empty account_scopes) CANNOT read work accounts via integration endpoints.
	//   - Explicitly scoped PATs receive metadata-only redacted view (no body, no attachment filenames).
	isWork := acc != nil && acc.Sensitivity == db.SensitivityWork
	if isWork && !tc.AccountScopeSet[acc.ID] {
		audit(msg.AccountID, "denied", "work account requires explicit PAT account scope")
		writeError(w, http.StatusNotFound, "message not found or access denied")
		return
	}

	atts, err := db.ListAttachmentsByMessage(ctx, s.store.DB(), msg.ID)
	if err != nil {
		audit(msg.AccountID, "error", "load attachments failed")
		writeError(w, http.StatusInternalServerError, "failed to load attachments")
		return
	}
	folders, err := db.ListFoldersForMessage(ctx, s.store.DB(), msg.ID)
	if err != nil {
		audit(msg.AccountID, "error", "load folders failed")
		writeError(w, http.StatusInternalServerError, "failed to load folders")
		return
	}
	folderPaths := make([]string, 0, len(folders))
	for _, fl := range folders {
		folderPaths = append(folderPaths, fl.Path)
	}

	dto := integrationMessageDTO{
		ID:              msg.ID,
		AccountID:       msg.AccountID,
		MessageIDHeader: msg.MessageIDHeader,
		ThreadID:        msg.ThreadID,
		DeliveredTo:     msg.DeliveredTo,
		FromText:        msg.FromText,
		From:            parseAddressesJSON(msg.FromJSON),
		ToText:          msg.ToText,
		To:              parseAddressesJSON(msg.ToJSON),
		CC:              parseAddressesJSON(msg.CCJSON),
		Subject:         msg.Subject,
		DateUTC:         msg.DateUTC,
		ReceivedAt:      msg.ReceivedAt,
		IsSent:          msg.IsSent,
		IsRead:          msg.IsRead,
		IsStarred:       msg.IsStarred,
		State:           msg.State,
		ArchiveRelPath:  msg.ArchiveRelPath,
		ContentSHA256:   msg.ContentSHA256,
		RawSize:         msg.RawSize,
		HasAttachments:  len(atts) > 0,
		AttachmentCount: len(atts),
		Attachments:     []integrationAttachmentDTO{},
		Folders:         folderPaths,
	}
	if acc != nil {
		dto.AccountName = acc.Name
		dto.AccountEmail = acc.Email
		dto.AccountSensitivity = acc.Sensitivity
	}

	if isWork {
		dto.BodyRedacted = true
	} else {
		rawHTML, warning := s.loadMessageHTML(msg)
		dto.ParseWarning = warning
		dto.SanitizedHTML = RewriteInlineCIDImages(SanitizeEmailHTML(rawHTML), msg.ID, atts)
		dto.Snippet = msg.Snippet
		textBody := msg.TextBody
		if (msg.TextBodyDerived || strings.TrimSpace(textBody) == "") && strings.TrimSpace(rawHTML) != "" {
			if fullText := mimeparse.HTMLToPlainText(rawHTML); strings.TrimSpace(fullText) != "" {
				textBody = fullText
			}
		}
		dto.TextBody = textBody

		attDTOs := make([]integrationAttachmentDTO, 0, len(atts))
		for _, a := range atts {
			attDTOs = append(attDTOs, integrationAttachmentDTO{
				ID:          a.ID,
				PartID:      a.PartID,
				Filename:    a.Filename,
				ContentType: a.ContentType,
				Size:        a.Size,
				ContentID:   a.ContentID,
				IsInline:    a.IsInline,
				SHA256:      a.ContentSHA256,
			})
		}
		dto.Attachments = attDTOs
	}

	audit(msg.AccountID, "allowed", "")
	writeJSON(w, http.StatusOK, map[string]any{"message": dto})
}

// handleIntegrationGetAttachment serves GET /api/integration/messages/{id}/attachments/{attId}
// strictly over Scoped PAT (read scope), streaming raw attachment bytes with X-LetterRoost-SHA256,
// Content-Type, Content-Disposition, and authenticated ETag revalidation headers.
// Work-account attachments are strictly blocked.
func (s *Server) handleIntegrationGetAttachment(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tc, ok := s.authenticateIntegrationPAT(w, r)
	if !ok {
		return
	}
	msgID := strings.TrimSpace(r.PathValue("id"))
	attID := strings.TrimSpace(r.PathValue("attId"))
	audit := func(accountID, outcome, errCode string) {
		s.mcpServer.RecordIntegrationAudit(ctx, tc, "integration_get_attachment", accountID, msgID, fmt.Sprintf(`{"message_id":%q,"attachment_id":%q}`, msgID, attID), outcome, errCode)
	}

	if !tc.HasScope(mcp.ScopeRead) {
		audit("", "denied", "missing read scope")
		writeError(w, http.StatusForbidden, "token missing required scope: read")
		return
	}

	msg, err := db.GetMessageByID(ctx, s.store.DB(), msgID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			audit("", "denied", "message not found")
			writeError(w, http.StatusNotFound, "message not found or access denied")
			return
		}
		audit("", "error", "load message failed")
		writeError(w, http.StatusInternalServerError, "failed to load message")
		return
	}
	if !tc.AllowsAccount(msg.AccountID) {
		audit(msg.AccountID, "denied", "account outside PAT scope")
		writeError(w, http.StatusNotFound, "message not found or access denied")
		return
	}

	acc, err := db.GetAccountByID(ctx, s.store.DB(), msg.AccountID)
	if err != nil {
		audit(msg.AccountID, "error", "load account failed")
		writeError(w, http.StatusInternalServerError, "failed to load account")
		return
	}
	if acc != nil && acc.Sensitivity == db.SensitivityWork {
		audit(msg.AccountID, "denied", "work account attachments are blocked on integration API")
		writeError(w, http.StatusForbidden, "work account attachments cannot be accessed via integration API")
		return
	}

	att, err := db.GetAttachmentByID(ctx, s.store.DB(), msgID, attID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			audit(msg.AccountID, "denied", "attachment not found")
			writeError(w, http.StatusNotFound, "attachment not found")
			return
		}
		audit(msg.AccountID, "error", "load attachment failed")
		writeError(w, http.StatusInternalServerError, "failed to load attachment")
		return
	}

	shaHex := strings.TrimSpace(att.ContentSHA256)
	if shaHex == "" {
		// Legacy pre-v11 attachment: compute SHA-256 once by streaming the MIME part and persist it.
		hf, oerr := s.storage.OpenArchive(msg.ArchiveRelPath)
		if oerr != nil {
			audit(msg.AccountID, "error", "archive eml missing")
			writeError(w, http.StatusNotFound, "archive eml file not found")
			return
		}
		hasher := sha256.New()
		_, xerr := mimeparse.ExtractPart(hf, att.PartID, hasher)
		_ = hf.Close()
		if xerr != nil {
			if errors.Is(xerr, mimeparse.ErrPartNotFound) {
				audit(msg.AccountID, "error", "attachment part not found")
				writeError(w, http.StatusNotFound, "attachment part not found in archive")
				return
			}
			audit(msg.AccountID, "error", "hash attachment part failed")
			writeError(w, http.StatusInternalServerError, "failed to compute attachment sha256")
			return
		}
		shaHex = hex.EncodeToString(hasher.Sum(nil))
		_ = db.UpdateAttachmentSHA256(ctx, s.store.DB(), att.ID, shaHex)
	}

	etag := attachmentETag(msg.ContentSHA256, att.ID, att.PartID)
	if matchesIfNoneMatch(r.Header.Get("If-None-Match"), etag) {
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "private, no-cache")
		if shaHex != "" {
			w.Header().Set("X-LetterRoost-SHA256", shaHex)
		}
		audit(msg.AccountID, "allowed", "not_modified")
		w.WriteHeader(http.StatusNotModified)
		return
	}

	f, err := s.storage.OpenArchive(msg.ArchiveRelPath)
	if err != nil {
		audit(msg.AccountID, "error", "archive eml missing")
		writeError(w, http.StatusNotFound, "archive eml file not found")
		return
	}
	defer f.Close()

	ct := strings.ToLower(strings.TrimSpace(att.ContentType))
	if ct == "" {
		ct = "application/octet-stream"
	}
	disposition := "attachment"
	if r.URL.Query().Get("inline") == "1" && isSafeInlineImageType(ct) {
		disposition = "inline"
	}
	filename := sanitizeHeaderFilename(att.Filename)
	if filename == "" {
		filename = fmt.Sprintf("attachment-%s.bin", att.ID)
	}

	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, no-cache")
	if shaHex != "" {
		w.Header().Set("X-LetterRoost-SHA256", shaHex)
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": filename}))
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	audit(msg.AccountID, "allowed", "")
	s.streamAttachment(w, f, att.PartID, msgID, attID)
}
