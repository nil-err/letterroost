package mcp

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/mimeparse"
	"github.com/nil-err/letterroost/internal/smtpsend"
	"github.com/nil-err/letterroost/internal/storage"
)

var (
	// ErrWorkAccountMCPSendBlocked is returned when attempting to approve or send a work-account draft via MCP.
	ErrWorkAccountMCPSendBlocked = errors.New("work account outbound sending via MCP is permanently blocked by system hard lock (work_accounts_block_mcp_send=true); please review and send manually in LetterRoost Web UI")
	// ErrExpectedDigestRequired is returned when approval is requested without expected_content_digest.
	ErrExpectedDigestRequired = errors.New("expected_content_digest is required to approve a draft for MCP send")
	// ErrDraftContentMismatch is returned when the draft changed since the owner reviewed it (CAS mismatch -> HTTP 409).
	ErrDraftContentMismatch = errors.New("draft content changed since review; please reload and re-review before approving")
)

// RemoteRemovalTrigger optionally wakes the background IMAP remote-removal worker after archive_message.
type RemoteRemovalTrigger interface {
	TriggerRemoteRemoval()
}

// Config configures the Streamable HTTP MCP server.
type Config struct {
	PublicBaseURL string
	ServerVersion string
	HTMLCache     *mimeparse.HTMLBodyCache
	Logger        *slog.Logger
	Clock         func() time.Time
}

// DraftApprovalResult is returned to the authenticated human owner by ApproveDraftForMCPSend.
type DraftApprovalResult struct {
	DraftID       string    `json:"draft_id"`
	ApprovalToken string    `json:"approval_token"`
	ExpiresAt     time.Time `json:"expires_at"`
	ContentDigest string    `json:"content_digest"`
}

// Server implements LetterRoost's native Streamable HTTP MCP endpoint (/mcp) with Scoped PAT auth,
// two-dimensional capability/account isolation, Draft-First + work hard lock, and full audit logging.
type Server struct {
	store                    *db.Store
	storage                  *storage.Manager
	archive                  *archive.Engine
	sender                   *smtpsend.Service
	removalTrigger           RemoteRemovalTrigger
	htmlCache                *mimeparse.HTMLBodyCache
	publicBaseURL            string
	serverVersion            string
	workAccountsBlockMCPSend bool
	logger                   *slog.Logger
	now                      func() time.Time
}

// NewServer creates a Streamable HTTP MCP server.
func NewServer(
	store *db.Store,
	storageMgr *storage.Manager,
	archiveEngine *archive.Engine,
	sender *smtpsend.Service,
	removalTrigger RemoteRemovalTrigger,
	cfg Config,
) *Server {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	ver := strings.TrimSpace(cfg.ServerVersion)
	if ver == "" {
		ver = DefaultServerVersion
	}
	htmlCache := cfg.HTMLCache
	if htmlCache == nil {
		htmlCache = mimeparse.NewHTMLBodyCache(mimeparse.DefaultHTMLCacheCapacity)
	}
	return &Server{
		store:                    store,
		storage:                  storageMgr,
		archive:                  archiveEngine,
		sender:                   sender,
		removalTrigger:           removalTrigger,
		htmlCache:                htmlCache,
		publicBaseURL:            strings.TrimRight(strings.TrimSpace(cfg.PublicBaseURL), "/"),
		serverVersion:            ver,
		workAccountsBlockMCPSend: true, // Hard lock: enabled and never mutable via MCP.
		logger:                   logger,
		now:                      clock,
	}
}

// HTMLCache returns the shared bounded HTML body cache used by this MCP server.
func (s *Server) HTMLCache() *mimeparse.HTMLBodyCache {
	if s == nil {
		return nil
	}
	return s.htmlCache
}

// WorkAccountsBlockMCPSend reports the immutable system hard lock status.
func (s *Server) WorkAccountsBlockMCPSend() bool {
	return s.workAccountsBlockMCPSend
}

// DraftReviewURL builds the Web UI deep link for human review of a draft.
func (s *Server) DraftReviewURL(draftID string) string {
	hashPath := "/#/drafts/" + draftID
	if s.publicBaseURL != "" {
		return s.publicBaseURL + hashPath
	}
	return hashPath
}

