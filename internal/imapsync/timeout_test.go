package imapsync

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/oauth"
	"github.com/nil-err/letterroost/internal/storage"
)

type mockTLSIMAPConfig struct {
	capabilities    string // space-separated caps advertised in CAPABILITY response (default: "IMAP4rev1 UIDPLUS MOVE IDLE ID")
	greetingWithCap bool   // if true, include [CAPABILITY ...] in greeting; default false (mimics QQMail XMIMAP4Server)
	idReject        bool   // if true, reply NO to ID command
	idCloseConn     bool   // if true, abruptly close TCP connection when ID command arrives
	hangStage       string // "", "greeting", "login", "after_login", "id", "select", "select_sent", "search", "search_sent", "list", "fetch", "fetch_mid_literal", "logout"
	inboxMessages   map[uint32]string
	sentMessages    map[uint32]string
	inboxUIDNext    uint32 // 0 omits UIDNEXT in SELECT response
	sentUIDNext     uint32
}

type mockTLSIMAPServer struct {
	t        *testing.T
	ln       net.Listener
	host     string
	port     int
	tlsCfg   *tls.Config
	stopCh   chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup

	mu          sync.Mutex
	cfg         mockTLSIMAPConfig
	conns       map[net.Conn]struct{}
	idLines     []string
	searchBoxes []string

	dialCount   atomic.Int32
	closedConns atomic.Int32
}

func newSelfSignedTLSConfig(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ecdsa key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create self-signed cert: %v", err)
	}
	cert := tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse cert: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(parsed)

	serverTLS := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}
	clientTLS := &tls.Config{
		RootCAs:    pool,
		ServerName: "127.0.0.1",
		MinVersion: tls.VersionTLS12,
	}
	return serverTLS, clientTLS
}

func newMockTLSIMAPServer(t *testing.T, cfg mockTLSIMAPConfig) *mockTLSIMAPServer {
	t.Helper()
	if cfg.capabilities == "" {
		cfg.capabilities = "IMAP4rev1 UIDPLUS MOVE IDLE ID"
	}
	serverTLS, clientTLS := newSelfSignedTLSConfig(t)
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	ln := tls.NewListener(rawLn, serverTLS)
	host, portStr, err := net.SplitHostPort(rawLn.Addr().String())
	if err != nil {
		t.Fatalf("split host port: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("parse port: %v", err)
	}

	s := &mockTLSIMAPServer{
		t:      t,
		ln:     ln,
		host:   host,
		port:   port,
		tlsCfg: clientTLS,
		stopCh: make(chan struct{}),
		cfg:    cfg,
		conns:  make(map[net.Conn]struct{}),
	}

	s.wg.Add(1)
	go s.acceptLoop()
	t.Cleanup(s.Close)
	return s
}

func (s *mockTLSIMAPServer) setHangStage(stage string) {
	s.mu.Lock()
	s.cfg.hangStage = stage
	s.mu.Unlock()
}

func (s *mockTLSIMAPServer) getConfig() mockTLSIMAPConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := s.cfg
	if s.cfg.inboxMessages != nil {
		cp.inboxMessages = make(map[uint32]string, len(s.cfg.inboxMessages))
		for k, v := range s.cfg.inboxMessages {
			cp.inboxMessages[k] = v
		}
	}
	if s.cfg.sentMessages != nil {
		cp.sentMessages = make(map[uint32]string, len(s.cfg.sentMessages))
		for k, v := range s.cfg.sentMessages {
			cp.sentMessages[k] = v
		}
	}
	return cp
}

func (s *mockTLSIMAPServer) getIDLines() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.idLines...)
}

func (s *mockTLSIMAPServer) getSearchBoxes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.searchBoxes...)
}

func (s *mockTLSIMAPServer) waitClosedConns(want int32, within time.Duration) bool {
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if s.closedConns.Load() >= want {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return s.closedConns.Load() >= want
}

func (s *mockTLSIMAPServer) Close() {
	s.stopOnce.Do(func() {
		close(s.stopCh)
		_ = s.ln.Close()
		s.mu.Lock()
		for c := range s.conns {
			_ = c.Close()
		}
		s.mu.Unlock()
		s.wg.Wait()
	})
}

func (s *mockTLSIMAPServer) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.dialCount.Add(1)
		s.mu.Lock()
		s.conns[conn] = struct{}{}
		s.mu.Unlock()

		s.wg.Add(1)
		go s.handleConn(conn)
	}
}

// stallUntilClosed reads and discards incoming bytes without replying until the peer closes the socket.
func (s *mockTLSIMAPServer) stallUntilClosed(conn net.Conn) {
	buf := make([]byte, 256)
	for {
		if _, err := conn.Read(buf); err != nil {
			return
		}
	}
}

