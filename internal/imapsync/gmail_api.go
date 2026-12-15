package imapsync

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const DefaultGmailAPIBaseURL = "https://gmail.googleapis.com"

var (
	errGmailUIDValidity      = errors.New("Gmail UIDValidity missing or changed")
	ErrMissingGmailMsgID     = errors.New("gmail message is missing X-GM-MSGID; refusing unsafe IMAP expunge fallback")
	ErrGmailOAuthUnavailable = errors.New("gmail oauth2 credentials unavailable; refusing unsafe IMAP expunge fallback")
)

// GmailLabelModifier abstracts Gmail REST API label removal so tests can verify exact requests via httptest.Server.
type GmailLabelModifier interface {
	RemoveInboxLabel(ctx context.Context, accessToken, xgmMsgID string) error
}

// HTTPGmailClient calls the official Gmail REST API to remove only the INBOX label while preserving All Mail.
type HTTPGmailClient struct {
	BaseURL    string
	HTTPClient *http.Client
}

// NewHTTPGmailClient constructs a production Gmail REST API client (baseURL optional; defaults to gmail.googleapis.com).
func NewHTTPGmailClient(httpClient *http.Client, baseURL string) *HTTPGmailClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 20 * time.Second}
	}
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = DefaultGmailAPIBaseURL
	}
	return &HTTPGmailClient{
		BaseURL:    baseURL,
		HTTPClient: httpClient,
	}
}

// FormatGmailMessageIDHex converts an IMAP X-GM-MSGID (64-bit unsigned decimal integer string)
// into the lowercase hexadecimal message ID required by Gmail REST API v1.
func FormatGmailMessageIDHex(xgmMsgID string) (string, error) {
	s := strings.TrimSpace(xgmMsgID)
	if s == "" {
		return "", ErrMissingGmailMsgID
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil || v == 0 {
		return "", fmt.Errorf("%w: invalid X-GM-MSGID %q", ErrMissingGmailMsgID, s)
	}
	return strconv.FormatUint(v, 16), nil
}

// RemoveInboxLabel calls POST /gmail/v1/users/me/messages/{hex(X-GM-MSGID)}/modify with {"removeLabelIds":["INBOX"]}.
func (c *HTTPGmailClient) RemoveInboxLabel(ctx context.Context, accessToken, xgmMsgID string) error {
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return ErrGmailOAuthUnavailable
	}
	hexID, err := FormatGmailMessageIDHex(xgmMsgID)
	if err != nil {
		return err
	}

	endpoint := fmt.Sprintf("%s/gmail/v1/users/me/messages/%s/modify", c.BaseURL, hexID)
	payload, err := json.Marshal(map[string][]string{
		"removeLabelIds": {"INBOX"},
	})
	if err != nil {
		return fmt.Errorf("marshal gmail modify payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build gmail modify request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("gmail modify request failed: %w", sanitizeTokenErr(err, accessToken))
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(body))
		if msg != "" {
			msg = strings.ReplaceAll(msg, accessToken, "[REDACTED]")
		}
		return fmt.Errorf("gmail modify failed (http %d): %s", resp.StatusCode, msg)
	}
	return nil
}

func sanitizeTokenErr(err error, secret string) error {
	if err == nil || secret == "" {
		return err
	}
	if !strings.Contains(err.Error(), secret) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), secret, "[REDACTED]"))
}

var (
	uidValidityPattern = regexp.MustCompile(`(?i)^\* OK \[UIDVALIDITY ([0-9]+)\]`)
	xgmFetchPattern    = regexp.MustCompile(`(?i)^\* [0-9]+ FETCH \((?:UID ([0-9]+) X-GM-MSGID ([0-9]+)|X-GM-MSGID ([0-9]+) UID ([0-9]+))\)$`)
)

