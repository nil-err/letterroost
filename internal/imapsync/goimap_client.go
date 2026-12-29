package imapsync

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-sasl"
	"github.com/nil-err/letterroost/internal/db"
)

const (
	capGmailExt imap.Cap = "X-GM-EXT-1"

	DefaultDialTimeout    = 30 * time.Second
	DefaultCommandTimeout = 30 * time.Second
	DefaultFetchTimeout   = 5 * time.Minute
	DefaultLogoutTimeout  = 3 * time.Second

	DefaultIMAPIDName       = "MailHub"
	DefaultIMAPIDVersion    = "dev"
	DefaultIMAPIDVendor     = "LetterRoost"
	DefaultIMAPIDSupportURL = "https://github.com/nil-err/letterroost"
	DefaultIMAPIDAddress    = "support@example.org"
)

var errEmptyBody = errors.New("returned empty body section")

// ErrTruncatedFetch is returned when an IMAP BODY.PEEK[] literal ends before its declared byte length.
var ErrTruncatedFetch = errors.New("imap fetch literal truncated before declared size")

// GoIMAPDialer dials real remote IMAP servers using github.com/emersion/go-imap/v2.
type GoIMAPDialer struct {
	DialTimeout    time.Duration
	CommandTimeout time.Duration
	FetchTimeout   time.Duration
	LogoutTimeout  time.Duration
	TLSConfig      *tls.Config
	TempDir        string
	ClientID       *imap.IDData
}

func (d *GoIMAPDialer) clientIDData() *imap.IDData {
	id := imap.IDData{
		Name:       DefaultIMAPIDName,
		Version:    DefaultIMAPIDVersion,
		Vendor:     DefaultIMAPIDVendor,
		SupportURL: DefaultIMAPIDSupportURL,
		Address:    DefaultIMAPIDAddress,
	}
	if d.ClientID != nil {
		if strings.TrimSpace(d.ClientID.Name) != "" {
			id.Name = strings.TrimSpace(d.ClientID.Name)
		}
		if strings.TrimSpace(d.ClientID.Version) != "" {
			id.Version = strings.TrimSpace(d.ClientID.Version)
		}
		if strings.TrimSpace(d.ClientID.Vendor) != "" {
			id.Vendor = strings.TrimSpace(d.ClientID.Vendor)
		}
		if strings.TrimSpace(d.ClientID.SupportURL) != "" {
			id.SupportURL = strings.TrimSpace(d.ClientID.SupportURL)
		}
		if strings.TrimSpace(d.ClientID.Address) != "" {
			id.Address = strings.TrimSpace(d.ClientID.Address)
		}
	}
	return &id
}

// NewGoIMAPDialer creates a production go-imap/v2 dialer with sensible defaults.
func NewGoIMAPDialer() *GoIMAPDialer {
	return &GoIMAPDialer{
		DialTimeout:    DefaultDialTimeout,
		CommandTimeout: DefaultCommandTimeout,
		FetchTimeout:   DefaultFetchTimeout,
		LogoutTimeout:  DefaultLogoutTimeout,
	}
}

func (d *GoIMAPDialer) dialTimeout() time.Duration {
	if d.DialTimeout > 0 {
		return d.DialTimeout
	}
	return DefaultDialTimeout
}

func (d *GoIMAPDialer) commandTimeout() time.Duration {
	if d.CommandTimeout > 0 {
		return d.CommandTimeout
	}
	return DefaultCommandTimeout
}

func (d *GoIMAPDialer) fetchTimeout() time.Duration {
	if d.FetchTimeout > 0 {
		return d.FetchTimeout
	}
	return DefaultFetchTimeout
}

func (d *GoIMAPDialer) logoutTimeout() time.Duration {
	if d.LogoutTimeout > 0 {
		return d.LogoutTimeout
	}
	return DefaultLogoutTimeout
}