func (s *mockTLSIMAPServer) handleConn(conn net.Conn) {
	defer s.wg.Done()
	defer func() {
		_ = conn.Close()
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
		s.closedConns.Add(1)
	}()

	// Complete TLS handshake before checking greeting hang.
	if tlsConn, ok := conn.(*tls.Conn); ok {
		if err := tlsConn.Handshake(); err != nil {
			return
		}
	}

	cfg := s.getConfig()
	if cfg.hangStage == "greeting" {
		s.stallUntilClosed(conn)
		return
	}

	if cfg.greetingWithCap {
		_, _ = fmt.Fprintf(conn, "* OK [CAPABILITY %s] XMIMAP4Server ready\r\n", cfg.capabilities)
	} else {
		_, _ = io.WriteString(conn, "* OK XMIMAP4Server ready\r\n")
	}

	br := bufio.NewReader(conn)
	loggedIn := false
	selectedBox := ""

	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		parts := strings.SplitN(line, " ", 2)
		if len(parts) < 2 {
			continue
		}
		tag := parts[0]
		rest := parts[1]
		upper := strings.ToUpper(rest)
		cfg = s.getConfig()

		switch {
		case strings.HasPrefix(upper, "LOGIN "):
			if cfg.hangStage == "login" {
				s.stallUntilClosed(conn)
				return
			}
			loggedIn = true
			// Mimic QQMail: OK without inline [CAPABILITY ...]
			_, _ = fmt.Fprintf(conn, "%s OK LOGIN completed\r\n", tag)
			if cfg.hangStage == "after_login" {
				s.stallUntilClosed(conn)
				return
			}

		case upper == "CAPABILITY":
			if loggedIn && cfg.hangStage == "after_login" {
				s.stallUntilClosed(conn)
				return
			}
			_, _ = fmt.Fprintf(conn, "* CAPABILITY %s\r\n%s OK CAPABILITY completed\r\n", cfg.capabilities, tag)

		case strings.HasPrefix(upper, "ID "):
			s.mu.Lock()
			s.idLines = append(s.idLines, rest)
			s.mu.Unlock()
			if cfg.hangStage == "id" {
				s.stallUntilClosed(conn)
				return
			}
			if cfg.idCloseConn {
				return
			}
			if cfg.idReject {
				_, _ = fmt.Fprintf(conn, "%s NO ID not accepted\r\n", tag)
			} else {
				_, _ = fmt.Fprintf(conn, "* ID (\"name\" \"XMIMAP4Server\")\r\n%s OK ID completed\r\n", tag)
			}

		case strings.HasPrefix(upper, "SELECT "), strings.HasPrefix(upper, "EXAMINE "):
			isSent := strings.Contains(upper, "SENT")
			if !isSent && cfg.hangStage == "select" {
				s.stallUntilClosed(conn)
				return
			}
			if isSent && cfg.hangStage == "select_sent" {
				s.stallUntilClosed(conn)
				return
			}
			var count int
			var uidValidity uint32
			var uidNext uint32
			if isSent {
				selectedBox = "Sent"
				count = len(cfg.sentMessages)
				uidValidity = 2002
				uidNext = cfg.sentUIDNext
			} else {
				selectedBox = "INBOX"
				count = len(cfg.inboxMessages)
				uidValidity = 1001
				uidNext = cfg.inboxUIDNext
			}
			_, _ = fmt.Fprintf(conn, "* %d EXISTS\r\n", count)
			_, _ = fmt.Fprintf(conn, "* OK [UIDVALIDITY %d] UIDs valid\r\n", uidValidity)
			if uidNext > 0 {
				_, _ = fmt.Fprintf(conn, "* OK [UIDNEXT %d] Predicted next UID\r\n", uidNext)
			}
			if strings.HasPrefix(upper, "EXAMINE ") {
				_, _ = fmt.Fprintf(conn, "%s OK [READ-ONLY] EXAMINE completed\r\n", tag)
			} else {
				_, _ = fmt.Fprintf(conn, "%s OK [READ-WRITE] SELECT completed\r\n", tag)
			}

		case strings.HasPrefix(upper, "UID SEARCH"):
			s.mu.Lock()
			s.searchBoxes = append(s.searchBoxes, selectedBox)
			s.mu.Unlock()
			if selectedBox == "INBOX" && cfg.hangStage == "search" {
				s.stallUntilClosed(conn)
				return
			}
			if selectedBox == "Sent" && cfg.hangStage == "search_sent" {
				s.stallUntilClosed(conn)
				return
			}
			msgs := cfg.inboxMessages
			if selectedBox == "Sent" {
				msgs = cfg.sentMessages
			}
			var uidStrs []string
			for uid := range msgs {
				uidStrs = append(uidStrs, strconv.FormatUint(uint64(uid), 10))
			}
			if len(uidStrs) > 0 {
				_, _ = fmt.Fprintf(conn, "* SEARCH %s\r\n", strings.Join(uidStrs, " "))
			} else {
				_, _ = io.WriteString(conn, "* SEARCH\r\n")
			}
			_, _ = fmt.Fprintf(conn, "%s OK UID SEARCH completed\r\n", tag)

		case strings.HasPrefix(upper, "LIST "):
			if cfg.hangStage == "list" {
				s.stallUntilClosed(conn)
				return
			}
			_, _ = io.WriteString(conn, "* LIST () \"/\" \"INBOX\"\r\n")
			_, _ = io.WriteString(conn, "* LIST (\\Sent) \"/\" \"Sent\"\r\n")
			_, _ = fmt.Fprintf(conn, "%s OK LIST completed\r\n", tag)

		case strings.HasPrefix(upper, "UID FETCH"):
			if cfg.hangStage == "fetch" {
				s.stallUntilClosed(conn)
				return
			}
			if cfg.hangStage == "fetch_mid_literal" {
				// Declare a 4096-byte literal, transmit only 64 bytes, then hang silently forever.
				_, _ = fmt.Fprintf(conn, "* 1 FETCH (UID 1 FLAGS () BODY[] {4096}\r\n%s", strings.Repeat("X", 64))
				s.stallUntilClosed(conn)
				return
			}
			msgs := cfg.inboxMessages
			if selectedBox == "Sent" {
				msgs = cfg.sentMessages
			}
			var targetUID uint32 = 1
			var raw string
			for uid, body := range msgs {
				targetUID = uid
				raw = body
				break
			}
			_, _ = fmt.Fprintf(conn, "* 1 FETCH (UID %d FLAGS () INTERNALDATE \"08-Dec-2026 09:00:00 +0000\" BODY[] {%d}\r\n%s)\r\n%s OK FETCH completed\r\n",
				targetUID, len(raw), raw, tag)

		case upper == "IDLE":
			_, _ = io.WriteString(conn, "+ idling\r\n")
			for {
				doneLine, derr := br.ReadString('\n')
				if derr != nil {
					return
				}
				if strings.EqualFold(strings.TrimSpace(doneLine), "DONE") {
					_, _ = fmt.Fprintf(conn, "%s OK IDLE terminated\r\n", tag)
					break
				}
			}

		case upper == "NOOP":
			if cfg.hangStage == "noop" {
				s.stallUntilClosed(conn)
				return
			}
			_, _ = fmt.Fprintf(conn, "%s OK NOOP completed\r\n", tag)

		case upper == "LOGOUT":
			if cfg.hangStage == "logout" {
				s.stallUntilClosed(conn)
				return
			}
			_, _ = fmt.Fprintf(conn, "* BYE Logging out\r\n%s OK LOGOUT completed\r\n", tag)
			return

		default:
			_, _ = fmt.Fprintf(conn, "%s OK\r\n", tag)
		}
	}
}

