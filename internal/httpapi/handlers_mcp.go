package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/mcp"
	"github.com/nil-err/letterroost/internal/smtpsend"
)

type mcpTokenDTO struct {
	LegacyFormat            bool       `json:"legacy_format"`
	ID                      string     `json:"id"`
	Name                    string     `json:"name"`
	TokenPrefix             string     `json:"token_prefix"`
	Scopes                  []string   `json:"scopes"`
	AccountScopes           []string   `json:"account_scopes"`
	Enabled                 bool       `json:"enabled"`
	Status                  string     `json:"status"`
	RateLimitPerHour        int        `json:"rate_limit_per_hour"`
	RateLimitPerDay         int        `json:"rate_limit_per_day"`
	MaxRecipientsPerMessage int        `json:"max_recipients_per_message"`
	LastUsedAt              *time.Time `json:"last_used_at"`
	ExpiresAt               *time.Time `json:"expires_at"`
	RevokedAt               *time.Time `json:"revoked_at"`
	CreatedAt               time.Time  `json:"created_at"`
}

func (s *Server) toMCPTokenDTO(tok *db.MCPToken) mcpTokenDTO {
	now := s.now().UTC()
	status := "active"
	if !tok.Enabled || tok.RevokedAt != nil {
		status = "revoked"
	} else if tok.ExpiresAt != nil && !now.Before(*tok.ExpiresAt) {
		status = "expired"
	}
	prefix := tok.TokenPrefix
	if prefix == "" {
		prefix = "mh_pat_***"
	}
	maxRcpt := tok.MaxRecipientsPerMessage
	if maxRcpt <= 0 {
		maxRcpt = mcp.DefaultMaxRecipientsPerMessage
	}
	return mcpTokenDTO{LegacyFormat: !strings.HasPrefix(prefix, mcp.PATPrefix),
		ID:                      tok.ID,
		Name:                    tok.Name,
		TokenPrefix:             prefix,
		Scopes:                  mcp.ParseStringListJSON(tok.ScopesJSON),
		AccountScopes:           mcp.ParseStringListJSON(tok.AccountScopesJSON),
		Enabled:                 tok.Enabled,
		Status:                  status,
		RateLimitPerHour:        tok.RateLimitPerHour,
		RateLimitPerDay:         tok.RateLimitPerDay,
		MaxRecipientsPerMessage: maxRcpt,
		LastUsedAt:              tok.LastUsedAt,
		ExpiresAt:               tok.ExpiresAt,
		RevokedAt:               tok.RevokedAt,
		CreatedAt:               tok.CreatedAt,
	}
}

type createMCPTokenRequest struct {
	Name                    string   `json:"name"`
	Scopes                  []string `json:"scopes"`
	AccountScopes           []string `json:"account_scopes"`
	ExpiresInDays           *int     `json:"expires_in_days"`
	ExpiresAt               string   `json:"expires_at"`
	RateLimitPerHour        int      `json:"rate_limit_per_hour"`
	RateLimitPerDay         int      `json:"rate_limit_per_day"`
	MaxRecipientsPerMessage int      `json:"max_recipients_per_message"`
}

func (s *Server) handleListMCPTokens(w http.ResponseWriter, r *http.Request) {
	tokens, err := db.ListMCPTokens(r.Context(), s.store.DB())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list mcp tokens")
		return
	}
	out := make([]mcpTokenDTO, 0, len(tokens))
	for _, tok := range tokens {
		out = append(out, s.toMCPTokenDTO(tok))
	}
	workLocked := true
	if s.mcpServer != nil {
		workLocked = s.mcpServer.WorkAccountsBlockMCPSend()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tokens":            out,
		"mcp_endpoint_path": "/mcp",
		"available_scopes":  mcp.AllScopes,
		"default_scopes":    mcp.DefaultScopes,
		"security_policy": map[string]any{
			"work_accounts_block_mcp_send": workLocked,
			"draft_first_default":          true,
			"require_human_approval_token": true,
		},
	})
}