// Dial connects over TLS (or STARTTLS on port 143) and authenticates via LOGIN or XOAUTH2.
func (d *GoIMAPDialer) Dial(ctx context.Context, account *db.Account, auth AuthCredentials) (IMAPSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if account == nil || strings.TrimSpace(account.IMAPHost) == "" {
		return nil, errors.New("imap host is not configured")
	}

	authType := strings.ToLower(strings.TrimSpace(auth.AuthType))
	switch authType {
	case "oauth2":
		if auth.Username == "" || auth.AccessToken == "" {
			return nil, errors.New("oauth2 username and access token are required")
		}
	default:
		if auth.Username == "" || auth.Password == "" {
			return nil, errors.New("imap username and password are required")
		}
	}

	port := account.IMAPPort
	if port <= 0 {
		port = 993
	}
	addr := net.JoinHostPort(strings.TrimSpace(account.IMAPHost), strconv.Itoa(port))

	tlsCfg := &tls.Config{
		ServerName: strings.TrimSpace(account.IMAPHost),
		MinVersion: tls.VersionTLS12,
	}
	if d.TLSConfig != nil {
		tlsCfg = d.TLSConfig.Clone()
		if tlsCfg.ServerName == "" {
			tlsCfg.ServerName = strings.TrimSpace(account.IMAPHost)
		}
	}

	updateCh := make(chan struct{}, 16)
	opts := &imapclient.Options{
		TLSConfig: tlsCfg,
		UnilateralDataHandler: &imapclient.UnilateralDataHandler{
			Mailbox: func(data *imapclient.UnilateralDataMailbox) {
				select {
				case updateCh <- struct{}{}:
				default:
				}
			},
			Expunge: func(seqNum uint32) {
				select {
				case updateCh <- struct{}{}:
				default:
				}
			},
		},
	}

	dialTimeout := d.dialTimeout()
	dialCtx, dialCancel := context.WithTimeout(ctx, dialTimeout)
	defer dialCancel()

	netDialer := &net.Dialer{Timeout: dialTimeout}
	var (
		conn net.Conn
		c    *imapclient.Client
		err  error
	)
	if port == 143 {
		conn, err = netDialer.DialContext(dialCtx, "tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("dial imap %s: %w", addr, err)
		}
		var startTLSC *imapclient.Client
		if err := runGuarded(ctx, func() { _ = conn.Close() }, d.commandTimeout(), "STARTTLS", func() error {
			var serr error
			startTLSC, serr = imapclient.NewStartTLS(conn, opts)
			return serr
		}); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("dial imap starttls %s: %w", addr, err)
		}
		c = startTLSC
	} else {
		tlsDialer := &tls.Dialer{
			NetDialer: netDialer,
			Config:    tlsCfg,
		}
		conn, err = tlsDialer.DialContext(dialCtx, "tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("dial imap %s: %w", addr, err)
		}
		c = imapclient.New(conn, opts)
	}

	sess := &goIMAPSession{
		conn:           conn,
		client:         c,
		updateCh:       updateCh,
		tempDir:        d.TempDir,
		commandTimeout: d.commandTimeout(),
		fetchTimeout:   d.fetchTimeout(),
		logoutTimeout:  d.logoutTimeout(),
	}

	// Wait for the server greeting under CommandTimeout + ctx guard.
	if err := sess.runCommand(ctx, sess.cmdTimeout(), "WaitGreeting", func() error {
		return c.WaitGreeting()
	}); err != nil {
		sess.closeImmediate()
		return nil, fmt.Errorf("imap greeting failed: %w", err)
	}

	// Authenticate according to account auth type.
	switch authType {
	case "oauth2":
		if err := sess.runCommand(ctx, sess.cmdTimeout(), "AUTHENTICATE", func() error {
			return c.Authenticate(newXOAUTH2Client(auth.Username, auth.AccessToken))
		}); err != nil {
			sess.closeImmediate()
			return nil, fmt.Errorf("imap xoauth2 auth failed: %w", sanitizeTokenErr(err, auth.AccessToken))
		}
	default:
		if err := sess.runCommand(ctx, sess.cmdTimeout(), "LOGIN", func() error {
			return c.Login(auth.Username, auth.Password).Wait()
		}); err != nil {
			sess.closeImmediate()
			return nil, fmt.Errorf("imap login failed: %w", sanitizeTokenErr(err, auth.Password))
		}
	}

	// Refresh post-auth capabilities under CommandTimeout so UIDPLUS / MOVE / IDLE / ID / X-GM-EXT-1 detection is accurate.
	var caps imap.CapSet
	if err := sess.runCommand(ctx, sess.cmdTimeout(), "CAPABILITY", func() error {
		var cerr error
		caps, cerr = c.Capability().Wait()
		return cerr
	}); err != nil {
		// Fail immediately on timeout, cancellation, or transport error; only ignore server-side NO/BAD if connection is still healthy.
		var imapErr *imap.Error
		if sess.aborted.Load() || ctx.Err() != nil || !errors.As(err, &imapErr) {
			sess.closeImmediate()
			return nil, fmt.Errorf("imap capability failed: %w", err)
		}
	}
	if len(caps) > 0 {
		sess.caps = caps
	} else {
		// Avoid an unguarded 30s wait inside c.Caps() if CAPABILITY returned no untagged capability list.
		var fallbackCaps imap.CapSet
		if err := sess.runCommand(ctx, sess.cmdTimeout(), "CAPS", func() error {
			fallbackCaps = c.Caps()
			return nil
		}); err != nil {
			sess.closeImmediate()
			return nil, fmt.Errorf("imap capability failed: %w", err)
		}
		if fallbackCaps != nil {
			sess.caps = fallbackCaps
		} else {
			sess.caps = make(imap.CapSet)
		}
	}

	// Best-effort RFC 2971 IMAP ID after login when advertised (improves QQMail / 163 compatibility).
	if sess.hasCap(imap.CapID) {
		if err := sess.runCommand(ctx, sess.cmdTimeout(), "ID", func() error {
			_, ierr := c.ID(d.clientIDData()).Wait()
			return ierr
		}); err != nil {
			// Ignore server-side protocol rejections (NO/BAD) while the connection stays healthy,
			// but fail immediately on timeout, cancellation, or transport disconnect (e.g. EOF).
			var imapErr *imap.Error
			if sess.aborted.Load() || ctx.Err() != nil || !errors.As(err, &imapErr) {
				sess.closeImmediate()
				return nil, fmt.Errorf("imap ID failed: %w", err)
			}
		}
	}

	if sess.hasCap(capGmailExt) {
		tlsClone := tlsCfg.Clone()
		authCopy := auth
		sess.xgmFetcher = func(qctx context.Context, mailbox string, uid uint32) (string, error) {
			return fetchGmailXGMMessageID(qctx, addr, tlsClone, authCopy, mailbox, uid, sess.uidValidity)
		}
	}
	return sess, nil
}