func (s *mockTLSIMAPServer) dialer(cmdTimeout, fetchTimeout, logoutTimeout time.Duration) *GoIMAPDialer {
	return &GoIMAPDialer{
		DialTimeout:    500 * time.Millisecond,
		CommandTimeout: cmdTimeout,
		FetchTimeout:   fetchTimeout,
		LogoutTimeout:  logoutTimeout,
		TLSConfig:      s.tlsCfg.Clone(),
		TempDir:        s.t.TempDir(),
	}
}

func (s *mockTLSIMAPServer) testAccount(name string) *db.Account {
	return &db.Account{
		Name:             name,
		Email:            "user@qq.test",
		ProviderType:     "qqmail",
		IMAPHost:         s.host,
		IMAPPort:         s.port,
		AuthType:         "password",
		RemoteRemoveMode: db.RemoteRemoveModeExpunge,
	}
}

func TestGoIMAPCommandTimeoutsAndConnClose(t *testing.T) {
	const testSecretPassword = "synthetic-qq-auth-code-never-log"
	creds := AuthCredentials{
		AuthType: "password",
		Username: "user@qq.test",
		Password: testSecretPassword,
	}

	cases := []struct {
		name          string
		hangStage     string
		wantErrSubstr string
		run           func(t *testing.T, d *GoIMAPDialer, acc *db.Account) error
	}{
		{
			name:          "hang_on_greeting",
			hangStage:     "greeting",
			wantErrSubstr: "WaitGreeting",
			run: func(t *testing.T, d *GoIMAPDialer, acc *db.Account) error {
				sess, err := d.Dial(context.Background(), acc, creds)
				if sess != nil {
					_ = sess.Close()
				}
				return err
			},
		},
		{
			name:          "hang_after_login",
			hangStage:     "after_login",
			wantErrSubstr: "CAPABILITY",
			run: func(t *testing.T, d *GoIMAPDialer, acc *db.Account) error {
				sess, err := d.Dial(context.Background(), acc, creds)
				if sess != nil {
					_ = sess.Close()
				}
				return err
			},
		},
		{
			name:          "hang_on_id",
			hangStage:     "id",
			wantErrSubstr: "ID",
			run: func(t *testing.T, d *GoIMAPDialer, acc *db.Account) error {
				sess, err := d.Dial(context.Background(), acc, creds)
				if sess != nil {
					_ = sess.Close()
				}
				return err
			},
		},
		{
			name:          "hang_on_login",
			hangStage:     "login",
			wantErrSubstr: "LOGIN",
			run: func(t *testing.T, d *GoIMAPDialer, acc *db.Account) error {
				sess, err := d.Dial(context.Background(), acc, creds)
				if sess != nil {
					_ = sess.Close()
				}
				return err
			},
		},
		{
			name:          "hang_on_select",
			hangStage:     "select",
			wantErrSubstr: "SELECT",
			run: func(t *testing.T, d *GoIMAPDialer, acc *db.Account) error {
				sess, err := d.Dial(context.Background(), acc, creds)
				if err != nil {
					t.Fatalf("unexpected Dial error: %v", err)
				}
				defer sess.Close()
				_, err = sess.Select(context.Background(), "INBOX", false)
				return err
			},
		},
		{
			name:          "hang_on_uid_search",
			hangStage:     "search",
			wantErrSubstr: "UID SEARCH",
			run: func(t *testing.T, d *GoIMAPDialer, acc *db.Account) error {
				sess, err := d.Dial(context.Background(), acc, creds)
				if err != nil {
					t.Fatalf("unexpected Dial error: %v", err)
				}
				defer sess.Close()
				if _, err := sess.Select(context.Background(), "INBOX", false); err != nil {
					t.Fatalf("unexpected Select error: %v", err)
				}
				_, err = sess.UIDSearchSince(context.Background(), 1)
				return err
			},
		},
		{
			name:          "hang_on_list_mailboxes",
			hangStage:     "list",
			wantErrSubstr: "LIST",
			run: func(t *testing.T, d *GoIMAPDialer, acc *db.Account) error {
				sess, err := d.Dial(context.Background(), acc, creds)
				if err != nil {
					t.Fatalf("unexpected Dial error: %v", err)
				}
				defer sess.Close()
				_, err = sess.ListMailboxes(context.Background())
				return err
			},
		},
		{
			name:          "hang_on_fetch_before_response",
			hangStage:     "fetch",
			wantErrSubstr: "FETCH",
			run: func(t *testing.T, d *GoIMAPDialer, acc *db.Account) error {
				sess, err := d.Dial(context.Background(), acc, creds)
				if err != nil {
					t.Fatalf("unexpected Dial error: %v", err)
				}
				defer sess.Close()
				if _, err := sess.Select(context.Background(), "INBOX", false); err != nil {
					t.Fatalf("unexpected Select error: %v", err)
				}
				var handleCalls atomic.Int32
				err = sess.FetchRawPeek(context.Background(), 1, func(meta MessageMeta, raw io.Reader) error {
					handleCalls.Add(1)
					return nil
				})
				if handleCalls.Load() != 0 {
					t.Fatalf("handle must not be invoked on hung FETCH")
				}
				return err
			},
		},
		{
			name:          "hang_on_fetch_mid_literal",
			hangStage:     "fetch_mid_literal",
			wantErrSubstr: "FETCH",
			run: func(t *testing.T, d *GoIMAPDialer, acc *db.Account) error {
				sess, err := d.Dial(context.Background(), acc, creds)
				if err != nil {
					t.Fatalf("unexpected Dial error: %v", err)
				}
				defer sess.Close()
				if _, err := sess.Select(context.Background(), "INBOX", false); err != nil {
					t.Fatalf("unexpected Select error: %v", err)
				}
				var handleCalls atomic.Int32
				err = sess.FetchRawPeek(context.Background(), 1, func(meta MessageMeta, raw io.Reader) error {
					handleCalls.Add(1)
					return nil
				})
				if handleCalls.Load() != 0 {
					t.Fatalf("handle must not be invoked on stalled mid-literal FETCH")
				}
				return err
			},
		},
		{
			name:          "hang_on_noop",
			hangStage:     "noop",
			wantErrSubstr: "NOOP",
			run: func(t *testing.T, d *GoIMAPDialer, acc *db.Account) error {
				sess, err := d.Dial(context.Background(), acc, creds)
				if err != nil {
					t.Fatalf("unexpected Dial error: %v", err)
				}
				defer sess.Close()
				return sess.Noop(context.Background())
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newMockTLSIMAPServer(t, mockTLSIMAPConfig{
				hangStage: tc.hangStage,
				inboxMessages: map[uint32]string{
					1: syntheticRawEmail("<msg1@qq.test>", "a@example.com", "user@qq.test", "Hi", "Body"),
				},
			})
			d := srv.dialer(150*time.Millisecond, 200*time.Millisecond, 150*time.Millisecond)
			acc := srv.testAccount("QQMail")

			start := time.Now()
			err := tc.run(t, d, acc)
			elapsed := time.Since(start)

			if err == nil {
				t.Fatalf("expected timeout error for %s, got nil", tc.name)
			}
			if elapsed >= time.Second {
				t.Fatalf("command %s took %v, expected < 1s", tc.name, elapsed)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected context.DeadlineExceeded in error chain, got %v", err)
			}
			if !strings.Contains(err.Error(), tc.wantErrSubstr) || !strings.Contains(err.Error(), "timed out") {
				t.Fatalf("expected error to contain %q and 'timed out', got %q", tc.wantErrSubstr, err.Error())
			}
			if strings.Contains(err.Error(), testSecretPassword) {
				t.Fatalf("CRITICAL: password leaked into error string: %q", err.Error())
			}
			if !srv.waitClosedConns(1, time.Second) {
				t.Fatalf("expected underlying TCP connection to be closed on timeout")
			}
		})
	}

	t.Run("hang_on_logout_close_returns_fast", func(t *testing.T) {
		srv := newMockTLSIMAPServer(t, mockTLSIMAPConfig{hangStage: "logout"})
		d := srv.dialer(150*time.Millisecond, 200*time.Millisecond, 150*time.Millisecond)
		sess, err := d.Dial(context.Background(), srv.testAccount("QQMail"), creds)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		start := time.Now()
		_ = sess.Close()
		elapsed := time.Since(start)
		if elapsed >= time.Second {
			t.Fatalf("Close() hung for %v on silent LOGOUT, expected < 1s", elapsed)
		}
		if !srv.waitClosedConns(1, time.Second) {
			t.Fatalf("expected connection closed after LOGOUT timeout")
		}
	})

	t.Run("ctx_cancel_aborts_hung_command", func(t *testing.T) {
		srv := newMockTLSIMAPServer(t, mockTLSIMAPConfig{hangStage: "select"})
		// Long CommandTimeout so only ctx cancellation can interrupt Select.
		d := srv.dialer(10*time.Second, 10*time.Second, 150*time.Millisecond)
		sess, err := d.Dial(context.Background(), srv.testAccount("QQMail"), creds)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer sess.Close()

		cmdCtx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(100 * time.Millisecond)
			cancel()
		}()

		start := time.Now()
		_, err = sess.Select(cmdCtx, "INBOX", false)
		elapsed := time.Since(start)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if elapsed >= time.Second {
			t.Fatalf("canceled Select took %v, expected < 1s", elapsed)
		}
		if !srv.waitClosedConns(1, time.Second) {
			t.Fatalf("expected connection closed on ctx cancellation")
		}
	})
}

