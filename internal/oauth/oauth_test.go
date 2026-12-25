package oauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
)

func makeFakeIDToken(claims map[string]any) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	raw, _ := json.Marshal(claims)
	pay := base64.RawURLEncoding.EncodeToString(raw)
	return hdr + "." + pay + ".fakesig"
}

func newTestStoreAndCipher(t *testing.T) (*db.Store, *crypto.Cipher) {
	t.Helper()
	store, err := db.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	keyB64, err := crypto.GenerateKeyBase64()
	if err != nil {
		t.Fatalf("GenerateKeyBase64: %v", err)
	}
	c, err := crypto.NewFromString(keyB64)
	if err != nil {
		t.Fatalf("crypto.NewFromString: %v", err)
	}
	return store, c
}

func TestGoogleOAuthStartCallbackEmailMismatchAndManualPaste(t *testing.T) {
	fakeAccess := "fixture-access-" + t.Name()
	fakeRefresh := "fixture-refresh-" + t.Name()
	ctx := context.Background()
	store, cipher := newTestStoreAndCipher(t)

	var userinfoEmail atomic.Value
	userinfoEmail.Store("gmail1@example.test")

	fakeOAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if err := r.ParseForm(); err != nil {
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			if r.Form.Get("grant_type") != "authorization_code" || r.Form.Get("code_verifier") == "" {
				http.Error(w, `{"error":"invalid_request"}`, http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  fakeAccess,
				"refresh_token": fakeRefresh,
				"token_type":    "Bearer",
				"expires_in":    3600,
				"scope":         "https://mail.google.com/ openid email",
			})
		case "/userinfo":
			if r.Header.Get("Authorization") != "Bearer "+fakeAccess {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"email": userinfoEmail.Load().(string),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer fakeOAuth.Close()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	mgr := NewManager(store, cipher, Config{
		PublicBaseURL: "https://mailhub.example.test:8443",
		Google: ProviderConfig{
			ClientID:     "google-client-id-synthetic",
			ClientSecret: "google-client-secret-synthetic",
			AuthURL:      fakeOAuth.URL + "/auth",
			TokenURL:     fakeOAuth.URL + "/token",
			UserInfoURL:  fakeOAuth.URL + "/userinfo",
		},
		HTTPClient: fakeOAuth.Client(),
		Clock:      func() time.Time { return now },
	})

	acc := &db.Account{
		Name:             "Google",
		Email:            "gmail1@example.test",
		ProviderType:     "google",
		IMAPHost:         "imap.gmail.com",
		AuthType:         "oauth2",
		RemoteRemoveMode: db.RemoteRemoveModeRemoveInboxLabel,
	}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	// 1) StartAuth MUST explicitly include include_granted_scopes=false, access_type=offline, prompt=consent, PKCE S256, and gmail scope.
	start, err := mgr.StartAuth(ctx, acc.ID, ProviderGoogle, "", "")
	if err != nil {
		t.Fatalf("StartAuth: %v", err)
	}
	parsedURL, err := url.Parse(start.AuthURL)
	if err != nil {
		t.Fatalf("parse AuthURL: %v", err)
	}
	q := parsedURL.Query()
	if q.Get("include_granted_scopes") != "false" {
		t.Fatalf("CRITICAL: expected include_granted_scopes=false in Google auth URL, got %q (%s)", q.Get("include_granted_scopes"), start.AuthURL)
	}
	if q.Get("access_type") != "offline" || q.Get("prompt") != "consent" {
		t.Fatalf("expected access_type=offline & prompt=consent, got %s", start.AuthURL)
	}
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		t.Fatalf("missing PKCE S256 challenge: %s", start.AuthURL)
	}
	if !strings.Contains(q.Get("scope"), "https://mail.google.com/") || !strings.Contains(q.Get("scope"), "openid") || !strings.Contains(q.Get("scope"), "email") {
		t.Fatalf("unexpected Google scope: %q", q.Get("scope"))
	}

	// 2) Email mismatch MUST be rejected without saving credentials.
	userinfoEmail.Store("wrong-gmail@example.test")
	if _, err := mgr.CompleteCallback(ctx, ProviderGoogle, "code_mismatch", start.State, ""); !errors.Is(err, ErrEmailMismatch) {
		t.Fatalf("expected ErrEmailMismatch when Google returns wrong email, got %v", err)
	}
	reloaded, _ := db.GetAccountByID(ctx, store.DB(), acc.ID)
	if reloaded.EncryptedCredentials != "" {
		t.Fatal("credentials must NOT be persisted when email mismatches")
	}

	// 3) Offline manual-paste callback URL mode with matching email succeeds and encrypts tokens.
	start2, err := mgr.StartAuth(ctx, acc.ID, ProviderGoogle, "", "")
	if err != nil {
		t.Fatalf("StartAuth 2: %v", err)
	}
	userinfoEmail.Store("GMAIL1@example.test") // case-insensitive match
	pastedURL := "https://mailhub.example.test:8443/api/oauth/google/callback?code=auth_code_ok&state=" + url.QueryEscape(start2.State)
	res, err := mgr.CompleteManualCallback(ctx, acc.ID, pastedURL)
	if err != nil {
		t.Fatalf("CompleteManualCallback: %v", err)
	}
	if !strings.EqualFold(res.BoundEmail, "gmail1@example.test") {
		t.Fatalf("unexpected bound email: %+v", res)
	}

	// Verify tokens are encrypted with v1: AES-256-GCM and decrypt cleanly.
	saved, err := db.GetAccountByID(ctx, store.DB(), acc.ID)
	if err != nil {
		t.Fatalf("GetAccountByID: %v", err)
	}
	if !strings.HasPrefix(saved.EncryptedCredentials, crypto.VersionPrefix) {
		t.Fatalf("expected v1: ciphertext, got %q", saved.EncryptedCredentials)
	}
	if strings.Contains(saved.EncryptedCredentials, fakeAccess) || strings.Contains(saved.EncryptedCredentials, fakeRefresh) {
		t.Fatal("plaintext OAuth tokens leaked into stored column")
	}
	creds, err := cipher.DecryptCredentials(saved.EncryptedCredentials)
	if err != nil || creds.AccessToken != fakeAccess || creds.RefreshToken != fakeRefresh {
		t.Fatalf("DecryptCredentials unexpected: %+v err=%v", creds, err)
	}
}

func TestMicrosoftOAuthAutoRefreshAndFailureAuthErrorOutbox(t *testing.T) {
	ctx := context.Background()
	store, cipher := newTestStoreAndCipher(t)

	var failRefresh atomic.Bool
	var refreshCalls atomic.Int32
	var msIDToken atomic.Value
	msIDToken.Store(makeFakeIDToken(map[string]any{
		"email":              "OUTLOOK@example.test",
		"preferred_username": "outlook@example.test",
	}))
	var msUserInfoEmail atomic.Value
	msUserInfoEmail.Store("")

	fakeMS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/userinfo" {
			email := msUserInfoEmail.Load().(string)
			if email == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"email": email})
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			resp := map[string]any{
				"access_token":  "ms-access-initial",
				"refresh_token": "ms-refresh-1",
				"token_type":    "Bearer",
				"expires_in":    1800, // 30 minutes
				"scope":         strings.Join(DefaultMicrosoftScopes, " "),
			}
			if tok := msIDToken.Load().(string); tok != "" {
				resp["id_token"] = tok
			}
			_ = json.NewEncoder(w).Encode(resp)
		case "refresh_token":
			refreshCalls.Add(1)
			if failRefresh.Load() {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error":             "invalid_grant",
					"error_description": "AADSTS70000: refresh token revoked",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "ms-access-refreshed",
				// Omit refresh_token to verify preservation of existing refresh_token!
				"token_type": "Bearer",
				"expires_in": 3600,
			})
		}
	}))
	defer fakeMS.Close()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	mgr := NewManager(store, cipher, Config{
		PublicBaseURL: "https://mailhub.example.test:8443",
		Microsoft: ProviderConfig{
			ClientID:     "ms-client-id-synthetic",
			ClientSecret: "ms-client-secret-synthetic",
			AuthURL:      DefaultMicrosoftAuthURL,
			TokenURL:     fakeMS.URL + "/token",
			UserInfoURL:  fakeMS.URL + "/userinfo",
		},
		HTTPClient: fakeMS.Client(),
		Clock:      func() time.Time { return now },
	})

	acc := &db.Account{
		Name:         "Outlook",
		Email:        "outlook@example.test",
		ProviderType: "microsoft",
		IMAPHost:     "outlook.office365.com",
		AuthType:     "oauth2",
	}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	// Register an enabled webhook subscription for account.auth_error.
	sub := &db.WebhookSubscription{
		Name:       "Ops Alert",
		URL:        "https://hooks.example.test/mailhub",
		Enabled:    true,
		EventsJSON: `["account.auth_error"]`,
	}
	if err := db.CreateWebhookSubscription(ctx, store.DB(), sub); err != nil {
		t.Fatalf("CreateWebhookSubscription: %v", err)
	}

	// P1-1 Check #1: Verify Microsoft auth URL includes OIDC scopes (openid email profile) + IMAP/SMTP scopes.
	startMissing, err := mgr.StartAuth(ctx, acc.ID, ProviderMicrosoft, "", "")
	if err != nil {
		t.Fatalf("StartAuth MS: %v", err)
	}
	if !strings.HasPrefix(startMissing.AuthURL, "https://login.microsoftonline.com/consumers/oauth2/v2.0/authorize?") {
		t.Fatalf("unexpected MS auth URL: %s", startMissing.AuthURL)
	}
	u, _ := url.Parse(startMissing.AuthURL)
	wantScope := "openid email profile offline_access https://outlook.office.com/IMAP.AccessAsUser.All https://outlook.office.com/SMTP.Send"
	if u.Query().Get("scope") != wantScope {
		t.Fatalf("unexpected MS scope: got %q want %q", u.Query().Get("scope"), wantScope)
	}

	// P1-1 Check #2: Missing trusted email (empty id_token and empty userinfo) MUST be rejected!
	msIDToken.Store("")
	msUserInfoEmail.Store("")
	if _, err := mgr.CompleteCallback(ctx, ProviderMicrosoft, "ms-code-noemail", startMissing.State, ""); !errors.Is(err, ErrMissingEmail) {
		t.Fatalf("expected ErrMissingEmail when MS returns no email, got %v", err)
	}
	if saved, _ := db.GetAccountByID(ctx, store.DB(), acc.ID); saved.EncryptedCredentials != "" {
		t.Fatal("credentials must NOT be saved when MS email is missing")
	}

	// P1-1 Check #3: Mismatched Microsoft email MUST be rejected!
	startMismatch, _ := mgr.StartAuth(ctx, acc.ID, ProviderMicrosoft, "", "")
	msIDToken.Store(makeFakeIDToken(map[string]any{"preferred_username": "wrong-ms-user@outlook.test"}))
	if _, err := mgr.CompleteCallback(ctx, ProviderMicrosoft, "ms-code-wrong", startMismatch.State, ""); !errors.Is(err, ErrEmailMismatch) {
		t.Fatalf("expected ErrEmailMismatch when MS returns wrong email, got %v", err)
	}
	if saved, _ := db.GetAccountByID(ctx, store.DB(), acc.ID); saved.EncryptedCredentials != "" {
		t.Fatal("credentials must NOT be saved when MS email mismatches")
	}

	// P1-1 Check #4: Matching Microsoft id_token email (case-insensitive) succeeds!
	start, err := mgr.StartAuth(ctx, acc.ID, ProviderMicrosoft, "", "")
	if err != nil {
		t.Fatalf("StartAuth MS ok: %v", err)
	}
	msIDToken.Store(makeFakeIDToken(map[string]any{"email": "OUTLOOK@example.test"}))
	if _, err := mgr.CompleteCallback(ctx, ProviderMicrosoft, "ms-code", start.State, ""); err != nil {
		t.Fatalf("CompleteCallback MS: %v", err)
	}

	// 15m left (>10m lead) -> returns cached token without refreshing.
	now = now.Add(15 * time.Minute)
	tok, user, err := mgr.EnsureAccessToken(ctx, acc.ID)
	if err != nil || tok != "ms-access-initial" || !strings.EqualFold(user, "outlook@example.test") || refreshCalls.Load() != 0 {
		t.Fatalf("unexpected cached token call: tok=%q user=%q calls=%d err=%v", tok, user, refreshCalls.Load(), err)
	}

	// 21m elapsed (9m left < 10m lead) -> auto-refreshes and preserves refresh_token!
	now = now.Add(6 * time.Minute)
	tok, _, err = mgr.EnsureAccessToken(ctx, acc.ID)
	if err != nil || tok != "ms-access-refreshed" || refreshCalls.Load() != 1 {
		t.Fatalf("expected auto-refresh within 10m lead: tok=%q calls=%d err=%v", tok, refreshCalls.Load(), err)
	}

	// Advance past expiry and force refresh failure -> must mark sync_status=auth_error + write account.auth_error Outbox!
	failRefresh.Store(true)
	now = now.Add(55 * time.Minute)
	if _, _, err := mgr.EnsureAccessToken(ctx, acc.ID); !errors.Is(err, ErrRefreshFailed) {
		t.Fatalf("expected ErrRefreshFailed, got %v", err)
	}

	updatedAcc, err := db.GetAccountByID(ctx, store.DB(), acc.ID)
	if err != nil {
		t.Fatalf("GetAccountByID: %v", err)
	}
	if updatedAcc.SyncStatus != "auth_error" {
		t.Fatalf("expected sync_status=auth_error, got %q", updatedAcc.SyncStatus)
	}
	if !strings.Contains(updatedAcc.LastError, "invalid_grant") {
		t.Fatalf("expected invalid_grant in last_error, got %q", updatedAcc.LastError)
	}
	if strings.Contains(updatedAcc.LastError, "ms-refresh-1") || strings.Contains(updatedAcc.LastError, "ms-client-secret-synthetic") {
		t.Fatalf("secret leaked into last_error: %q", updatedAcc.LastError)
	}

	deliveries, err := db.QueryWebhookDeliveries(ctx, store.DB(), db.WebhookDeliveryFilter{EventType: archive.EventAccountAuthError, Limit: 200})
	if err != nil || len(deliveries) != 1 {
		t.Fatalf("expected 1 account.auth_error Outbox event, got %d err=%v", len(deliveries), err)
	}
	if deliveries[0].AccountID != acc.ID || !strings.Contains(deliveries[0].PayloadJSON, "invalid_grant") {
		t.Fatalf("unexpected outbox payload: %+v", deliveries[0])
	}

	// Repeat refresh failures while still in auth_error within 24h must NOT create push storms.
	now = now.Add(5 * time.Minute)
	if _, _, err := mgr.EnsureAccessToken(ctx, acc.ID); !errors.Is(err, ErrRefreshFailed) {
		t.Fatalf("expected repeat ErrRefreshFailed, got %v", err)
	}
	if dels, _ := db.QueryWebhookDeliveries(ctx, store.DB(), db.WebhookDeliveryFilter{EventType: archive.EventAccountAuthError, Limit: 200}); len(dels) != 1 {
		t.Fatalf("expected repeat auth_error within 24h to be deduplicated, got %d", len(dels))
	}

	// Once 24h has elapsed since last alert, allow a single reminder alert.
	now = now.Add(24 * time.Hour)
	if _, _, err := mgr.EnsureAccessToken(ctx, acc.ID); !errors.Is(err, ErrRefreshFailed) {
		t.Fatalf("expected ErrRefreshFailed after 24h, got %v", err)
	}
	if dels, _ := db.QueryWebhookDeliveries(ctx, store.DB(), db.WebhookDeliveryFilter{EventType: archive.EventAccountAuthError, Limit: 200}); len(dels) != 2 {
		t.Fatalf("expected reminder alert after 24h cooldown, got %d", len(dels))
	}
}

