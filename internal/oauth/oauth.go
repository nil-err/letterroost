package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
)

const (
	ProviderGoogle    = "google"
	ProviderMicrosoft = "microsoft"

	DefaultGoogleAuthURL     = "https://accounts.google.com/o/oauth2/v2/auth"
	DefaultGoogleTokenURL    = "https://oauth2.googleapis.com/token"
	DefaultGoogleUserInfoURL = "https://openidconnect.googleapis.com/v1/userinfo"

	DefaultMicrosoftAuthURL     = "https://login.microsoftonline.com/consumers/oauth2/v2.0/authorize"
	DefaultMicrosoftTokenURL    = "https://login.microsoftonline.com/consumers/oauth2/v2.0/token"
	DefaultMicrosoftUserInfoURL = "https://graph.microsoft.com/oidc/userinfo"

	DefaultRefreshLead = 10 * time.Minute
	DefaultStateTTL    = 15 * time.Minute
)

var (
	DefaultGoogleScopes = []string{
		"https://mail.google.com/",
		"openid",
		"email",
	}
	DefaultMicrosoftScopes = []string{
		"openid",
		"email",
		"profile",
		"offline_access",
		"https://outlook.office.com/IMAP.AccessAsUser.All",
		"https://outlook.office.com/SMTP.Send",
	}

	ErrUnsupportedProvider  = errors.New("unsupported oauth provider")
	ErrProviderNotConfig    = errors.New("oauth provider client_id is not configured")
	ErrInvalidState         = errors.New("oauth state is missing, expired, or already used")
	ErrStateAccountMismatch = errors.New("oauth state does not match target account")
	ErrEmailMismatch        = errors.New("oauth authenticated email does not match target account email")
	ErrMissingEmail         = errors.New("oauth provider did not return authenticated email")
	ErrMissingRefreshToken  = errors.New("oauth account has no refresh token stored")
	ErrRefreshFailed        = errors.New("oauth token refresh failed")
)

// ProviderConfig defines OAuth2 client credentials and endpoints for a provider.
type ProviderConfig struct {
	ClientID     string
	ClientSecret string
	AuthURL      string
	TokenURL     string
	UserInfoURL  string
	Scopes       []string
}

// Config configures the OAuth2 manager.
type Config struct {
	PublicBaseURL string
	Google        ProviderConfig
	Microsoft     ProviderConfig
	HTTPClient    *http.Client
	Clock         func() time.Time
	RefreshLead   time.Duration
	StateTTL      time.Duration
}

// StartAuthResult contains the generated authorization URL and state metadata.
type StartAuthResult struct {
	AuthURL     string `json:"auth_url"`
	State       string `json:"state"`
	Provider    string `json:"provider"`
	RedirectURI string `json:"redirect_uri"`
}

// CallbackResult summarizes a completed OAuth2 account binding.
type CallbackResult struct {
	AccountID     string    `json:"account_id"`
	Provider      string    `json:"provider"`
	BoundEmail    string    `json:"bound_email"`
	ReturnBaseURL string    `json:"return_base_url,omitempty"`
	Expiry        time.Time `json:"expiry"`
}

// Manager orchestrates Google (Gmail) and Microsoft (Outlook Personal) OAuth2 binding and token refresh.
type Manager struct {
	store         *db.Store
	cipher        *crypto.Cipher
	publicBaseURL string
	providers     map[string]ProviderConfig
	httpClient    *http.Client
	now           func() time.Time
	refreshLead   time.Duration
	stateTTL      time.Duration

	mu        sync.Mutex
	acctLocks map[string]*sync.Mutex
}