// fetchGmailXGMMessageID dials a lightweight read-only IMAP query to retrieve Gmail's X-GM-MSGID for uid.
func fetchGmailXGMMessageID(ctx context.Context, addr string, tlsCfg *tls.Config, auth AuthCredentials, mailbox string, uid, validity uint32) (string, error) {
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 15 * time.Second},
		Config:    tlsCfg,
	}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return "", fmt.Errorf("dial gmail X-GM-MSGID query: %w", err)
	}
	defer conn.Close()
	return queryXGMMessageIDOverConn(ctx, conn, auth, mailbox, uid, validity)
}

func queryXGMMessageIDOverConn(ctx context.Context, conn net.Conn, auth AuthCredentials, mailbox string, uid, validity uint32) (string, error) {
	deadline := time.Now().Add(15 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	br := bufio.NewReader(conn)
	bw := bufio.NewWriter(conn)

	// 1) Read server greeting.
	if _, err := br.ReadString('\n'); err != nil {
		return "", fmt.Errorf("read imap greeting: %w", err)
	}

	sendCmd := func(tag, cmd string) ([]string, error) {
		if _, err := bw.WriteString(tag + " " + cmd + "\r\n"); err != nil {
			return nil, err
		}
		if err := bw.Flush(); err != nil {
			return nil, err
		}
		var lines []string
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return lines, err
			}
			trimmed := strings.TrimRight(line, "\r\n")
			if strings.HasPrefix(trimmed, tag+" ") {
				rest := strings.TrimPrefix(trimmed, tag+" ")
				if !strings.HasPrefix(strings.ToUpper(rest), "OK") {
					return lines, fmt.Errorf("imap command %s failed: %s", tag, rest)
				}
				return lines, nil
			}
			// Handle continuation challenge on XOAUTH2 failure cleanly.
			if strings.HasPrefix(trimmed, "+") {
				_, _ = bw.WriteString("\r\n")
				_ = bw.Flush()
				continue
			}
			lines = append(lines, trimmed)
		}
	}

	// 2) Authenticate.
	switch strings.ToLower(strings.TrimSpace(auth.AuthType)) {
	case "oauth2":
		raw := fmt.Sprintf("user=%s\x01auth=Bearer %s\x01\x01", auth.Username, auth.AccessToken)
		b64 := base64.StdEncoding.EncodeToString([]byte(raw))
		if _, err := sendCmd("G1", "AUTHENTICATE XOAUTH2 "+b64); err != nil {
			return "", fmt.Errorf("xoauth2 auth for X-GM-MSGID: %w", sanitizeTokenErr(err, auth.AccessToken))
		}
	default:
		if _, err := sendCmd("G1", fmt.Sprintf("LOGIN %s %s", quoteIMAPString(auth.Username), quoteIMAPString(auth.Password))); err != nil {
			return "", fmt.Errorf("login for X-GM-MSGID: %w", sanitizeTokenErr(err, auth.Password))
		}
	}

	// 3) Select mailbox read-only (EXAMINE) and query X-GM-MSGID.
	if mailbox == "" {
		mailbox = "INBOX"
	}
	examined, err := sendCmd("G2", "EXAMINE "+quoteIMAPString(mailbox))
	if err != nil {
		return "", err
	}
	// This is a separate connection. The mailbox may have been recreated since Select.
	var remoteValidity string
	for _, line := range examined {
		if m := uidValidityPattern.FindStringSubmatch(line); m != nil {
			remoteValidity = m[1]
		}
	}
	if validity == 0 || remoteValidity != strconv.FormatUint(uint64(validity), 10) {
		return "", errGmailUIDValidity
	}
	lines, err := sendCmd("G3", fmt.Sprintf("UID FETCH %d (X-GM-MSGID)", uid))
	_, _ = sendCmd("G4", "LOGOUT")
	if err != nil {
		return "", err
	}

	for _, l := range lines {
		// UID FETCH includes UID even when it wasn't explicitly requested.
		m := xgmFetchPattern.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		gotUID, id := m[1], m[2]
		if gotUID == "" { // X-GM-MSGID preceded UID.
			gotUID, id = m[4], m[3]
		}
		if gotUID == strconv.FormatUint(uint64(uid), 10) {
			return id, nil
		}
	}
	return "", ErrMissingGmailMsgID
}

func quoteIMAPString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}