// ApproveDraftForMCPSend validates a draft inside an atomic transaction (enforcing the work-account hard lock,
// sender identity, non-empty recipients, and strict CAS match against expectedContentDigest) and mints a one-time
// short-lived approval token bound to the exact reviewed draft+attachment digest.
// This MUST ONLY be exposed behind authenticated human Web UI session + CSRF (POST /api/drafts/:id/approve-mcp-send).
func (s *Server) ApproveDraftForMCPSend(ctx context.Context, draftID, expectedContentDigest string, ttl time.Duration) (*DraftApprovalResult, error) {
	expectedDigest := strings.TrimSpace(expectedContentDigest)
	if expectedDigest == "" {
		return nil, ErrExpectedDigestRequired
	}
	if ttl <= 0 {
		ttl = DefaultApprovalTTL
	}
	if ttl > MaxApprovalTTL {
		ttl = MaxApprovalTTL
	}

	var result *DraftApprovalResult
	err := s.store.WithTx(ctx, func(tx *sql.Tx) error {
		draft, err := db.GetDraftByID(ctx, tx, draftID)
		if err != nil {
			return err
		}
		account, err := db.GetAccountByID(ctx, tx, draft.AccountID)
		if err != nil {
			return err
		}

		// Gate 1 (Hard Lock): sensitivity=work accounts are strictly forbidden from MCP direct send.
		if s.workAccountsBlockMCPSend && account.Sensitivity == db.SensitivityWork {
			return ErrWorkAccountMCPSendBlocked
		}
		if strings.EqualFold(strings.TrimSpace(account.SyncStatus), "disabled") {
			return smtpsend.ErrAccountDisabled
		}

		// Validate draft is sendable before issuing an approval token.
		toList := parseAddrListJSON(draft.ToJSON)
		ccList := parseAddrListJSON(draft.CCJSON)
		bccList := parseAddrListJSON(draft.BCCJSON)
		if len(toList)+len(ccList)+len(bccList) == 0 {
			return smtpsend.ErrNoRecipients
		}
		identities, err := db.ListIdentitiesByAccount(ctx, tx, account.ID)
		if err != nil {
			return fmt.Errorf("load account identities: %w", err)
		}
		if _, err := smtpsend.ResolveFrom(account, identities, draft.FromAddress, draft.FromName, draft.ReplyTo); err != nil {
			return err
		}

		atts, err := db.ListDraftAttachments(ctx, tx, draft.ID)
		if err != nil {
			return fmt.Errorf("load draft attachments: %w", err)
		}
		digest := db.ComputeDraftContentDigest(draft, atts)
		if subtle.ConstantTimeCompare([]byte(digest), []byte(expectedDigest)) != 1 {
			return ErrDraftContentMismatch
		}

		plaintext, hashHex, err := GenerateApprovalToken()
		if err != nil {
			return err
		}
		now := s.now().UTC()
		exp := now.Add(ttl)

		if err := db.SetDraftApproval(ctx, tx, draft.ID, hashHex, digest, exp, now); err != nil {
			return err
		}
		result = &DraftApprovalResult{
			DraftID:       draft.ID,
			ApprovalToken: plaintext,
			ExpiresAt:     exp,
			ContentDigest: digest,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// ServeHTTP handles Streamable HTTP MCP requests on /mcp (Bearer PAT only; no browser cookies/CSRF).
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Always authenticate Bearer PAT first so unauthenticated probes receive 401 regardless of method.
	tc, ok := s.authenticatePAT(r)
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="mailhub-mcp"`)
		writeHTTPJSON(w, http.StatusUnauthorized, map[string]any{
			"error": "unauthorized: valid Bearer Scoped PAT (lr_pat_... or mh_pat_...) required",
		})
		return
	}

	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeHTTPJSON(w, http.StatusMethodNotAllowed, map[string]any{
			"error": "method not allowed: Streamable HTTP MCP endpoint accepts POST JSON-RPC 2.0 requests",
		})
		return
	}

	// Negotiate MCP-Protocol-Version header (echo negotiated version on all JSON-RPC responses).
	protoVer := negotiateProtocolVersion(strings.TrimSpace(r.Header.Get(HeaderProtocolVersion)))
	w.Header().Set(HeaderProtocolVersion, protoVer)

	// Enforce application/json Content-Type when provided.
	if ct := strings.TrimSpace(r.Header.Get("Content-Type")); ct != "" {
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil || !strings.EqualFold(mediaType, "application/json") {
			writeHTTPJSON(w, http.StatusUnsupportedMediaType, map[string]any{
				"error": "Content-Type must be application/json",
			})
			return
		}
	}

	// Update PAT last_used_at timestamp (best effort).
	s.touchPAT(r, tc.Token)

	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 2<<20+1))
	if err != nil {
		writeRPCError(w, http.StatusBadRequest, json.RawMessage("null"), ErrCodeParseError, "failed to read request body")
		return
	}
	if len(bodyBytes) > 2<<20 {
		writeRPCError(w, http.StatusRequestEntityTooLarge, json.RawMessage("null"), ErrCodeInvalidRequest, "request payload too large")
		return
	}

	var req rpcRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		writeRPCError(w, http.StatusBadRequest, json.RawMessage("null"), ErrCodeParseError, "invalid JSON-RPC payload")
		return
	}
	if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
		writeRPCError(w, http.StatusBadRequest, rawIDOrNull(req.ID), ErrCodeInvalidRequest, "jsonrpc must be '2.0' and method must be non-empty")
		return
	}

	// JSON-RPC Notification (omitted id): acknowledge with HTTP 202 Accepted and no body per MCP Streamable HTTP spec.
	if len(req.ID) == 0 {
		switch req.Method {
		case "notifications/initialized", "notifications/cancelled":
			w.WriteHeader(http.StatusAccepted)
			return
		default:
			w.WriteHeader(http.StatusAccepted)
			return
		}
	}

	switch req.Method {
	case "initialize":
		var params initializeParams
		if len(req.Params) > 0 {
			if err := json.Unmarshal(req.Params, &params); err != nil {
				writeRPCError(w, http.StatusOK, req.ID, ErrCodeInvalidParams, "invalid initialize params")
				return
			}
		}
		negVer := negotiateProtocolVersion(strings.TrimSpace(params.ProtocolVersion))
		w.Header().Set(HeaderProtocolVersion, negVer)

		res := initializeResult{
			ProtocolVersion: negVer,
			Capabilities: map[string]any{
				"tools": map[string]any{"listChanged": false},
			},
			Instructions: "LetterRoost Streamable HTTP MCP Server. Default outbound mode is Draft-First (create_draft/update_draft). Work accounts (sensitivity=work) are permanently locked against MCP send_draft; personal accounts require send scope plus a one-time Web UI human approval_token and idempotency_key.",
		}
		res.ServerInfo.Name = ServerName
		res.ServerInfo.Title = "LetterRoost（信巢）"
		res.ServerInfo.Version = s.serverVersion
		writeRPCResult(w, req.ID, res)

	case "ping":
		writeRPCResult(w, req.ID, map[string]any{})

	case "tools/list":
		writeRPCResult(w, req.ID, map[string]any{
			"tools": AllToolDefinitions(),
		})

	case "tools/call":
		var params toolsCallParams
		if err := json.Unmarshal(req.Params, &params); err != nil || strings.TrimSpace(params.Name) == "" {
			writeRPCError(w, http.StatusOK, req.ID, ErrCodeInvalidParams, "tools/call requires non-empty tool name")
			return
		}
		res, rpcErr := s.dispatchToolCall(r.Context(), tc, strings.TrimSpace(params.Name), params.Arguments)
		if rpcErr != nil {
			writeRPCError(w, http.StatusOK, req.ID, rpcErr.Code, rpcErr.Message)
			return
		}
		writeRPCResult(w, req.ID, res)

	default:
		writeRPCError(w, http.StatusOK, req.ID, ErrCodeMethodNotFound, fmt.Sprintf("method %q not found", req.Method))
	}
}

func (s *Server) touchPAT(r *http.Request, tok *db.MCPToken) {
	now := s.now().UTC()
	if tok.LastUsedAt == nil || now.Sub(*tok.LastUsedAt) >= time.Minute {
		_ = db.TouchMCPTokenLastUsed(r.Context(), s.store.DB(), tok.ID, now)
	}
}

// AuthenticatePAT verifies either generation of Bearer Scoped PAT in constant time,
// checks active/revoked/expired status, and touches last_used_at on success.
func (s *Server) AuthenticatePAT(r *http.Request) (*TokenContext, bool) {
	tc, ok := s.authenticatePAT(r)
	if !ok {
		return nil, false
	}
	s.touchPAT(r, tc.Token)
	return tc, true
}

// RecordIntegrationAudit records an authenticated integration HTTP read event in mcp_audit_logs.
func (s *Server) RecordIntegrationAudit(ctx context.Context, tc *TokenContext, action, accountID, messageID, argsSummaryJSON, outcome, errCode string) {
	if strings.TrimSpace(argsSummaryJSON) == "" {
		argsSummaryJSON = "{}"
	}
	s.recordAudit(ctx, tc, action, auditMeta{AccountID: accountID, MessageID: messageID}, argsSummaryJSON, outcome, errCode)
}

func (s *Server) authenticatePAT(r *http.Request) (*TokenContext, bool) {
	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authz) < 8 || !strings.EqualFold(authz[:7], "Bearer ") {
		return nil, false
	}
	rawTok := strings.TrimSpace(authz[7:])
	prefix, ok := ExtractPATPrefix(rawTok)
	if !ok {
		return nil, false
	}
	candidates, err := db.ListMCPTokensByPrefix(r.Context(), s.store.DB(), prefix)
	if err != nil || len(candidates) == 0 {
		return nil, false
	}

	wantHash := []byte(HashToken(rawTok))
	var matched *db.MCPToken
	for _, cand := range candidates {
		if cand == nil {
			continue
		}
		candHash := []byte(cand.TokenHash)
		if len(candHash) == len(wantHash) && subtle.ConstantTimeCompare(candHash, wantHash) == 1 {
			matched = cand
		}
	}
	if matched == nil {
		return nil, false
	}
	if !matched.Enabled || matched.RevokedAt != nil {
		return nil, false
	}
	now := s.now().UTC()
	if matched.ExpiresAt != nil && !now.Before(*matched.ExpiresAt) {
		return nil, false
	}
	return newTokenContext(matched), true
}

func rawIDOrNull(id json.RawMessage) json.RawMessage {
	if len(id) == 0 {
		return json.RawMessage("null")
	}
	return id
}

func writeHTTPJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	writeHTTPJSON(w, http.StatusOK, rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
}

func writeRPCError(w http.ResponseWriter, status int, id json.RawMessage, code int, msg string) {
	writeHTTPJSON(w, status, rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &rpcError{
			Code:    code,
			Message: msg,
		},
	})
}