// NewManager creates an OAuth2 Manager with safe provider defaults.
func NewManager(store *db.Store, cipher *crypto.Cipher, cfg Config) *Manager {
	googleCfg := cfg.Google
	if googleCfg.AuthURL == "" {
		googleCfg.AuthURL = DefaultGoogleAuthURL
	}
	if googleCfg.TokenURL == "" {
		googleCfg.TokenURL = DefaultGoogleTokenURL
	}
	if googleCfg.UserInfoURL == "" {
		googleCfg.UserInfoURL = DefaultGoogleUserInfoURL
	}
	if len(googleCfg.Scopes) == 0 {
		googleCfg.Scopes = append([]string(nil), DefaultGoogleScopes...)
	}

	msCfg := cfg.Microsoft
	if msCfg.AuthURL == "" {
		msCfg.AuthURL = DefaultMicrosoftAuthURL
	}
	if msCfg.TokenURL == "" {
		msCfg.TokenURL = DefaultMicrosoftTokenURL
	}
	if msCfg.UserInfoURL == "" {
		msCfg.UserInfoURL = DefaultMicrosoftUserInfoURL
	}
	if len(msCfg.Scopes) == 0 {
		msCfg.Scopes = append([]string(nil), DefaultMicrosoftScopes...)
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 20 * time.Second}
	}
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	refreshLead := cfg.RefreshLead
	if refreshLead <= 0 {
		refreshLead = DefaultRefreshLead
	}
	stateTTL := cfg.StateTTL
	if stateTTL <= 0 {
		stateTTL = DefaultStateTTL
	}

	return &Manager{
		store:         store,
		cipher:        cipher,
		publicBaseURL: strings.TrimRight(strings.TrimSpace(cfg.PublicBaseURL), "/"),
		providers: map[string]ProviderConfig{
			ProviderGoogle:    googleCfg,
			ProviderMicrosoft: msCfg,
		},
		httpClient:  httpClient,
		now:         clock,
		refreshLead: refreshLead,
		stateTTL:    stateTTL,
		acctLocks:   make(map[string]*sync.Mutex),
	}
}

// ProviderForAccount resolves the canonical OAuth2 provider ("google" or "microsoft") from an account.
func ProviderForAccount(acc *db.Account) (string, error) {
	if acc == nil {
		return "", ErrUnsupportedProvider
	}
	switch strings.ToLower(strings.TrimSpace(acc.ProviderType)) {
	case "google", "gmail":
		return ProviderGoogle, nil
	case "microsoft", "outlook", "hotmail", "live":
		return ProviderMicrosoft, nil
	}
	host := strings.ToLower(strings.TrimSpace(acc.IMAPHost))
	switch {
	case strings.Contains(host, "gmail.com"):
		return ProviderGoogle, nil
	case strings.Contains(host, "office365.com"), strings.Contains(host, "outlook.com"):
		return ProviderMicrosoft, nil
	default:
		return "", fmt.Errorf("%w: provider_type=%q", ErrUnsupportedProvider, acc.ProviderType)
	}
}

// PublicBaseURL returns the configured canonical public base URL (empty if unset).
func (m *Manager) PublicBaseURL() string {
	return m.publicBaseURL
}

// ProviderConfigured reports whether provider ("google" or "microsoft") has a non-empty OAuth2 ClientID configured.
func (m *Manager) ProviderConfigured(provider string) bool {
	if m == nil {
		return false
	}
	cfg, ok := m.providers[strings.ToLower(strings.TrimSpace(provider))]
	return ok && strings.TrimSpace(cfg.ClientID) != ""
}

// DefaultRedirectURI constructs the callback URI for provider using PublicBaseURL or fallbackBase.
func (m *Manager) DefaultRedirectURI(provider, fallbackBase string) (string, error) {
	base := m.publicBaseURL
	if base == "" {
		base = strings.TrimRight(strings.TrimSpace(fallbackBase), "/")
	}
	if base == "" {
		return "", errors.New("redirect_uri or MAILHUB_PUBLIC_BASE_URL is required")
	}
	return fmt.Sprintf("%s/api/oauth/%s/callback", base, provider), nil
}