func TestGoIMAPBestEffortRFC2971ID(t *testing.T) {
	creds := AuthCredentials{
		AuthType: "password",
		Username: "user@qq.test",
		Password: "synthetic-password",
	}

	t.Run("sends_id_when_advertised", func(t *testing.T) {
		srv := newMockTLSIMAPServer(t, mockTLSIMAPConfig{
			capabilities: "IMAP4rev1 UIDPLUS IDLE ID",
		})
		d := srv.dialer(500*time.Millisecond, time.Second, 200*time.Millisecond)
		sess, err := d.Dial(context.Background(), srv.testAccount("QQMail"), creds)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer sess.Close()

		idLines := srv.getIDLines()
		if len(idLines) != 1 {
			t.Fatalf("expected 1 RFC 2971 ID command, got %d (%v)", len(idLines), idLines)
		}
		if !strings.Contains(idLines[0], `"name" "MailHub"`) ||
			!strings.Contains(idLines[0], `"version" "dev"`) ||
			!strings.Contains(idLines[0], `"vendor" "LetterRoost"`) ||
			!strings.Contains(idLines[0], `"support-url" "https://github.com/nil-err/letterroost"`) ||
			!strings.Contains(idLines[0], `"address" "support@example.org"`) {
			t.Fatalf("unexpected RFC 2971 ID payload: %q", idLines[0])
		}
	})

	t.Run("uses_injected_version_in_id", func(t *testing.T) {
		srv := newMockTLSIMAPServer(t, mockTLSIMAPConfig{
			capabilities: "IMAP4rev1 UIDPLUS IDLE ID",
		})
		d := srv.dialer(500*time.Millisecond, time.Second, 200*time.Millisecond)
		d.ClientID = &imap.IDData{Version: "v0.3.0-test"}
		sess, err := d.Dial(context.Background(), srv.testAccount("QQMail"), creds)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer sess.Close()
		idLines := srv.getIDLines()
		if len(idLines) != 1 || !strings.Contains(idLines[0], `"version" "v0.3.0-test"`) {
			t.Fatalf("expected injected version in ID payload, got %v", idLines)
		}
	})

	t.Run("fails_dial_when_server_closes_conn_on_id", func(t *testing.T) {
		srv := newMockTLSIMAPServer(t, mockTLSIMAPConfig{
			capabilities: "IMAP4rev1 UIDPLUS IDLE ID",
			idCloseConn:  true,
		})
		d := srv.dialer(500*time.Millisecond, time.Second, 200*time.Millisecond)
		sess, err := d.Dial(context.Background(), srv.testAccount("NetEase163"), creds)
		if err == nil {
			_ = sess.Close()
			t.Fatal("expected Dial to fail immediately when server closes TCP connection on ID")
		}
		if !strings.Contains(err.Error(), "imap ID failed") {
			t.Fatalf("expected imap ID failed error, got %v", err)
		}
		if got := classifyIMAPError(err); got != "eof" {
			t.Fatalf("expected classifyIMAPError=%q, got %q (err=%v)", "eof", got, err)
		}
	})

	t.Run("ignores_id_no_rejection", func(t *testing.T) {
		srv := newMockTLSIMAPServer(t, mockTLSIMAPConfig{
			capabilities: "IMAP4rev1 UIDPLUS IDLE ID",
			idReject:     true,
		})
		d := srv.dialer(500*time.Millisecond, time.Second, 200*time.Millisecond)
		sess, err := d.Dial(context.Background(), srv.testAccount("QQMail"), creds)
		if err != nil {
			t.Fatalf("ID rejection must not block Dial/sync, got %v", err)
		}
		defer sess.Close()

		if _, err := sess.Select(context.Background(), "INBOX", false); err != nil {
			t.Fatalf("Select after ignored ID rejection failed: %v", err)
		}
	})

	t.Run("skips_id_when_not_advertised", func(t *testing.T) {
		srv := newMockTLSIMAPServer(t, mockTLSIMAPConfig{
			capabilities: "IMAP4rev1 UIDPLUS IDLE",
		})
		d := srv.dialer(500*time.Millisecond, time.Second, 200*time.Millisecond)
		sess, err := d.Dial(context.Background(), srv.testAccount("QQMail"), creds)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer sess.Close()

		if got := srv.getIDLines(); len(got) != 0 {
			t.Fatalf("expected no ID command when server lacks ID capability, got %v", got)
		}
	})
}

