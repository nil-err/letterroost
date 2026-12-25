package smtpsend

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/mimeparse"
	"github.com/nil-err/letterroost/internal/oauth"
	"github.com/nil-err/letterroost/internal/storage"
)

// ---------- 1. Identity & Custom From Resolver Tests ----------

func TestResolveFromIdentityDomainWhitelistAndCRLF(t *testing.T) {
	purelyAcc := &db.Account{
		ID:                     "acc_pm",
		Name:                   "example.org",
		Email:                  "owner@example.org",
		AllowCustomFrom:        true,
		AllowedFromDomainsJSON: `["example.org", "mail.example.org"]`,
	}
	strictAcc := &db.Account{
		ID:                     "acc_work",
		Name:                   "WorkMail",
		Email:                  "worker@corp.test",
		AllowCustomFrom:        false,
		AllowedFromDomainsJSON: `["corp.test"]`,
	}
	emptyWhitelistAcc := &db.Account{
		ID:                     "acc_empty",
		Name:                   "EmptyDomain",
		Email:                  "owner@empty.test",
		AllowCustomFrom:        true,
		AllowedFromDomainsJSON: `[]`,
	}

	identities := []*db.AccountIdentity{
		{
			ID:          "idn_def",
			AccountID:   purelyAcc.ID,
			Email:       "owner@example.org",
			DisplayName: "示例用户",
			ReplyTo:     "reply@example.org",
			Signature:   "Best regards,\nHan",
			IsDefault:   true,
		},
		{
			ID:          "idn_bill",
			AccountID:   purelyAcc.ID,
			Email:       "billing@example.org",
			DisplayName: "Billing Desk",
			ReplyTo:     "finance@example.org",
			Signature:   "Billing Team",
		},
	}

	// Default identity when from_address omitted.
	res, err := ResolveFrom(purelyAcc, identities, "", "", "")
	if err != nil || res.Address != "owner@example.org" || res.DisplayName != "示例用户" || res.ReplyTo != "reply@example.org" || res.IsCustom {
		t.Fatalf("default resolve unexpected: %+v err=%v", res, err)
	}

	// Explicit configured identity match.
	res, err = ResolveFrom(purelyAcc, identities, "BILLING@example.org", "", "")
	if err != nil || res.Address != "BILLING@example.org" || res.DisplayName != "Billing Desk" || res.ReplyTo != "finance@example.org" || res.IsCustom {
		t.Fatalf("preset identity resolve unexpected: %+v err=%v", res, err)
	}

	// Dynamic Purelymail custom alias in whitelisted domain.
	res, err = ResolveFrom(purelyAcc, identities, "amazon@example.org", "", "")
	if err != nil || res.Address != "amazon@example.org" || !res.IsCustom || res.DisplayName != "示例用户" {
		t.Fatalf("custom alias resolve unexpected: %+v err=%v", res, err)
	}

	// Subdomain only allowed if explicitly listed.
	res, err = ResolveFrom(purelyAcc, identities, "ops@mail.example.org", "Ops", "")
	if err != nil || res.Address != "ops@mail.example.org" || res.DisplayName != "Ops" || !res.IsCustom {
		t.Fatalf("explicitly listed subdomain resolve unexpected: %+v err=%v", res, err)
	}
	if _, err := ResolveFrom(purelyAcc, identities, "ops@sub.example.org", "", ""); !errors.Is(err, ErrDomainNotAllowed) {
		t.Fatalf("expected ErrDomainNotAllowed for unlisted subdomain, got %v", err)
	}
	if _, err := ResolveFrom(purelyAcc, identities, "spoof@evil-example.org.test", "", ""); !errors.Is(err, ErrDomainNotAllowed) {
		t.Fatalf("expected ErrDomainNotAllowed for lookalike domain, got %v", err)
	}
	if _, err := ResolveFrom(purelyAcc, identities, "spoof@gmail.example.org", "", ""); !errors.Is(err, ErrDomainNotAllowed) {
		t.Fatalf("expected ErrDomainNotAllowed for unauthorized domain, got %v", err)
	}

	// Empty allowed_from_domains must reject custom From even when allow_custom_from=true.
	if _, err := ResolveFrom(emptyWhitelistAcc, nil, "any@empty.test", "", ""); !errors.Is(err, ErrDomainNotAllowed) {
		t.Fatalf("expected ErrDomainNotAllowed when whitelist is empty, got %v", err)
	}

	// Account with allow_custom_from=false allows primary email, rejects unconfigured alias.
	res, err = ResolveFrom(strictAcc, nil, "worker@corp.test", "Worker", "")
	if err != nil || res.Address != "worker@corp.test" || res.IsCustom {
		t.Fatalf("strict account primary email failed: %+v err=%v", res, err)
	}
	if _, err := ResolveFrom(strictAcc, nil, "alias@corp.test", "", ""); !errors.Is(err, ErrCustomFromNotAllowed) {
		t.Fatalf("expected ErrCustomFromNotAllowed on strict account, got %v", err)
	}

	// CRLF header injection MUST be rejected on every field.
	if _, err := ResolveFrom(purelyAcc, identities, "ok@example.org\r\nBcc: evil@attacker.test", "", ""); !errors.Is(err, ErrHeaderInjection) {
		t.Fatalf("expected ErrHeaderInjection for from_address CRLF, got %v", err)
	}
	if _, err := ResolveFrom(purelyAcc, identities, "owner@example.org", "Bad\nName", ""); !errors.Is(err, ErrHeaderInjection) {
		t.Fatalf("expected ErrHeaderInjection for from_name LF, got %v", err)
	}
	if _, err := ResolveFrom(purelyAcc, identities, "owner@example.org", "", "r@example.org\r\nX-Inject: 1"); !errors.Is(err, ErrHeaderInjection) {
		t.Fatalf("expected ErrHeaderInjection for reply_to CRLF, got %v", err)
	}
}

// ---------- 2. Smart Reply-From Priority Tests ----------

func TestSuggestReplyFromFullPriorityOrder(t *testing.T) {
	acc := &db.Account{
		ID:                     "acc_pm",
		Name:                   "example.org",
		Email:                  "owner@example.org",
		AllowCustomFrom:        true,
		AllowedFromDomainsJSON: `["example.org"]`,
	}
	identities := []*db.AccountIdentity{
		{
			ID:          "idn_def",
			AccountID:   acc.ID,
			Email:       "owner@example.org",
			DisplayName: "Demo Default",
			Signature:   "Default Sig",
			IsDefault:   true,
		},
		{
			ID:          "idn_preset",
			AccountID:   acc.ID,
			Email:       "github@example.org",
			DisplayName: "Demo GitHub",
			ReplyTo:     "gh-reply@example.org",
			Signature:   "GH Sig",
		},
	}

	// 1) Delivered-To takes highest priority over X-Original-To, Envelope-To, To, Cc.
	s1 := SuggestReplyFrom(acc, identities, ReplySourceMessage{
		DeliveredTo: []string{"delivered-alias@example.org"},
		XOriginalTo: []string{"xorig@example.org"},
		EnvelopeTo:  []string{"env@example.org"},
		To:          []mimeparse.Address{{Address: "github@example.org"}},
		CC:          []mimeparse.Address{{Address: "cc@example.org"}},
	})
	if s1.Address != "delivered-alias@example.org" || s1.MatchSource != "delivered_to" || !s1.IsCustom || s1.DisplayName != "Demo Default" || s1.Signature != "Default Sig" {
		t.Fatalf("priority 1 (Delivered-To) failed: %+v", s1)
	}

	// 2) X-Original-To wins when Delivered-To is absent or unrelated domain.
	s2 := SuggestReplyFrom(acc, identities, ReplySourceMessage{
		DeliveredTo: []string{"forwarder@other-domain.test"},
		XOriginalTo: []string{"github@example.org"},
		EnvelopeTo:  []string{"env@example.org"},
		To:          []mimeparse.Address{{Address: "to@example.org"}},
	})
	if s2.Address != "github@example.org" || s2.MatchSource != "x_original_to" || s2.IsCustom || s2.DisplayName != "Demo GitHub" || s2.ReplyTo != "gh-reply@example.org" || s2.Signature != "GH Sig" {
		t.Fatalf("priority 2 (X-Original-To preset identity) failed: %+v", s2)
	}

	// 3) Envelope-To wins when Delivered-To & X-Original-To do not match.
	s3 := SuggestReplyFrom(acc, identities, ReplySourceMessage{
		EnvelopeTo: []string{"env-alias@example.org"},
		To:         []mimeparse.Address{{Address: "to-alias@example.org"}},
		CC:         []mimeparse.Address{{Address: "cc-alias@example.org"}},
	})
	if s3.Address != "env-alias@example.org" || s3.MatchSource != "envelope_to" || !s3.IsCustom {
		t.Fatalf("priority 3 (Envelope-To) failed: %+v", s3)
	}

	// 4) To wins over Cc.
	s4 := SuggestReplyFrom(acc, identities, ReplySourceMessage{
		To: []mimeparse.Address{{Address: "external@example.com"}, {Address: "stripe@example.org"}},
		CC: []mimeparse.Address{{Address: "cc-alias@example.org"}},
	})
	if s4.Address != "stripe@example.org" || s4.MatchSource != "to" || !s4.IsCustom {
		t.Fatalf("priority 4 (To) failed: %+v", s4)
	}

	// 5) Cc matches when only Cc has an address belonging to the account.
	s5 := SuggestReplyFrom(acc, identities, ReplySourceMessage{
		To: []mimeparse.Address{{Address: "list@example.com"}},
		CC: []mimeparse.Address{{Address: "newsletter@example.org"}},
	})
	if s5.Address != "newsletter@example.org" || s5.MatchSource != "cc" || !s5.IsCustom {
		t.Fatalf("priority 5 (Cc) failed: %+v", s5)
	}

	// 6) Fallback to default Identity when nothing matches.
	s6 := SuggestReplyFrom(acc, identities, ReplySourceMessage{
		To: []mimeparse.Address{{Address: "mailing-list@list.test"}},
	})
	if s6.Address != "owner@example.org" || s6.MatchSource != "default_identity" || s6.DisplayName != "Demo Default" || s6.IdentityID != "idn_def" {
		t.Fatalf("priority 6 (default identity fallback) failed: %+v", s6)
	}

	// 7) Fallback to account.Email when no identities exist.
	s7 := SuggestReplyFrom(acc, nil, ReplySourceMessage{
		To: []mimeparse.Address{{Address: "other@list.test"}},
	})
	if s7.Address != "owner@example.org" || s7.MatchSource != "account_email" {
		t.Fatalf("priority 7 (account email fallback) failed: %+v", s7)
	}

	// 8) Non-custom account ignores unconfigured alias in Delivered-To and matches configured identity in To.
	strictAcc := &db.Account{
		ID:              "acc_strict",
		Name:            "Gmail",
		Email:           "main@gmail.test",
		AllowCustomFrom: false,
	}
	strictIdns := []*db.AccountIdentity{
		{ID: "idn_s1", AccountID: strictAcc.ID, Email: "alias@gmail.test", DisplayName: "Strict Alias"},
	}
	s8 := SuggestReplyFrom(strictAcc, strictIdns, ReplySourceMessage{
		DeliveredTo: []string{"random@gmail.test"},
		To:          []mimeparse.Address{{Address: "alias@gmail.test"}},
	})
	if s8.Address != "alias@gmail.test" || s8.MatchSource != "to" || s8.DisplayName != "Strict Alias" {
		t.Fatalf("strict account should skip unconfigured Delivered-To and match preset identity in To: %+v", s8)
	}

	// 9) ExtractReplySourceFromMessage extracts distinct X-Original-To & Reply-To from raw EML.
	rawEML := "X-Original-To: shop@example.org\r\n" +
		"Envelope-To: env@example.org\r\n" +
		"Reply-To: Support Team <support@vendor.test>\r\n" +
		"From: noreply@vendor.test\r\n" +
		"To: customer@other.test\r\n" +
		"Subject: Order\r\n\r\nHello\r\n"
	extracted := ExtractReplySourceFromMessage(&db.Message{
		DeliveredTo: "shop@example.org",
		XOriginalTo: "shop@example.org",
		EnvelopeTo:  "env@example.org",
	}, strings.NewReader(rawEML))
	s9 := SuggestReplyFrom(acc, identities, extracted)
	if s9.Address != "shop@example.org" || s9.MatchSource != "x_original_to" {
		t.Fatalf("expected raw EML X-Original-To extraction with exact match_source, got %+v", s9)
	}
	if len(extracted.ReplyTo) != 1 || extracted.ReplyTo[0].Address != "support@vendor.test" {
		t.Fatalf("expected Reply-To extracted from raw EML, got %+v", extracted.ReplyTo)
	}
}