func (s *Server) handleCreateMCPToken(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req createMCPTokenRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeError(w, http.StatusBadRequest, "token name is required")
		return
	}

	scopes, err := mcp.ValidateScopes(req.Scopes)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	accountScopes := cleanTrimmedList(req.AccountScopes)
	for _, accID := range accountScopes {
		if _, err := db.GetAccountByID(ctx, s.store.DB(), accID); err != nil {
			if errors.Is(err, db.ErrNotFound) {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("unknown account_id %q in account_scopes", accID))
				return
			}
			writeError(w, http.StatusInternalServerError, "failed to validate account_scopes")
			return
		}
	}

	now := s.now().UTC()
	var expiresAt *time.Time
	if strings.TrimSpace(req.ExpiresAt) != "" {
		t, perr := time.Parse(time.RFC3339, strings.TrimSpace(req.ExpiresAt))
		if perr != nil {
			writeError(w, http.StatusBadRequest, "invalid expires_at (expected RFC3339)")
			return
		}
		if !t.After(now) {
			writeError(w, http.StatusBadRequest, "expires_at must be in the future")
			return
		}
		tUTC := t.UTC()
		expiresAt = &tUTC
	} else if req.ExpiresInDays != nil && *req.ExpiresInDays > 0 {
		tUTC := now.Add(time.Duration(*req.ExpiresInDays) * 24 * time.Hour)
		expiresAt = &tUTC
	}

	hourly := req.RateLimitPerHour
	if hourly <= 0 {
		hourly = mcp.DefaultRateLimitPerHour
	}
	daily := req.RateLimitPerDay
	if daily <= 0 {
		daily = mcp.DefaultRateLimitPerDay
	}
	maxRcpt := req.MaxRecipientsPerMessage
	if maxRcpt <= 0 {
		maxRcpt = mcp.DefaultMaxRecipientsPerMessage
	}

	plaintext, hashHex, prefix, err := mcp.GeneratePAT()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to generate mcp token")
		return
	}
	scopesJSON, _ := json.Marshal(scopes)
	accScopesJSON, _ := json.Marshal(accountScopes)

	tok := &db.MCPToken{
		Name:                    name,
		TokenHash:               hashHex,
		TokenPrefix:             prefix,
		ScopesJSON:              string(scopesJSON),
		AccountScopesJSON:       string(accScopesJSON),
		Enabled:                 true,
		RateLimitPerHour:        hourly,
		RateLimitPerDay:         daily,
		MaxRecipientsPerMessage: maxRcpt,
		ExpiresAt:               expiresAt,
		CreatedAt:               now,
	}
	if err := db.CreateMCPToken(ctx, s.store.DB(), tok); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to store mcp token")
		return
	}

	s.audit(r, current(r), "token_create", "")
	// Plaintext token is returned ONCE at creation; only its SHA-256 hash is persisted.
	writeJSON(w, http.StatusCreated, map[string]any{
		"token":           s.toMCPTokenDTO(tok),
		"plaintext_token": plaintext,
	})
}

func (s *Server) handleDeleteMCPToken(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	purge := r.URL.Query().Get("purge") == "1" || strings.EqualFold(r.URL.Query().Get("purge"), "true")

	if purge {
		if err := db.DeleteMCPToken(ctx, s.store.DB(), id); err != nil {
			if errors.Is(err, db.ErrNotFound) {
				writeError(w, http.StatusNotFound, "mcp token not found")
				return
			}
			writeError(w, http.StatusInternalServerError, "failed to delete mcp token")
			return
		}
		s.audit(r, current(r), "token_revoke", "")
		writeJSON(w, http.StatusOK, map[string]any{"revoked": true, "deleted": true, "id": id})
		return
	}

	if err := db.RevokeMCPToken(ctx, s.store.DB(), id, s.now().UTC()); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "mcp token not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to revoke mcp token")
		return
	}
	s.audit(r, current(r), "token_revoke", "")
	writeJSON(w, http.StatusOK, map[string]any{"revoked": true, "deleted": false, "id": id})
}