// xoauth2Client implements Google / Microsoft IMAP SASL XOAUTH2 authentication.
type xoauth2Client struct {
	username    string
	accessToken string
}

func newXOAUTH2Client(username, accessToken string) sasl.Client {
	return &xoauth2Client{username: username, accessToken: accessToken}
}

func (x *xoauth2Client) Start() (string, []byte, error) {
	ir := fmt.Sprintf("user=%s\x01auth=Bearer %s\x01\x01", x.username, x.accessToken)
	return "XOAUTH2", []byte(ir), nil
}

func (x *xoauth2Client) Next(_ []byte) ([]byte, error) {
	return []byte{}, nil
}

type goIMAPSession struct {
	conn               net.Conn
	client             *imapclient.Client
	caps               imap.CapSet
	updateCh           chan struct{}
	tempDir            string
	selectedMailbox    string
	uidValidity        uint32
	commandTimeout     time.Duration
	fetchTimeout       time.Duration
	logoutTimeout      time.Duration
	xgmFetcher         func(ctx context.Context, mailbox string, uid uint32) (string, error)
	fetchWriterFactory func(tmpFile *os.File) io.Writer // test hook for simulating local disk write failures
	aborted            atomic.Bool
	closeMu            sync.Mutex
	closed             bool
	clientCloseOnce    sync.Once
	clientCloseErr     error
}