// ---------- 3. RFC 5322 MIME Composer Tests ----------

func TestComposeMIMERFC5322ThreadingAttachmentsNoBCCLeakAndCRLFGuard(t *testing.T) {
	dt := time.Date(2026, 12, 8, 10, 30, 0, 0, time.UTC)
	comp, err := ComposeMIME(ComposeInput{
		From:       mimeparse.Address{Name: "示例用户", Address: "billing@example.org"},
		ReplyTo:    "finance@example.org",
		To:         []mimeparse.Address{{Name: "张三", Address: "zhang@example.com"}},
		Cc:         []mimeparse.Address{{Address: "cc@example.com"}},
		Bcc:        []mimeparse.Address{{Name: "Secret Auditor", Address: "secret-bcc@hidden.test"}},
		Subject:    "Re: 2026年Q4报销发票核对",
		TextBody:   "请查收附件中的发票明细。",
		HTMLBody:   "<p>请查收<strong>附件</strong>中的发票明细。</p>",
		InReplyTo:  "<parent-2@example.com>",
		References: []string{"<root-1@example.com>", "<parent-2@example.com>", "<root-1@example.com>"},
		Date:       dt,
		Attachments: []AttachmentPayload{
			{
				Filename:    "发票_2026.pdf",
				ContentType: "application/pdf",
				Data:        []byte("%PDF-1.4 synthetic pdf bytes"),
			},
			{
				Filename:    "notes.txt",
				ContentType: "text/plain",
				Data:        []byte("plain attachment"),
			},
		},
	})
	if err != nil {
		t.Fatalf("ComposeMIME: %v", err)
	}

	// Envelope alignment: MAIL FROM == resolved From; RCPT TO includes To + Cc + Bcc.
	if comp.EnvelopeFrom != "billing@example.org" {
		t.Fatalf("unexpected EnvelopeFrom: %q", comp.EnvelopeFrom)
	}
	if !strings.HasSuffix(comp.MessageID, "@example.org>") || !strings.HasPrefix(comp.MessageID, "<") {
		t.Fatalf("Message-ID must use From domain: %q", comp.MessageID)
	}
	if len(comp.RcptTo) != 3 {
		t.Fatalf("expected 3 RCPT TO recipients (To+Cc+Bcc), got %v", comp.RcptTo)
	}

	// CRITICAL SECURITY INVARIANT: Bcc MUST NOT appear ANYWHERE in outgoing wire RFC 5322 bytes!
	rawStr := string(comp.Raw)
	if strings.Contains(strings.ToLower(rawStr), "secret-bcc@hidden.test") || strings.Contains(strings.ToLower(rawStr), "bcc:") {
		t.Fatalf("CRITICAL SECURITY FAILURE: Bcc leaked into outgoing MIME payload!\n%s", rawStr)
	}

	// Round-trip parse with mimeparse to verify RFC 2047 Chinese headers, threading, bodies, and attachments.
	parsed := mimeparse.ParseBytes(comp.Raw)
	if parsed.MessageID != comp.MessageID {
		t.Fatalf("parsed Message-ID %q != %q", parsed.MessageID, comp.MessageID)
	}
	if parsed.InReplyTo != "<parent-2@example.com>" {
		t.Fatalf("unexpected In-Reply-To: %q", parsed.InReplyTo)
	}
	if len(parsed.References) != 2 || parsed.References[0] != "<root-1@example.com>" || parsed.References[1] != "<parent-2@example.com>" {
		t.Fatalf("unexpected deduplicated References: %v", parsed.References)
	}
	if parsed.Subject != "Re: 2026年Q4报销发票核对" {
		t.Fatalf("RFC 2047 subject round-trip mismatch: %q", parsed.Subject)
	}
	if len(parsed.From) != 1 || parsed.From[0].Name != "示例用户" || parsed.From[0].Address != "billing@example.org" {
		t.Fatalf("RFC 2047 From round-trip mismatch: %+v", parsed.From)
	}
	if !strings.Contains(parsed.TextBody, "请查收附件中的发票明细") || !strings.Contains(parsed.HTMLBody, "<strong>附件</strong>") {
		t.Fatalf("multipart/alternative bodies mismatch: text=%q html=%q", parsed.TextBody, parsed.HTMLBody)
	}
	if len(parsed.Attachments) != 2 {
		t.Fatalf("expected 2 attachments, got %+v", parsed.Attachments)
	}

	// CRLF injection tests across Subject, To, Cc, Bcc, and attachment filename.
	crlfCases := []ComposeInput{
		{From: mimeparse.Address{Address: "a@example.org"}, To: []mimeparse.Address{{Address: "b@example.com"}}, Subject: "OK\r\nBcc: evil@x.test"},
		{From: mimeparse.Address{Address: "a@example.org"}, To: []mimeparse.Address{{Name: "Bad\nName", Address: "b@example.com"}}, Subject: "OK"},
		{From: mimeparse.Address{Address: "a@example.org"}, Cc: []mimeparse.Address{{Address: "c@example.com\r\nX: 1"}}, Subject: "OK"},
		{From: mimeparse.Address{Address: "a@example.org"}, Bcc: []mimeparse.Address{{Address: "b@example.com\nX: 1"}}, Subject: "OK"},
		{From: mimeparse.Address{Address: "a@example.org"}, To: []mimeparse.Address{{Address: "b@example.com"}}, Subject: "OK", Attachments: []AttachmentPayload{{Filename: "a\r\n.txt", Data: []byte("x")}}},
	}
	for i, tc := range crlfCases {
		if _, err := ComposeMIME(tc); !errors.Is(err, ErrHeaderInjection) {
			t.Fatalf("CRLF case %d: expected ErrHeaderInjection, got %v", i, err)
		}
	}

	// No recipients must fail with ErrNoRecipients.
	if _, err := ComposeMIME(ComposeInput{From: mimeparse.Address{Address: "a@example.org"}, Subject: "No rcpt"}); !errors.Is(err, ErrNoRecipients) {
		t.Fatalf("expected ErrNoRecipients, got %v", err)
	}
}

// ---------- 4. Wire-Level Fake SMTP Server Tests (Implicit TLS 465 / STARTTLS 587 / PLAIN / LOGIN / XOAUTH2) ----------

type capturedSMTPMail struct {
	AuthMech string
	AuthUser string
	AuthCred string
	MailFrom string
	RcptTo   []string
	Data     []byte
}

type fakeSMTPBackend struct {
	mu           sync.Mutex
	allowedMechs []string
	expectUser   string
	expectSecret string // password or access token
	failData     bool
	received     []capturedSMTPMail
}

func (b *fakeSMTPBackend) NewSession(_ *smtp.Conn) (smtp.Session, error) {
	return &fakeSMTPSession{be: b}, nil
}

type fakeSMTPSession struct {
	be       *fakeSMTPBackend
	authed   bool
	authMech string
	authUser string
	authCred string
	mailFrom string
	rcptTo   []string
}

func (s *fakeSMTPSession) AuthMechanisms() []string {
	return s.be.allowedMechs
}

func (s *fakeSMTPSession) Auth(mech string) (sasl.Server, error) {
	switch mech {
	case sasl.Plain:
		return sasl.NewPlainServer(func(_, username, password string) error {
			if username != s.be.expectUser || password != s.be.expectSecret {
				return smtp.ErrAuthFailed
			}
			s.authed = true
			s.authMech = sasl.Plain
			s.authUser = username
			s.authCred = password
			return nil
		}), nil
	case sasl.Login:
		return &fakeLoginServer{onAuth: func(u, p string) error {
			if u != s.be.expectUser || p != s.be.expectSecret {
				return smtp.ErrAuthFailed
			}
			s.authed = true
			s.authMech = sasl.Login
			s.authUser = u
			s.authCred = p
			return nil
		}}, nil
	case "XOAUTH2":
		return &fakeXOAUTH2Server{onAuth: func(u, tok string) error {
			if u != s.be.expectUser || tok != s.be.expectSecret {
				return smtp.ErrAuthFailed
			}
			s.authed = true
			s.authMech = "XOAUTH2"
			s.authUser = u
			s.authCred = tok
			return nil
		}}, nil
	default:
		return nil, smtp.ErrAuthUnsupported
	}
}

func (s *fakeSMTPSession) Mail(from string, _ *smtp.MailOptions) error {
	if !s.authed {
		return smtp.ErrAuthRequired
	}
	s.mailFrom = from
	return nil
}

func (s *fakeSMTPSession) Rcpt(to string, _ *smtp.RcptOptions) error {
	if !s.authed {
		return smtp.ErrAuthRequired
	}
	s.rcptTo = append(s.rcptTo, to)
	return nil
}