// StartAuth generates a PKCE S256 + state record in SQLite and returns the provider authorization URL.
// For Google, include_granted_scopes=false is ALWAYS set explicitly to prevent project-level scope conflicts.
func (m *Manager) StartAuth(ctx context.Context, accountID, provider, redirectURI, returnBaseURL string) (*StartAuthResult, error) {
	acc, err := db.GetAccountByID(ctx, m.store.DB(), accountID)
	if err != nil {
		return nil, fmt.Errorf("load account: %w", err)
	}
	if provider == "" {
		provider, err = ProviderForAccount(acc)
		if err != nil {
			return nil, err
		}
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	pcfg, ok := m.providers[provider]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedProvider, provider)
	}
	if strings.TrimSpace(pcfg.ClientID) == "" {
		return nil, fmt.Errorf("%w: %s", ErrProviderNotConfig, provider)
	}
	if strings.TrimSpace(redirectURI) == "" {
		redirectURI, err = m.DefaultRedirectURI(provider, "")
		if err != nil {
			return nil, err
		}
	}

	state, err := randomURLToken(32)
	if err != nil {
		return nil, fmt.Errorf("generate oauth state: %w", err)
	}
	verifier, err := randomURLToken(48)
	if err != nil {
		return nil, fmt.Errorf("generate pkce verifier: %w", err)
	}
	challenge := pkceChallengeS256(verifier)

	now := m.now().UTC()
	_ = db.DeleteExpiredOAuthStates(ctx, m.store.DB(), now)
	if err := db.CreateOAuthState(ctx, m.store.DB(), &db.OAuthState{
		State:         state,
		AccountID:     acc.ID,
		Provider:      provider,
		CodeVerifier:  verifier,
		RedirectURI:   redirectURI,
		ReturnBaseURL: strings.TrimRight(strings.TrimSpace(returnBaseURL), "/"),
		ExpiresAt:     now.Add(m.stateTTL),
		CreatedAt:     now,
	}); err != nil {
		return nil, err
	}

	u, err := url.Parse(pcfg.AuthURL)
	if err != nil {
		return nil, fmt.Errorf("parse provider auth url: %w", err)
	}
	q := u.Query()
	q.Set("client_id", pcfg.ClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("response_type", "code")
	q.Set("scope", strings.Join(pcfg.Scopes, " "))
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	if strings.TrimSpace(acc.Email) != "" {
		q.Set("login_hint", strings.TrimSpace(acc.Email))
	}

	switch provider {
	case ProviderGoogle:
		// Security invariant: explicitly disable incremental scope grants.
		q.Set("include_granted_scopes", "false")
		q.Set("access_type", "offline")
		q.Set("prompt", "consent")
	case ProviderMicrosoft:
		q.Set("response_mode", "query")
		q.Set("prompt", "select_account")
	}

	u.RawQuery = q.Encode()
	return &StartAuthResult{
		AuthURL:     u.String(),
		State:       state,
		Provider:    provider,
		RedirectURI: redirectURI,
	}, nil
}

// CompleteCallback exchanges an authorization code using a single-use state record,
// verifies email ownership against the target account, and stores encrypted OAuth2 tokens.
func (m *Manager) CompleteCallback(ctx context.Context, provider, code, state, expectedAccountID string) (*CallbackResult, error) {
	if strings.TrimSpace(code) == "" {
		return nil, errors.New("oauth authorization code is empty")
	}
	st, err := db.ConsumeOAuthState(ctx, m.store, state)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil, ErrInvalidState
		}
		return nil, err
	}
	now := m.now().UTC()
	if !st.ExpiresAt.After(now) {
		return nil, ErrInvalidState
	}
	if provider != "" && !strings.EqualFold(provider, st.Provider) {
		return nil, fmt.Errorf("%w: provider mismatch (%s vs %s)", ErrInvalidState, provider, st.Provider)
	}
	if expectedAccountID != "" && st.AccountID != expectedAccountID {
		return nil, ErrStateAccountMismatch
	}

	pcfg, ok := m.providers[st.Provider]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedProvider, st.Provider)
	}
	if strings.TrimSpace(pcfg.ClientID) == "" {
		return nil, fmt.Errorf("%w: %s", ErrProviderNotConfig, st.Provider)
	}

	acc, err := db.GetAccountByID(ctx, m.store.DB(), st.AccountID)
	if err != nil {
		return nil, fmt.Errorf("load target account: %w", err)
	}

	tok, err := m.exchangeCode(ctx, pcfg, code, st.CodeVerifier, st.RedirectURI)
	if err != nil {
		return nil, err
	}

	boundEmail, err := m.resolveVerifiedEmail(ctx, st.Provider, pcfg, tok)
	if err != nil {
		return nil, err
	}
	// P1-1: Mandatory verified email check for BOTH Google and Microsoft.
	// If provider returned no trusted email, or it differs from target account email, REJECT binding.
	boundEmail = strings.TrimSpace(boundEmail)
	if boundEmail == "" {
		return nil, ErrMissingEmail
	}
	if strings.TrimSpace(acc.Email) != "" && !strings.EqualFold(strings.TrimSpace(acc.Email), boundEmail) {
		return nil, fmt.Errorf("%w: target=%s got=%s", ErrEmailMismatch, acc.Email, boundEmail)
	}

	// Preserve any previously saved refresh_token if the provider omitted one on re-authorization.
	refreshToken := tok.RefreshToken
	if refreshToken == "" && acc.EncryptedCredentials != "" {
		if prev, derr := m.cipher.DecryptCredentials(acc.EncryptedCredentials); derr == nil && prev.RefreshToken != "" {
			refreshToken = prev.RefreshToken
		}
	}

	expiry := now.Add(time.Duration(tok.ExpiresIn) * time.Second)
	if tok.ExpiresIn <= 0 {
		expiry = now.Add(1 * time.Hour)
	}

	creds := &crypto.AccountCredentials{
		Username:     boundEmail,
		Provider:     st.Provider,
		AccessToken:  tok.AccessToken,
		RefreshToken: refreshToken,
		TokenType:    tok.TokenType,
		Expiry:       expiry,
		Scope:        tok.Scope,
		BoundEmail:   boundEmail,
	}
	enc, err := m.cipher.EncryptCredentials(creds)
	if err != nil {
		return nil, fmt.Errorf("encrypt oauth credentials: %w", err)
	}

	if err := db.UpdateAccountCredentials(ctx, m.store.DB(), acc.ID, boundEmail, "oauth2", enc, "idle", ""); err != nil {
		return nil, fmt.Errorf("save oauth credentials: %w", err)
	}

	return &CallbackResult{
		AccountID:     acc.ID,
		Provider:      st.Provider,
		BoundEmail:    boundEmail,
		ReturnBaseURL: st.ReturnBaseURL,
		Expiry:        expiry,
	}, nil
}

