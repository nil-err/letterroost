package smtpsend

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/oauth"
)

// SMTPAuth holds decrypted/refreshed runtime authentication material for SMTP dialing.
type SMTPAuth struct {
	AuthType    string // "password" | "oauth2"
	Username    string
	Password    string
	AccessToken string
}

// SMTPClient abstracts an authenticated outbound SMTP session.
type SMTPClient interface {
	Send(ctx context.Context, envelopeFrom string, rcptTo []string, raw io.Reader) error
	Close() error
}

// SMTPDialer establishes and authenticates an SMTPClient for an account.
// Both the production go-smtp adapter and mock/fake dialers implement this interface.
type SMTPDialer interface {
	Dial(ctx context.Context, account *db.Account, auth SMTPAuth) (SMTPClient, error)
}

// CredentialResolver resolves encrypted password credentials or auto-refreshes OAuth2 tokens for SMTP.
type CredentialResolver struct {
	cipher *crypto.Cipher
	oauth  *oauth.Manager
}

// NewCredentialResolver creates a credential resolver backed by AES-256-GCM cipher and OAuth2 manager.
func NewCredentialResolver(cipher *crypto.Cipher, oauthMgr *oauth.Manager) *CredentialResolver {
	return &CredentialResolver{
		cipher: cipher,
		oauth:  oauthMgr,
	}
}

// Resolve decrypts or refreshes runtime SMTP credentials for account.
func (r *CredentialResolver) Resolve(ctx context.Context, account *db.Account) (SMTPAuth, error) {
	if account == nil {
		return SMTPAuth{}, ErrSMTPNotConfigured
	}
	if strings.EqualFold(strings.TrimSpace(account.SyncStatus), "disabled") {
		return SMTPAuth{}, ErrAccountDisabled
	}
	if strings.TrimSpace(account.SMTPHost) == "" || strings.TrimSpace(account.EncryptedCredentials) == "" {
		return SMTPAuth{}, ErrSMTPNotConfigured
	}

	authType := strings.ToLower(strings.TrimSpace(account.AuthType))
	if authType == "oauth2" {
		if r.oauth == nil {
			return SMTPAuth{}, errors.New("oauth manager is not configured")
		}
		tok, username, err := r.oauth.EnsureAccessToken(ctx, account.ID)
		if err != nil {
			return SMTPAuth{}, err
		}
		if username == "" {
			username = strings.TrimSpace(account.Email)
		}
		return SMTPAuth{
			AuthType:    "oauth2",
			Username:    username,
			AccessToken: tok,
		}, nil
	}

	if r.cipher == nil {
		return SMTPAuth{}, errors.New("credential cipher is not configured")
	}
	creds, err := r.cipher.DecryptCredentials(account.EncryptedCredentials)
	if err != nil {
		return SMTPAuth{}, fmt.Errorf("decrypt smtp credentials: %w", err)
	}
	username := strings.TrimSpace(creds.Username)
	if username == "" {
		username = strings.TrimSpace(account.Email)
	}
	if username == "" || creds.Password == "" {
		return SMTPAuth{}, ErrSMTPNotConfigured
	}
	return SMTPAuth{
		AuthType: "password",
		Username: username,
		Password: creds.Password,
	}, nil
}

// TLSMode controls whether GoSMTPDialer uses Implicit TLS (SMTPS) or STARTTLS.
type TLSMode int

const (
	// TLSModeAuto selects Implicit TLS for port 465 and mandatory STARTTLS for all other ports (e.g. 587).
	TLSModeAuto TLSMode = iota
	// TLSModeImplicit forces Implicit TLS (SMTPS) regardless of port (useful for testing or custom ports).
	TLSModeImplicit
	// TLSModeStartTLS forces mandatory STARTTLS upgrade regardless of port.
	TLSModeStartTLS
)