func (s *fakeSMTPSession) Data(r io.Reader) error {
	if !s.authed {
		return smtp.ErrAuthRequired
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if s.be.failData {
		return &smtp.SMTPError{Code: 550, Message: "simulated remote rejection"}
	}
	s.be.mu.Lock()
	s.be.received = append(s.be.received, capturedSMTPMail{
		AuthMech: s.authMech,
		AuthUser: s.authUser,
		AuthCred: s.authCred,
		MailFrom: s.mailFrom,
		RcptTo:   append([]string(nil), s.rcptTo...),
		Data:     b,
	})
	s.be.mu.Unlock()
	return nil
}

func (s *fakeSMTPSession) Reset() {
	s.mailFrom = ""
	s.rcptTo = nil
}

func (s *fakeSMTPSession) Logout() error { return nil }

type fakeLoginServer struct {
	step   int
	user   string
	onAuth func(user, pass string) error
}

func (l *fakeLoginServer) Next(resp []byte) ([]byte, bool, error) {
	switch l.step {
	case 0:
		l.step = 1
		if len(resp) > 0 {
			l.user = string(resp)
			l.step = 2
			return []byte("Password:"), false, nil
		}
		return []byte("Username:"), false, nil
	case 1:
		l.user = string(resp)
		l.step = 2
		return []byte("Password:"), false, nil
	case 2:
		l.step = 3
		return nil, true, l.onAuth(l.user, string(resp))
	default:
		return nil, true, sasl.ErrUnexpectedClientResponse
	}
}

type fakeXOAUTH2Server struct {
	onAuth func(user, token string) error
}

func (x *fakeXOAUTH2Server) Next(resp []byte) ([]byte, bool, error) {
	// Format: user=<user>\x01auth=Bearer <token>\x01\x01
	parts := strings.Split(string(resp), "\x01")
	var user, token string
	for _, p := range parts {
		if strings.HasPrefix(p, "user=") {
			user = strings.TrimPrefix(p, "user=")
		} else if strings.HasPrefix(p, "auth=Bearer ") {
			token = strings.TrimPrefix(p, "auth=Bearer ")
		}
	}
	return nil, true, x.onAuth(user, token)
}

func generateTestTLSConfig(t *testing.T) (serverTLS *tls.Config, clientTLS *tls.Config) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-1 * time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	cert := tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
	}
	x509Cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("ParseCertificate: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(x509Cert)
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
		&tls.Config{RootCAs: pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}
}

func startFakeSMTPServer(t *testing.T, be *fakeSMTPBackend, implicitTLS bool) (host string, port int, clientTLS *tls.Config) {
	t.Helper()
	srvTLS, cliTLS := generateTestTLSConfig(t)
	s := smtp.NewServer(be)
	s.Domain = "localhost"
	s.TLSConfig = srvTLS
	s.AllowInsecureAuth = false

	var ln net.Listener
	var err error
	if implicitTLS {
		ln, err = tls.Listen("tcp", "127.0.0.1:0", srvTLS)
	} else {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		t.Fatalf("listen fake smtp: %v", err)
	}

	go func() {
		_ = s.Serve(ln)
	}()
	t.Cleanup(func() {
		_ = s.Close()
		_ = ln.Close()
	})

	h, pStr, _ := net.SplitHostPort(ln.Addr().String())
	p, _ := strconv.Atoi(pStr)
	return h, p, cliTLS
}

func TestFakeSMTPEndToEndImplicitTLSStartTLSLoginAndXOAUTH2(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()

	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "mailhub.sqlite"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()
	storageMgr, err := storage.NewManager(dataDir)
	if err != nil {
		t.Fatalf("storage.NewManager: %v", err)
	}
	defer storageMgr.Close()
	keyB64, _ := crypto.GenerateKeyBase64()
	cipher, _ := crypto.NewFromString(keyB64)
	eng := archive.NewEngine(store, storageMgr)

	// Create a webhook subscription listening for mail.sent to verify Outbox emission.
	if err := db.CreateWebhookSubscription(ctx, store.DB(), &db.WebhookSubscription{
		Name:       "Sent Listener",
		URL:        "https://hooks.example.test/sent",
		Enabled:    true,
		EventsJSON: `["mail.sent"]`,
	}); err != nil {
		t.Fatalf("CreateWebhookSubscription: %v", err)
	}

	// --- Subtest A: Implicit TLS (465 semantics) + PLAIN + Purelymail custom alias + Bcc stripped + Sent archived ---
	t.Run("ImplicitTLS_PLAIN_PurelymailCustomAlias", func(t *testing.T) {
		be := &fakeSMTPBackend{
			allowedMechs: []string{sasl.Plain},
			expectUser:   "owner@example.org",
			expectSecret: "purely-app-pass",
		}
		host, port, cliTLS := startFakeSMTPServer(t, be, true)

		enc, _ := cipher.EncryptCredentials(&crypto.AccountCredentials{
			Username: "owner@example.org",
			Password: "purely-app-pass",
		})
		acc := &db.Account{
			Name:                   "example.org",
			Email:                  "owner@example.org",
			ProviderType:           "purelymail",
			SMTPHost:               host,
			SMTPPort:               port,
			AuthType:               "password",
			EncryptedCredentials:   enc,
			AllowCustomFrom:        true,
			AllowedFromDomainsJSON: `["example.org"]`,
		}
		if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
			t.Fatalf("CreateAccount: %v", err)
		}

		dialer := NewGoSMTPDialer()
		dialer.TLSConfig = cliTLS
		dialer.TLSMode = TLSModeImplicit
		svc := NewService(store, storageMgr, eng, dialer, NewCredentialResolver(cipher, nil),
			WithClock(func() time.Time { return time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC) }))

		res, err := svc.SendDirect(ctx, SendRequest{
			AccountID:   acc.ID,
			FromAddress: "billing@example.org",
			FromName:    "示例用户账单",
			To:          []mimeparse.Address{{Address: "vendor@example.com"}},
			Cc:          []mimeparse.Address{{Address: "acct@example.com"}},
			Bcc:         []mimeparse.Address{{Address: "hidden-bcc@example.net"}},
			Subject:     "Purelymail 动态别名实测",
			TextBody:    "通过 billing@example.org 发出。",
		})
		if err != nil {
			t.Fatalf("SendDirect failed: %v", err)
		}

		be.mu.Lock()
		if len(be.received) != 1 {
			t.Fatalf("expected 1 SMTP delivery, got %d", len(be.received))
		}
		got := be.received[0]
		be.mu.Unlock()

		if got.AuthMech != sasl.Plain {
			t.Fatalf("expected PLAIN auth, got %q", got.AuthMech)
		}
		if got.MailFrom != "billing@example.org" {
			t.Fatalf("MAIL FROM alignment broken: got %q want billing@example.org", got.MailFrom)
		}
		if len(got.RcptTo) != 3 {
			t.Fatalf("expected 3 RCPT TO (including Bcc), got %v", got.RcptTo)
		}
		if strings.Contains(strings.ToLower(string(got.Data)), "hidden-bcc@example.net") || strings.Contains(strings.ToLower(string(got.Data)), "bcc:") {
			t.Fatalf("CRITICAL: Bcc leaked onto SMTP wire!\n%s", string(got.Data))
		}

		// Verify Sent atomic archival + DB status + Outbox mail.sent.
		if !res.Message.IsSent || res.Message.State != db.StateRemoteRemoved || res.Message.InboxActive {
			t.Fatalf("unexpected archived Sent flags: %+v", res.Message)
		}
		if !strings.HasPrefix(res.Message.ArchiveRelPath, "archive/example.org/Sent/2026/2026-12/") {
			t.Fatalf("unexpected Sent archive path: %q", res.Message.ArchiveRelPath)
		}
		if err := storageMgr.VerifyArchive(res.Message.ArchiveRelPath, res.Message.ContentSHA256, res.Message.RawSize); err != nil {
			t.Fatalf("VerifyArchive Sent failed: %v", err)
		}
		if !strings.Contains(res.Message.BCCJSON, "hidden-bcc@example.net") {
			t.Fatalf("expected local DB BCC metadata preserved, got %q", res.Message.BCCJSON)
		}
		deliveries, err := db.QueryWebhookDeliveries(ctx, store.DB(), db.WebhookDeliveryFilter{EventType: archive.EventMailSent, Limit: 200})
		if err != nil || len(deliveries) != 1 || deliveries[0].MessageID != res.Message.ID {
			t.Fatalf("expected 1 mail.sent Outbox event, got %+v err=%v", deliveries, err)
		}
	})

	// --- Subtest B: STARTTLS (587 semantics) + LOGIN-only server ---
	t.Run("STARTTLS_LOGIN", func(t *testing.T) {
		be := &fakeSMTPBackend{
			allowedMechs: []string{sasl.Login},
			expectUser:   "corpuser@corp.test",
			expectSecret: "corp-smtp-pass",
		}
		host, port, cliTLS := startFakeSMTPServer(t, be, false)

		enc, _ := cipher.EncryptCredentials(&crypto.AccountCredentials{
			Username: "corpuser@corp.test",
			Password: "corp-smtp-pass",
		})
		acc := &db.Account{
			Name:                 "WorkMail",
			Email:                "corpuser@corp.test",
			ProviderType:         "workmail",
			SMTPHost:             host,
			SMTPPort:             port,
			AuthType:             "password",
			Sensitivity:          db.SensitivityWork,
			EncryptedCredentials: enc,
		}
		if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
			t.Fatalf("CreateAccount: %v", err)
		}

		dialer := NewGoSMTPDialer()
		dialer.TLSConfig = cliTLS
		dialer.TLSMode = TLSModeStartTLS
		svc := NewService(store, storageMgr, eng, dialer, NewCredentialResolver(cipher, nil))

		if _, err := svc.SendDirect(ctx, SendRequest{
			AccountID: acc.ID,
			To:        []mimeparse.Address{{Address: "colleague@corp.test"}},
			Subject:   "STARTTLS LOGIN Test",
			TextBody:  "Hello via STARTTLS + LOGIN",
		}); err != nil {
			t.Fatalf("STARTTLS LOGIN send failed: %v", err)
		}

		be.mu.Lock()
		defer be.mu.Unlock()
		if len(be.received) != 1 || be.received[0].AuthMech != sasl.Login {
			t.Fatalf("expected 1 LOGIN delivery, got %+v", be.received)
		}
	})

	// --- Subtest C: STARTTLS (587) + XOAUTH2 + Automatic OAuth2 Refresh ---
	t.Run("STARTTLS_XOAUTH2_AutoRefresh", func(t *testing.T) {
		var refreshHits atomic.Int32
		fakeOAuthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			refreshHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "fresh-xoauth2-smtp-token",
				"token_type":   "Bearer",
				"expires_in":   3600,
			})
		}))
		defer fakeOAuthSrv.Close()

		now := time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC)
		oauthMgr := oauth.NewManager(store, cipher, oauth.Config{
			Microsoft: oauth.ProviderConfig{
				ClientID:     "ms-client-id",
				ClientSecret: "ms-client-secret",
				TokenURL:     fakeOAuthSrv.URL + "/token",
			},
			HTTPClient: fakeOAuthSrv.Client(),
			Clock:      func() time.Time { return now },
		})

		be := &fakeSMTPBackend{
			allowedMechs: []string{"XOAUTH2"},
			expectUser:   "outlookuser@outlook.test",
			expectSecret: "fresh-xoauth2-smtp-token",
		}
		host, port, cliTLS := startFakeSMTPServer(t, be, false)

		encExpired, _ := cipher.EncryptCredentials(&crypto.AccountCredentials{
			Username:     "outlookuser@outlook.test",
			Provider:     oauth.ProviderMicrosoft,
			AccessToken:  "stale-expired-token",
			RefreshToken: "valid-refresh-token",
			Expiry:       now.Add(-5 * time.Minute),
		})
		acc := &db.Account{
			Name:                 "Outlook",
			Email:                "outlookuser@outlook.test",
			ProviderType:         "microsoft",
			SMTPHost:             host,
			SMTPPort:             port,
			AuthType:             "oauth2",
			EncryptedCredentials: encExpired,
		}
		if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
			t.Fatalf("CreateAccount Outlook: %v", err)
		}

		dialer := NewGoSMTPDialer()
		dialer.TLSConfig = cliTLS
		dialer.TLSMode = TLSModeStartTLS
		svc := NewService(store, storageMgr, eng, dialer, NewCredentialResolver(cipher, oauthMgr), WithClock(func() time.Time { return now }))

		if _, err := svc.SendDirect(ctx, SendRequest{
			AccountID: acc.ID,
			To:        []mimeparse.Address{{Address: "friend@example.com"}},
			Subject:   "XOAUTH2 Test",
			TextBody:  "Sent after automatic OAuth2 token refresh",
		}); err != nil {
			t.Fatalf("XOAUTH2 send failed: %v", err)
		}
		if refreshHits.Load() != 1 {
			t.Fatalf("expected 1 OAuth2 refresh hit, got %d", refreshHits.Load())
		}
		be.mu.Lock()
		defer be.mu.Unlock()
		if len(be.received) != 1 || be.received[0].AuthMech != "XOAUTH2" || be.received[0].AuthCred != "fresh-xoauth2-smtp-token" {
			t.Fatalf("expected XOAUTH2 with refreshed token, got %+v", be.received)
		}
	})
}