// CompleteManualCallback parses an offline-pasted full callback URL (containing ?code=...&state=...)
// and binds the resulting OAuth2 tokens strictly to accountID.
func (m *Manager) CompleteManualCallback(ctx context.Context, accountID, callbackURL string) (*CallbackResult, error) {
	u, err := url.Parse(strings.TrimSpace(callbackURL))
	if err != nil {
		return nil, fmt.Errorf("parse callback url: %w", err)
	}
	q := u.Query()
	if oauthErr := strings.TrimSpace(q.Get("error")); oauthErr != "" {
		desc := strings.TrimSpace(q.Get("error_description"))
		if desc != "" {
			return nil, fmt.Errorf("oauth provider returned error %s: %s", oauthErr, desc)
		}
		return nil, fmt.Errorf("oauth provider returned error %s", oauthErr)
	}
	code := strings.TrimSpace(q.Get("code"))
	state := strings.TrimSpace(q.Get("state"))
	if code == "" || state == "" {
		return nil, errors.New("callback url must contain both code and state query parameters")
	}
	return m.CompleteCallback(ctx, "", code, state, accountID)
}

// EnsureAccessToken returns a valid OAuth2 access token and username for accountID.
// If the token expires within RefreshLead (default 10 minutes), it refreshes atomically,
// encrypts the updated token back to SQLite, and on failure marks sync_status=auth_error
// plus enqueues an account.auth_error Outbox event.
func (m *Manager) EnsureAccessToken(ctx context.Context, accountID string) (accessToken string, username string, err error) {
	lock := m.accountLock(accountID)
	lock.Lock()
	defer lock.Unlock()

	acc, err := db.GetAccountByID(ctx, m.store.DB(), accountID)
	if err != nil {
		return "", "", fmt.Errorf("load account: %w", err)
	}
	if strings.TrimSpace(acc.EncryptedCredentials) == "" {
		return "", "", ErrMissingRefreshToken
	}
	creds, err := m.cipher.DecryptCredentials(acc.EncryptedCredentials)
	if err != nil {
		return "", "", fmt.Errorf("decrypt oauth credentials: %w", err)
	}

	username = strings.TrimSpace(creds.Username)
	if username == "" {
		username = strings.TrimSpace(acc.Email)
	}

	now := m.now().UTC()
	if creds.AccessToken != "" && creds.Expiry.After(now.Add(m.refreshLead)) {
		return creds.AccessToken, username, nil
	}

	if strings.TrimSpace(creds.RefreshToken) == "" {
		safeMsg := formatSafeOAuthError(ErrMissingRefreshToken)
		_ = m.recordAuthFailure(ctx, acc, safeMsg, now)
		return "", "", fmt.Errorf("%w: %s", ErrRefreshFailed, safeMsg)
	}

	provider := strings.ToLower(strings.TrimSpace(creds.Provider))
	if provider == "" {
		provider, err = ProviderForAccount(acc)
		if err != nil {
			safeMsg := "oauth_provider_unsupported: OAuth provider could not be determined"
			_ = m.recordAuthFailure(ctx, acc, safeMsg, now)
			return "", "", fmt.Errorf("%w: %s", ErrRefreshFailed, safeMsg)
		}
	}
	pcfg, ok := m.providers[provider]
	if !ok || strings.TrimSpace(pcfg.ClientID) == "" {
		safeMsg := "oauth_provider_unconfigured: OAuth provider is not configured"
		_ = m.recordAuthFailure(ctx, acc, safeMsg, now)
		return "", "", fmt.Errorf("%w: %s", ErrRefreshFailed, safeMsg)
	}

	tok, err := m.refreshToken(ctx, pcfg, creds.RefreshToken)
	if err != nil {
		safeMsg := formatSafeOAuthError(err)
		_ = m.recordAuthFailure(ctx, acc, safeMsg, now)
		return "", "", fmt.Errorf("%w: %s", ErrRefreshFailed, safeMsg)
	}

	expiry := now.Add(time.Duration(tok.ExpiresIn) * time.Second)
	if tok.ExpiresIn <= 0 {
		expiry = now.Add(1 * time.Hour)
	}
	creds.AccessToken = tok.AccessToken
	if tok.RefreshToken != "" {
		creds.RefreshToken = tok.RefreshToken
	}
	if tok.TokenType != "" {
		creds.TokenType = tok.TokenType
	}
	if tok.Scope != "" {
		creds.Scope = tok.Scope
	}
	creds.Expiry = expiry
	creds.Provider = provider
	if creds.Username == "" {
		creds.Username = username
	}

	enc, err := m.cipher.EncryptCredentials(creds)
	if err != nil {
		return "", "", fmt.Errorf("encrypt refreshed oauth credentials: %w", err)
	}
	// Background token refresh must not clear a persistent IMAP auth_error (or other
	// non-OAuth sync error); only recover sync_status when the account had no error or
	// failed specifically during OAuth token refresh.
	if err := m.store.WithTx(ctx, func(tx *sql.Tx) error {
		latest, gerr := db.GetAccountByID(ctx, tx, acc.ID)
		if gerr != nil {
			return gerr
		}
		nextStatus := latest.SyncStatus
		nextError := latest.LastError
		if nextStatus == "" {
			nextStatus = "ok"
			nextError = ""
		} else if strings.EqualFold(strings.TrimSpace(nextStatus), "auth_error") && isOAuthErrorReason(latest.LastError) {
			nextStatus = "ok"
			nextError = ""
		}
		return db.UpdateAccountCredentials(ctx, tx, acc.ID, "", "oauth2", enc, nextStatus, nextError)
	}); err != nil {
		return "", "", fmt.Errorf("persist refreshed oauth credentials: %w", err)
	}
	return creds.AccessToken, username, nil
}