// GoSMTPDialer dials real SMTP servers using github.com/emersion/go-smtp:
//   - Port 465 (or TLSModeImplicit): Implicit TLS (SMTPS)
//   - Port 587 (or TLSModeStartTLS): Mandatory STARTTLS upgrade
//   - Supports SASL PLAIN, LOGIN, and XOAUTH2 (for Gmail & Outlook OAuth2)
type GoSMTPDialer struct {
	DialTimeout       time.Duration
	CommandTimeout    time.Duration
	SubmissionTimeout time.Duration
	TLSConfig         *tls.Config
	TLSMode           TLSMode
	LocalName         string
}

// NewGoSMTPDialer creates a production go-smtp dialer with secure TLS 1.2+ defaults.
func NewGoSMTPDialer() *GoSMTPDialer {
	return &GoSMTPDialer{
		DialTimeout:       30 * time.Second,
		CommandTimeout:    30 * time.Second,
		SubmissionTimeout: 2 * time.Minute,
		LocalName:         "mailhub.local",
	}
}

// Dial establishes an encrypted SMTP connection and authenticates using XOAUTH2, PLAIN, or LOGIN.
func (d *GoSMTPDialer) Dial(ctx context.Context, account *db.Account, auth SMTPAuth) (SMTPClient, error) {
	if account == nil || strings.TrimSpace(account.SMTPHost) == "" {
		return nil, ErrSMTPNotConfigured
	}
	host := strings.TrimSpace(account.SMTPHost)
	port := account.SMTPPort
	if port <= 0 {
		port = 465
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))

	dialTimeout := d.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = 30 * time.Second
	}
	tlsCfg := &tls.Config{
		ServerName: host,
		MinVersion: tls.VersionTLS12,
	}
	if d.TLSConfig != nil {
		tlsCfg = d.TLSConfig.Clone()
		if tlsCfg.ServerName == "" {
			tlsCfg.ServerName = host
		}
	}

	netDialer := &net.Dialer{Timeout: dialTimeout}
	var (
		c    *smtp.Client
		conn net.Conn
		err  error
	)

	useImplicitTLS := d.TLSMode == TLSModeImplicit || (d.TLSMode == TLSModeAuto && port == 465)

	if useImplicitTLS {
		// Implicit TLS (SMTPS).
		tlsDialer := &tls.Dialer{
			NetDialer: netDialer,
			Config:    tlsCfg,
		}
		conn, err = tlsDialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("dial smtps %s: %w", addr, err)
		}
		c = smtp.NewClient(conn)
	} else {
		// STARTTLS (e.g. port 587). Always require TLS before authenticating.
		conn, err = netDialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("dial smtp %s: %w", addr, err)
		}
		c, err = smtp.NewClientStartTLS(conn, tlsCfg)
		if err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("smtp starttls %s: %w", addr, err)
		}
	}

	if d.CommandTimeout > 0 {
		c.CommandTimeout = d.CommandTimeout
	}
	if d.SubmissionTimeout > 0 {
		c.SubmissionTimeout = d.SubmissionTimeout
	}

	localName := strings.TrimSpace(d.LocalName)
	if localName == "" {
		localName = "mailhub.local"
	}
	// Run EHLO with explicit localName on both Implicit TLS and post-STARTTLS connections
	// so server AUTH capabilities are loaded under TLS with a valid FQDN EHLO identity.
	if err := c.Hello(localName); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("smtp ehlo %s: %w", addr, err)
	}

	// Authenticate via XOAUTH2 / PLAIN / LOGIN.
	saslClient, err := selectSASLClient(c, auth)
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	if err := c.Auth(saslClient); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("smtp auth (%s): %w", auth.AuthType, sanitizeAuthError(err, auth.Password, auth.AccessToken))
	}

	return &goSMTPClient{
		client: c,
		conn:   conn,
	}, nil
}