// ---------- 5. Draft Send, Attachment Cleanup, Idempotency, Compose Context & Optional Async IMAP APPEND ----------

type mockSentAppender struct {
	mu       sync.Mutex
	calls    int
	failNext bool
	lastRaw  []byte
}

func (m *mockSentAppender) AppendSent(_ context.Context, _ *db.Account, raw []byte, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	m.lastRaw = append([]byte(nil), raw...)
	if m.failNext {
		return errors.New("simulated remote IMAP APPEND failure")
	}
	return nil
}

func TestSendDraftAttachmentsCleanupIdempotencyAndComposeContext(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "mailhub.sqlite"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()
	storageMgr, err := storage.NewManager(dataDir)
	if err != nil {
		t.Fatalf("storage.NewManager: %v", err)
	}
	defer storageMgr.Close()
	keyB64, _ := crypto.GenerateKeyBase64()
	cipher, _ := crypto.NewFromString(keyB64)
	eng := archive.NewEngine(store, storageMgr)

	be := &fakeSMTPBackend{
		allowedMechs: []string{sasl.Plain},
		expectUser:   "owner@example.org",
		expectSecret: "pm-secret",
	}
	host, port, cliTLS := startFakeSMTPServer(t, be, true)

	enc, _ := cipher.EncryptCredentials(&crypto.AccountCredentials{Username: "owner@example.org", Password: "pm-secret"})
	acc := &db.Account{
		Name:                   "example.org",
		Email:                  "owner@example.org",
		ProviderType:           "purelymail",
		SMTPHost:               host,
		SMTPPort:               port,
		AuthType:               "password",
		EncryptedCredentials:   enc,
		AllowCustomFrom:        true,
		AllowedFromDomainsJSON: `["example.org"]`,
		AppendSentIMAP:         true, // exercise optional async IMAP APPEND
	}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	if err := db.CreateIdentityAtomic(ctx, store, &db.AccountIdentity{
		AccountID:   acc.ID,
		Email:       "owner@example.org",
		DisplayName: "Demo Main",
		Signature:   "Cheers,\nHan",
		IsDefault:   true,
	}); err != nil {
		t.Fatalf("CreateIdentityAtomic: %v", err)
	}

	// Ingest an original multipart message with an attachment to test compose-context (reply_all + forward) and forwarding its attachment.
	origComposed, err := ComposeMIME(ComposeInput{
		From:       mimeparse.Address{Name: "Alice", Address: "alice@partner.test"},
		To:         []mimeparse.Address{{Address: "project@example.org"}, {Address: "bob@partner.test"}},
		Cc:         []mimeparse.Address{{Address: "owner@example.org"}, {Address: "carol@partner.test"}},
		Subject:    "Project Proposal",
		TextBody:   "Please review attached spec.",
		MessageID:  "<orig-100@partner.test>",
		References: []string{"<root-001@partner.test>"},
		Date:       time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC),
		Attachments: []AttachmentPayload{
			{Filename: "spec.pdf", ContentType: "application/pdf", Data: []byte("ORIGINAL-SPEC-PDF-DATA")},
		},
	})
	if err != nil {
		t.Fatalf("compose orig: %v", err)
	}
	// Prepend Delivered-To header so Smart Reply-From matches project@example.org.
	origRaw := append([]byte("Delivered-To: project@example.org\r\n"), origComposed.Raw...)
	origIng, err := eng.IngestLocal(ctx, archive.IngestRequest{
		AccountID: acc.ID,
		Raw:       bytes.NewReader(origRaw),
	})
	if err != nil {
		t.Fatalf("IngestLocal orig: %v", err)
	}
	origAtts, _ := db.ListAttachmentsByMessage(ctx, store.DB(), origIng.Message.ID)
	if len(origAtts) != 1 {
		t.Fatalf("expected 1 original attachment, got %d", len(origAtts))
	}

	// 1) Verify BuildComposeContext for reply_all: Smart Reply-From == project@example.org, self excluded from CC, References chained!
	replyAllCtx, err := BuildComposeContext(ctx, store, storageMgr, origIng.Message.ID, db.DraftModeReplyAll)
	if err != nil {
		t.Fatalf("BuildComposeContext reply_all: %v", err)
	}
	if replyAllCtx.SuggestedFrom.Address != "project@example.org" || replyAllCtx.SuggestedFrom.MatchSource != "delivered_to" {
		t.Fatalf("unexpected reply_all Smart Reply-From: %+v", replyAllCtx.SuggestedFrom)
	}
	if replyAllCtx.Subject != "Re: Project Proposal" || replyAllCtx.InReplyTo != "<orig-100@partner.test>" {
		t.Fatalf("unexpected reply_all subject/in_reply_to: %q / %q", replyAllCtx.Subject, replyAllCtx.InReplyTo)
	}
	if len(replyAllCtx.References) != 2 || replyAllCtx.References[0] != "<root-001@partner.test>" || replyAllCtx.References[1] != "<orig-100@partner.test>" {
		t.Fatalf("unexpected reply_all references: %v", replyAllCtx.References)
	}
	// CC must contain bob and carol, and MUST exclude project@example.org & owner@example.org!
	ccSet := make(map[string]bool)
	for _, c := range replyAllCtx.CC {
		ccSet[c.Address] = true
	}
	if !ccSet["bob@partner.test"] || !ccSet["carol@partner.test"] || ccSet["project@example.org"] || ccSet["owner@example.org"] {
		t.Fatalf("reply_all CC self-exclusion broken: %+v", replyAllCtx.CC)
	}

	// 2) Verify BuildComposeContext for forward exposes original attachments & Fwd: subject.
	fwdCtx, err := BuildComposeContext(ctx, store, storageMgr, origIng.Message.ID, db.DraftModeForward)
	if err != nil {
		t.Fatalf("BuildComposeContext forward: %v", err)
	}
	if fwdCtx.Subject != "Fwd: Project Proposal" || len(fwdCtx.ForwardAttachments) != 1 || fwdCtx.ForwardAttachments[0].Filename != "spec.pdf" {
		t.Fatalf("unexpected forward context: %+v", fwdCtx)
	}

	// 3) Create a draft with BOTH an uploaded attachment AND the forwarded original attachment, then SendDraft with idempotency_key.
	drf := &db.Draft{
		AccountID:              acc.ID,
		FromAddress:            "project@example.org",
		FromName:               "Demo Project",
		Mode:                   db.DraftModeForward,
		ToJSON:                 mimeparse.FormatAddressesJSON([]mimeparse.Address{{Address: "reviewer@partner.test"}}),
		Subject:                fwdCtx.Subject,
		TextBody:               "FYI forwarding spec + addendum.",
		ForwardSourceMessageID: origIng.Message.ID,
	}
	if err := db.CreateDraft(ctx, store.DB(), drf); err != nil {
		t.Fatalf("CreateDraft: %v", err)
	}
	relUp, szUp, err := storageMgr.WriteDraftAttachment(drf.ID, "datt_up1", "addendum.txt", strings.NewReader("ADDENDUM-TEXT"), 1024)
	if err != nil {
		t.Fatalf("WriteDraftAttachment: %v", err)
	}
	if err := db.InsertDraftAttachment(ctx, store.DB(), &db.DraftAttachment{
		ID:             "datt_up1",
		DraftID:        drf.ID,
		Filename:       "addendum.txt",
		ContentType:    "text/plain",
		Size:           szUp,
		StorageRelPath: relUp,
	}); err != nil {
		t.Fatalf("InsertDraftAttachment uploaded: %v", err)
	}
	if err := db.InsertDraftAttachment(ctx, store.DB(), &db.DraftAttachment{
		ID:                 "datt_fwd1",
		DraftID:            drf.ID,
		Filename:           origAtts[0].Filename,
		ContentType:        origAtts[0].ContentType,
		Size:               origAtts[0].Size,
		SourceMessageID:    origIng.Message.ID,
		SourceAttachmentID: origAtts[0].ID,
	}); err != nil {
		t.Fatalf("InsertDraftAttachment forwarded: %v", err)
	}

	// Even if optional async IMAP APPEND fails, SendDraft MUST still succeed!
	appender := &mockSentAppender{failNext: true}
	dialer := NewGoSMTPDialer()
	dialer.TLSConfig = cliTLS
	dialer.TLSMode = TLSModeImplicit
	svc := NewService(store, storageMgr, eng, dialer, NewCredentialResolver(cipher, nil), WithSentAppender(appender))

	sendRes, err := svc.SendDraft(ctx, drf.ID, "idem-draft-key-1")
	if err != nil {
		t.Fatalf("SendDraft failed: %v", err)
	}
	svc.WaitBackground()

	if sendRes.Deduplicated {
		t.Fatal("first SendDraft should not be marked deduplicated")
	}
	appender.mu.Lock()
	appendCalls := appender.calls
	appender.mu.Unlock()
	if appendCalls != 1 {
		t.Fatalf("expected 1 optional async AppendSent attempt, got %d", appendCalls)
	}

	// Verify both attachments reached SMTP and were archived cleanly.
	sentAtts, err := db.ListAttachmentsByMessage(ctx, store.DB(), sendRes.Message.ID)
	if err != nil || len(sentAtts) != 2 {
		t.Fatalf("expected 2 attachments on sent message, got %+v err=%v", sentAtts, err)
	}

	// Draft row and temp attachment dir MUST be cleaned up, while original archive file remains 100% intact!
	if _, err := db.GetDraftByID(ctx, store.DB(), drf.ID); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("expected draft deleted after send, got err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "drafts", drf.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected draft temp dir removed after send, got err=%v", err)
	}
	if err := storageMgr.VerifyArchive(origIng.Message.ArchiveRelPath, origIng.Message.ContentSHA256, origIng.Message.RawSize); err != nil {
		t.Fatalf("original forwarded message archive must remain untouched: %v", err)
	}

	// 4) Idempotency retry with SAME draftID + SAME idempotency_key returns cached Sent message WITHOUT dialing SMTP again!
	retryRes, err := svc.SendDraft(ctx, drf.ID, "idem-draft-key-1")
	if err != nil {
		t.Fatalf("idempotent retry SendDraft failed: %v", err)
	}
	if !retryRes.Deduplicated || retryRes.Message.ID != sendRes.Message.ID {
		t.Fatalf("expected deduplicated cached Sent message %s, got %+v", sendRes.Message.ID, retryRes)
	}
	be.mu.Lock()
	totalDelivered := len(be.received)
	be.mu.Unlock()
	if totalDelivered != 1 {
		t.Fatalf("CRITICAL: idempotency retry sent a duplicate email over SMTP! delivered=%d", totalDelivered)
	}
}