func isOAuthErrorReason(lastError string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(lastError))
	if trimmed == "" {
		return true
	}
	return strings.HasPrefix(trimmed, "oauth_") ||
		strings.HasPrefix(trimmed, "oauth ") ||
		strings.Contains(trimmed, "oauth_refresh_failed") ||
		strings.Contains(trimmed, "oauth_missing_refresh_token") ||
		strings.Contains(trimmed, "oauth_provider_")
}

func (m *Manager) recordAuthFailure(ctx context.Context, acc *db.Account, safeReason string, now time.Time) error {
	return m.store.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := archive.RecordAccountAuthErrorTx(ctx, tx, acc.ID, safeReason, now, archive.DefaultAuthErrorAlertCooldown)
		return err
	})
}

type tokenResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	TokenType        string `json:"token_type"`
	ExpiresIn        int64  `json:"expires_in"`
	Scope            string `json:"scope"`
	IDToken          string `json:"id_token"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

func (m *Manager) exchangeCode(ctx context.Context, pcfg ProviderConfig, code, verifier, redirectURI string) (*tokenResponse, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("client_id", pcfg.ClientID)
	if pcfg.ClientSecret != "" {
		form.Set("client_secret", pcfg.ClientSecret)
	}
	form.Set("code", code)
	form.Set("code_verifier", verifier)
	form.Set("redirect_uri", redirectURI)
	return m.postTokenForm(ctx, pcfg.TokenURL, form)
}

func (m *Manager) refreshToken(ctx context.Context, pcfg ProviderConfig, refreshTok string) (*tokenResponse, error) {
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("client_id", pcfg.ClientID)
	if pcfg.ClientSecret != "" {
		form.Set("client_secret", pcfg.ClientSecret)
	}
	form.Set("refresh_token", refreshTok)
	if len(pcfg.Scopes) > 0 {
		form.Set("scope", strings.Join(pcfg.Scopes, " "))
	}
	return m.postTokenForm(ctx, pcfg.TokenURL, form)
}

func (m *Manager) postTokenForm(ctx context.Context, tokenURL string, form url.Values) (*tokenResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("token endpoint request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return nil, fmt.Errorf("read token response: %w", err)
	}

	var tok tokenResponse
	_ = json.Unmarshal(body, &tok)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || tok.Error != "" {
		return nil, &oauthTokenEndpointError{
			code:       normalizeAllowlistedOAuthErrorCode(tok.Error),
			statusCode: resp.StatusCode,
		}
	}
	if strings.TrimSpace(tok.AccessToken) == "" {
		return nil, errors.New("token endpoint returned empty access_token")
	}
	return &tok, nil
}

func (m *Manager) resolveVerifiedEmail(ctx context.Context, provider string, pcfg ProviderConfig, tok *tokenResponse) (string, error) {
	// For Microsoft, token endpoint returns OIDC id_token directly over TLS backchannel when openid+email+profile are requested.
	if provider == ProviderMicrosoft && tok.IDToken != "" {
		if email := extractEmailFromJWTPayload(tok.IDToken); email != "" {
			return email, nil
		}
	}

	if pcfg.UserInfoURL != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, pcfg.UserInfoURL, nil)
		if err != nil {
			return "", fmt.Errorf("build userinfo request: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
		req.Header.Set("Accept", "application/json")
		resp, err := m.httpClient.Do(req)
		if err != nil {
			return "", fmt.Errorf("userinfo request failed: %w", err)
		}
		defer resp.Body.Close()

		body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		if err != nil {
			return "", fmt.Errorf("read userinfo response: %w", err)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", fmt.Errorf("userinfo endpoint returned HTTP %d", resp.StatusCode)
		}
		var ui struct {
			Email             string `json:"email"`
			PreferredUsername string `json:"preferred_username"`
			Mail              string `json:"mail"`
			UserPrincipalName string `json:"userPrincipalName"`
		}
		if err := json.Unmarshal(body, &ui); err != nil {
			return "", fmt.Errorf("decode userinfo json: %w", err)
		}
		for _, cand := range []string{ui.Email, ui.PreferredUsername, ui.Mail, ui.UserPrincipalName} {
			if e := strings.TrimSpace(cand); strings.Contains(e, "@") {
				return e, nil
			}
		}
	}

	if tok.IDToken != "" {
		if email := extractEmailFromJWTPayload(tok.IDToken); email != "" {
			return email, nil
		}
	}
	return "", nil
}

func extractEmailFromJWTPayload(jwt string) string {
	parts := strings.Split(jwt, ".")
	if len(parts) < 2 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Email             string `json:"email"`
		PreferredUsername string `json:"preferred_username"`
		UPN               string `json:"upn"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return ""
	}
	for _, cand := range []string{claims.Email, claims.PreferredUsername, claims.UPN} {
		if s := strings.TrimSpace(cand); strings.Contains(s, "@") {
			return s
		}
	}
	return ""
}