func selectSASLClient(c *smtp.Client, auth SMTPAuth) (sasl.Client, error) {
	switch strings.ToLower(strings.TrimSpace(auth.AuthType)) {
	case "oauth2":
		if strings.TrimSpace(auth.Username) == "" || strings.TrimSpace(auth.AccessToken) == "" {
			return nil, errors.New("smtp oauth2 username and access token are required")
		}
		return newXOAUTH2Client(auth.Username, auth.AccessToken), nil
	default:
		if strings.TrimSpace(auth.Username) == "" || auth.Password == "" {
			return nil, errors.New("smtp username and password are required")
		}
		// Prefer PLAIN when advertised; fall back to LOGIN when server only advertises LOGIN (e.g. some enterprise/QQ MTAs).
		if c.SupportsAuth(sasl.Plain) {
			return sasl.NewPlainClient("", auth.Username, auth.Password), nil
		}
		if c.SupportsAuth(sasl.Login) {
			return sasl.NewLoginClient(auth.Username, auth.Password), nil
		}
		return sasl.NewPlainClient("", auth.Username, auth.Password), nil
	}
}

type goSMTPClient struct {
	client *smtp.Client
	conn   net.Conn
	closed bool
}

func (g *goSMTPClient) Send(ctx context.Context, envelopeFrom string, rcptTo []string, raw io.Reader) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && g.conn != nil {
		_ = g.conn.SetDeadline(deadline)
		defer func() { _ = g.conn.SetDeadline(time.Time{}) }()
	}

	var opts *smtp.MailOptions
	if !isASCIIString(envelopeFrom) || !allASCIIStrings(rcptTo) {
		opts = &smtp.MailOptions{UTF8: true}
	}
	if err := g.client.Mail(envelopeFrom, opts); err != nil {
		return err
	}
	for _, addr := range rcptTo {
		if err := g.client.Rcpt(addr, nil); err != nil {
			return err
		}
	}
	w, err := g.client.Data()
	if err != nil {
		return err
	}
	if _, err := io.Copy(w, raw); err != nil {
		return err
	}
	// w.Close() sends the terminating <CRLF>.<CRLF> and awaits the server's 250 OK.
	// - An explicit *smtp.SMTPError (4xx/5xx) means the server definitively rejected the message.
	// - Any non-SMTPError I/O failure (EOF/timeout/reset) means delivery outcome is ambiguous.
	if err := w.Close(); err != nil {
		var smtpErr *smtp.SMTPError
		if errors.As(err, &smtpErr) {
			return err
		}
		return fmt.Errorf("%w: %v", ErrSMTPDeliveryAmbiguous, err)
	}

	// IRREVERSIBLE DELIVERY BOUNDARY: server accepted DATA (250 OK).
	// QUIT is strictly best-effort; a QUIT error or post-DATA disconnect MUST NEVER mark the send as failed.
	if qerr := g.client.Quit(); qerr != nil {
		slog.Default().Warn("smtp QUIT failed after DATA 250 OK; treating message as delivered", "error", qerr)
	}
	return nil
}

func isASCIIString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func allASCIIStrings(list []string) bool {
	for _, s := range list {
		if !isASCIIString(s) {
			return false
		}
	}
	return true
}

func (g *goSMTPClient) Close() error {
	if g.closed {
		return nil
	}
	g.closed = true
	return g.client.Close()
}

// xoauth2Client implements Google / Microsoft SMTP SASL XOAUTH2 authentication.
type xoauth2Client struct {
	username    string
	accessToken string
}

func newXOAUTH2Client(username, accessToken string) sasl.Client {
	return &xoauth2Client{
		username:    username,
		accessToken: accessToken,
	}
}

func (x *xoauth2Client) Start() (string, []byte, error) {
	ir := fmt.Sprintf("user=%s\x01auth=Bearer %s\x01\x01", x.username, x.accessToken)
	return "XOAUTH2", []byte(ir), nil
}

func (x *xoauth2Client) Next(_ []byte) ([]byte, error) {
	return []byte{}, nil
}

func sanitizeAuthError(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, s := range secrets {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "[REDACTED]")
		}
	}
	return errors.New(msg)
}