// Verify subject Re:/Fwd: does not double-stack.
func TestSubjectPrefixNoDoubleStack(t *testing.T) {
	if got := ensureReplySubject("Re: Hello"); got != "Re: Hello" {
		t.Fatalf("double Re: %q", got)
	}
	if got := ensureReplySubject("RE: Hello"); got != "RE: Hello" {
		t.Fatalf("double RE: %q", got)
	}
	if got := ensureReplySubject("回复：报销"); got != "回复：报销" {
		t.Fatalf("double Chinese reply: %q", got)
	}
	if got := ensureForwardSubject("Fwd: Spec"); got != "Fwd: Spec" {
		t.Fatalf("double Fwd: %q", got)
	}
	if got := ensureForwardSubject("Fw: Spec"); got != "Fw: Spec" {
		t.Fatalf("double Fw: %q", got)
	}
	if got := ensureForwardSubject("转发: 资料"); got != "转发: 资料" {
		t.Fatalf("double Chinese forward: %q", got)
	}
	if got := fmt.Sprintf("%s|%s", ensureReplySubject("Topic"), ensureForwardSubject("Topic")); got != "Re: Topic|Fwd: Topic" {
		t.Fatalf("unexpected fresh prefixes: %q", got)
	}
}

// ---------- 6. Round 1 Review Regression Tests (P0-1, P1-2, P1-3) ----------

type rawSMTPFaultMode int

const (
	rawSMTPNormal rawSMTPFaultMode = iota
	rawSMTPDropAfterData250
	rawSMTPDropBeforeData250
	rawSMTPRejectData550Once
)

type rawFakeSMTPS struct {
	mode          atomic.Int32
	dialCount     atomic.Int32
	dataDelivered atomic.Int32
	rejectOnce    atomic.Bool
}

func startRawSMTPSServer(t *testing.T, mode rawSMTPFaultMode) (host string, port int, clientTLS *tls.Config, srv *rawFakeSMTPS) {
	t.Helper()
	srvTLS, cliTLS := generateTestTLSConfig(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", srvTLS)
	if err != nil {
		t.Fatalf("tls.Listen: %v", err)
	}

	ctrl := &rawFakeSMTPS{}
	ctrl.mode.Store(int32(mode))
	if mode == rawSMTPRejectData550Once {
		ctrl.rejectOnce.Store(true)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			ctrl.dialCount.Add(1)
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				handleRawSMTPConn(c, ctrl)
			}(conn)
		}
	}()

	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})

	h, pStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	p, err := strconv.Atoi(pStr)
	if err != nil {
		t.Fatalf("Atoi port: %v", err)
	}
	return h, p, cliTLS, ctrl
}

func handleRawSMTPConn(c net.Conn, ctrl *rawFakeSMTPS) {
	_ = c.SetDeadline(time.Now().Add(15 * time.Second))
	r := bufio.NewReader(c)
	writeLine := func(s string) bool {
		_, err := io.WriteString(c, s+"\r\n")
		return err == nil
	}
	if !writeLine("220 fake-raw-smtp.local ESMTP ready") {
		return
	}
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.TrimRight(line, "\r\n")
		upper := strings.ToUpper(cmd)
		switch {
		case strings.HasPrefix(upper, "EHLO "):
			if !writeLine("250-fake-raw-smtp.local") || !writeLine("250 AUTH PLAIN") {
				return
			}
		case strings.HasPrefix(upper, "AUTH PLAIN"):
			if !writeLine("235 2.7.0 Authentication successful") {
				return
			}
		case strings.HasPrefix(upper, "MAIL FROM:"):
			if !writeLine("250 2.1.0 OK") {
				return
			}
		case strings.HasPrefix(upper, "RCPT TO:"):
			if !writeLine("250 2.1.5 OK") {
				return
			}
		case upper == "DATA":
			if !writeLine("354 Start mail input; end with <CRLF>.<CRLF>") {
				return
			}
			for {
				dline, derr := r.ReadString('\n')
				if derr != nil {
					return
				}
				if dline == ".\r\n" || dline == ".\n" {
					break
				}
			}
			switch rawSMTPFaultMode(ctrl.mode.Load()) {
			case rawSMTPRejectData550Once:
				if ctrl.rejectOnce.Swap(false) {
					_ = writeLine("550 5.7.1 Simulated definitive DATA rejection")
					continue
				}
				ctrl.dataDelivered.Add(1)
				if !writeLine("250 2.0.0 OK queued") {
					return
				}
			case rawSMTPDropBeforeData250:
				// Server received DATA dot (and may have queued it) but TCP drops BEFORE 250 OK.
				ctrl.dataDelivered.Add(1)
				return
			case rawSMTPDropAfterData250:
				// Server explicitly acknowledges 250 OK for DATA, then abruptly closes TCP before QUIT!
				ctrl.dataDelivered.Add(1)
				_ = writeLine("250 2.0.0 OK queued")
				return
			default:
				ctrl.dataDelivered.Add(1)
				if !writeLine("250 2.0.0 OK queued") {
					return
				}
			}
		case upper == "QUIT":
			_ = writeLine("221 2.0.0 Bye")
			return
		case upper == "RSET":
			if !writeLine("250 OK") {
				return
			}
		default:
			if !writeLine("502 Command not implemented") {
				return
			}
		}
	}
}

func setupTestSendEnv(t *testing.T, smtpHost string, smtpPort int, clientTLS *tls.Config) (*db.Store, *storage.Manager, *archive.Engine, *Service, *db.Account) {
	t.Helper()
	ctx := context.Background()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "mailhub.sqlite"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	storageMgr, err := storage.NewManager(dataDir)
	if err != nil {
		t.Fatalf("storage.NewManager: %v", err)
	}
	t.Cleanup(func() { _ = storageMgr.Close() })

	keyB64, err := crypto.GenerateKeyBase64()
	if err != nil {
		t.Fatalf("GenerateKeyBase64: %v", err)
	}
	cipher, err := crypto.NewFromString(keyB64)
	if err != nil {
		t.Fatalf("crypto.NewFromString: %v", err)
	}
	eng := archive.NewEngine(store, storageMgr)

	enc, err := cipher.EncryptCredentials(&crypto.AccountCredentials{
		Username: "owner@example.org",
		Password: "secret-password",
	})
	if err != nil {
		t.Fatalf("EncryptCredentials: %v", err)
	}
	acc := &db.Account{
		Name:                   "example.org",
		Email:                  "owner@example.org",
		ProviderType:           "purelymail",
		SMTPHost:               smtpHost,
		SMTPPort:               smtpPort,
		AuthType:               "password",
		EncryptedCredentials:   enc,
		AllowCustomFrom:        true,
		AllowedFromDomainsJSON: `["example.org"]`,
	}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	dialer := NewGoSMTPDialer()
	dialer.TLSConfig = clientTLS
	dialer.TLSMode = TLSModeImplicit
	svc := NewService(store, storageMgr, eng, dialer, NewCredentialResolver(cipher, nil))
	return store, storageMgr, eng, svc, acc
}

// P0-1 Regression 1: Once SMTP DATA receives 250 OK, a QUIT error or abrupt TCP disconnect
// MUST NOT fail the send, and retrying with the same idempotency_key MUST NOT re-send SMTP.
func TestSMTPData250ThenQuitDisconnectSucceedsAndNoResend(t *testing.T) {
	ctx := context.Background()
	host, port, cliTLS, fakeSrv := startRawSMTPSServer(t, rawSMTPDropAfterData250)
	store, storageMgr, _, svc, acc := setupTestSendEnv(t, host, port, cliTLS)

	req := SendRequest{
		AccountID:      acc.ID,
		FromAddress:    "alias@example.org",
		To:             []mimeparse.Address{{Address: "peer@example.com"}},
		Subject:        "QUIT drop after DATA 250 OK",
		TextBody:       "Must succeed without duplicate delivery.",
		IdempotencyKey: "idem-quit-drop-001",
	}

	res1, err := svc.SendDirect(ctx, req)
	if err != nil {
		t.Fatalf("expected SendDirect to succeed when QUIT disconnects after DATA 250 OK, got err=%v", err)
	}
	if res1.Deduplicated || res1.Message == nil || !res1.Message.IsSent {
		t.Fatalf("unexpected first send result: %+v", res1)
	}
	if err := storageMgr.VerifyArchive(res1.Message.ArchiveRelPath, res1.Message.ContentSHA256, res1.Message.RawSize); err != nil {
		t.Fatalf("VerifyArchive Sent failed: %v", err)
	}
	idemRec, err := db.GetSendIdempotency(ctx, store.DB(), "idem-quit-drop-001")
	if err != nil || idemRec.Status != db.SendIdempotencySent || idemRec.MessageID != res1.Message.ID {
		t.Fatalf("expected send_idempotency='sent', got %+v err=%v", idemRec, err)
	}

	// Retry with the same idempotency_key: must return cached Sent message with ZERO extra SMTP delivery.
	res2, err := svc.SendDirect(ctx, req)
	if err != nil {
		t.Fatalf("idempotent retry failed: %v", err)
	}
	if !res2.Deduplicated || res2.Message.ID != res1.Message.ID {
		t.Fatalf("expected deduplicated cached message %s, got %+v", res1.Message.ID, res2)
	}
	if got := fakeSrv.dataDelivered.Load(); got != 1 {
		t.Fatalf("CRITICAL: expected exactly 1 SMTP DATA delivery, got %d", got)
	}
	if got := fakeSrv.dialCount.Load(); got != 1 {
		t.Fatalf("expected exactly 1 SMTP dial, got %d", got)
	}
}