type mcpAuditLogDTO struct {
	ID              string    `json:"id"`
	TokenID         string    `json:"token_id"`
	TokenName       string    `json:"token_name,omitempty"`
	ToolName        string    `json:"tool_name"`
	AccountID       string    `json:"account_id,omitempty"`
	AccountName     string    `json:"account_name,omitempty"`
	MessageID       string    `json:"message_id,omitempty"`
	ArgsSummaryJSON string    `json:"args_summary_json"`
	Outcome         string    `json:"outcome"`
	ErrorMessage    string    `json:"error_message,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
}

func (s *Server) handleListMCPAuditLogs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	limit := 50
	if v, err := strconv.Atoi(strings.TrimSpace(q.Get("limit"))); err == nil && v > 0 {
		limit = v
	}
	if limit > 200 {
		limit = 200
	}
	offset := 0
	if v, err := strconv.Atoi(strings.TrimSpace(q.Get("offset"))); err == nil && v >= 0 {
		offset = v
	}

	filter := db.MCPAuditLogFilter{
		TokenID:   strings.TrimSpace(q.Get("token_id")),
		ToolName:  strings.TrimSpace(q.Get("tool_name")),
		AccountID: strings.TrimSpace(q.Get("account_id")),
		Outcome:   strings.TrimSpace(q.Get("outcome")),
		Limit:     limit,
		Offset:    offset,
	}

	total, err := db.CountMCPAuditLogs(ctx, s.store.DB(), filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to count mcp audit logs")
		return
	}
	logs, err := db.QueryMCPAuditLogs(ctx, s.store.DB(), filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to query mcp audit logs")
		return
	}

	tokens, _ := db.ListMCPTokens(ctx, s.store.DB())
	tokNames := make(map[string]string, len(tokens))
	for _, t := range tokens {
		tokNames[t.ID] = t.Name
	}
	accounts, _ := db.ListAccounts(ctx, s.store.DB())
	accNames := make(map[string]string, len(accounts))
	for _, a := range accounts {
		accNames[a.ID] = a.Name
	}

	out := make([]mcpAuditLogDTO, 0, len(logs))
	for _, l := range logs {
		out = append(out, mcpAuditLogDTO{
			ID:              l.ID,
			TokenID:         l.TokenID,
			TokenName:       tokNames[l.TokenID],
			ToolName:        l.ToolName,
			AccountID:       l.AccountID,
			AccountName:     accNames[l.AccountID],
			MessageID:       l.MessageID,
			ArgsSummaryJSON: l.ArgsSummaryJSON,
			Outcome:         l.Outcome,
			ErrorMessage:    l.ErrorMessage,
			CreatedAt:       l.CreatedAt,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"logs":   out,
		"total":  total,
		"limit":  limit,
		"offset": offset,
	})
}

type approveDraftMCPSendRequest struct {
	ExpectedContentDigest string `json:"expected_content_digest"`
	TTLMinutes            int    `json:"ttl_minutes"`
}

func (s *Server) handleApproveDraftMCPSend(w http.ResponseWriter, r *http.Request) {
	if s.mcpServer == nil {
		writeError(w, http.StatusServiceUnavailable, "mcp server is not configured")
		return
	}
	draftID := r.PathValue("id")
	var req approveDraftMCPSendRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if strings.TrimSpace(req.ExpectedContentDigest) == "" {
		writeError(w, http.StatusBadRequest, "expected_content_digest is required")
		return
	}
	ttl := mcp.DefaultApprovalTTL
	if req.TTLMinutes > 0 {
		ttl = time.Duration(req.TTLMinutes) * time.Minute
	}

	res, err := s.mcpServer.ApproveDraftForMCPSend(r.Context(), draftID, req.ExpectedContentDigest, ttl)
	if err != nil {
		switch {
		case errors.Is(err, db.ErrNotFound):
			writeError(w, http.StatusNotFound, "draft not found")
		case errors.Is(err, mcp.ErrExpectedDigestRequired):
			writeError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, mcp.ErrDraftContentMismatch):
			writeJSON(w, http.StatusConflict, map[string]any{
				"error": "草稿内容已变更，请重新加载审阅后再签发审批令牌",
				"code":  "draft_content_mismatch",
			})
		case errors.Is(err, mcp.ErrWorkAccountMCPSendBlocked):
			writeJSON(w, http.StatusForbidden, map[string]any{
				"error":                        err.Error(),
				"code":                         "work_account_mcp_send_blocked",
				"work_accounts_block_mcp_send": true,
			})
		case errors.Is(err, smtpsend.ErrNoRecipients),
			errors.Is(err, smtpsend.ErrInvalidFromAddress),
			errors.Is(err, smtpsend.ErrCustomFromNotAllowed),
			errors.Is(err, smtpsend.ErrDomainNotAllowed),
			errors.Is(err, smtpsend.ErrAccountDisabled),
			errors.Is(err, smtpsend.ErrHeaderInjection),
			errors.Is(err, smtpsend.ErrInvalidEmail):
			writeError(w, http.StatusBadRequest, err.Error())
		default:
			writeError(w, http.StatusInternalServerError, "failed to approve draft for mcp send")
		}
		return
	}

	writeJSON(w, http.StatusOK, res)
}
