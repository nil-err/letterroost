package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/imapsync"
	"github.com/nil-err/letterroost/internal/oauth"
	"github.com/nil-err/letterroost/internal/smtpsend"
)

// accountDTO strictly redacts all credentials, passwords, refresh tokens, and access tokens.
type accountDTO struct {
	ID                 string        `json:"id"`
	Name               string        `json:"name"`
	Email              string        `json:"email"`
	ProviderType       string        `json:"provider_type"`
	IMAPHost           string        `json:"imap_host"`
	IMAPPort           int           `json:"imap_port"`
	SMTPHost           string        `json:"smtp_host"`
	SMTPPort           int           `json:"smtp_port"`
	AuthType           string        `json:"auth_type"`
	Sensitivity        string        `json:"sensitivity"`
	ArchiveTrigger     string        `json:"archive_trigger"`
	RemoteRemoveMode   string        `json:"remote_remove_mode"`
	AllowCustomFrom    bool          `json:"allow_custom_from"`
	AllowedFromDomains []string      `json:"allowed_from_domains"`
	AppendSentIMAP     bool          `json:"append_sent_imap"`
	Identities         []identityDTO `json:"identities"`
	HasCredentials     bool          `json:"has_credentials"`
	OAuthConnected     bool          `json:"oauth_connected"`
	OAuthProvider      string        `json:"oauth_provider,omitempty"`
	OAuthExpiry        *time.Time    `json:"oauth_expiry,omitempty"`
	MessageCount       int           `json:"message_count"`
	SyncStatus         string        `json:"sync_status"`
	LastSyncAt         *time.Time    `json:"last_sync_at,omitempty"`
	LastError          string        `json:"last_error"`
	CreatedAt          time.Time     `json:"created_at"`
	UpdatedAt          time.Time     `json:"updated_at"`
}

func (s *Server) toAccountDTO(a *db.Account, messageCount int, identities ...*db.AccountIdentity) accountDTO {
	domains := smtpsend.ParseAllowedDomainsJSON(a.AllowedFromDomainsJSON)
	if domains == nil {
		domains = []string{}
	}
	idnDTOs := make([]identityDTO, 0, len(identities))
	for _, idn := range identities {
		if idn != nil {
			idnDTOs = append(idnDTOs, toIdentityDTO(idn))
		}
	}

	dto := accountDTO{
		ID:                 a.ID,
		Name:               a.Name,
		Email:              a.Email,
		ProviderType:       a.ProviderType,
		IMAPHost:           a.IMAPHost,
		IMAPPort:           a.IMAPPort,
		SMTPHost:           a.SMTPHost,
		SMTPPort:           a.SMTPPort,
		AuthType:           a.AuthType,
		Sensitivity:        a.Sensitivity,
		ArchiveTrigger:     a.ArchiveTrigger,
		RemoteRemoveMode:   a.RemoteRemoveMode,
		AllowCustomFrom:    a.AllowCustomFrom,
		AllowedFromDomains: domains,
		AppendSentIMAP:     a.AppendSentIMAP,
		Identities:         idnDTOs,
		HasCredentials:     strings.TrimSpace(a.EncryptedCredentials) != "",
		MessageCount:       messageCount,
		SyncStatus:         a.SyncStatus,
		LastSyncAt:         a.LastSyncAt,
		LastError:          a.LastError,
		CreatedAt:          a.CreatedAt,
		UpdatedAt:          a.UpdatedAt,
	}

	if dto.HasCredentials && s.cipher != nil {
		if creds, err := s.cipher.DecryptCredentials(a.EncryptedCredentials); err == nil {
			if creds.HasOAuthToken() {
				dto.OAuthConnected = true
				dto.OAuthProvider = creds.Provider
				if !creds.Expiry.IsZero() {
					exp := creds.Expiry.UTC()
					dto.OAuthExpiry = &exp
				}
			}
		}
	}
	return dto
}

type accountUpsertRequest struct {
	Name               string   `json:"name"`
	Email              string   `json:"email"`
	ProviderType       string   `json:"provider_type"`
	IMAPHost           string   `json:"imap_host"`
	IMAPPort           int      `json:"imap_port"`
	SMTPHost           string   `json:"smtp_host"`
	SMTPPort           int      `json:"smtp_port"`
	AuthType           string   `json:"auth_type"`
	Username           string   `json:"username"`
	Password           string   `json:"password"`
	Sensitivity        string   `json:"sensitivity"`
	ArchiveTrigger     string   `json:"archive_trigger"`
	RemoteRemoveMode   string   `json:"remote_remove_mode"`
	AllowCustomFrom    *bool    `json:"allow_custom_from"`
	AllowedFromDomains []string `json:"allowed_from_domains"`
	AppendSentIMAP     *bool    `json:"append_sent_imap"`
}