func setupRealDialerManagerEnv(t *testing.T, dialer Dialer) (*db.Store, *crypto.Cipher, *Manager) {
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
	oauthMgr := oauth.NewManager(store, cipher, oauth.Config{})
	resolver := NewCredentialResolver(cipher, oauthMgr)
	engine := archive.NewEngine(store, storageMgr, archive.WithRemoteCleaner(NewRemoteCleaner(dialer, resolver)))
	syncMgr := NewManager(store, engine, dialer, resolver, ManagerConfig{
		PollInterval:          200 * time.Millisecond,
		RemovalInterval:       100 * time.Millisecond,
		ReconnectInitialDelay: 40 * time.Millisecond,
		ReconnectMaxDelay:     80 * time.Millisecond,
	})
	return store, cipher, syncMgr
}

func TestManagerHungServerMarksErrorWithStageAndReconnects(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rawMsg := syntheticRawEmail("<qq-recover-1@qq.test>", "sender@example.com", "user@qq.test", "QQ Recover", "Synced after reconnect")
	srv := newMockTLSIMAPServer(t, mockTLSIMAPConfig{
		hangStage:     "select",
		inboxMessages: map[uint32]string{1: rawMsg},
	})
	dialer := srv.dialer(150*time.Millisecond, 200*time.Millisecond, 100*time.Millisecond)
	store, cipher, syncMgr := setupRealDialerManagerEnv(t, dialer)

	encCreds, err := cipher.EncryptCredentials(&crypto.AccountCredentials{
		Username: "user@qq.test",
		Password: "synthetic-qq-password",
	})
	if err != nil {
		t.Fatalf("EncryptCredentials: %v", err)
	}
	acc := srv.testAccount("QQMail")
	acc.EncryptedCredentials = encCreds
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	if err := syncMgr.Start(ctx); err != nil {
		t.Fatalf("syncMgr.Start: %v", err)
	}
	defer syncMgr.Stop()

	// Phase 1: While server hangs on SELECT INBOX, Manager must NEVER stay stuck in "syncing";
	// it must transition to "error" with stage "select INBOX" in last_error and retry with backoff.
	var observedErrorAcc *db.Account
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		cur, gerr := db.GetAccountByID(ctx, store.DB(), acc.ID)
		if gerr == nil && cur.SyncStatus == "error" && strings.Contains(cur.LastError, "select INBOX") && srv.dialCount.Load() >= 2 {
			observedErrorAcc = cur
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if observedErrorAcc == nil {
		cur, _ := db.GetAccountByID(ctx, store.DB(), acc.ID)
		t.Fatalf("expected sync_status=error with stage 'select INBOX' and dialCount>=2; got status=%q last_error=%q dials=%d",
			cur.SyncStatus, cur.LastError, srv.dialCount.Load())
	}
	if !strings.Contains(observedErrorAcc.LastError, "timed out") {
		t.Fatalf("expected timeout reason in last_error, got %q", observedErrorAcc.LastError)
	}

	// Verify timeout did NOT falsely raise an account.auth_error webhook event.
	authDeliveries, err := db.QueryWebhookDeliveries(ctx, store.DB(), db.WebhookDeliveryFilter{EventType: archive.EventAccountAuthError, Limit: 200})
	if err != nil || len(authDeliveries) != 0 {
		t.Fatalf("timeout must not trigger account.auth_error alerts: len=%d err=%v", len(authDeliveries), err)
	}

	// Phase 2: Unblock server -> Manager reconnects after backoff and completes sync to "ok".
	srv.setHangStage("")
	deadline = time.Now().Add(3 * time.Second)
	var recovered *db.Account
	for time.Now().Before(deadline) {
		cur, gerr := db.GetAccountByID(ctx, store.DB(), acc.ID)
		if gerr == nil && cur.SyncStatus == "ok" && cur.UIDValidity == 1001 && cur.LastUID == 1 {
			recovered = cur
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if recovered == nil {
		cur, _ := db.GetAccountByID(ctx, store.DB(), acc.ID)
		t.Fatalf("expected recovery to sync_status=ok after server unblocked; got status=%q last_error=%q uidv=%d last_uid=%d",
			cur.SyncStatus, cur.LastError, cur.UIDValidity, cur.LastUID)
	}
	msgs, err := db.SearchMessages(ctx, store.DB(), db.SearchFilter{AccountID: acc.ID})
	if err != nil || len(msgs) != 1 {
		t.Fatalf("expected 1 ingested message after recovery, got %d err=%v", len(msgs), err)
	}
}

func TestManagerStageErrorsRecordedAcrossAllStages(t *testing.T) {
	stages := []struct {
		name      string
		hangStage string
		wantStage string
	}{
		{name: "dial_auth_after_login", hangStage: "after_login", wantStage: "dial/auth"},
		{name: "list_mailboxes", hangStage: "list", wantStage: "list mailboxes"},
		{name: "select_sent", hangStage: "select_sent", wantStage: "select Sent"},
		{name: "search_sent", hangStage: "search_sent", wantStage: "search Sent"},
	}

	for _, tc := range stages {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			srv := newMockTLSIMAPServer(t, mockTLSIMAPConfig{
				hangStage: tc.hangStage,
				sentMessages: map[uint32]string{
					1: syntheticRawEmail("<sent1@qq.test>", "user@qq.test", "bob@example.com", "Sent", "Body"),
				},
			})
			dialer := srv.dialer(150*time.Millisecond, 200*time.Millisecond, 100*time.Millisecond)
			store, cipher, syncMgr := setupRealDialerManagerEnv(t, dialer)

			encCreds, _ := cipher.EncryptCredentials(&crypto.AccountCredentials{
				Username: "user@qq.test",
				Password: "synthetic-qq-password",
			})
			acc := srv.testAccount("QQMail")
			acc.EncryptedCredentials = encCreds
			if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
				t.Fatalf("CreateAccount: %v", err)
			}

			start := time.Now()
			err := syncMgr.SyncAccountOnce(ctx, acc.ID)
			if err == nil {
				t.Fatalf("expected SyncAccountOnce error for %s", tc.name)
			}
			if time.Since(start) >= time.Second {
				t.Fatalf("SyncAccountOnce(%s) took too long: %v", tc.name, time.Since(start))
			}
			if !strings.Contains(err.Error(), tc.wantStage) {
				t.Fatalf("expected stage %q in error, got %q", tc.wantStage, err.Error())
			}

			reloaded, _ := db.GetAccountByID(ctx, store.DB(), acc.ID)
			if reloaded.SyncStatus != "error" {
				t.Fatalf("expected sync_status=error (not auth_error or syncing), got %q (last_error=%q)",
					reloaded.SyncStatus, reloaded.LastError)
			}
			if !strings.Contains(reloaded.LastError, tc.wantStage) {
				t.Fatalf("expected last_error to include %q, got %q", tc.wantStage, reloaded.LastError)
			}
		})
	}
}

