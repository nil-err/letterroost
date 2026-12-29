package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/netip"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/imapsync"
	"github.com/nil-err/letterroost/internal/mcp"
	"github.com/nil-err/letterroost/internal/mimeparse"
	"github.com/nil-err/letterroost/internal/oauth"
	"github.com/nil-err/letterroost/internal/smtpsend"
	"github.com/nil-err/letterroost/internal/storage"
	"github.com/nil-err/letterroost/internal/webhook"
)

// Config configures the HTTP API & embedded SPA server.
type Config struct {
	AdminUser               string
	AdminPasswordHash       string
	AdminTOTPSecret         string
	PublicBaseURL           string
	TrustedProxies          []netip.Prefix
	StaticFS                fs.FS
	Logger                  *slog.Logger
	Clock                   func() time.Time
	Sender                  *smtpsend.Service
	IMAPDialer              imapsync.Dialer
	SMTPDialer              smtpsend.SMTPDialer
	MaxDraftAttachmentBytes int64
	WebhookWorker           *webhook.Worker
	MCPServer               *mcp.Server
	HTMLCache               *mimeparse.HTMLBodyCache
}

// Server serves LetterRoost's REST API, Streamable HTTP MCP endpoint (/mcp), and embedded React SPA.
type Server struct {
	writes                  sync.RWMutex
	store                   *db.Store
	storage                 *storage.Manager
	cipher                  *crypto.Cipher
	archive                 *archive.Engine
	oauth                   *oauth.Manager
	syncMgr                 *imapsync.Manager
	sender                  *smtpsend.Service
	imapDialer              imapsync.Dialer
	smtpDialer              smtpsend.SMTPDialer
	webhookWorker           *webhook.Worker
	mcpServer               *mcp.Server
	htmlCache               *mimeparse.HTMLBodyCache
	maxDraftAttachmentBytes int64
	factor                  *authenticator
	sessions                *auth.SessionManager
	limiter                 *auth.LoginLimiter
	cfg                     Config
	logger                  *slog.Logger
	now                     func() time.Time
	mux                     *http.ServeMux
	handler                 http.Handler
	mobile                  mobileCodes
}