func validateAccountName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		return errors.New("account name is required")
	}
	if strings.ContainsAny(name, `/\`) || strings.ContainsRune(name, 0) {
		return errors.New("account name must not contain path separators")
	}
	return nil
}

func applyProviderDefaults(acc *db.Account) {
	switch strings.ToLower(strings.TrimSpace(acc.ProviderType)) {
	case "google", "gmail":
		acc.ProviderType = "google"
		if acc.IMAPHost == "" {
			acc.IMAPHost = "imap.gmail.com"
		}
		if acc.IMAPPort == 0 {
			acc.IMAPPort = 993
		}
		if acc.SMTPHost == "" {
			acc.SMTPHost = "smtp.gmail.com"
		}
		if acc.SMTPPort == 0 {
			acc.SMTPPort = 465
		}
		if acc.AuthType == "" {
			acc.AuthType = "oauth2"
		}
		if acc.RemoteRemoveMode == "" {
			acc.RemoteRemoveMode = db.RemoteRemoveModeRemoveInboxLabel
		}
	case "microsoft", "outlook":
		acc.ProviderType = "microsoft"
		if acc.IMAPHost == "" {
			acc.IMAPHost = "outlook.office365.com"
		}
		if acc.IMAPPort == 0 {
			acc.IMAPPort = 993
		}
		if acc.SMTPHost == "" {
			acc.SMTPHost = "smtp-mail.outlook.com"
		}
		if acc.SMTPPort == 0 {
			acc.SMTPPort = 587
		}
		if acc.AuthType == "" {
			acc.AuthType = "oauth2"
		}
		if acc.RemoteRemoveMode == "" {
			acc.RemoteRemoveMode = db.RemoteRemoveModeExpunge
		}
	case "qqmail":
		if acc.IMAPHost == "" {
			acc.IMAPHost = "imap.qq.com"
		}
		if acc.IMAPPort == 0 {
			acc.IMAPPort = 993
		}
		if acc.SMTPHost == "" {
			acc.SMTPHost = "smtp.qq.com"
		}
		if acc.SMTPPort == 0 {
			acc.SMTPPort = 465
		}
	case "163", "netease163":
		acc.ProviderType = "163"
		if acc.IMAPHost == "" {
			acc.IMAPHost = "imap.163.com"
		}
		if acc.IMAPPort == 0 {
			acc.IMAPPort = 993
		}
		if acc.SMTPHost == "" {
			acc.SMTPHost = "smtp.163.com"
		}
		if acc.SMTPPort == 0 {
			acc.SMTPPort = 465
		}
	case "126", "netease126":
		acc.ProviderType = "126"
		if acc.IMAPHost == "" {
			acc.IMAPHost = "imap.126.com"
		}
		if acc.IMAPPort == 0 {
			acc.IMAPPort = 993
		}
		if acc.SMTPHost == "" {
			acc.SMTPHost = "smtp.126.com"
		}
		if acc.SMTPPort == 0 {
			acc.SMTPPort = 465
		}
	case "icloud":
		acc.ProviderType = "icloud"
		if acc.IMAPHost == "" {
			acc.IMAPHost = "imap.mail.me.com"
		}
		if acc.IMAPPort == 0 {
			acc.IMAPPort = 993
		}
		if acc.SMTPHost == "" {
			acc.SMTPHost = "smtp.mail.me.com"
		}
		if acc.SMTPPort == 0 {
			acc.SMTPPort = 587
		}
	case "fastmail":
		acc.ProviderType = "fastmail"
		if acc.IMAPHost == "" {
			acc.IMAPHost = "imap.fastmail.com"
		}
		if acc.IMAPPort == 0 {
			acc.IMAPPort = 993
		}
		if acc.SMTPHost == "" {
			acc.SMTPHost = "smtp.fastmail.com"
		}
		if acc.SMTPPort == 0 {
			acc.SMTPPort = 465
		}
	case "purelymail":
		if acc.IMAPHost == "" {
			acc.IMAPHost = "imap.purelymail.com"
		}
		if acc.IMAPPort == 0 {
			acc.IMAPPort = 993
		}
		if acc.SMTPHost == "" {
			acc.SMTPHost = "smtp.purelymail.com"
		}
		if acc.SMTPPort == 0 {
			acc.SMTPPort = 465
		}
	default:
		// Unknown and legacy providers must not silently default to personal.
		if acc.Sensitivity == "" {
			acc.Sensitivity = db.SensitivityWork
		}
	}
}

func validateAccountEnums(acc *db.Account) error {
	if acc.Sensitivity == "" {
		acc.Sensitivity = db.SensitivityPersonal
	}
	if acc.Sensitivity != db.SensitivityPersonal && acc.Sensitivity != db.SensitivityWork {
		return fmt.Errorf("invalid sensitivity %q", acc.Sensitivity)
	}
	if acc.ArchiveTrigger == "" {
		acc.ArchiveTrigger = db.ArchiveTriggerManual
	}
	if acc.ArchiveTrigger != db.ArchiveTriggerManual && acc.ArchiveTrigger != db.ArchiveTriggerAuto {
		return fmt.Errorf("invalid archive_trigger %q", acc.ArchiveTrigger)
	}
	if acc.RemoteRemoveMode == "" {
		acc.RemoteRemoveMode = db.RemoteRemoveModeExpunge
	}
	switch acc.RemoteRemoveMode {
	case db.RemoteRemoveModeRemoveInboxLabel, db.RemoteRemoveModeExpunge, db.RemoteRemoveModeMoveTrash:
	default:
		return fmt.Errorf("invalid remote_remove_mode %q", acc.RemoteRemoveMode)
	}
	if acc.AuthType == "" {
		acc.AuthType = "password"
	}
	if acc.AuthType != "password" && acc.AuthType != "oauth2" {
		return fmt.Errorf("invalid auth_type %q", acc.AuthType)
	}
	return nil
}

type oauthProviderReadinessDTO struct {
	Configured  bool   `json:"configured"`
	RedirectURI string `json:"redirect_uri"`
}

func (s *Server) oauthProvidersReadiness(r *http.Request) map[string]oauthProviderReadinessDTO {
	base := ""
	if s.oauth != nil {
		base = s.oauth.PublicBaseURL()
	}
	if base == "" {
		base = strings.TrimRight(s.effectiveRequestOrigin(r), "/")
	}
	build := func(provider string) oauthProviderReadinessDTO {
		configured := s.oauth != nil && s.oauth.ProviderConfigured(provider)
		redirectURI := ""
		if s.oauth != nil {
			if uri, err := s.oauth.DefaultRedirectURI(provider, base); err == nil {
				redirectURI = uri
			}
		} else if base != "" {
			redirectURI = fmt.Sprintf("%s/api/oauth/%s/callback", base, provider)
		}
		return oauthProviderReadinessDTO{
			Configured:  configured,
			RedirectURI: redirectURI,
		}
	}
	return map[string]oauthProviderReadinessDTO{
		oauth.ProviderGoogle:    build(oauth.ProviderGoogle),
		oauth.ProviderMicrosoft: build(oauth.ProviderMicrosoft),
	}
}

func (s *Server) handleListAccounts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	accounts, err := db.ListAccounts(ctx, s.store.DB())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list accounts")
		return
	}
	counts, _ := db.ListAccountCounts(ctx, s.store.DB())
	idnsByAcc, _ := db.ListAllIdentitiesByAccounts(ctx, s.store.DB())
	out := make([]accountDTO, 0, len(accounts))
	for _, a := range accounts {
		cnt := 0
		if c, ok := counts[a.ID]; ok {
			cnt = c.TotalCount
		}
		out = append(out, s.toAccountDTO(a, cnt, idnsByAcc[a.ID]...))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"accounts":        out,
		"oauth_providers": s.oauthProvidersReadiness(r),
	})
}

type accountTestRequest struct {
	AccountID    string `json:"account_id"`
	Email        string `json:"email"`
	ProviderType string `json:"provider_type"`
	IMAPHost     string `json:"imap_host"`
	IMAPPort     int    `json:"imap_port"`
	SMTPHost     string `json:"smtp_host"`
	SMTPPort     int    `json:"smtp_port"`
	AuthType     string `json:"auth_type"`
	Username     string `json:"username"`
	Password     string `json:"password"`
	TestSMTP     *bool  `json:"test_smtp"`
}

type accountTestIMAPResult struct {
	OK        bool   `json:"ok"`
	LatencyMS int64  `json:"latency_ms"`
	Messages  uint32 `json:"messages,omitempty"`
	Error     string `json:"error,omitempty"`
}

type accountTestSMTPResult struct {
	Tested    bool   `json:"tested"`
	OK        bool   `json:"ok"`
	LatencyMS int64  `json:"latency_ms,omitempty"`
	Error     string `json:"error,omitempty"`
}

func classifyConnTestError(stage string, err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "连接超时，请检查服务器地址、端口与网络连通性"
	}
	if errors.Is(err, context.Canceled) {
		return "连接测试已取消"
	}
	low := strings.ToLower(err.Error())
	switch {
	case stage == "oauth":
		return "OAuth 授权令牌无效或已过期，请重新授权"
	case strings.Contains(low, "unsafe login"):
		return "邮箱服务商拒绝登录（Unsafe Login），请确认已开启客户端 IMAP/SMTP 授权"
	case strings.Contains(low, "auth") || strings.Contains(low, "login") || strings.Contains(low, "credential") ||
		strings.Contains(low, "password") || strings.Contains(low, "535") || strings.Contains(low, "534"):
		return "账号认证失败，请检查用户名、密码或应用授权码"
	case strings.Contains(low, "tls") || strings.Contains(low, "x509") || strings.Contains(low, "certificate"):
		return "TLS 安全握手失败，请核对服务器域名与端口"
	case strings.Contains(low, "timeout") || strings.Contains(low, "deadline"):
		return "连接超时，请检查服务器地址、端口与网络连通性"
	case strings.Contains(low, "no such host") || strings.Contains(low, "connection refused") ||
		strings.Contains(low, "network is unreachable") || strings.Contains(low, "dial"):
		return "无法连接到邮件服务器，请检查主机名与端口"
	case strings.Contains(low, "eof") || strings.Contains(low, "closed") || strings.Contains(low, "reset by peer"):
		return "服务器主动中断了连接，请核对端口与加密方式"
	case stage == "select_inbox":
		return "登录成功，但打开 INBOX 失败，请检查邮箱 IMAP 权限设置"
	default:
		return "连接测试失败，请核对邮箱服务器与凭据配置"
	}
}

// handleTestAccount performs a bounded live IMAP login + SELECT INBOX check (and optional SMTP login check)
// without persisting any changes. Supports either fresh form values or an existing saved account_id.
// Saved credentials/OAuth tokens are strictly bound to the saved account's persisted endpoints: overriding
// host, port, provider, email, or auth_type while attempting to reuse saved credentials is rejected (400).
func (s *Server) handleTestAccount(w http.ResponseWriter, r *http.Request) {
	var req accountTestRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}

	reqEmail := strings.TrimSpace(req.Email)
	reqProvider := strings.TrimSpace(req.ProviderType)
	reqIMAPHost := strings.TrimSpace(req.IMAPHost)
	reqSMTPHost := strings.TrimSpace(req.SMTPHost)
	reqAuthType := strings.TrimSpace(req.AuthType)
	reqUsername := strings.TrimSpace(req.Username)

	acc := &db.Account{
		Name:         "test-connection",
		Email:        reqEmail,
		ProviderType: reqProvider,
		IMAPHost:     reqIMAPHost,
		IMAPPort:     req.IMAPPort,
		SMTPHost:     reqSMTPHost,
		SMTPPort:     req.SMTPPort,
		AuthType:     reqAuthType,
	}

	var savedAcc *db.Account
	reusingSavedCreds := false
	if id := strings.TrimSpace(req.AccountID); id != "" {
		existing, err := db.GetAccountByID(r.Context(), s.store.DB(), id)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				writeError(w, http.StatusNotFound, "account not found")
				return
			}
			writeError(w, http.StatusInternalServerError, "failed to load account")
			return
		}
		savedAcc = existing

		effectiveAuth := reqAuthType
		if effectiveAuth == "" {
			effectiveAuth = existing.AuthType
		}
		if effectiveAuth == "" {
			effectiveAuth = "password"
		}
		reusingSavedCreds = strings.EqualFold(effectiveAuth, "oauth2") || (req.Password == "" && existing.EncryptedCredentials != "")

		savedIMAPPort := existing.IMAPPort
		if savedIMAPPort <= 0 {
			savedIMAPPort = 993
		}
		savedSMTPPort := existing.SMTPPort
		if savedSMTPPort <= 0 && strings.TrimSpace(existing.SMTPHost) != "" {
			savedSMTPPort = 465
		}
		savedAuthType := strings.TrimSpace(existing.AuthType)
		if savedAuthType == "" {
			savedAuthType = "password"
		}
		endpointOrIdentityOverridden :=
			(reqIMAPHost != "" && !strings.EqualFold(reqIMAPHost, existing.IMAPHost)) ||
				(req.IMAPPort > 0 && req.IMAPPort != savedIMAPPort) ||
				(reqSMTPHost != "" && !strings.EqualFold(reqSMTPHost, existing.SMTPHost)) ||
				(strings.TrimSpace(existing.SMTPHost) != "" && req.SMTPPort > 0 && req.SMTPPort != savedSMTPPort) ||
				(reqProvider != "" && !strings.EqualFold(reqProvider, existing.ProviderType)) ||
				(reqAuthType != "" && !strings.EqualFold(reqAuthType, savedAuthType)) ||
				(reqEmail != "" && !strings.EqualFold(reqEmail, existing.Email))

		if reusingSavedCreds && endpointOrIdentityOverridden {
			writeError(w, http.StatusBadRequest, "cannot reuse saved credentials when overriding host, port, provider, email, or auth_type; provide explicit new credentials")
			return
		}

		acc.ID = existing.ID
		acc.Name = existing.Name
		if reusingSavedCreds {
			// Strictly bind to the persisted account endpoint configuration.
			acc.Email = existing.Email
			acc.ProviderType = existing.ProviderType
			acc.IMAPHost = existing.IMAPHost
			acc.IMAPPort = existing.IMAPPort
			acc.SMTPHost = existing.SMTPHost
			acc.SMTPPort = existing.SMTPPort
			acc.AuthType = existing.AuthType
		} else {
			if acc.Email == "" {
				acc.Email = existing.Email
			}
			if acc.ProviderType == "" {
				acc.ProviderType = existing.ProviderType
			}
			if acc.IMAPHost == "" {
				acc.IMAPHost = existing.IMAPHost
			}
			if acc.IMAPPort == 0 {
				acc.IMAPPort = existing.IMAPPort
			}
			if acc.SMTPHost == "" {
				acc.SMTPHost = existing.SMTPHost
			}
			if acc.SMTPPort == 0 {
				acc.SMTPPort = existing.SMTPPort
			}
			if acc.AuthType == "" {
				acc.AuthType = existing.AuthType
			}
		}
	}

	applyProviderDefaults(acc)
	if acc.IMAPPort <= 0 {
		acc.IMAPPort = 993
	}
	if acc.AuthType == "" {
		acc.AuthType = "password"
	}
	if strings.TrimSpace(acc.IMAPHost) == "" {
		writeError(w, http.StatusBadRequest, "imap_host is required")
		return
	}

	testCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	var (
		imapCreds imapsync.AuthCredentials
		smtpCreds smtpsend.SMTPAuth
	)

	if strings.EqualFold(acc.AuthType, "oauth2") {
		if savedAcc == nil {
			writeError(w, http.StatusBadRequest, "OAuth2 accounts must be saved and authorized before testing connection")
			return
		}
		if s.oauth == nil {
			writeError(w, http.StatusServiceUnavailable, "oauth manager is not configured")
			return
		}
		tok, user, err := s.oauth.EnsureAccessToken(testCtx, savedAcc.ID)
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": false,
				"imap": accountTestIMAPResult{
					OK:    false,
					Error: classifyConnTestError("oauth", err),
				},
				"smtp": accountTestSMTPResult{Tested: false},
			})
			return
		}
		if user == "" {
			user = acc.Email
		}
		imapCreds = imapsync.AuthCredentials{AuthType: "oauth2", Username: user, AccessToken: tok}
		smtpCreds = smtpsend.SMTPAuth{AuthType: "oauth2", Username: user, AccessToken: tok}
	} else {
		username := reqUsername
		password := req.Password
		if password == "" && savedAcc != nil && savedAcc.EncryptedCredentials != "" && s.cipher != nil {
			dec, err := s.cipher.DecryptCredentials(savedAcc.EncryptedCredentials)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "failed to read saved credentials")
				return
			}
			storedUser := strings.TrimSpace(dec.Username)
			if storedUser == "" {
				storedUser = strings.TrimSpace(savedAcc.Email)
			}
			if username != "" && !strings.EqualFold(username, storedUser) {
				writeError(w, http.StatusBadRequest, "cannot reuse saved credentials with a different username")
				return
			}
			username = storedUser
			password = dec.Password
		}
		if username == "" {
			username = acc.Email
		}
		if username == "" || password == "" {
			writeError(w, http.StatusBadRequest, "username/email and password are required to test connection")
			return
		}
		imapCreds = imapsync.AuthCredentials{AuthType: "password", Username: username, Password: password}
		smtpCreds = smtpsend.SMTPAuth{AuthType: "password", Username: username, Password: password}
	}

	imapDialer := s.imapDialer
	if imapDialer == nil {
		d := imapsync.NewGoIMAPDialer()
		d.DialTimeout = 10 * time.Second
		d.CommandTimeout = 10 * time.Second
		imapDialer = d
	}

	imapStart := time.Now()
	var imapRes accountTestIMAPResult
	sess, err := imapDialer.Dial(testCtx, acc, imapCreds)
	if err != nil {
		imapRes = accountTestIMAPResult{
			OK:        false,
			LatencyMS: time.Since(imapStart).Milliseconds(),
			Error:     classifyConnTestError("imap_dial", err),
		}
	} else {
		st, serr := sess.Select(testCtx, "INBOX", true)
		_ = sess.Close()
		if serr != nil {
			imapRes = accountTestIMAPResult{
				OK:        false,
				LatencyMS: time.Since(imapStart).Milliseconds(),
				Error:     classifyConnTestError("select_inbox", serr),
			}
		} else {
			var num uint32
			if st != nil {
				num = st.NumMessages
			}
			imapRes = accountTestIMAPResult{
				OK:        true,
				LatencyMS: time.Since(imapStart).Milliseconds(),
				Messages:  num,
			}
		}
	}

	shouldTestSMTP := strings.TrimSpace(acc.SMTPHost) != "" && (req.TestSMTP == nil || *req.TestSMTP)
	smtpRes := accountTestSMTPResult{Tested: shouldTestSMTP}
	if shouldTestSMTP {
		smtpDialer := s.smtpDialer
		if smtpDialer == nil {
			d := smtpsend.NewGoSMTPDialer()
			d.DialTimeout = 10 * time.Second
			d.CommandTimeout = 10 * time.Second
			smtpDialer = d
		}
		smtpStart := time.Now()
		cli, serr := smtpDialer.Dial(testCtx, acc, smtpCreds)
		if serr != nil {
			smtpRes.OK = false
			smtpRes.LatencyMS = time.Since(smtpStart).Milliseconds()
			smtpRes.Error = classifyConnTestError("smtp_dial", serr)
		} else {
			_ = cli.Close()
			smtpRes.OK = true
			smtpRes.LatencyMS = time.Since(smtpStart).Milliseconds()
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   imapRes.OK && (!smtpRes.Tested || smtpRes.OK),
		"imap": imapRes,
		"smtp": smtpRes,
	})
}

func (s *Server) handleCreateAccount(w http.ResponseWriter, r *http.Request) {
	var req accountUpsertRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if err := validateAccountName(req.Name); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	acc := &db.Account{
		Name:             strings.TrimSpace(req.Name),
		Email:            strings.TrimSpace(req.Email),
		ProviderType:     strings.TrimSpace(req.ProviderType),
		IMAPHost:         strings.TrimSpace(req.IMAPHost),
		IMAPPort:         req.IMAPPort,
		SMTPHost:         strings.TrimSpace(req.SMTPHost),
		SMTPPort:         req.SMTPPort,
		AuthType:         strings.TrimSpace(req.AuthType),
		Sensitivity:      strings.TrimSpace(req.Sensitivity),
		ArchiveTrigger:   strings.TrimSpace(req.ArchiveTrigger),
		RemoteRemoveMode: strings.TrimSpace(req.RemoteRemoveMode),
		RemoteBindingGen: 1,
	}
	if req.AllowCustomFrom != nil {
		acc.AllowCustomFrom = *req.AllowCustomFrom
	}
	if req.AppendSentIMAP != nil {
		acc.AppendSentIMAP = *req.AppendSentIMAP
	}
	if len(req.AllowedFromDomains) > 0 {
		normDomains, err := smtpsend.NormalizeAllowedDomains(req.AllowedFromDomains)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		raw, _ := json.Marshal(normDomains)
		acc.AllowedFromDomainsJSON = string(raw)
	}
	applyProviderDefaults(acc)
	if err := validateAccountEnums(acc); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if req.Password != "" {
		if s.cipher == nil {
			writeError(w, http.StatusInternalServerError, "credential cipher not configured")
			return
		}
		username := strings.TrimSpace(req.Username)
		if username == "" {
			username = acc.Email
		}
		enc, err := s.cipher.EncryptCredentials(&crypto.AccountCredentials{
			Username: username,
			Password: req.Password,
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to encrypt credentials")
			return
		}
		acc.EncryptedCredentials = enc
	}

	if err := db.CreateAccount(r.Context(), s.store.DB(), acc); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			writeError(w, http.StatusConflict, "account with this name already exists")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to create account")
		return
	}
	if s.syncMgr != nil {
		s.syncMgr.RestartAccount(acc.ID)
	}
	writeJSON(w, http.StatusCreated, map[string]any{"account": s.toAccountDTO(acc, 0)})
}

var (
	errAccountIdentityLocked = errors.New("account identity locked by archived messages")
	errAccountHasMessages    = errors.New("account has archived messages")
)

func (s *Server) handleUpdateAccount(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")

	var req accountUpsertRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}

	var updatedAcc *db.Account
	var msgCount int
	var validationErr error

	err := s.store.WithTx(ctx, func(tx *sql.Tx) error {
		existing, err := db.GetAccountByID(ctx, tx, id)
		if err != nil {
			return err
		}
		msgCount, err = db.CountMessagesByAccount(ctx, tx, id)
		if err != nil {
			return err
		}

		newEmail := strings.TrimSpace(req.Email)
		newIMAPHost := strings.TrimSpace(req.IMAPHost)
		newSMTPHost := strings.TrimSpace(req.SMTPHost)
		newProvider := strings.TrimSpace(req.ProviderType)
		newAuthType := strings.TrimSpace(req.AuthType)

		identityChanged := (newEmail != "" && !strings.EqualFold(newEmail, existing.Email)) ||
			(newIMAPHost != "" && !strings.EqualFold(newIMAPHost, existing.IMAPHost)) ||
			(req.IMAPPort > 0 && req.IMAPPort != existing.IMAPPort) ||
			(newProvider != "" && !strings.EqualFold(newProvider, existing.ProviderType)) ||
			(newAuthType != "" && newAuthType != existing.AuthType)
		smtpEndpointChanged := (newSMTPHost != "" && !strings.EqualFold(newSMTPHost, existing.SMTPHost)) ||
			(req.SMTPPort > 0 && req.SMTPPort != existing.SMTPPort)

		username := strings.TrimSpace(req.Username)
		if req.Password != "" {
			if s.cipher == nil {
				return errors.New("credential cipher not configured")
			}
			currentUsername := strings.TrimSpace(existing.Email)
			if existing.EncryptedCredentials != "" {
				creds, err := s.cipher.DecryptCredentials(existing.EncryptedCredentials)
				if err != nil {
					return fmt.Errorf("read current login identity: %w", err)
				}
				if stored := strings.TrimSpace(creds.Username); stored != "" {
					currentUsername = stored
				}
			} else if msgCount > 0 && existing.SyncStatus == "disabled" {
				// Disabling used to clear the credentials, including the login name.
				// With no stored binding, there is no way to verify a proposed login.
				return errAccountIdentityLocked
			}
			if username == "" {
				username = currentUsername
				if identityChanged && newEmail != "" && strings.EqualFold(currentUsername, existing.Email) {
					username = newEmail
				}
			}
			identityChanged = identityChanged || username != currentUsername
		}

		if (identityChanged || smtpEndpointChanged) && msgCount > 0 {
			return errAccountIdentityLocked
		}

		if strings.TrimSpace(req.Name) != "" {
			if err := validateAccountName(req.Name); err != nil {
				validationErr = err
				return validationErr
			}
			existing.Name = strings.TrimSpace(req.Name)
		}
		if newEmail != "" {
			existing.Email = newEmail
		}
		if newProvider != "" {
			existing.ProviderType = newProvider
		}
		if newIMAPHost != "" {
			existing.IMAPHost = newIMAPHost
		}
		if req.IMAPPort > 0 {
			existing.IMAPPort = req.IMAPPort
		}
		if newSMTPHost != "" {
			existing.SMTPHost = newSMTPHost
		}
		if req.SMTPPort > 0 {
			existing.SMTPPort = req.SMTPPort
		}
		if newAuthType != "" {
			existing.AuthType = newAuthType
		}
		if req.Sensitivity != "" {
			existing.Sensitivity = strings.TrimSpace(req.Sensitivity)
		}
		if req.ArchiveTrigger != "" {
			existing.ArchiveTrigger = strings.TrimSpace(req.ArchiveTrigger)
		}
		if req.RemoteRemoveMode != "" {
			existing.RemoteRemoveMode = strings.TrimSpace(req.RemoteRemoveMode)
		}
		if req.AllowCustomFrom != nil {
			existing.AllowCustomFrom = *req.AllowCustomFrom
		}
		if req.AppendSentIMAP != nil {
			existing.AppendSentIMAP = *req.AppendSentIMAP
		}
		if req.AllowedFromDomains != nil {
			normDomains, err := smtpsend.NormalizeAllowedDomains(req.AllowedFromDomains)
			if err != nil {
				validationErr = err
				return validationErr
			}
			raw, _ := json.Marshal(normDomains)
			existing.AllowedFromDomainsJSON = string(raw)
		}

		if err := validateAccountEnums(existing); err != nil {
			validationErr = err
			return validationErr
		}

		// When rebinding an empty account, bump remote_binding_gen and reset IMAP cursors + stale credentials.
		if identityChanged {
			if existing.RemoteBindingGen <= 0 {
				existing.RemoteBindingGen = 1
			}
			existing.RemoteBindingGen++
			existing.UIDValidity = 0
			existing.LastUID = 0
			existing.SentUIDValidity = 0
			existing.SentLastUID = 0
			if req.Password == "" {
				existing.EncryptedCredentials = ""
			}
		}

		// Only replace credentials when a new password is explicitly supplied.
		if req.Password != "" {
			enc, err := s.cipher.EncryptCredentials(&crypto.AccountCredentials{
				Username: username,
				Password: req.Password,
			})
			if err != nil {
				return fmt.Errorf("encrypt credentials: %w", err)
			}
			existing.EncryptedCredentials = enc
			existing.LastError = ""
			if existing.SyncStatus == "auth_error" || existing.SyncStatus == "disabled" {
				existing.SyncStatus = "idle"
			}
		}

		if err := db.UpdateAccount(ctx, tx, existing); err != nil {
			return err
		}
		updatedAcc = existing
		return nil
	})
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "account not found")
			return
		}
		if errors.Is(err, errAccountIdentityLocked) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":         "cannot change or verify the login identity or mail endpoint on an account with archived messages; create a new account instead",
				"message_count": msgCount,
			})
			return
		}
		if validationErr != nil && errors.Is(err, validationErr) {
			writeError(w, http.StatusBadRequest, validationErr.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to update account")
		return
	}
	if s.syncMgr != nil {
		s.syncMgr.RestartAccount(updatedAcc.ID)
	}
	idns, _ := db.ListIdentitiesByAccount(ctx, s.store.DB(), updatedAcc.ID)
	writeJSON(w, http.StatusOK, map[string]any{"account": s.toAccountDTO(updatedAcc, msgCount, idns...)})
}

// handleDisableAccount stops synchronization and clears stored credentials while preserving all archived history.
func (s *Server) handleDisableAccount(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")

	acc, err := db.DisableAndClearAccountCredentials(ctx, s.store, id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "account not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to disable account")
		return
	}
	if s.syncMgr != nil {
		s.syncMgr.StopAccount(id)
	}
	cnt, _ := db.CountMessagesByAccount(ctx, s.store.DB(), id)
	writeJSON(w, http.StatusOK, map[string]any{
		"disabled": true,
		"account":  s.toAccountDTO(acc, cnt),
	})
}

// handleDeleteAccount refuses hard deletion (409 Conflict) whenever the account has archived messages,
// protecting messages, messages_fts, attachments, and folder_items from ON DELETE CASCADE loss.
func (s *Server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	var msgCount int

	err := s.store.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := db.GetAccountByID(ctx, tx, id); err != nil {
			return err
		}
		cnt, err := db.CountMessagesByAccount(ctx, tx, id)
		if err != nil {
			return err
		}
		msgCount = cnt
		if cnt > 0 {
			return errAccountHasMessages
		}
		return db.DeleteAccount(ctx, tx, id)
	})
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "account not found")
			return
		}
		if errors.Is(err, errAccountHasMessages) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":         "account has archived messages and cannot be physically deleted; use POST /api/accounts/:id/disable to stop sync and clear credentials while preserving archive history",
				"message_count": msgCount,
				"can_disable":   true,
			})
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to delete account")
		return
	}
	if s.syncMgr != nil {
		s.syncMgr.StopAccount(id)
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func (s *Server) handleTriggerAccountSync(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	acc, err := db.GetAccountByID(r.Context(), s.store.DB(), id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "account not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load account")
		return
	}
	if strings.EqualFold(acc.SyncStatus, "disabled") {
		writeError(w, http.StatusConflict, "account is disabled; configure credentials before syncing")
		return
	}
	if s.syncMgr != nil {
		s.syncMgr.TriggerSync(id)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"queued": true, "account_id": id})
}

type oauthStartRequest struct {
	Provider      string `json:"provider"`
	RedirectURI   string `json:"redirect_uri"`
	ReturnBaseURL string `json:"return_base_url"`
}

func (s *Server) handleOAuthStart(w http.ResponseWriter, r *http.Request) {
	if s.oauth == nil {
		writeError(w, http.StatusServiceUnavailable, "oauth manager is not configured")
		return
	}
	accountID := r.PathValue("id")
	acc, err := db.GetAccountByID(r.Context(), s.store.DB(), accountID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "account not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load account")
		return
	}

	var req oauthStartRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	provider := strings.TrimSpace(req.Provider)
	if provider == "" {
		provider, err = oauth.ProviderForAccount(acc)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	// P1-2: Validate return_base_url (preserving reverse-proxy prefix such as /mail) against same-origin or configured public base URL.
	returnBaseURL, err := s.validateReturnBaseURL(r, req.ReturnBaseURL, s.oauth.PublicBaseURL())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	redirectURI := strings.TrimSpace(req.RedirectURI)
	if redirectURI != "" {
		if _, err := validateHTTPURL(redirectURI); err != nil {
			writeError(w, http.StatusBadRequest, "invalid redirect_uri")
			return
		}
	} else {
		// Use MAILHUB_PUBLIC_BASE_URL if configured; otherwise preserve the current prefixed returnBaseURL (e.g. https://intranet.example.org/mail).
		redirectURI, err = s.oauth.DefaultRedirectURI(provider, returnBaseURL)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	res, err := s.oauth.StartAuth(r.Context(), accountID, provider, redirectURI, returnBaseURL)
	if err != nil {
		if errors.Is(err, oauth.ErrProviderNotConfig) || errors.Is(err, oauth.ErrUnsupportedProvider) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to start oauth authorization")
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func validateHTTPURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return nil, errors.New("invalid http/https url")
	}
	return u, nil
}

func canonicalOrigin(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Host)
	if scheme == "http" && strings.HasSuffix(host, ":80") {
		host = strings.TrimSuffix(host, ":80")
	} else if scheme == "https" && strings.HasSuffix(host, ":443") {
		host = strings.TrimSuffix(host, ":443")
	}
	return scheme + "://" + host
}

func (s *Server) validateReturnBaseURL(r *http.Request, rawReturn, publicBaseURL string) (string, error) {
	rawReturn = strings.TrimSpace(rawReturn)
	if rawReturn == "" {
		if pb := strings.TrimRight(strings.TrimSpace(publicBaseURL), "/"); pb != "" {
			return pb, nil
		}
		return strings.TrimRight(s.effectiveRequestOrigin(r), "/"), nil
	}

	u, err := validateHTTPURL(rawReturn)
	if err != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("invalid return_base_url")
	}

	allowed := make(map[string]struct{}, 3)
	if eff := s.effectiveRequestOrigin(r); eff != "" {
		if eu, err := url.Parse(eff); err == nil {
			allowed[canonicalOrigin(eu)] = struct{}{}
		}
	}
	if r.Host != "" {
		if hu, err := url.Parse("http://" + r.Host); err == nil {
			allowed[canonicalOrigin(hu)] = struct{}{}
		}
		if hu, err := url.Parse("https://" + r.Host); err == nil {
			allowed[canonicalOrigin(hu)] = struct{}{}
		}
	}
	if pb := strings.TrimSpace(publicBaseURL); pb != "" {
		if pu, err := url.Parse(pb); err == nil && pu.Host != "" {
			allowed[canonicalOrigin(pu)] = struct{}{}
		}
	}

	gotOrigin := canonicalOrigin(u)
	if _, ok := allowed[gotOrigin]; !ok {
		return "", errors.New("return_base_url origin does not match request or MAILHUB_PUBLIC_BASE_URL")
	}

	cleanPath := ""
	if u.Path != "" && u.Path != "/" {
		if strings.Contains(u.Path, "..") {
			return "", errors.New("return_base_url path must not contain traversal")
		}
		cleanPath = strings.TrimRight(path.Clean("/"+u.Path), "/")
		if cleanPath == "/" {
			cleanPath = ""
		}
	}
	return gotOrigin + cleanPath, nil
}

// handleOAuthCallback completes standard browser OAuth2 redirects using the single-use PKCE state
// stored in oauth_states (no cross-domain session cookie required when returning from intranet -> public callback).
func (s *Server) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	if s.oauth == nil {
		writeError(w, http.StatusServiceUnavailable, "oauth manager is not configured")
		return
	}
	provider := r.PathValue("provider")
	q := r.URL.Query()
	if oauthErr := strings.TrimSpace(q.Get("error")); oauthErr != "" {
		desc := strings.TrimSpace(q.Get("error_description"))
		s.renderOAuthResultPage(w, http.StatusBadRequest, false, fmt.Sprintf("授权失败：%s %s", oauthErr, desc), "")
		return
	}

	res, err := s.oauth.CompleteCallback(r.Context(), provider, q.Get("code"), q.Get("state"), "")
	if err != nil {
		status := http.StatusBadRequest
		if !errors.Is(err, oauth.ErrInvalidState) &&
			!errors.Is(err, oauth.ErrEmailMismatch) &&
			!errors.Is(err, oauth.ErrMissingEmail) &&
			!errors.Is(err, oauth.ErrUnsupportedProvider) {
			status = http.StatusBadGateway
		}
		if strings.Contains(r.Header.Get("Accept"), "application/json") {
			writeError(w, status, err.Error())
			return
		}
		s.renderOAuthResultPage(w, status, false, err.Error(), "")
		return
	}

	if s.syncMgr != nil {
		s.syncMgr.RestartAccount(res.AccountID)
	}

	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		writeJSON(w, http.StatusOK, res)
		return
	}
	s.renderOAuthResultPage(w, http.StatusOK, true, fmt.Sprintf("账号 %s 已成功完成 OAuth 授权绑定。", res.BoundEmail), res.ReturnBaseURL)
}

func (s *Server) renderOAuthResultPage(w http.ResponseWriter, status int, ok bool, message, returnBaseURL string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	title := "LetterRoost OAuth 授权失败"
	accent := "#B91C1C"
	if ok {
		title = "LetterRoost OAuth 授权完成"
		accent = "#047857"
	}
	base := strings.TrimRight(strings.TrimSpace(returnBaseURL), "/")
	var backURL string
	if base != "" {
		backURL = base + "/#/settings"
	} else {
		backURL = "../../../#/settings"
	}
	if ok {
		backURL += "?oauth=ok"
	} else {
		backURL += "?oauth=error&msg=" + url.QueryEscape(message)
	}
	_, _ = fmt.Fprintf(w, `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><title>%s</title></head><body style="font-family:system-ui,sans-serif;max-width:480px;margin:4rem auto;padding:1.5rem;border:1px solid #e4e7ec;border-radius:10px;"><h2 style="color:%s;margin-top:0;">%s</h2><p style="color:#344054;line-height:1.6;">%s</p><p><a href="%s" style="color:#1d4ed8;text-decoration:none;font-weight:600;">返回 LetterRoost 设置页</a></p><a download href="../../../source.tar.gz">源码 / Source</a></body></html>`,
		html.EscapeString(title), accent, html.EscapeString(title), html.EscapeString(message), html.EscapeString(backURL))
}

type oauthManualCallbackRequest struct {
	CallbackURL string `json:"callback_url"`
}

func (s *Server) handleOAuthManualCallback(w http.ResponseWriter, r *http.Request) {
	if s.oauth == nil {
		writeError(w, http.StatusServiceUnavailable, "oauth manager is not configured")
		return
	}
	accountID := r.PathValue("id")
	var req oauthManualCallbackRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if strings.TrimSpace(req.CallbackURL) == "" {
		writeError(w, http.StatusBadRequest, "callback_url is required")
		return
	}

	res, err := s.oauth.CompleteManualCallback(r.Context(), accountID, req.CallbackURL)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.syncMgr != nil {
		s.syncMgr.RestartAccount(res.AccountID)
	}
	acc, _ := db.GetAccountByID(r.Context(), s.store.DB(), accountID)
	cnt, _ := db.CountMessagesByAccount(r.Context(), s.store.DB(), accountID)
	resp := map[string]any{"result": res}
	if acc != nil {
		resp["account"] = s.toAccountDTO(acc, cnt)
	}
	writeJSON(w, http.StatusOK, resp)
}