func (m *Manager) accountLock(accountID string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.acctLocks[accountID]
	if !ok {
		l = &sync.Mutex{}
		m.acctLocks[accountID] = l
	}
	return l
}

func randomURLToken(numBytes int) (string, error) {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func pkceChallengeS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

type oauthTokenEndpointError struct {
	code       string
	statusCode int
}

func (e *oauthTokenEndpointError) Error() string {
	if e == nil {
		return "oauth token endpoint error"
	}
	if e.code != "" {
		return fmt.Sprintf("oauth error %s (http %d)", e.code, e.statusCode)
	}
	return fmt.Sprintf("token endpoint returned HTTP %d", e.statusCode)
}

func normalizeAllowlistedOAuthErrorCode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "invalid_grant", "invalid_client", "invalid_request", "unauthorized_client",
		"access_denied", "invalid_scope", "unsupported_grant_type",
		"temporarily_unavailable", "server_error",
		"interaction_required", "login_required", "consent_required":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return ""
	}
}

// formatSafeOAuthError produces a controlled, fixed-vocabulary error summary that never
// embeds raw upstream error descriptions, HTTP URLs/userinfo, Basic Auth headers, or JSON secrets.
func formatSafeOAuthError(err error) string {
	if err == nil {
		return "oauth_refresh_failed: OAuth token refresh failed"
	}
	if errors.Is(err, ErrMissingRefreshToken) {
		return "oauth_missing_refresh_token: refresh token is missing; re-authorize account"
	}
	var tokErr *oauthTokenEndpointError
	if errors.As(err, &tokErr) {
		if tokErr.code != "" {
			return fmt.Sprintf("oauth_refresh_failed: %s (http %d)", tokErr.code, tokErr.statusCode)
		}
		if tokErr.statusCode > 0 {
			return fmt.Sprintf("oauth_refresh_failed: token endpoint HTTP %d", tokErr.statusCode)
		}
		return "oauth_refresh_failed: token endpoint rejected request"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "oauth_refresh_failed: token endpoint timed out"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "oauth_refresh_failed: token endpoint timed out"
	}
	var (
		tlsRecErr    tls.RecordHeaderError
		tlsAlertErr  tls.AlertError
		x509Unknown  x509.UnknownAuthorityError
		x509Hostname x509.HostnameError
		x509Invalid  x509.CertificateInvalidError
	)
	if errors.As(err, &tlsRecErr) || errors.As(err, &tlsAlertErr) ||
		errors.As(err, &x509Unknown) || errors.As(err, &x509Hostname) || errors.As(err, &x509Invalid) {
		return "oauth_refresh_failed: TLS verification failed"
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "oauth_refresh_failed: token endpoint connection closed"
	}
	var opErr *net.OpError
	var dnsErr *net.DNSError
	if errors.As(err, &opErr) || errors.As(err, &dnsErr) {
		return "oauth_refresh_failed: token endpoint network error"
	}
	return "oauth_refresh_failed: OAuth token refresh failed"
}