// P0-1 Regression 2: If SMTP DATA succeeds (250 OK) and local Sent archival fails on the first attempt,
// send_idempotency MUST remain in irreversible 'delivered_pending_archive' (never 'failed'), and retrying
// with the same idempotency_key MUST NOT dial SMTP again while recovering local Sent archival cleanly.
func TestSMTPData250ThenLocalArchiveFailureRetryRecoversWithoutResend(t *testing.T) {
	ctx := context.Background()
	host, port, cliTLS, fakeSrv := startRawSMTPSServer(t, rawSMTPNormal)
	store, storageMgr, eng, svc, acc := setupTestSendEnv(t, host, port, cliTLS)

	// Fail the very first local Sent archive attempt, then allow recovery to succeed.
	var archiveCalls atomic.Int32
	svc.ingestSentFn = func(ctx context.Context, req archive.IngestRequest) (*archive.IngestResult, error) {
		if archiveCalls.Add(1) == 1 {
			return nil, errors.New("simulated transient local Sent archive failure")
		}
		return eng.IngestLocal(ctx, req)
	}

	drf := &db.Draft{
		AccountID:   acc.ID,
		FromAddress: "billing@example.org",
		FromName:    "Demo Billing",
		ToJSON:      mimeparse.FormatAddressesJSON([]mimeparse.Address{{Address: "client@example.com"}}),
		BCCJSON:     mimeparse.FormatAddressesJSON([]mimeparse.Address{{Address: "audit-bcc@example.net"}}),
		Subject:     "Invoice #42",
		TextBody:    "Please find invoice details.",
	}
	if err := db.CreateDraft(ctx, store.DB(), drf); err != nil {
		t.Fatalf("CreateDraft: %v", err)
	}
	relUp, szUp, err := storageMgr.WriteDraftAttachment(drf.ID, "datt_inv", "invoice.txt", strings.NewReader("INVOICE-42"), 1024)
	if err != nil {
		t.Fatalf("WriteDraftAttachment: %v", err)
	}
	if err := db.InsertDraftAttachment(ctx, store.DB(), &db.DraftAttachment{
		ID:             "datt_inv",
		DraftID:        drf.ID,
		Filename:       "invoice.txt",
		ContentType:    "text/plain",
		Size:           szUp,
		StorageRelPath: relUp,
	}); err != nil {
		t.Fatalf("InsertDraftAttachment: %v", err)
	}

	const idemKey = "idem-archive-fail-recover-002"

	// Attempt 1: SMTP DATA 250 OK succeeds, local archival fails.
	_, err = svc.SendDraft(ctx, drf.ID, idemKey)
	if !errors.Is(err, ErrSentArchivePending) {
		t.Fatalf("expected ErrSentArchivePending on first local archive failure, got %v", err)
	}
	if got := fakeSrv.dataDelivered.Load(); got != 1 {
		t.Fatalf("expected 1 SMTP delivery on attempt 1, got %d", got)
	}

	// Verify DB record is irreversibly 'delivered_pending_archive' (NOT 'failed') with staged tmp file.
	rec1, err := db.GetSendIdempotency(ctx, store.DB(), idemKey)
	if err != nil {
		t.Fatalf("GetSendIdempotency: %v", err)
	}
	if rec1.Status != db.SendIdempotencyDeliveredPendingArchive {
		t.Fatalf("CRITICAL: expected status=%q, got %q", db.SendIdempotencyDeliveredPendingArchive, rec1.Status)
	}
	if rec1.PendingArchiveTmpPath == "" {
		t.Fatal("expected staged pending_archive_tmp_path to be persisted")
	}
	stagedPath := rec1.PendingArchiveTmpPath
	if _, serr := os.Stat(stagedPath); serr != nil {
		t.Fatalf("expected staged tmp file %q to exist on disk: %v", stagedPath, serr)
	}

	// Build a new service as well as using a new key. The binding lives in SQLite.
	reopened := NewService(store, storageMgr, eng, svc.dialer, svc.resolver)
	res2, err := reopened.SendDraft(ctx, drf.ID, "reopened-editor-key")
	if err != nil {
		t.Fatalf("retry recovery failed: %v", err)
	}
	if got := fakeSrv.dataDelivered.Load(); got != 1 {
		t.Fatalf("retry re-sent email over SMTP: deliveries=%d", got)
	}

	if !res2.Deduplicated || res2.Message == nil || !res2.Message.IsSent || res2.Message.State != db.StateRemoteRemoved || res2.Message.InboxActive {
		t.Fatalf("unexpected recovered Sent result: %+v", res2)
	}
	if !strings.Contains(res2.Message.BCCJSON, "audit-bcc@example.net") {
		t.Fatalf("expected recovered Sent BCC metadata preserved, got %q", res2.Message.BCCJSON)
	}
	if err := storageMgr.VerifyArchive(res2.Message.ArchiveRelPath, res2.Message.ContentSHA256, res2.Message.RawSize); err != nil {
		t.Fatalf("VerifyArchive on recovered Sent failed: %v", err)
	}

	// Verify ZERO extra SMTP dials or deliveries occurred!
	if got := fakeSrv.dataDelivered.Load(); got != 1 {
		t.Fatalf("CRITICAL: retry re-sent email over SMTP! deliveries=%d", got)
	}
	if got := fakeSrv.dialCount.Load(); got != 1 {
		t.Fatalf("CRITICAL: retry dialed SMTP again! dials=%d", got)
	}

	// Verify idempotency transitioned to 'sent', staged tmp cleaned, draft & draft dir deleted.
	rec2, err := db.GetSendIdempotency(ctx, store.DB(), idemKey)
	if err != nil || rec2.Status != db.SendIdempotencySent || rec2.MessageID != res2.Message.ID || rec2.PendingArchiveTmpPath != "" {
		t.Fatalf("unexpected finalized send_idempotency: %+v err=%v", rec2, err)
	}
	if _, serr := os.Stat(stagedPath); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("expected staged tmp file %q to be discarded after recovery, got %v", stagedPath, serr)
	}
	if _, derr := db.GetDraftByID(ctx, store.DB(), drf.ID); !errors.Is(derr, db.ErrNotFound) {
		t.Fatalf("expected draft deleted after recovery, got %v", derr)
	}
	if _, derr := os.Stat(filepath.Join(storageMgr.DataDir(), "drafts", drf.ID)); !errors.Is(derr, os.ErrNotExist) {
		t.Fatalf("expected draft temp dir removed after recovery, got %v", derr)
	}

	// A retry after draft deletion still resolves against the original delivery.
	res3, err := reopened.SendDraft(ctx, drf.ID, "")
	if err != nil || !res3.Deduplicated || res3.Message.ID != res2.Message.ID {
		t.Fatalf("third retry unexpected: res=%+v err=%v", res3, err)
	}
	if got := fakeSrv.dataDelivered.Load(); got != 1 {
		t.Fatalf("expected still 1 SMTP delivery after 3rd retry, got %d", got)
	}
}

// P0-1 Regression 3: Ambiguous network drop during DATA finalization (before 250 OK) marks
// 'delivery_uncertain' and blocks re-send on retry, while an explicit SMTP 550 rejection marks
// 'failed' and allows safe retry.
func TestSMTPAmbiguousDATADropBlocksResendAndExplicit550AllowsRetry(t *testing.T) {
	ctx := context.Background()

	t.Run("AmbiguousDATADrop", func(t *testing.T) {
		host, port, cliTLS, fakeSrv := startRawSMTPSServer(t, rawSMTPDropBeforeData250)
		store, _, _, svc, acc := setupTestSendEnv(t, host, port, cliTLS)

		req := SendRequest{
			AccountID:      acc.ID,
			FromAddress:    "owner@example.org",
			To:             []mimeparse.Address{{Address: "peer@example.com"}},
			Subject:        "Ambiguous DATA drop",
			TextBody:       "Network drops before 250 OK.",
			IdempotencyKey: "idem-ambiguous-003",
		}
		if _, err := svc.SendDirect(ctx, req); !errors.Is(err, ErrSMTPDeliveryAmbiguous) {
			t.Fatalf("expected ErrSMTPDeliveryAmbiguous on EOF during DATA close, got %v", err)
		}
		rec, err := db.GetSendIdempotency(ctx, store.DB(), "idem-ambiguous-003")
		if err != nil || rec.Status != db.SendIdempotencyDeliveryUncertain {
			t.Fatalf("expected delivery_uncertain, got %+v err=%v", rec, err)
		}

		// Retry with same idempotency_key MUST NOT re-dial SMTP!
		if _, err := svc.SendDirect(ctx, req); !errors.Is(err, ErrSMTPDeliveryAmbiguous) {
			t.Fatalf("expected retry to return ErrSMTPDeliveryAmbiguous, got %v", err)
		}
		if got := fakeSrv.dialCount.Load(); got != 1 {
			t.Fatalf("CRITICAL: ambiguous DATA retry re-dialed SMTP! dials=%d", got)
		}
		if got := fakeSrv.dataDelivered.Load(); got != 1 {
			t.Fatalf("CRITICAL: ambiguous DATA retry re-sent DATA! count=%d", got)
		}
	})

	t.Run("Explicit550RejectionAllowsRetry", func(t *testing.T) {
		host, port, cliTLS, fakeSrv := startRawSMTPSServer(t, rawSMTPRejectData550Once)
		store, _, _, svc, acc := setupTestSendEnv(t, host, port, cliTLS)

		req := SendRequest{
			AccountID:      acc.ID,
			FromAddress:    "owner@example.org",
			To:             []mimeparse.Address{{Address: "peer@example.com"}},
			Subject:        "Explicit 550 then succeed",
			TextBody:       "Definitive 550 rejection should remain retryable.",
			IdempotencyKey: "idem-550-retry-004",
		}
		if _, err := svc.SendDirect(ctx, req); !errors.Is(err, ErrSMTPDeliveryFailed) || errors.Is(err, ErrSMTPDeliveryAmbiguous) {
			t.Fatalf("expected definitive ErrSMTPDeliveryFailed on 550, got %v", err)
		}
		rec, err := db.GetSendIdempotency(ctx, store.DB(), "idem-550-retry-004")
		if err != nil || rec.Status != db.SendIdempotencyFailed {
			t.Fatalf("expected status='failed' after definitive 550, got %+v err=%v", rec, err)
		}

		// Second attempt succeeds cleanly because first rejection was definitive (0 deliveries).
		res, err := svc.SendDirect(ctx, req)
		if err != nil || res.Message == nil || !res.Message.IsSent {
			t.Fatalf("expected retry after definitive 550 to succeed, got res=%+v err=%v", res, err)
		}
		if got := fakeSrv.dataDelivered.Load(); got != 1 {
			t.Fatalf("expected 1 successful delivery after retry, got %d", got)
		}
	})
}