// NewServer builds the LetterRoost HTTP server with full auth, CSRF, API routes, and embedded SPA.
func NewServer(
	store *db.Store,
	storageMgr *storage.Manager,
	cipher *crypto.Cipher,
	archiveEngine *archive.Engine,
	oauthMgr *oauth.Manager,
	syncMgr *imapsync.Manager,
	sessions *auth.SessionManager,
	limiter *auth.LoginLimiter,
	cfg Config,
) (*Server, error) {
	if store == nil || storageMgr == nil || archiveEngine == nil || sessions == nil {
		return nil, errors.New("store, storage, archive engine, and session manager are required")
	}
	if strings.TrimSpace(cfg.AdminUser) == "" {
		cfg.AdminUser = "admin"
	}
	if limiter == nil {
		limiter = auth.NewLoginLimiter(auth.DefaultMaxLoginFailures, auth.DefaultLoginWindow, cfg.Clock)
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}

	maxAttBytes := cfg.MaxDraftAttachmentBytes
	if maxAttBytes <= 0 {
		maxAttBytes = storage.DefaultMaxDraftAttachmentBytes
	}

	webhookWorker := cfg.WebhookWorker
	if webhookWorker == nil {
		webhookWorker = webhook.NewWorker(store, cipher, webhook.Config{
			Storage:       storageMgr,
			PublicBaseURL: cfg.PublicBaseURL,
			Clock:         clock,
			Logger:        logger,
		})
	}
	htmlCache := cfg.HTMLCache
	if htmlCache == nil && cfg.MCPServer != nil {
		htmlCache = cfg.MCPServer.HTMLCache()
	}
	if htmlCache == nil {
		htmlCache = mimeparse.NewHTMLBodyCache(mimeparse.DefaultHTMLCacheCapacity)
	}

	mcpServer := cfg.MCPServer
	if mcpServer == nil {
		var removalTrig mcp.RemoteRemovalTrigger
		if syncMgr != nil {
			removalTrig = syncMgr
		}
		mcpServer = mcp.NewServer(store, storageMgr, archiveEngine, cfg.Sender, removalTrig, mcp.Config{
			PublicBaseURL: cfg.PublicBaseURL,
			HTMLCache:     htmlCache,
			Logger:        logger,
			Clock:         clock,
		})
	}

	s := &Server{
		store:                   store,
		storage:                 storageMgr,
		cipher:                  cipher,
		archive:                 archiveEngine,
		oauth:                   oauthMgr,
		syncMgr:                 syncMgr,
		sender:                  cfg.Sender,
		imapDialer:              cfg.IMAPDialer,
		smtpDialer:              cfg.SMTPDialer,
		webhookWorker:           webhookWorker,
		mcpServer:               mcpServer,
		htmlCache:               htmlCache,
		maxDraftAttachmentBytes: maxAttBytes,
		sessions:                sessions,
		limiter:                 limiter,
		cfg:                     cfg,
		logger:                  logger,
		now:                     clock,
		mux:                     http.NewServeMux(),
	}
	if err := s.initAuthenticator(); err != nil {
		return nil, err
	}
	s.mux.HandleFunc("GET /api/auth/security", s.securityPage)
	s.mux.HandleFunc("POST /api/auth/security", s.securityPage)
	s.registerRoutes()

	csrf := auth.NewCSRFCheck(cfg.TrustedProxies, cfg.PublicBaseURL)

	// Read-only Scoped PAT integration endpoints (/api/integration/*): mounted outside browser
	// CSRF middleware alongside /mcp; strictly authenticate via Bearer PATs (zero cookies).
	integrationMux := http.NewServeMux()
	integrationMux.HandleFunc("GET /api/integration/messages/{id}", s.handleIntegrationGetMessage)
	integrationMux.HandleFunc("GET /api/integration/messages/{id}/attachments/{attId}", s.handleIntegrationGetAttachment)
	integrationMux.HandleFunc("/api/integration/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "integration endpoint not found")
	})

	root := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w = apiWriter{w, wantsProblem(r)}
		}
		if len(r.Header.Values("Authorization")) > 1 {
			expired(w)
			return
		}
		if strings.HasPrefix(bearer(r), "lr_app_") && (r.URL.Path == "/mcp" || r.URL.Path == "/mcp/" || strings.HasPrefix(r.URL.Path, "/api/integration/")) {
			failure(w, 403, "credential_not_allowed", "credential not allowed")
			return
		}
		if r.URL.Path == "/mcp" || r.URL.Path == "/mcp/" {
			s.mcpServer.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/integration/") {
			integrationMux.ServeHTTP(w, r)
			return
		}
		s.interactive(w, r, csrf)
	})
	s.handler = s.securityHeaders(root)
	return s, nil
}