// PersonalGoogleToken refreshes in memory only. Never update credentials,
// sync status or error fields on the read-only source. Recheck the exact
// Google identity using the very same token that will authenticate SMTP.
func (m *Manager) PersonalGoogleToken(ctx context.Context, creds *crypto.AccountCredentials, address string) (string, error) {
	if !m.store.ReadOnly() || creds.Provider != ProviderGoogle || creds.BoundEmail != address || creds.Username != address || address == "" {
		return "", ErrEmailMismatch
	}
	cfg := m.providers[ProviderGoogle]
	token := creds.AccessToken
	if token == "" || !creds.Expiry.After(m.now().Add(time.Minute)) {
		if creds.RefreshToken == "" || cfg.ClientID == "" {
			return "", ErrMissingRefreshToken
		}
		fresh, err := m.refreshToken(ctx, cfg, creds.RefreshToken)
		if err != nil {
			return "", ErrRefreshFailed
		}
		token = fresh.AccessToken
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.UserInfoURL, nil)
	if err != nil {
		return "", ErrMissingEmail
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return "", ErrMissingEmail
	}
	defer resp.Body.Close()
	var profile struct {
		Email    string `json:"email"`
		Verified bool   `json:"email_verified"`
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&profile) != nil || !profile.Verified || profile.Email != address {
		return "", ErrEmailMismatch
	}
	return token, nil
}