// P1-2 Regression: HTML-only emails (>500 chars) MUST retain complete plain-text body (not 240-char snippet)
// in BOTH forward and reply compose contexts, while stripping <script>/<style> blocks and decoding entities.
func TestHTMLOnlyReplyAndForwardPreservesFullBodyOver500Chars(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "mailhub.sqlite"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()
	storageMgr, err := storage.NewManager(dataDir)
	if err != nil {
		t.Fatalf("storage.NewManager: %v", err)
	}
	defer storageMgr.Close()
	eng := archive.NewEngine(store, storageMgr)

	acc := &db.Account{
		Name:                   "example.org",
		Email:                  "owner@example.org",
		ProviderType:           "purelymail",
		AllowCustomFrom:        true,
		AllowedFromDomainsJSON: `["example.org"]`,
	}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	const tailMarker = "FINAL_PARAGRAPH_TAIL_MARKER_2026_VERIFIED"
	longPara1 := strings.Repeat("Section one detailed quarterly operations summary & review notes. ", 5)
	longPara2 := strings.Repeat("Section two architecture decisions &amp; compliance checklist items. ", 5)
	htmlOnlyRaw := strings.Join([]string{
		"From: Alice <alice@partner.test>",
		"To: owner@example.org",
		"Date: Tue, 08 Dec 2026 10:00:00 +0000",
		"Message-ID: <html-only-long-001@partner.test>",
		"Subject: Quarterly HTML Report",
		"MIME-Version: 1.0",
		`Content-Type: text/html; charset="utf-8"`,
		"",
		`<!DOCTYPE html><html><head><title>Hidden Title</title><style>body { color: #111; } .secret-css { display: none; }</style></head>` +
			`<body><!-- hidden html comment --><script>if (1 < 2) { console.log("SECRET_SCRIPT_LEAK"); }</script>` +
			`<p>` + longPara1 + `</p>` +
			`<div>` + longPara2 + `<br/>Line after break with &lt;brackets&gt; &amp; non&nbsp;breaking space.</div>` +
			`<ul><li>Action item one</li><li>Action item two: ` + tailMarker + `</li></ul>` +
			`</body></html>`,
	}, "\r\n")

	ing, err := eng.IngestLocal(ctx, archive.IngestRequest{
		AccountID: acc.ID,
		Raw:       strings.NewReader(htmlOnlyRaw),
	})
	if err != nil {
		t.Fatalf("IngestLocal html-only: %v", err)
	}
	if ing.Message.TextBody == "" || !strings.Contains(ing.Message.TextBody, tailMarker) {
		t.Fatalf("expected HTML-only email to backfill searchable TextBody containing %q, got %q", tailMarker, ing.Message.TextBody)
	}
	for _, forbidden := range []string{"SECRET_SCRIPT_LEAK", "secret-css", "Hidden Title", "hidden html comment"} {
		if strings.Contains(ing.Message.TextBody, forbidden) {
			t.Fatalf("HTML-only backfilled TextBody leaked %q: %q", forbidden, ing.Message.TextBody)
		}
	}
	if len([]rune(ing.Message.Snippet)) > 240 {
		t.Fatalf("expected Snippet to be <= 240 runes, got %d", len([]rune(ing.Message.Snippet)))
	}
	if strings.Contains(ing.Message.Snippet, tailMarker) {
		t.Fatalf("test setup error: tailMarker must be beyond 240-char snippet truncation")
	}

	// Verify BOTH forward and reply preserve complete text (>500 chars) including tailMarker,
	// with scripts/styles stripped and HTML entities decoded, both with backfilled TextBody
	// and when reading a legacy historical row whose text_body column is empty.
	for _, clearTextBody := range []bool{false, true} {
		if clearTextBody {
			if _, err := store.DB().ExecContext(ctx, `UPDATE messages SET text_body = '' WHERE id = ?`, ing.Message.ID); err != nil {
				t.Fatalf("clear legacy text_body: %v", err)
			}
		}
		for _, mode := range []string{db.DraftModeForward, db.DraftModeReply} {
			cc, err := BuildComposeContext(ctx, store, storageMgr, ing.Message.ID, mode)
			if err != nil {
				t.Fatalf("clearTextBody=%v mode=%s BuildComposeContext: %v", clearTextBody, mode, err)
			}
			if len(cc.TextBody) < 550 {
				t.Fatalf("clearTextBody=%v mode=%s: expected full body (>550 chars), got len=%d:\n%s", clearTextBody, mode, len(cc.TextBody), cc.TextBody)
			}
			if !strings.Contains(cc.TextBody, tailMarker) {
				t.Fatalf("clearTextBody=%v mode=%s: missing tail marker %q (body appears truncated):\n%s", clearTextBody, mode, tailMarker, cc.TextBody)
			}
			if !strings.Contains(cc.TextBody, "<brackets> & non breaking space.") {
				t.Fatalf("clearTextBody=%v mode=%s: expected decoded HTML entities, got:\n%s", clearTextBody, mode, cc.TextBody)
			}
			for _, forbidden := range []string{"SECRET_SCRIPT_LEAK", "secret-css", "Hidden Title", "hidden html comment"} {
				if strings.Contains(cc.TextBody, forbidden) {
					t.Fatalf("clearTextBody=%v mode=%s: forbidden non-content token %q leaked into body:\n%s", clearTextBody, mode, forbidden, cc.TextBody)
				}
			}
		}
	}
}

// P1-1 Regression: Long HTML-only emails (>64 KiB) whose indexed TextBody was capped at
// MaxIndexedHTMLTextBytes must NOT lose their tail when quoted in reply/forward compose-context,
// while genuine multipart/alternative text/plain parts retain strict priority.
func TestBuildComposeContextLongHTMLOnlyExceeds64KiBPreservesTail(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	storageMgr, err := storage.NewManager(t.TempDir())
	if err != nil {
		t.Fatalf("storage.NewManager: %v", err)
	}
	defer storageMgr.Close()

	acc := &db.Account{
		Name:         "LongHTMLReplyAcc",
		Email:        "owner@example.org",
		ProviderType: "generic",
		Sensitivity:  db.SensitivityPersonal,
	}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	eng := archive.NewEngine(store, storageMgr)

	const tailMarker = "OVER_64K_HTML_TAIL_MARKER_2026"
	hugeHTML := `<!DOCTYPE html><html><head><title>Hidden</title><body><p>` +
		strings.Repeat("Long quarterly ledger row for audit reconciliation. ", 1600) +
		`</p><p>` + tailMarker + `</p></body></html>`

	rawHTMLOnly := strings.Join([]string{
		"From: Finance <finance@partner.test>",
		"To: owner@example.org",
		"Date: Tue, 08 Dec 2026 11:00:00 +0000",
		"Message-ID: <long-html-over-64k@partner.test>",
		"Subject: Oversized HTML Ledger",
		"MIME-Version: 1.0",
		`Content-Type: text/html; charset="utf-8"`,
		"",
		hugeHTML,
	}, "\r\n")

	ing, err := eng.IngestLocal(ctx, archive.IngestRequest{
		AccountID: acc.ID,
		Raw:       strings.NewReader(rawHTMLOnly),
	})
	if err != nil {
		t.Fatalf("IngestLocal huge html-only: %v", err)
	}
	if !ing.Message.TextBodyDerived {
		t.Fatal("expected persisted text_body_derived=true for HTML-only email")
	}
	if len(ing.Message.TextBody) == 0 || len(ing.Message.TextBody) > mimeparse.MaxIndexedHTMLTextBytes {
		t.Fatalf("expected capped indexed TextBody <= %d, got %d", mimeparse.MaxIndexedHTMLTextBytes, len(ing.Message.TextBody))
	}
	if strings.Contains(ing.Message.TextBody, tailMarker) {
		t.Fatal("test setup error: tailMarker must fall beyond 64 KiB indexed TextBody cap")
	}

	// Also simulate an older/different parser backfill stored in text_body while text_body_derived=1:
	// quoting must still convert full HTMLBody rather than relying on prefix equality.
	for _, overwriteLegacyDerived := range []bool{false, true} {
		if overwriteLegacyDerived {
			if _, err := store.DB().ExecContext(ctx, `UPDATE messages SET text_body = 'LEGACY_DIFFERENT_PARSER_TEXT' WHERE id = ?`, ing.Message.ID); err != nil {
				t.Fatalf("overwrite derived text_body: %v", err)
			}
		}
		for _, mode := range []string{db.DraftModeReply, db.DraftModeForward} {
			cc, err := BuildComposeContext(ctx, store, storageMgr, ing.Message.ID, mode)
			if err != nil {
				t.Fatalf("overwrite=%v BuildComposeContext(%s): %v", overwriteLegacyDerived, mode, err)
			}
			if !strings.Contains(cc.TextBody, tailMarker) {
				t.Fatalf("overwrite=%v mode=%s lost tail beyond 64 KiB cap (len=%d)", overwriteLegacyDerived, mode, len(cc.TextBody))
			}
			if len(cc.TextBody) <= mimeparse.MaxIndexedHTMLTextBytes {
				t.Fatalf("overwrite=%v mode=%s expected complete >64 KiB quoted body, got len=%d", overwriteLegacyDerived, mode, len(cc.TextBody))
			}
		}
	}

	// Genuine multipart/alternative whose text/plain is BYTE-FOR-BYTE IDENTICAL to the 64 KiB
	// prefix of HTMLToPlainText(hugeHTML) (text_body_derived=0) MUST keep genuine text/plain
	// without substituting the full HTML tail!
	exact64KPrefix := mimeparse.HTMLToIndexedPlainText(hugeHTML, mimeparse.MaxIndexedHTMLTextBytes)
	rawAlt := strings.Join([]string{
		"From: Finance <finance@partner.test>",
		"To: owner@example.org",
		"Date: Tue, 08 Dec 2026 11:05:00 +0000",
		"Message-ID: <multipart-priority-over-64k@partner.test>",
		"Subject: Multipart With Identical 64K Prefix",
		"MIME-Version: 1.0",
		`Content-Type: multipart/alternative; boundary="mix-alt-64k"`,
		"",
		"--mix-alt-64k",
		"Content-Type: text/plain; charset=utf-8",
		"",
		exact64KPrefix,
		"--mix-alt-64k",
		"Content-Type: text/html; charset=utf-8",
		"",
		hugeHTML,
		"--mix-alt-64k--",
	}, "\r\n")

	ingAlt, err := eng.IngestLocal(ctx, archive.IngestRequest{
		AccountID: acc.ID,
		Raw:       strings.NewReader(rawAlt),
	})
	if err != nil {
		t.Fatalf("IngestLocal multipart: %v", err)
	}
	if ingAlt.Message.TextBodyDerived {
		t.Fatal("expected text_body_derived=false for genuine multipart/alternative")
	}
	ccAlt, err := BuildComposeContext(ctx, store, storageMgr, ingAlt.Message.ID, db.DraftModeReply)
	if err != nil {
		t.Fatalf("BuildComposeContext multipart reply: %v", err)
	}
	if strings.Contains(ccAlt.TextBody, tailMarker) {
		t.Fatalf("genuine text/plain (text_body_derived=0) matching 64 KiB HTML prefix was wrongly replaced with full HTML tail")
	}
	if !strings.Contains(ccAlt.TextBody, exact64KPrefix[:120]) {
		t.Fatalf("expected genuine text/plain body preserved in reply quote")
	}
}