func TestSyncSkipsUIDSearchWhenMailboxEmpty(t *testing.T) {
	t.Run("empty_inbox_and_empty_sent_skip_uid_search_over_real_tls", func(t *testing.T) {
		ctx := context.Background()
		// Both INBOX and Sent have 0 messages, with UIDNext=0 (the exact case that previously always issued UID SEARCH 1:*).
		srv := newMockTLSIMAPServer(t, mockTLSIMAPConfig{
			inboxMessages: nil,
			sentMessages:  nil,
			inboxUIDNext:  0,
			sentUIDNext:   0,
		})
		dialer := srv.dialer(500*time.Millisecond, time.Second, 200*time.Millisecond)
		store, cipher, syncMgr := setupRealDialerManagerEnv(t, dialer)

		encCreds, _ := cipher.EncryptCredentials(&crypto.AccountCredentials{
			Username: "user@qq.test",
			Password: "synthetic-qq-password",
		})
		acc := srv.testAccount("QQMail")
		acc.EncryptedCredentials = encCreds
		if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
			t.Fatalf("CreateAccount: %v", err)
		}

		if err := syncMgr.SyncAccountOnce(ctx, acc.ID); err != nil {
			t.Fatalf("SyncAccountOnce empty mailboxes: %v", err)
		}
		if got := srv.getSearchBoxes(); len(got) != 0 {
			t.Fatalf("expected 0 UID SEARCH commands for empty INBOX/Sent, got %v", got)
		}
		reloaded, _ := db.GetAccountByID(ctx, store.DB(), acc.ID)
		if reloaded.SyncStatus != "ok" || reloaded.UIDValidity != 1001 || reloaded.SentUIDValidity != 2002 {
			t.Fatalf("unexpected account sync state after empty sync: %+v", reloaded)
		}
	})

	t.Run("non_empty_inbox_searches_while_empty_sent_skips", func(t *testing.T) {
		ctx := context.Background()
		srv := newMockTLSIMAPServer(t, mockTLSIMAPConfig{
			inboxMessages: map[uint32]string{
				1: syntheticRawEmail("<only-inbox@qq.test>", "a@example.com", "user@qq.test", "One", "Body"),
			},
			sentMessages: nil,
			inboxUIDNext: 2,
			sentUIDNext:  10, // even with UIDNext > 1, NumMessages == 0 must skip UID SEARCH
		})
		dialer := srv.dialer(500*time.Millisecond, time.Second, 200*time.Millisecond)
		store, cipher, syncMgr := setupRealDialerManagerEnv(t, dialer)

		encCreds, _ := cipher.EncryptCredentials(&crypto.AccountCredentials{
			Username: "user@qq.test",
			Password: "synthetic-qq-password",
		})
		acc := srv.testAccount("QQMail")
		acc.EncryptedCredentials = encCreds
		if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
			t.Fatalf("CreateAccount: %v", err)
		}

		if err := syncMgr.SyncAccountOnce(ctx, acc.ID); err != nil {
			t.Fatalf("SyncAccountOnce: %v", err)
		}
		got := srv.getSearchBoxes()
		if len(got) != 1 || got[0] != "INBOX" {
			t.Fatalf("expected UID SEARCH only on INBOX (skipping empty Sent), got %v", got)
		}
	})
}