// Handler returns the root http.Handler.
func (s *Server) Handler() http.Handler {
	return s.handler
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

func (s *Server) registerRoutes() {
	// Unauthenticated health probe (strictly minimal).
	s.mux.HandleFunc("GET /health", s.handleHealth)
	s.mux.HandleFunc("GET /source.tar.gz", func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.StaticFS == nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Disposition", `attachment; filename="letterroost-server.tar.gz"`)
		w.Header().Set("Content-Type", "application/gzip")
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFileFS(w, r, s.cfg.StaticFS, "source.tar.gz")
	})

	// Authentication endpoints.
	s.mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	s.mux.HandleFunc("POST /api/auth/logout", s.handleLogout)
	s.mux.HandleFunc("POST /api/mobile/auth/login", s.handleLogin)
	s.mux.HandleFunc("POST /api/mobile/auth/logout", s.handleLogout)
	for pattern, handler := range map[string]http.HandlerFunc{
		"GET /api/auth/me":                   s.handleMe,
		"POST /api/auth/reauth":              s.handleReauth,
		"GET /api/auth/sessions":             s.handleSessions,
		"DELETE /api/auth/sessions/{id}":     s.handleRevoke,
		"POST /api/auth/sessions/revoke-all": s.handleRevokeAll,
		"POST /api/mobile/auth/refresh":      s.handleRefresh,
		"GET /api/auth/totp":                 s.handleTOTP,
		"POST /api/auth/totp/start":          s.handleTOTP,
		"POST /api/auth/totp/confirm":        s.handleTOTP,
		"POST /api/auth/totp/disable":        s.handleTOTP,
		"POST /api/auth/totp/recovery-codes": s.handleTOTP,
		"POST /api/messages/batch-flags":     s.handleBatchFlags,
	} {
		s.mux.Handle(pattern, s.requireAuth(handler))
	}

	// Mobile auth handoff endpoints (Web + iOS).
	s.mux.HandleFunc("GET /api/mobile/authorize", s.mobileAuthorize)
	s.mux.HandleFunc("POST /api/mobile/exchange", s.mobileExchange)

	// Accounts & OAuth endpoints.
	s.mux.Handle("GET /api/accounts", s.requireAuth(http.HandlerFunc(s.handleListAccounts)))
	s.mux.Handle("POST /api/accounts", s.requireAuth(http.HandlerFunc(s.handleCreateAccount)))
	s.mux.Handle("POST /api/accounts/test", s.requireAuth(http.HandlerFunc(s.handleTestAccount)))
	s.mux.Handle("PUT /api/accounts/{id}", s.requireAuth(http.HandlerFunc(s.handleUpdateAccount)))
	s.mux.Handle("DELETE /api/accounts/{id}", s.requireAuth(http.HandlerFunc(s.handleDeleteAccount)))
	s.mux.Handle("POST /api/accounts/{id}/disable", s.requireAuth(http.HandlerFunc(s.handleDisableAccount)))
	s.mux.Handle("POST /api/accounts/{id}/sync", s.requireAuth(http.HandlerFunc(s.handleTriggerAccountSync)))
	s.mux.Handle("POST /api/accounts/{id}/oauth/start", s.requireAuth(http.HandlerFunc(s.handleOAuthStart)))
	// P1-2: OAuth redirect callback is authorized by the high-entropy single-use PKCE state stored in SQLite,
	// avoiding 401 when initiated from intranet (/mail/) and returned via public HTTPS callback domain.
	s.mux.HandleFunc("GET /api/oauth/{provider}/callback", s.handleOAuthCallback)
	s.mux.Handle("POST /api/accounts/{id}/oauth/manual-callback", s.requireAuth(http.HandlerFunc(s.handleOAuthManualCallback)))

	// Account Identities CRUD (M2).
	s.mux.Handle("GET /api/accounts/{id}/identities", s.requireAuth(http.HandlerFunc(s.handleListAccountIdentities)))
	s.mux.Handle("POST /api/accounts/{id}/identities", s.requireAuth(http.HandlerFunc(s.handleCreateAccountIdentity)))
	s.mux.Handle("PUT /api/accounts/{id}/identities", s.requireAuth(http.HandlerFunc(s.handleUpdateAccountIdentity)))
	s.mux.Handle("DELETE /api/accounts/{id}/identities", s.requireAuth(http.HandlerFunc(s.handleDeleteAccountIdentity)))
	s.mux.Handle("PUT /api/accounts/{id}/identities/{identityId}", s.requireAuth(http.HandlerFunc(s.handleUpdateAccountIdentity)))
	s.mux.Handle("DELETE /api/accounts/{id}/identities/{identityId}", s.requireAuth(http.HandlerFunc(s.handleDeleteAccountIdentity)))

	// Navigation tree.
	s.mux.Handle("GET /api/nav/tree", s.requireAuth(http.HandlerFunc(s.handleNavTree)))

	// Messages & attachments.
	s.mux.Handle("GET /api/messages", s.requireAuth(http.HandlerFunc(s.handleListMessages)))
	s.mux.Handle("POST /api/messages/batch-archive", s.requireAuth(http.HandlerFunc(s.handleBatchArchive)))
	s.mux.Handle("GET /api/messages/{id}", s.requireAuth(http.HandlerFunc(s.handleGetMessage)))
	s.mux.Handle("GET /api/messages/{id}/raw", s.requireAuth(http.HandlerFunc(s.handleGetMessageRaw)))
	s.mux.Handle("GET /api/messages/{id}/attachments/{attId}", s.requireAuth(http.HandlerFunc(s.handleGetAttachment)))
	s.mux.Handle("GET /api/messages/{id}/compose-context", s.requireAuth(http.HandlerFunc(s.handleComposeContext)))
	s.mux.Handle("POST /api/messages/{id}/reply-context", s.requireAuth(http.HandlerFunc(s.handleComposeContext)))
	s.mux.Handle("POST /api/messages/{id}/archive", s.requireAuth(http.HandlerFunc(s.handleArchiveMessage)))
	s.mux.Handle("POST /api/messages/{id}/flags", s.requireAuth(http.HandlerFunc(s.handleUpdateMessageFlags)))

	// Drafts, draft attachments & outbound send (M2).
	s.mux.Handle("GET /api/drafts", s.requireAuth(http.HandlerFunc(s.handleListDrafts)))
	s.mux.Handle("POST /api/drafts", s.requireAuth(http.HandlerFunc(s.handleCreateDraft)))
	s.mux.Handle("GET /api/drafts/{id}", s.requireAuth(http.HandlerFunc(s.handleGetDraft)))
	s.mux.Handle("PUT /api/drafts/{id}", s.requireAuth(http.HandlerFunc(s.handleUpdateDraft)))
	s.mux.Handle("DELETE /api/drafts/{id}", s.requireAuth(http.HandlerFunc(s.handleDeleteDraft)))
	s.mux.Handle("POST /api/drafts/{id}/attachments", s.requireAuth(http.HandlerFunc(s.handleUploadDraftAttachment)))
	s.mux.Handle("DELETE /api/drafts/{id}/attachments/{attId}", s.requireAuth(http.HandlerFunc(s.handleDeleteDraftAttachment)))
	s.mux.Handle("POST /api/drafts/{id}/approve-mcp-send", s.requireAuth(http.HandlerFunc(s.handleApproveDraftMCPSend)))
	s.mux.Handle("POST /api/drafts/{id}/send", s.requireAuth(http.HandlerFunc(s.handleSendDraft)))
	s.mux.Handle("POST /api/send", s.requireAuth(http.HandlerFunc(s.handleSendDirect)))

	// Webhooks & Outbox Deliveries (M3).
	s.mux.Handle("GET /api/webhooks", s.requireAuth(http.HandlerFunc(s.handleListWebhooks)))
	s.mux.Handle("POST /api/webhooks", s.requireAuth(http.HandlerFunc(s.handleCreateWebhook)))
	s.mux.Handle("PUT /api/webhooks/{id}", s.requireAuth(http.HandlerFunc(s.handleUpdateWebhook)))
	s.mux.Handle("DELETE /api/webhooks/{id}", s.requireAuth(http.HandlerFunc(s.handleDeleteWebhook)))
	s.mux.Handle("POST /api/webhooks/{id}/test", s.requireAuth(http.HandlerFunc(s.handleTestWebhook)))
	s.mux.Handle("POST /api/webhooks/{id}/replay-history", s.requireAuth(http.HandlerFunc(s.handleReplayWebhookHistory)))
	s.mux.Handle("GET /api/webhooks/deliveries", s.requireAuth(http.HandlerFunc(s.handleListWebhookDeliveries)))
	s.mux.Handle("POST /api/webhooks/deliveries/{id}/replay", s.requireAuth(http.HandlerFunc(s.handleReplayWebhookDelivery)))

	// MCP Scoped PATs & Audit Logs (M3).
	s.mux.Handle("GET /api/mcp/tokens", s.requireAuth(http.HandlerFunc(s.handleListMCPTokens)))
	s.mux.Handle("POST /api/mcp/tokens", s.requireAuth(http.HandlerFunc(s.handleCreateMCPToken)))
	s.mux.Handle("DELETE /api/mcp/tokens/{id}", s.requireAuth(http.HandlerFunc(s.handleDeleteMCPToken)))
	s.mux.Handle("GET /api/mcp/audit-logs", s.requireAuth(http.HandlerFunc(s.handleListMCPAuditLogs)))

	// Processing folders & message-folder links.
	s.mux.Handle("POST /api/folders", s.requireAuth(http.HandlerFunc(s.handleCreateFolder)))
	s.mux.Handle("PATCH /api/folders/{id}", s.requireAuth(http.HandlerFunc(s.handleRenameFolder)))
	s.mux.Handle("DELETE /api/folders/{id}", s.requireAuth(http.HandlerFunc(s.handleDeleteFolder)))
	s.mux.Handle("POST /api/messages/{id}/folders", s.requireAuth(http.HandlerFunc(s.handleCopyMessageToFolder)))
	s.mux.Handle("DELETE /api/messages/{id}/folders/{folderId}", s.requireAuth(http.HandlerFunc(s.handleRemoveMessageFromFolder)))

	// Triage rules.
	s.mux.Handle("GET /api/rules", s.requireAuth(http.HandlerFunc(s.handleListRules)))
	s.mux.Handle("POST /api/rules", s.requireAuth(http.HandlerFunc(s.handleCreateRule)))
	s.mux.Handle("POST /api/rules/dry-run", s.requireAuth(http.HandlerFunc(s.handleDryRunRule)))
	s.mux.Handle("POST /api/rules/{id}/dry-run", s.requireAuth(http.HandlerFunc(s.handleDryRunRule)))
	s.mux.Handle("POST /api/rules/{id}/replay", s.requireAuth(http.HandlerFunc(s.handleReplayRule)))
	s.mux.Handle("PUT /api/rules/{id}", s.requireAuth(http.HandlerFunc(s.handleUpdateRule)))
	s.mux.Handle("DELETE /api/rules/{id}", s.requireAuth(http.HandlerFunc(s.handleDeleteRule)))

	// API 404 catch-all so unmatched /api/* never returns SPA HTML.
	s.mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "api endpoint not found")
	})

	// Embedded SPA static files.
	s.mux.HandleFunc("/", s.handleSPA)
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		w.Header().Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleSPA(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.cfg.StaticFS == nil {
		s.servePlaceholderUI(w)
		return
	}

	reqPath := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if reqPath == "" || reqPath == "." {
		reqPath = "index.html"
	}

	// Reject dotfile requests like .gitkeep.
	if strings.HasPrefix(path.Base(reqPath), ".") {
		http.NotFound(w, r)
		return
	}

	if f, err := s.cfg.StaticFS.Open(reqPath); err == nil {
		stat, serr := f.Stat()
		_ = f.Close()
		if serr == nil && !stat.IsDir() {
			if strings.HasPrefix(reqPath, "assets/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			} else if reqPath == "index.html" {
				w.Header().Set("Cache-Control", "no-cache")
			}
			http.ServeFileFS(w, r, s.cfg.StaticFS, reqPath)
			return
		}
	}

	// Fallback to index.html for SPA routes when built.
	if f, err := s.cfg.StaticFS.Open("index.html"); err == nil {
		_ = f.Close()
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFileFS(w, r, s.cfg.StaticFS, "index.html")
		return
	}
	s.servePlaceholderUI(w)
}

func (s *Server) servePlaceholderUI(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><title>LetterRoost</title></head><body style="font-family:system-ui,sans-serif;padding:2rem;"><h1>LetterRoost API Running</h1><p>Web UI assets are not built yet. Run <code>cd web &amp;&amp; npm run build</code> and rebuild the Go binary.</p></body></html>`))
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if body, ok := payload.(map[string]any); ok && status >= 400 {
		errorBody(w, status, body)
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func decodeJSONBody(r *http.Request, dst any) error {
	if r.Body == nil {
		return errors.New("empty request body")
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20)) // 1 MiB max JSON body
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	return nil
}

func (s *Server) effectiveRequestOrigin(r *http.Request) string {
	scheme := "http"
	if auth.IsHTTPSRequestFrom(r, s.cfg.TrustedProxies...) {
		scheme = "https"
	}
	host := auth.TrustedForwardedHost(r, s.cfg.TrustedProxies...)
	if host == "" {
		host = r.Host
	}
	if host == "" {
		return ""
	}
	return scheme + "://" + host
}