// P1-3 Regression: Per RFC 5322 §3.6.4, when parent References is empty and parent In-Reply-To
// contains a single valid message identifier, both reply and reply_all MUST seed References
// with [parent In-Reply-To, parent Message-ID] (deduplicated).
func TestBuildReplyReferencesRFC5322InReplyToFallback(t *testing.T) {
	// Unit checks on BuildReplyReferences.
	got1 := BuildReplyReferences(nil, "<root-001@partner.test>", "<parent-002@partner.test>")
	if len(got1) != 2 || got1[0] != "<root-001@partner.test>" || got1[1] != "<parent-002@partner.test>" {
		t.Fatalf("expected [root, parent], got %v", got1)
	}

	// Deduplicate if parentInReplyTo == parentMessageID.
	gotDedup := BuildReplyReferences(nil, "<same@partner.test>", "<same@partner.test>")
	if len(gotDedup) != 1 || gotDedup[0] != "<same@partner.test>" {
		t.Fatalf("expected deduplicated [same], got %v", gotDedup)
	}

	// Multi-ID In-Reply-To MUST be ignored per RFC 5322 §3.6.4.
	gotMulti := BuildReplyReferences(nil, "<a@partner.test> <b@partner.test>", "<parent-002@partner.test>")
	if len(gotMulti) != 1 || gotMulti[0] != "<parent-002@partner.test>" {
		t.Fatalf("expected multi-ID In-Reply-To to be ignored, got %v", gotMulti)
	}

	// Non-empty parent References takes precedence over parent In-Reply-To.
	gotExisting := BuildReplyReferences([]string{"<chain-001@partner.test>"}, "<other-inreply@partner.test>", "<parent-002@partner.test>")
	if len(gotExisting) != 2 || gotExisting[0] != "<chain-001@partner.test>" || gotExisting[1] != "<parent-002@partner.test>" {
		t.Fatalf("expected existing References precedence, got %v", gotExisting)
	}

	// End-to-end BuildComposeContext verification for BOTH reply and reply_all!
	ctx := context.Background()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "mailhub.sqlite"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()
	storageMgr, err := storage.NewManager(dataDir)
	if err != nil {
		t.Fatalf("storage.NewManager: %v", err)
	}
	defer storageMgr.Close()
	eng := archive.NewEngine(store, storageMgr)

	acc := &db.Account{Name: "example.org", Email: "owner@example.org", ProviderType: "purelymail"}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	// Case A: Parent message has NO References header, single valid In-Reply-To.
	parentSingleRaw := strings.Join([]string{
		"From: Alice <alice@partner.test>",
		"To: owner@example.org, bob@partner.test",
		"Date: Tue, 08 Dec 2026 11:00:00 +0000",
		"Message-ID: <parent-single@partner.test>",
		"In-Reply-To: <grandparent-001@partner.test>",
		"Subject: Re: Thread without References",
		"",
		"Hello there",
	}, "\r\n")
	ingSingle, err := eng.IngestLocal(ctx, archive.IngestRequest{
		AccountID: acc.ID,
		Raw:       strings.NewReader(parentSingleRaw),
	})
	if err != nil {
		t.Fatalf("IngestLocal parentSingle: %v", err)
	}

	for _, mode := range []string{db.DraftModeReply, db.DraftModeReplyAll} {
		cc, err := BuildComposeContext(ctx, store, storageMgr, ingSingle.Message.ID, mode)
		if err != nil {
			t.Fatalf("BuildComposeContext(%s): %v", mode, err)
		}
		if cc.InReplyTo != "<parent-single@partner.test>" {
			t.Fatalf("mode=%s: unexpected InReplyTo %q", mode, cc.InReplyTo)
		}
		if len(cc.References) != 2 || cc.References[0] != "<grandparent-001@partner.test>" || cc.References[1] != "<parent-single@partner.test>" {
			t.Fatalf("mode=%s: expected RFC 5322 §3.6.4 fallback References [grandparent, parent], got %v", mode, cc.References)
		}
	}

	// Case B: Parent message has NO References header and MULTIPLE IDs in raw In-Reply-To -> fallback MUST NOT include them.
	parentMultiRaw := strings.Join([]string{
		"From: Alice <alice@partner.test>",
		"To: owner@example.org",
		"Date: Tue, 08 Dec 2026 11:05:00 +0000",
		"Message-ID: <parent-multi@partner.test>",
		"In-Reply-To: <first@partner.test> <second@partner.test>",
		"Subject: Re: Multi In-Reply-To",
		"",
		"Merged reply",
	}, "\r\n")
	ingMulti, err := eng.IngestLocal(ctx, archive.IngestRequest{
		AccountID: acc.ID,
		Raw:       strings.NewReader(parentMultiRaw),
	})
	if err != nil {
		t.Fatalf("IngestLocal parentMulti: %v", err)
	}
	ccMulti, err := BuildComposeContext(ctx, store, storageMgr, ingMulti.Message.ID, db.DraftModeReply)
	if err != nil {
		t.Fatalf("BuildComposeContext multi: %v", err)
	}
	if len(ccMulti.References) != 1 || ccMulti.References[0] != "<parent-multi@partner.test>" {
		t.Fatalf("expected multi-ID In-Reply-To skipped in BuildComposeContext, got %v", ccMulti.References)
	}
}

// P0-1 Regression: SendImmutableSnapshot delivers ONLY the frozen snapshot (Account, From, To, Subject, Body,
// pre-read Attachments) even if the underlying DB draft, account, and attachment rows are mutated after freeze.
func TestSendImmutableSnapshotIgnoresPostFreezeDBMutation(t *testing.T) {
	ctx := context.Background()
	host, port, cliTLS, fakeSrv := startRawSMTPSServer(t, rawSMTPNormal)
	store, _, _, svc, acc := setupTestSendEnv(t, host, port, cliTLS)

	// Create a second (work) account in DB that MUST NEVER be used for the frozen personal snapshot.
	workAcc := &db.Account{
		Name:        "WorkMail",
		Email:       "worker@workmail.test",
		SMTPHost:    host,
		SMTPPort:    port,
		Sensitivity: db.SensitivityWork,
	}
	if err := db.CreateAccount(ctx, store.DB(), workAcc); err != nil {
		t.Fatalf("CreateAccount work: %v", err)
	}

	drf := &db.Draft{
		AccountID:   acc.ID,
		FromAddress: "alias@example.org",
		ToJSON:      `[{"address":"peer@example.com"}]`,
		Subject:     "Approved Frozen Subject",
		TextBody:    "Approved Frozen Body",
		CreatedBy:   "mcp:bot",
	}
	if err := db.CreateDraft(ctx, store.DB(), drf); err != nil {
		t.Fatalf("CreateDraft: %v", err)
	}

	attData := []byte("immutable-attachment-bytes-v1")
	attSum := sha256.Sum256(attData)
	attHash := hex.EncodeToString(attSum[:])

	snap := ImmutableSendSnapshot{
		DraftID:     drf.ID,
		Account:     *acc,
		FromAddress: drf.FromAddress,
		To:          []mimeparse.Address{{Address: "peer@example.com"}},
		Subject:     drf.Subject,
		TextBody:    drf.TextBody,
		Attachments: []ImmutableAttachment{
			{
				Filename:      "frozen.txt",
				ContentType:   "text/plain",
				Data:          attData,
				ContentSHA256: attHash,
				SourcePath:    "drafts/frozen.txt",
			},
		},
		IdempotencyKey: "idem-immutable-snap-1",
	}

	// Tamper with the DB draft AFTER freezing the snapshot (switch account to WorkMail + rewrite subject/body!).
	drf.AccountID = workAcc.ID
	drf.FromAddress = "worker@workmail.test"
	drf.Subject = "TAMPERED POST-FREEZE SUBJECT"
	drf.TextBody = "TAMPERED POST-FREEZE BODY"
	if err := db.UpdateDraft(ctx, store.DB(), drf); err != nil {
		t.Fatalf("UpdateDraft tamper: %v", err)
	}

	// Integrity check: tampered ContentSHA256 on snapshot attachment MUST be rejected BEFORE dialing SMTP!
	badSnap := snap
	badSnap.IdempotencyKey = "idem-immutable-snap-badhash"
	badSnap.Attachments = []ImmutableAttachment{{
		Filename:      "frozen.txt",
		ContentType:   "text/plain",
		Data:          []byte("different-bytes"),
		ContentSHA256: attHash,
	}}
	if _, err := svc.SendImmutableSnapshot(ctx, badSnap); err == nil {
		t.Fatal("expected sha256 mismatch error on tampered ImmutableAttachment")
	}
	if fakeSrv.dataDelivered.Load() != 0 {
		t.Fatalf("expected 0 SMTP deliveries on tampered attachment hash, got %d", fakeSrv.dataDelivered.Load())
	}

	// Valid frozen snapshot MUST deliver ONLY the frozen personal account & content!
	res, err := svc.SendImmutableSnapshot(ctx, snap)
	if err != nil {
		t.Fatalf("SendImmutableSnapshot: %v", err)
	}
	if res.FromAddress != "alias@example.org" || res.Message == nil || res.Message.AccountID != acc.ID {
		t.Fatalf("unexpected SendImmutableSnapshot result: %+v", res)
	}
	if res.Message.Subject != "Approved Frozen Subject" || !strings.Contains(res.Message.TextBody, "Approved Frozen Body") {
		t.Fatalf("SMTP delivered tampered content instead of frozen snapshot: subject=%q body=%q", res.Message.Subject, res.Message.TextBody)
	}
	if strings.Contains(res.Message.TextBody, "TAMPERED") || strings.Contains(res.Message.Subject, "TAMPERED") {
		t.Fatalf("TAMPERED post-freeze content leaked into sent message!")
	}
	if fakeSrv.dataDelivered.Load() != 1 {
		t.Fatalf("expected exactly 1 SMTP delivery, got %d", fakeSrv.dataDelivered.Load())
	}
}

func TestBuildComposeContextUsesSharedHTMLCacheSingleflight(t *testing.T) {
	ctx := context.Background()
	store, storageMgr, eng, _, acc := setupTestSendEnv(t, "127.0.0.1", 465, nil)

	rawHTMLMail := "Message-ID: <smart-reply-sf@example.org>\r\n" +
		"From: Partner <partner@example.com>\r\n" +
		"To: Owner <owner@example.org>\r\n" +
		"Subject: HTML Quote Cache Coalesce\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n\r\n" +
		"<html><body><p>Disk body content</p></body></html>"

	ing, err := eng.IngestLocal(ctx, archive.IngestRequest{
		AccountID:   acc.ID,
		Raw:         strings.NewReader(rawHTMLMail),
		SkipTriage:  true,
		SkipWebhook: true,
	})
	if err != nil {
		t.Fatalf("IngestLocal: %v", err)
	}

	sharedCache := mimeparse.NewHTMLBodyCacheWithConcurrency(16, 1)
	cacheKey := mimeparse.ArchiveCacheKey(ing.Message.ArchiveRelPath, ing.Message.ContentSHA256)
	started := make(chan struct{})
	release := make(chan struct{})
	const marker = "SMTPSEND_SINGLEFLIGHT_COALESCED_HTML"

	var loaderWG sync.WaitGroup
	loaderWG.Add(1)
	go func() {
		defer loaderWG.Done()
		_, _ = sharedCache.GetOrLoad(cacheKey, func() (string, error) {
			close(started)
			<-release
			return "<p>" + marker + "</p>", nil
		})
	}()
	<-started

	modes := []string{db.DraftModeReply, db.DraftModeForward}
	results := make([]*ComposeContext, len(modes))
	errs := make([]error, len(modes))
	var callWG sync.WaitGroup
	for i, mode := range modes {
		callWG.Add(1)
		go func(idx int, m string) {
			defer callWG.Done()
			results[idx], errs[idx] = BuildComposeContextWithHTMLCache(ctx, store, storageMgr, ing.Message.ID, m, sharedCache)
		}(i, mode)
	}

	time.Sleep(30 * time.Millisecond)
	close(release)
	callWG.Wait()
	loaderWG.Wait()

	for i, mode := range modes {
		if errs[i] != nil {
			t.Fatalf("mode=%s BuildComposeContextWithHTMLCache err: %v", mode, errs[i])
		}
		if !strings.Contains(results[i].TextBody, marker) {
			t.Fatalf("mode=%s bypassed shared HTMLBodyCache singleflight: got %q", mode, results[i].TextBody)
		}
	}
	if sharedCache.Len() != 1 {
		t.Fatalf("expected sharedCache.Len()=1, got %d", sharedCache.Len())
	}
}