func (s *goIMAPSession) cmdTimeout() time.Duration {
	if s.commandTimeout > 0 {
		return s.commandTimeout
	}
	return DefaultCommandTimeout
}

func (s *goIMAPSession) getFetchTimeout() time.Duration {
	if s.fetchTimeout > 0 {
		return s.fetchTimeout
	}
	return DefaultFetchTimeout
}

func (s *goIMAPSession) getLogoutTimeout() time.Duration {
	if s.logoutTimeout > 0 {
		return s.logoutTimeout
	}
	return DefaultLogoutTimeout
}

func (s *goIMAPSession) abortConn() {
	s.aborted.Store(true)
	if s.conn != nil {
		_ = s.conn.Close()
	}
}

func (s *goIMAPSession) closeImmediate() {
	s.abortConn()
	_ = s.Close()
}

// forceCloseClient ensures underlying conn is closed and waits briefly for go-imap/v2's
// decoder goroutine (<-c.decCh) without ever deadlocking.
func (s *goIMAPSession) forceCloseClient() error {
	s.abortConn()
	if s.client == nil {
		return nil
	}
	s.clientCloseOnce.Do(func() {
		errCh := make(chan error, 1)
		go func() {
			errCh <- s.client.Close()
		}()
		select {
		case err := <-errCh:
			if !errors.Is(err, net.ErrClosed) && !errors.Is(err, io.ErrClosedPipe) {
				s.clientCloseErr = err
			}
		case <-time.After(s.getLogoutTimeout()):
		}
	})
	return s.clientCloseErr
}

type literalReadTracker struct {
	r       io.Reader
	readErr bool
}

func (t *literalReadTracker) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if err != nil {
		t.readErr = true
	}
	return n, err
}

// abortLiteralFetch breaks out of a mid-literal FETCH failure (such as local write error or
// truncated literal) by closing the underlying net.Conn FIRST. Only when the literal reader
// has NOT yet observed a read error (e.g. local disk Write failed while go-imap/v2's decoder
// is still blocked waiting on its literal-done channel) do we drain buffered literal bytes
// to unblock the decoder cleanly without racing on bufio.Reader.
func (s *goIMAPSession) abortLiteralFetch(lit io.Reader, literalAlreadyEnded bool) {
	s.abortConn()
	if lit != nil && !literalAlreadyEnded && s.conn != nil {
		_, _ = io.Copy(io.Discard, lit)
	}
	_ = s.forceCloseClient()
}

func (s *goIMAPSession) runCommand(ctx context.Context, timeout time.Duration, op string, fn func() error) error {
	return runGuarded(ctx, s.abortConn, timeout, op, fn)
}

func runGuarded(ctx context.Context, abort func(), timeout time.Duration, op string, fn func() error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		if abort != nil {
			abort()
		}
		return fmt.Errorf("imap %s canceled: %w", op, err)
	}

	var (
		runCtx context.Context
		cancel context.CancelFunc
	)
	if timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
	} else {
		runCtx, cancel = context.WithCancel(ctx)
	}
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- fn()
	}()

	select {
	case err := <-done:
		return err
	case <-runCtx.Done():
		// Force-close underlying net.Conn immediately to break go-imap/v2's blocking read/write.
		if abort != nil {
			abort()
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
		if ctx.Err() == nil && errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("imap %s timed out after %s: %w", op, timeout, context.DeadlineExceeded)
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("imap %s timed out: %w", op, ctx.Err())
		}
		return fmt.Errorf("imap %s canceled: %w", op, runCtx.Err())
	}
}

func wrapIMAPOpErr(op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	return fmt.Errorf("imap %s: %w", op, err)
}

func (s *goIMAPSession) hasCap(cap imap.Cap) bool {
	if s.caps != nil {
		return s.caps.Has(cap)
	}
	if s.client == nil {
		return false
	}
	return s.client.Caps().Has(cap)
}