type failingAfterNBytesWriter struct {
	limit   int
	written int
	err     error
}

func (w *failingAfterNBytesWriter) Write(p []byte) (int, error) {
	if w.written >= w.limit {
		return 0, w.err
	}
	remain := w.limit - w.written
	if len(p) <= remain {
		w.written += len(p)
		return len(p), nil
	}
	w.written += remain
	return remain, w.err
}

func TestFetchRawPeekLocalWriteFailureDoesNotDeadlock(t *testing.T) {
	t.Run("mid_literal_disk_write_error_aborts_cleanly_without_decCh_deadlock", func(t *testing.T) {
		// Stream a 128KB literal in small chunks and then stall mid-literal on the wire.
		// Without closing conn first and draining/unblocking fetchLiteralReader, calling
		// client.Close() would deadlock forever on <-c.decCh!
		const totalSize = 128 * 1024
		sess, cleanup := runWireFetchServer(t, func(tag string, w io.Writer) {
			_, _ = fmt.Fprintf(w, "* 1 FETCH (UID 42 FLAGS () BODY[] {%d}\r\n", totalSize)
			chunk := []byte(strings.Repeat("A", 1024))
			for i := 0; i < 8; i++ {
				if _, err := w.Write(chunk); err != nil {
					return
				}
			}
			// Simulate slow/stalled sender waiting for remaining bytes until client closes conn.
			if conn, ok := w.(net.Conn); ok {
				buf := make([]byte, 64)
				for {
					if _, err := conn.Read(buf); err != nil {
						return
					}
				}
			}
		})
		defer cleanup()

		diskFullErr := errors.New("simulated disk full (ENOSPC)")
		sess.fetchWriterFactory = func(*os.File) io.Writer {
			return &failingAfterNBytesWriter{limit: 32, err: diskFullErr}
		}
		sess.fetchTimeout = 5 * time.Second
		sess.logoutTimeout = 200 * time.Millisecond

		var handleCalls atomic.Int32
		start := time.Now()
		err := sess.FetchRawPeek(context.Background(), 42, func(meta MessageMeta, raw io.Reader) error {
			handleCalls.Add(1)
			return nil
		})
		elapsed := time.Since(start)

		if err == nil || !errors.Is(err, diskFullErr) {
			t.Fatalf("expected diskFullErr, got %v", err)
		}
		if elapsed >= time.Second {
			t.Fatalf("FetchRawPeek write failure took %v (possible deadlock), expected < 1s", elapsed)
		}
		if handleCalls.Load() != 0 {
			t.Fatalf("handle must not be called on local write error")
		}
		entries, _ := os.ReadDir(sess.tempDir)
		if len(entries) != 0 {
			t.Fatalf("expected temp file cleaned up, found %d entries", len(entries))
		}

		// Subsequent sess.Close() must also return immediately without deadlock.
		closeStart := time.Now()
		_ = sess.Close()
		if time.Since(closeStart) >= time.Second {
			t.Fatalf("sess.Close() after write failure hung for %v", time.Since(closeStart))
		}
	})

	t.Run("unwritable_temp_dir_fails_fast", func(t *testing.T) {
		sess, cleanup := runWireFetchServer(t, func(tag string, w io.Writer) {
			t.Errorf("server should never receive FETCH when temp file creation fails")
		})
		defer cleanup()

		sess.tempDir = filepath.Join(t.TempDir(), "nonexistent", "subdir")
		start := time.Now()
		err := sess.FetchRawPeek(context.Background(), 43, func(meta MessageMeta, raw io.Reader) error {
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "create imap fetch temp file") {
			t.Fatalf("expected create temp file error, got %v", err)
		}
		if time.Since(start) >= time.Second {
			t.Fatalf("unwritable tempDir took %v, expected immediate failure", time.Since(start))
		}
	})
}