// P1-5 Regression: OAuth refresh failures must persist only controlled allowlisted summaries,
// never leaking Basic Auth headers, URL userinfo, or JSON-quoted secrets from error_description
// or transport errors into accounts.last_error or webhook outbox payloads.
func TestOAuthRefreshFailureNeverLeaksSecretsFromErrorDescriptionOrURL(t *testing.T) {
	ctx := context.Background()
	store, cipher := newTestStoreAndCipher(t)

	forbidden := []string{
		"c2VjcmV0X2Jhc2lj",
		"urlpass99",
		"alice:urlpass99",
		"json_pw_secret_77",
		"json_token_88",
		"synthetic-refresh-token",
		"synthetic-client-secret",
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error":             "invalid_grant",
			"error_description": `Authorization: Basic c2VjcmV0X2Jhc2lj https://alice:urlpass99@idp.example.test {"password":"json_pw_secret_77","access_token":"json_token_88"}`,
		})
	}))
	defer ts.Close()

	encCreds, err := cipher.EncryptCredentials(&crypto.AccountCredentials{
		Provider:     ProviderGoogle,
		Username:     "owner@example.test",
		AccessToken:  "expired-access",
		RefreshToken: "synthetic-refresh-token",
		Expiry:       time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	acc := &db.Account{
		Name:                 "OAuthRedactionAcc",
		Email:                "owner@example.test",
		ProviderType:         "gmail",
		AuthType:             "oauth2",
		EncryptedCredentials: encCreds,
		SyncStatus:           "ok",
	}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatal(err)
	}
	sub := &db.WebhookSubscription{
		Name:                "OAuth Alert Hook",
		URL:                 "https://hooks.example.test/oauth",
		EventsJSON:          `["account.auth_error"]`,
		Enabled:             true,
		IncludeWorkAccounts: true,
	}
	if err := db.CreateWebhookSubscription(ctx, store.DB(), sub); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	mgr := NewManager(store, cipher, Config{
		Google: ProviderConfig{
			ClientID:     "client-id",
			ClientSecret: "synthetic-client-secret",
			AuthURL:      ts.URL + "/auth",
			TokenURL:     ts.URL + "/token",
		},
		HTTPClient: ts.Client(),
		Clock:      func() time.Time { return now },
	})

	if _, _, err := mgr.EnsureAccessToken(ctx, acc.ID); !errors.Is(err, ErrRefreshFailed) {
		t.Fatalf("expected ErrRefreshFailed, got %v", err)
	}

	gotAcc, _ := db.GetAccountByID(ctx, store.DB(), acc.ID)
	if gotAcc.SyncStatus != "auth_error" || !strings.Contains(gotAcc.LastError, "invalid_grant") {
		t.Fatalf("expected controlled invalid_grant summary, got status=%q last_error=%q", gotAcc.SyncStatus, gotAcc.LastError)
	}
	dels, _ := db.QueryWebhookDeliveries(ctx, store.DB(), db.WebhookDeliveryFilter{EventType: archive.EventAccountAuthError, Limit: 200})
	if len(dels) != 1 {
		t.Fatalf("expected 1 outbox alert, got %d", len(dels))
	}
	for _, secret := range forbidden {
		if strings.Contains(gotAcc.LastError, secret) {
			t.Fatalf("secret %q leaked into accounts.last_error: %q", secret, gotAcc.LastError)
		}
		if strings.Contains(dels[0].PayloadJSON, secret) {
			t.Fatalf("secret %q leaked into outbox payload: %s", secret, dels[0].PayloadJSON)
		}
	}

	// Transport/URL error containing URL userinfo must also never leak into last_error or outbox.
	if err := db.UpdateAccountStatus(ctx, store.DB(), acc.ID, "ok", ""); err != nil {
		t.Fatal(err)
	}
	errTransport := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return nil, &url.Error{
				Op:  "Post",
				URL: "https://alice:urlpass99@proxy.example.test/token",
				Err: errors.New(`Authorization: Basic c2VjcmV0X2Jhc2lj {"password":"json_pw_secret_77"}`),
			}
		}),
	}
	mgr2 := NewManager(store, cipher, Config{
		Google: ProviderConfig{
			ClientID:     "client-id",
			ClientSecret: "synthetic-client-secret",
			AuthURL:      ts.URL + "/auth",
			TokenURL:     "https://alice:urlpass99@proxy.example.test/token",
		},
		HTTPClient: errTransport,
		Clock:      func() time.Time { return now.Add(time.Minute) },
	})
	if _, _, err := mgr2.EnsureAccessToken(ctx, acc.ID); !errors.Is(err, ErrRefreshFailed) {
		t.Fatalf("expected ErrRefreshFailed on transport error, got %v", err)
	}
	gotAcc2, _ := db.GetAccountByID(ctx, store.DB(), acc.ID)
	dels2, _ := db.QueryWebhookDeliveries(ctx, store.DB(), db.WebhookDeliveryFilter{EventType: archive.EventAccountAuthError, Limit: 200})
	if len(dels2) != 2 {
		t.Fatalf("expected 2nd outbox alert after ok->auth_error transition, got %d", len(dels2))
	}
	for _, secret := range forbidden {
		if strings.Contains(gotAcc2.LastError, secret) {
			t.Fatalf("secret %q leaked into transport last_error: %q", secret, gotAcc2.LastError)
		}
		if strings.Contains(dels2[1].PayloadJSON, secret) {
			t.Fatalf("secret %q leaked into transport outbox payload: %s", secret, dels2[1].PayloadJSON)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