func (s *goIMAPSession) HasUIDPlus() bool {
	return s.hasCap(imap.CapUIDPlus) || s.hasCap(imap.CapIMAP4rev2)
}

func (s *goIMAPSession) HasMove() bool {
	return s.hasCap(imap.CapMove) || s.hasCap(imap.CapIMAP4rev2)
}

func (s *goIMAPSession) HasIdle() bool {
	return s.hasCap(imap.CapIdle) || s.hasCap(imap.CapIMAP4rev2)
}

func (s *goIMAPSession) ListMailboxes(ctx context.Context) ([]MailboxInfo, error) {
	var list []*imap.ListData
	if err := s.runCommand(ctx, s.cmdTimeout(), "LIST", func() error {
		var cerr error
		list, cerr = s.client.List("", "*", nil).Collect()
		return cerr
	}); err != nil {
		return nil, wrapIMAPOpErr("LIST", err)
	}
	out := make([]MailboxInfo, 0, len(list))
	for _, item := range list {
		attrs := make([]string, 0, len(item.Attrs))
		for _, a := range item.Attrs {
			attrs = append(attrs, string(a))
		}
		out = append(out, MailboxInfo{
			Name:  item.Mailbox,
			Attrs: attrs,
		})
	}
	return out, nil
}

func (s *goIMAPSession) Select(ctx context.Context, mailbox string, readOnly bool) (*MailboxStatus, error) {
	op := fmt.Sprintf("SELECT %q", mailbox)
	if readOnly {
		op = fmt.Sprintf("EXAMINE %q", mailbox)
	}
	var data *imap.SelectData
	if err := s.runCommand(ctx, s.cmdTimeout(), op, func() error {
		var cerr error
		data, cerr = s.client.Select(mailbox, &imap.SelectOptions{ReadOnly: readOnly}).Wait()
		return cerr
	}); err != nil {
		return nil, wrapIMAPOpErr(op, err)
	}
	s.selectedMailbox = mailbox
	s.uidValidity = data.UIDValidity
	return &MailboxStatus{
		Name:        mailbox,
		UIDValidity: data.UIDValidity,
		UIDNext:     uint32(data.UIDNext),
		NumMessages: data.NumMessages,
	}, nil
}

func (s *goIMAPSession) UIDSearchSince(ctx context.Context, minUID uint32) ([]uint32, error) {
	if minUID == 0 {
		minUID = 1
	}
	var uidSet imap.UIDSet
	uidSet.AddRange(imap.UID(minUID), 0) // minUID:*
	op := fmt.Sprintf("UID SEARCH >= %d", minUID)
	var data *imap.SearchData
	if err := s.runCommand(ctx, s.cmdTimeout(), op, func() error {
		var cerr error
		data, cerr = s.client.UIDSearch(&imap.SearchCriteria{
			UID: []imap.UIDSet{uidSet},
		}, nil).Wait()
		return cerr
	}); err != nil {
		return nil, wrapIMAPOpErr(op, err)
	}
	rawUIDs := data.AllUIDs()
	out := make([]uint32, 0, len(rawUIDs))
	for _, u := range rawUIDs {
		if uint32(u) >= minUID {
			out = append(out, uint32(u))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

func (s *goIMAPSession) UIDExists(ctx context.Context, uid uint32) (bool, error) {
	if uid == 0 {
		return false, nil
	}
	op := fmt.Sprintf("UID SEARCH %d", uid)
	var data *imap.SearchData
	if err := s.runCommand(ctx, s.cmdTimeout(), op, func() error {
		var cerr error
		data, cerr = s.client.UIDSearch(&imap.SearchCriteria{
			UID: []imap.UIDSet{imap.UIDSetNum(imap.UID(uid))},
		}, nil).Wait()
		return cerr
	}); err != nil {
		return false, wrapIMAPOpErr(op, err)
	}
	for _, u := range data.AllUIDs() {
		if uint32(u) == uid {
			return true, nil
		}
	}
	return false, nil
}

// FetchRawPeek streams BODY.PEEK[] into an ephemeral temp file, strictly verifies that
// written == literal.Size() with zero read error AND that the entire FETCH command completed
// cleanly (fetchCmd.Close() == nil), and ONLY THEN invokes handle for archive ingestion.
func (s *goIMAPSession) FetchRawPeek(ctx context.Context, uid uint32, handle func(meta MessageMeta, raw io.Reader) error) error {
	tmpFile, err := os.CreateTemp(s.tempDir, "mailhub-imap-fetch-*.eml")
	if err != nil {
		return fmt.Errorf("create imap fetch temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}()

	var dst io.Writer = tmpFile
	if s.fetchWriterFactory != nil {
		dst = s.fetchWriterFactory(tmpFile)
	}

	var meta MessageMeta
	op := fmt.Sprintf("FETCH UID %d", uid)
	if err := s.runCommand(ctx, s.getFetchTimeout(), op, func() error {
		uidSet := imap.UIDSetNum(imap.UID(uid))
		var gotBody bool
		var err error
		meta, gotBody, err = s.spoolFetchBody(uidSet, uid, dst)
		if err == nil && !gotBody {
			// go-imap routes UID FETCH literals before it can read a trailing UID.
			// Resolve the current sequence number without a literal, then fetch using
			// that number so routing is independent of field order. spoolFetchBody
			// verifies the returned UID before its bytes can reach the caller.
			matches, lookupErr := s.client.Fetch(uidSet, &imap.FetchOptions{UID: true}).Collect()
			if lookupErr != nil {
				return lookupErr
			}
			for _, match := range matches {
				if match.UID == imap.UID(uid) {
					meta, gotBody, err = s.spoolFetchBody(imap.SeqSetNum(match.SeqNum), uid, dst)
					break
				}
			}
		}
		if err != nil {
			return err
		}
		if !gotBody {
			return fmt.Errorf("imap FETCH UID %d %w", uid, errEmptyBody)
		}
		return nil
	}); err != nil {
		return err
	}

	// Capture Gmail X-GM-MSGID when server supports X-GM-EXT-1 (used by Gmail REST API INBOX label removal).
	if s.xgmFetcher != nil && meta.RemoteMsgID == "" {
		id, err := s.fetchGmailIDWithRetry(ctx, meta.UID)
		if err != nil {
			slog.Warn("archiving without X-GM-MSGID", "mailbox", s.selectedMailbox, "uid", meta.UID, "error", gmailLookupError(err))
		} else {
			meta.RemoteMsgID = id
		}
	}

	if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind imap fetch temp file: %w", err)
	}
	return handle(meta, tmpFile)
}

func (s *goIMAPSession) gmailMessageID(ctx context.Context, uid uint32) (string, error) {
	if s.xgmFetcher == nil {
		return "", ErrMissingGmailMsgID
	}
	return s.xgmFetcher(ctx, s.selectedMailbox, uid)
}

func (s *goIMAPSession) fetchGmailIDWithRetry(ctx context.Context, uid uint32) (string, error) {
	var err error
	for _, delay := range [...]time.Duration{0, 250 * time.Millisecond, 750 * time.Millisecond} {
		if delay > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(delay):
			}
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		var id string
		id, err = s.gmailMessageID(ctx, uid)
		if err == nil {
			if _, err = FormatGmailMessageIDHex(id); err == nil {
				return strings.TrimSpace(id), nil
			}
		}
	}
	return "", err
}

// Never include server text or credentials in logs or persisted removal errors.
func gmailLookupError(err error) string {
	var netErr net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	case errors.Is(err, errGmailUIDValidity):
		return errGmailUIDValidity.Error()
	case errors.Is(err, ErrMissingGmailMsgID):
		return "missing or invalid X-GM-MSGID"
	default:
		return "IMAP lookup failed"
	}
}

// spoolFetchBody keeps the literal private until the tagged response succeeds
// and the response identifies the requested UID.
func (s *goIMAPSession) spoolFetchBody(set imap.NumSet, uid uint32, dst io.Writer) (MessageMeta, bool, error) {
	bodySec := &imap.FetchItemBodySection{Peek: true}
	fetchCmd := s.client.Fetch(set, &imap.FetchOptions{
		UID: true, Flags: true, InternalDate: true,
		BodySection: []*imap.FetchItemBodySection{bodySec},
	})
	var meta MessageMeta
	gotBody := false
	if msg := fetchCmd.Next(); msg != nil {
		for item := msg.Next(); item != nil; item = msg.Next() {
			switch v := item.(type) {
			case imapclient.FetchItemDataUID:
				meta.UID = uint32(v.UID)
			case imapclient.FetchItemDataFlags:
				for _, f := range v.Flags {
					switch f {
					case imap.FlagSeen:
						meta.Seen = true
					case imap.FlagFlagged:
						meta.Flagged = true
					}
				}
			case imapclient.FetchItemDataInternalDate:
				meta.InternalDate = v.Time.UTC()
			case imapclient.FetchItemDataBodySection:
				if v.Literal == nil || gotBody || !v.MatchCommand(bodySec) {
					continue
				}
				expectedSize := v.Literal.Size()
				if expectedSize < 0 {
					s.abortLiteralFetch(v.Literal, false)
					return meta, false, fmt.Errorf("%w: uid=%d negative declared size %d", ErrTruncatedFetch, uid, expectedSize)
				}
				tracker := &literalReadTracker{r: v.Literal}
				written, err := io.Copy(dst, tracker)
				if err != nil {
					// Close the connection before draining on a local write failure so
					// go-imap can exit without racing another reader.
					s.abortLiteralFetch(v.Literal, tracker.readErr)
					return meta, false, fmt.Errorf("read imap literal uid=%d: %w", uid, err)
				}
				if written != expectedSize {
					s.abortLiteralFetch(v.Literal, tracker.readErr)
					return meta, false, fmt.Errorf("%w: uid=%d got %d bytes, expected %d", ErrTruncatedFetch, uid, written, expectedSize)
				}
				gotBody = true
			}
		}
	}
	if err := fetchCmd.Close(); err != nil {
		return meta, false, fmt.Errorf("imap FETCH UID %d failed: %w", uid, err)
	}
	if gotBody && meta.UID != uid {
		return meta, false, fmt.Errorf("imap FETCH UID mismatch: requested %d, received %d", uid, meta.UID)
	}
	return meta, gotBody, nil
}

func (s *goIMAPSession) StoreDeleted(ctx context.Context, uid uint32) error {
	op := fmt.Sprintf("UID STORE +FLAGS (\\Deleted) uid=%d", uid)
	err := s.runCommand(ctx, s.cmdTimeout(), op, func() error {
		cmd := s.client.Store(imap.UIDSetNum(imap.UID(uid)), &imap.StoreFlags{
			Op:     imap.StoreFlagsAdd,
			Silent: true,
			Flags:  []imap.Flag{imap.FlagDeleted},
		}, nil)
		return cmd.Close()
	})
	return wrapIMAPOpErr(op, err)
}

func (s *goIMAPSession) UIDExpunge(ctx context.Context, uid uint32) error {
	if !s.HasUIDPlus() {
		return errors.New("imap server lacks UIDPLUS capability; refusing unsafe EXPUNGE")
	}
	op := fmt.Sprintf("UID EXPUNGE uid=%d", uid)
	err := s.runCommand(ctx, s.cmdTimeout(), op, func() error {
		return s.client.UIDExpunge(imap.UIDSetNum(imap.UID(uid))).Close()
	})
	return wrapIMAPOpErr(op, err)
}

func (s *goIMAPSession) UIDMove(ctx context.Context, uid uint32, destMailbox string) error {
	if !s.HasMove() {
		return errors.New("imap server lacks MOVE capability; refusing unsafe EXPUNGE fallback")
	}
	op := fmt.Sprintf("UID MOVE uid=%d to %q", uid, destMailbox)
	err := s.runCommand(ctx, s.cmdTimeout(), op, func() error {
		_, cerr := s.client.Move(imap.UIDSetNum(imap.UID(uid)), destMailbox).Wait()
		return cerr
	})
	return wrapIMAPOpErr(op, err)
}

func (s *goIMAPSession) Append(ctx context.Context, mailbox string, r io.Reader, size int64, flags []string, date time.Time) error {
	imapFlags := make([]imap.Flag, 0, len(flags))
	for _, f := range flags {
		if strings.TrimSpace(f) != "" {
			imapFlags = append(imapFlags, imap.Flag(f))
		}
	}
	opts := &imap.AppendOptions{
		Flags: imapFlags,
		Time:  date.UTC(),
	}
	op := fmt.Sprintf("APPEND %q", mailbox)
	return s.runCommand(ctx, s.cmdTimeout(), op, func() error {
		cmd := s.client.Append(mailbox, size, opts)
		if _, err := io.Copy(cmd, r); err != nil {
			_ = cmd.Close()
			return fmt.Errorf("imap APPEND write to %q: %w", mailbox, err)
		}
		if err := cmd.Close(); err != nil {
			return fmt.Errorf("imap APPEND close %q: %w", mailbox, err)
		}
		if _, err := cmd.Wait(); err != nil {
			return fmt.Errorf("imap APPEND wait %q: %w", mailbox, err)
		}
		return nil
	})
}

func (s *goIMAPSession) Idle(ctx context.Context) (<-chan IdleEvent, func() error, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !s.HasIdle() {
		return nil, nil, errors.New("imap server does not support IDLE")
	}
	for {
		select {
		case <-s.updateCh:
		default:
			goto drained
		}
	}
drained:
	var idleCmd *imapclient.IdleCommand
	if err := s.runCommand(ctx, s.cmdTimeout(), "IDLE start", func() error {
		var ierr error
		idleCmd, ierr = s.client.Idle()
		return ierr
	}); err != nil {
		return nil, nil, wrapIMAPOpErr("IDLE start", err)
	}

	events := make(chan IdleEvent, 4)
	doneCh := make(chan struct{})
	var stopOnce sync.Once
	stopFn := func() error {
		var stopErr error
		stopOnce.Do(func() {
			timeout := s.cmdTimeout()
			if ctx.Err() != nil {
				timeout = s.getLogoutTimeout()
			}
			stopErr = runGuarded(context.Background(), s.abortConn, timeout, "IDLE DONE", func() error {
				err := idleCmd.Close()
				<-doneCh
				return err
			})
		})
		return stopErr
	}

	go func() {
		defer close(doneCh)
		waitErrCh := make(chan error, 1)
		go func() {
			waitErrCh <- idleCmd.Wait()
		}()

		for {
			select {
			case <-s.updateCh:
				select {
				case events <- IdleEvent{MailboxUpdated: true}:
				default:
				}
			case err := <-waitErrCh:
				if err != nil {
					select {
					case events <- IdleEvent{Err: err}:
					default:
					}
				}
				close(events)
				return
			case <-ctx.Done():
				_ = runGuarded(context.Background(), s.abortConn, s.getLogoutTimeout(), "IDLE cancel", func() error {
					_ = idleCmd.Close()
					<-waitErrCh
					return nil
				})
				close(events)
				return
			}
		}
	}()

	return events, stopFn, nil
}

func (s *goIMAPSession) Noop(ctx context.Context) error {
	err := s.runCommand(ctx, s.cmdTimeout(), "NOOP", func() error {
		return s.client.Noop().Wait()
	})
	return wrapIMAPOpErr("NOOP", err)
}

func (s *goIMAPSession) Close() error {
	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		return nil
	}
	s.closed = true
	aborted := s.aborted.Load()
	s.closeMu.Unlock()

	if !aborted && s.client != nil {
		_ = s.runCommand(context.Background(), s.getLogoutTimeout(), "LOGOUT", func() error {
			return s.client.Logout().Wait()
		})
	}
	return s.forceCloseClient()
}
