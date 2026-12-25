package imapsync

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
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

type fakeMessage struct {
	UID          uint32
	RemoteMsgID  string
	Raw          []byte
	Seen         bool
	Flagged      bool
	Deleted      bool
	InternalDate time.Time
}

type fakeMailbox struct {
	Info        MailboxInfo
	UIDValidity uint32
	NextUID     uint32
	Messages    map[uint32]*fakeMessage
}

type fakeIMAPServer struct {
	mu           sync.Mutex
	hasUIDPlus   bool
	hasMove      bool
	hasIdle      bool
	isGmail      bool
	mailboxes    map[string]*fakeMailbox
	dialCount    int
	failNextDial int
	idleWaiters  []chan IdleEvent

	// Audit trails for assertions.
	peekedUIDs   []uint32
	deletedUIDs  []uint32
	expungedUIDs []uint32
	movedRecords []string
	sentSelectRO []bool
}

func newFakeIMAPServer(hasUIDPlus, hasMove, hasIdle, isGmail bool) *fakeIMAPServer {
	s := &fakeIMAPServer{
		hasUIDPlus: hasUIDPlus,
		hasMove:    hasMove,
		hasIdle:    hasIdle,
		isGmail:    isGmail,
		mailboxes:  make(map[string]*fakeMailbox),
	}
	s.addMailbox("INBOX", nil, 1001)
	if isGmail {
		s.addMailbox("[Gmail]/All Mail", []string{`\All`}, 1002)
		s.addMailbox("[Gmail]/Sent Mail", []string{`\Sent`}, 1003)
		s.addMailbox("[Gmail]/Trash", []string{`\Trash`}, 1004)
	} else {
		s.addMailbox("Sent", []string{`\Sent`}, 2001)
		s.addMailbox("Trash", []string{`\Trash`}, 2002)
	}
	return s
}

func (s *fakeIMAPServer) addMailbox(name string, attrs []string, uidValidity uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mailboxes[name] = &fakeMailbox{
		Info:        MailboxInfo{Name: name, Attrs: attrs},
		UIDValidity: uidValidity,
		NextUID:     1,
		Messages:    make(map[uint32]*fakeMessage),
	}
}

func (s *fakeIMAPServer) appendMessage(mailbox string, raw string, seen, flagged bool) uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	mb := s.mailboxes[mailbox]
	uid := mb.NextUID
	mb.NextUID++
	msg := &fakeMessage{
		UID:          uid,
		Raw:          []byte(raw),
		Seen:         seen,
		Flagged:      flagged,
		InternalDate: time.Date(2026, 12, 8, 9, 0, int(uid), 0, time.UTC),
	}
	if s.isGmail {
		msg.RemoteMsgID = fmt.Sprintf("%d", uint64(1278455344230334860)+uint64(uid))
	}
	mb.Messages[uid] = msg
	if s.isGmail && mailbox == "INBOX" {
		// Mirror in Gmail All Mail to model Gmail label semantics.
		all := s.mailboxes["[Gmail]/All Mail"]
		allUID := all.NextUID
		all.NextUID++
		cp := *msg
		cp.UID = allUID
		all.Messages[allUID] = &cp
	}
	if mailbox == "INBOX" {
		for _, ch := range s.idleWaiters {
			select {
			case ch <- IdleEvent{MailboxUpdated: true}:
			default:
			}
		}
	}
	return uid
}

func (s *fakeIMAPServer) forceIdleDisconnect() {
	s.mu.Lock()
	waiters := append([]chan IdleEvent(nil), s.idleWaiters...)
	s.idleWaiters = nil
	s.mu.Unlock()
	for _, ch := range waiters {
		select {
		case ch <- IdleEvent{Err: errors.New("simulated TCP reset during IDLE")}:
		default:
		}
	}
}

type fakeDialer struct {
	mu      sync.Mutex
	servers map[string]*fakeIMAPServer
}

func newFakeDialer() *fakeDialer {
	return &fakeDialer{servers: make(map[string]*fakeIMAPServer)}
}

func (d *fakeDialer) register(accountName string, srv *fakeIMAPServer) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.servers[accountName] = srv
}

func (d *fakeDialer) Dial(_ context.Context, account *db.Account, _ AuthCredentials) (IMAPSession, error) {
	d.mu.Lock()
	srv, ok := d.servers[account.Name]
	d.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("no fake IMAP server for %q", account.Name)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	srv.dialCount++
	if srv.failNextDial > 0 {
		srv.failNextDial--
		return nil, errors.New("simulated transient network failure")
	}
	return &fakeIMAPSession{srv: srv}, nil
}

type fakeIMAPSession struct {
	srv      *fakeIMAPServer
	selected string
	readOnly bool
}

func (fs *fakeIMAPSession) HasUIDPlus() bool { return fs.srv.hasUIDPlus }
func (fs *fakeIMAPSession) HasMove() bool    { return fs.srv.hasMove }
func (fs *fakeIMAPSession) HasIdle() bool    { return fs.srv.hasIdle }

func (fs *fakeIMAPSession) ListMailboxes(_ context.Context) ([]MailboxInfo, error) {
	fs.srv.mu.Lock()
	defer fs.srv.mu.Unlock()
	out := make([]MailboxInfo, 0, len(fs.srv.mailboxes))
	for _, mb := range fs.srv.mailboxes {
		out = append(out, mb.Info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (fs *fakeIMAPSession) Select(_ context.Context, mailbox string, readOnly bool) (*MailboxStatus, error) {
	fs.srv.mu.Lock()
	defer fs.srv.mu.Unlock()
	mb, ok := fs.srv.mailboxes[mailbox]
	if !ok {
		return nil, fmt.Errorf("mailbox %q does not exist", mailbox)
	}
	fs.selected = mailbox
	fs.readOnly = readOnly
	if strings.Contains(strings.ToLower(mailbox), "sent") || strings.Contains(mailbox, "已发送") {
		fs.srv.sentSelectRO = append(fs.srv.sentSelectRO, readOnly)
	}
	return &MailboxStatus{
		Name:        mailbox,
		UIDValidity: mb.UIDValidity,
		UIDNext:     mb.NextUID,
		NumMessages: uint32(len(mb.Messages)),
	}, nil
}

func (fs *fakeIMAPSession) UIDSearchSince(_ context.Context, minUID uint32) ([]uint32, error) {
	fs.srv.mu.Lock()
	defer fs.srv.mu.Unlock()
	mb := fs.srv.mailboxes[fs.selected]
	if mb == nil {
		return nil, errors.New("no mailbox selected")
	}
	var uids []uint32
	for uid := range mb.Messages {
		if uid >= minUID {
			uids = append(uids, uid)
		}
	}
	sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })
	return uids, nil
}

func (fs *fakeIMAPSession) UIDExists(_ context.Context, uid uint32) (bool, error) {
	fs.srv.mu.Lock()
	defer fs.srv.mu.Unlock()
	mb := fs.srv.mailboxes[fs.selected]
	if mb == nil {
		return false, errors.New("no mailbox selected")
	}
	_, ok := mb.Messages[uid]
	return ok, nil
}

func (fs *fakeIMAPSession) FetchRawPeek(_ context.Context, uid uint32, handle func(meta MessageMeta, raw io.Reader) error) error {
	fs.srv.mu.Lock()
	mb := fs.srv.mailboxes[fs.selected]
	if mb == nil {
		fs.srv.mu.Unlock()
		return errors.New("no mailbox selected")
	}
	m, ok := mb.Messages[uid]
	if !ok {
		fs.srv.mu.Unlock()
		return fmt.Errorf("uid %d not found", uid)
	}
	// BODY.PEEK[] MUST NEVER set m.Seen = true!
	fs.srv.peekedUIDs = append(fs.srv.peekedUIDs, uid)
	rawCopy := append([]byte(nil), m.Raw...)
	meta := MessageMeta{
		UID:          m.UID,
		RemoteMsgID:  m.RemoteMsgID,
		Seen:         m.Seen,
		Flagged:      m.Flagged,
		InternalDate: m.InternalDate,
	}
	fs.srv.mu.Unlock()

	return handle(meta, bytes.NewReader(rawCopy))
}

func (fs *fakeIMAPSession) StoreDeleted(_ context.Context, uid uint32) error {
	fs.srv.mu.Lock()
	defer fs.srv.mu.Unlock()
	if fs.readOnly {
		return errors.New("mailbox selected read-only")
	}
	mb := fs.srv.mailboxes[fs.selected]
	m, ok := mb.Messages[uid]
	if !ok {
		return nil
	}
	m.Deleted = true
	fs.srv.deletedUIDs = append(fs.srv.deletedUIDs, uid)
	return nil
}

func (fs *fakeIMAPSession) UIDExpunge(_ context.Context, uid uint32) error {
	fs.srv.mu.Lock()
	defer fs.srv.mu.Unlock()
	if !fs.srv.hasUIDPlus {
		return errors.New("UIDPLUS not supported")
	}
	mb := fs.srv.mailboxes[fs.selected]
	if m, ok := mb.Messages[uid]; ok && m.Deleted {
		delete(mb.Messages, uid)
	}
	fs.srv.expungedUIDs = append(fs.srv.expungedUIDs, uid)
	return nil
}

func (fs *fakeIMAPSession) UIDMove(_ context.Context, uid uint32, destMailbox string) error {
	fs.srv.mu.Lock()
	defer fs.srv.mu.Unlock()
	if !fs.srv.hasMove {
		return errors.New("MOVE not supported")
	}
	src := fs.srv.mailboxes[fs.selected]
	dst := fs.srv.mailboxes[destMailbox]
	if src == nil || dst == nil {
		return fmt.Errorf("invalid move %s -> %s", fs.selected, destMailbox)
	}
	if m, ok := src.Messages[uid]; ok {
		delete(src.Messages, uid)
		newUID := dst.NextUID
		dst.NextUID++
		cp := *m
		cp.UID = newUID
		dst.Messages[newUID] = &cp
		fs.srv.movedRecords = append(fs.srv.movedRecords, fmt.Sprintf("%d->%s", uid, destMailbox))
	}
	return nil
}

func (fs *fakeIMAPSession) Append(_ context.Context, mailbox string, r io.Reader, _ int64, flags []string, date time.Time) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	fs.srv.mu.Lock()
	defer fs.srv.mu.Unlock()
	mb, ok := fs.srv.mailboxes[mailbox]
	if !ok {
		return fmt.Errorf("mailbox %q does not exist", mailbox)
	}
	seen := false
	for _, f := range flags {
		if strings.EqualFold(f, `\Seen`) {
			seen = true
		}
	}
	uid := mb.NextUID
	mb.NextUID++
	mb.Messages[uid] = &fakeMessage{
		UID:          uid,
		Raw:          raw,
		Seen:         seen,
		InternalDate: date.UTC(),
	}
	return nil
}

func (fs *fakeIMAPSession) Idle(ctx context.Context) (<-chan IdleEvent, func() error, error) {
	ch := make(chan IdleEvent, 4)
	fs.srv.mu.Lock()
	fs.srv.idleWaiters = append(fs.srv.idleWaiters, ch)
	fs.srv.mu.Unlock()

	var once sync.Once
	stop := func() error {
		once.Do(func() {
			fs.srv.mu.Lock()
			kept := fs.srv.idleWaiters[:0]
			for _, w := range fs.srv.idleWaiters {
				if w != ch {
					kept = append(kept, w)
				}
			}
			fs.srv.idleWaiters = kept
			fs.srv.mu.Unlock()
		})
		return nil
	}
	return ch, stop, nil
}

func (fs *fakeIMAPSession) Noop(_ context.Context) error { return nil }
func (fs *fakeIMAPSession) Close() error                 { return nil }

func setupSyncTestEnv(t *testing.T) (*db.Store, *storage.Manager, *crypto.Cipher, *fakeDialer, *oauth.Manager, *archive.Engine, *Manager) {
	t.Helper()
	ctx := context.Background()
	dataDir := t.TempDir()

	store, err := db.Open(ctx, dataDir+"/db/mailhub.sqlite")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	storageMgr, err := storage.NewManager(dataDir)
	if err != nil {
		t.Fatalf("storage.NewManager: %v", err)
	}
	t.Cleanup(func() { _ = storageMgr.Close() })

	keyB64, _ := crypto.GenerateKeyBase64()
	cipher, _ := crypto.NewFromString(keyB64)
	oauthMgr := oauth.NewManager(store, cipher, oauth.Config{})
	dialer := newFakeDialer()
	resolver := NewCredentialResolver(cipher, oauthMgr)
	cleaner := NewRemoteCleaner(dialer, resolver)
	engine := archive.NewEngine(store, storageMgr, archive.WithRemoteCleaner(cleaner))
	syncMgr := NewManager(store, engine, dialer, resolver, ManagerConfig{
		PollInterval:          40 * time.Millisecond,
		RemovalInterval:       30 * time.Millisecond,
		ReconnectInitialDelay: 15 * time.Millisecond,
		ReconnectMaxDelay:     60 * time.Millisecond,
	})
	return store, storageMgr, cipher, dialer, oauthMgr, engine, syncMgr
}

func syntheticRawEmail(msgID, from, to, subject, body string) string {
	return fmt.Sprintf("Message-ID: %s\r\nFrom: %s\r\nTo: %s\r\nSubject: %s\r\nDate: Tue, 08 Dec 2026 09:00:00 +0000\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n%s\r\n",
		msgID, from, to, subject, body)
}

func TestSyncBodyPeekSentReadOnlyAndReconnectBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	store, storageMgr, cipher, dialer, _, _, syncMgr := setupSyncTestEnv(t)

	encCreds, err := cipher.EncryptCredentials(&crypto.AccountCredentials{
		Username: "user@qq.test",
		Password: "synthetic-app-password",
	})
	if err != nil {
		t.Fatalf("EncryptCredentials: %v", err)
	}
	acc := &db.Account{
		Name:                 "QQMail",
		Email:                "user@qq.test",
		ProviderType:         "qqmail",
		IMAPHost:             "imap.qq.com",
		IMAPPort:             993,
		AuthType:             "password",
		EncryptedCredentials: encCreds,
		RemoteRemoveMode:     db.RemoteRemoveModeExpunge,
	}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	// Custom Chinese Sent mailbox without \Sent attribute to test fallback discovery ("已发送").
	srv := newFakeIMAPServer(true, true, true, false)
	delete(srv.mailboxes, "Sent")
	srv.addMailbox("已发送", nil, 3001)
	srv.failNextDial = 1 // Force initial transient dial failure -> verify exponential backoff reconnect!

	uid1 := srv.appendMessage("INBOX", syntheticRawEmail("<in-1@qq.test>", "alice@example.com", "user@qq.test", "Unseen Test", "Must stay unread remotely"), false, false)
	sentUID := srv.appendMessage("已发送", syntheticRawEmail("<sent-1@qq.test>", "user@qq.test", "bob@example.com", "Sent Copy", "Outgoing message"), true, false)
	dialer.register("QQMail", srv)

	if err := syncMgr.Start(ctx); err != nil {
		t.Fatalf("syncMgr.Start: %v", err)
	}
	defer syncMgr.Stop()

	// Wait until backoff reconnect succeeds and both INBOX + Sent are ingested.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		msgs, _ := db.SearchMessages(ctx, store.DB(), db.SearchFilter{AccountID: acc.ID})
		if len(msgs) >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Inject an IDLE disconnect + new message to verify IDLE reconnect & delivery!
	srv.forceIdleDisconnect()
	time.Sleep(30 * time.Millisecond)
	srv.appendMessage("INBOX", syntheticRawEmail("<in-2@qq.test>", "carol@example.com", "user@qq.test", "After Reconnect", "Arrived after disconnect"), false, true)

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		msgs, _ := db.SearchMessages(ctx, store.DB(), db.SearchFilter{AccountID: acc.ID})
		if len(msgs) >= 3 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	msgs, err := db.SearchMessages(ctx, store.DB(), db.SearchFilter{AccountID: acc.ID})
	if err != nil || len(msgs) != 3 {
		t.Fatalf("expected 3 ingested messages (2 inbox + 1 sent), got %d err=%v", len(msgs), err)
	}

	// Verify BODY.PEEK[] left remote \Seen flag untouched on uid1.
	srv.mu.Lock()
	remoteMsg1 := srv.mailboxes["INBOX"].Messages[uid1]
	remoteSent := srv.mailboxes["已发送"].Messages[sentUID]
	dialCount := srv.dialCount
	sentRO := append([]bool(nil), srv.sentSelectRO...)
	srv.mu.Unlock()

	if remoteMsg1 == nil || remoteMsg1.Seen {
		t.Fatalf("CRITICAL: BODY.PEEK[] must NOT modify remote \\Seen flag on INBOX uid=%d", uid1)
	}
	if remoteSent == nil {
		t.Fatal("CRITICAL: remote Sent message must NEVER be deleted")
	}
	if dialCount < 2 {
		t.Fatalf("expected reconnect dialCount >= 2, got %d", dialCount)
	}
	for _, ro := range sentRO {
		if !ro {
			t.Fatal("Sent mailbox must always be selected read-only (EXAMINE)")
		}
	}

	// Verify Sent landed in archive/QQMail/Sent/YYYY/YYYY-MM/ and is deduplicated on re-sync.
	var foundSent bool
	for _, m := range msgs {
		if m.IsSent {
			foundSent = true
			if !strings.HasPrefix(m.ArchiveRelPath, "archive/QQMail/Sent/2026/2026-12/") {
				t.Fatalf("unexpected Sent archive path: %q", m.ArchiveRelPath)
			}
			if m.InboxActive {
				t.Fatal("Sent message must not have inbox_active=true")
			}
			if err := storageMgr.VerifyArchive(m.ArchiveRelPath, m.ContentSHA256, m.RawSize); err != nil {
				t.Fatalf("VerifyArchive Sent: %v", err)
			}
		}
	}
	if !foundSent {
		t.Fatal("expected Sent message to be archived locally")
	}

	// Re-syncing explicitly must remain completely idempotent (no duplicate Sent/Inbox rows).
	if err := syncMgr.SyncAccountOnce(ctx, acc.ID); err != nil {
		t.Fatalf("SyncAccountOnce idempotency check: %v", err)
	}
	msgsAfter, _ := db.SearchMessages(ctx, store.DB(), db.SearchFilter{AccountID: acc.ID})
	if len(msgsAfter) != 3 {
		t.Fatalf("expected 3 messages after idempotent re-sync, got %d", len(msgsAfter))
	}
}

func TestRemoteRemovalGmailExpungeAndNoUIDPlusFallbackToMove(t *testing.T) {
	fakeAccess := "fixture-access-" + t.Name()
	fakeRefresh := "fixture-refresh-" + t.Name()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dataDir := t.TempDir()
	store, err := db.Open(ctx, dataDir+"/db/mailhub.sqlite")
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
	oauthMgr := oauth.NewManager(store, cipher, oauth.Config{})

	var gmailModifyCalls []string
	var gmailModifyMu sync.Mutex
	fakeGmailAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+fakeAccess {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var body struct {
			RemoveLabelIDs []string `json:"removeLabelIds"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gmailModifyMu.Lock()
		gmailModifyCalls = append(gmailModifyCalls, r.URL.Path+":"+strings.Join(body.RemoveLabelIDs, ","))
		gmailModifyMu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"ok","labelIds":[]}`))
	}))
	defer fakeGmailAPI.Close()

	dialer := newFakeDialer()
	resolver := NewCredentialResolver(cipher, oauthMgr)
	gmailClient := NewHTTPGmailClient(fakeGmailAPI.Client(), fakeGmailAPI.URL)
	cleaner := NewRemoteCleaner(dialer, resolver, WithGmailLabelModifier(gmailClient))
	engine := archive.NewEngine(store, storageMgr, archive.WithRemoteCleaner(cleaner))
	syncMgr := NewManager(store, engine, dialer, resolver, ManagerConfig{
		PollInterval:          40 * time.Millisecond,
		RemovalInterval:       30 * time.Millisecond,
		ReconnectInitialDelay: 15 * time.Millisecond,
		ReconnectMaxDelay:     60 * time.Millisecond,
	})

	encGmailOAuth, _ := cipher.EncryptCredentials(&crypto.AccountCredentials{
		Username:     "owner@gmail.test",
		Provider:     oauth.ProviderGoogle,
		AccessToken:  fakeAccess,
		RefreshToken: fakeRefresh,
		Expiry:       time.Now().UTC().Add(1 * time.Hour),
	})
	encWorkPass, _ := cipher.EncryptCredentials(&crypto.AccountCredentials{
		Username: "eng@workmail.test",
		Password: "synthetic-password",
	})
	encLegacyPass, _ := cipher.EncryptCredentials(&crypto.AccountCredentials{
		Username: "legacy@example.test",
		Password: "synthetic-password",
	})

	// Account 1: Gmail (remove_inbox_label -> Gmail REST API modify ONLY, NEVER IMAP EXPUNGE!)
	gmailAcc := &db.Account{
		Name:                 "Google",
		Email:                "owner@gmail.test",
		ProviderType:         "google",
		IMAPHost:             "imap.gmail.com",
		AuthType:             "oauth2",
		EncryptedCredentials: encGmailOAuth,
		RemoteRemoveMode:     db.RemoteRemoveModeRemoveInboxLabel,
	}
	// Account 2: WorkMail (expunge with UIDPLUS -> targeted UID EXPUNGE <uid>, sibling UID untouched!)
	workAcc := &db.Account{
		Name:                 "WorkMail",
		Email:                "eng@workmail.test",
		ProviderType:         "workmail",
		IMAPHost:             "imap.office.example.org",
		AuthType:             "password",
		EncryptedCredentials: encWorkPass,
		Sensitivity:          db.SensitivityWork,
		RemoteRemoveMode:     db.RemoteRemoveModeExpunge,
	}
	// Account 3: Legacy IMAP without UIDPLUS (expunge degrades safely to UID MOVE -> Trash!)
	legacyAcc := &db.Account{
		Name:                 "LegacyNoUIDPlus",
		Email:                "legacy@example.test",
		ProviderType:         "generic",
		IMAPHost:             "imap.legacy.test",
		AuthType:             "password",
		EncryptedCredentials: encLegacyPass,
		RemoteRemoveMode:     db.RemoteRemoveModeExpunge,
	}
	for _, a := range []*db.Account{gmailAcc, workAcc, legacyAcc} {
		if err := db.CreateAccount(ctx, store.DB(), a); err != nil {
			t.Fatalf("CreateAccount %s: %v", a.Name, err)
		}
	}

	gmailSrv := newFakeIMAPServer(true, true, true, true)
	gmailUID := gmailSrv.appendMessage("INBOX", syntheticRawEmail("<g-1@gmail.test>", "sender@example.com", gmailAcc.Email, "Gmail Label Removal", "Archive me"), false, false)

	workSrv := newFakeIMAPServer(true, true, true, false)
	workUID1 := workSrv.appendMessage("INBOX", syntheticRawEmail("<w-1@corp.test>", "hr@corp.test", workAcc.Email, "Archive Target", "Remove only UID 1"), false, false)
	workUID2 := workSrv.appendMessage("INBOX", syntheticRawEmail("<w-2@corp.test>", "ops@corp.test", workAcc.Email, "Keep Me", "Must remain in INBOX"), false, false)

	legacySrv := newFakeIMAPServer(false, true, false, false) // UIDPLUS=false, MOVE=true!
	legacyUID := legacySrv.appendMessage("INBOX", syntheticRawEmail("<l-1@legacy.test>", "news@example.com", legacyAcc.Email, "Degrade To Move", "No UIDPLUS"), false, false)

	dialer.register(gmailAcc.Name, gmailSrv)
	dialer.register(workAcc.Name, workSrv)
	dialer.register(legacyAcc.Name, legacySrv)

	// Ingest via SyncAccountOnce for deterministic setup.
	for _, a := range []*db.Account{gmailAcc, workAcc, legacyAcc} {
		if err := syncMgr.SyncAccountOnce(ctx, a.ID); err != nil {
			t.Fatalf("SyncAccountOnce %s: %v", a.Name, err)
		}
	}

	// Request archive on Gmail msg, WorkMail UID1 (NOT UID2!), and Legacy msg.
	gMsg, err := db.FindMessageByIMAPCursor(ctx, store.DB(), gmailAcc.ID, "INBOX", 1001, int64(gmailUID))
	if err != nil {
		t.Fatalf("find gmail msg: %v", err)
	}
	if gMsg.RemoteMsgID == "" {
		t.Fatal("expected Gmail message to store X-GM-MSGID in remote_msg_id")
	}
	wMsg1, err := db.FindMessageByIMAPCursor(ctx, store.DB(), workAcc.ID, "INBOX", 1001, int64(workUID1))
	if err != nil {
		t.Fatalf("find work msg1: %v", err)
	}
	lMsg, err := db.FindMessageByIMAPCursor(ctx, store.DB(), legacyAcc.ID, "INBOX", 1001, int64(legacyUID))
	if err != nil {
		t.Fatalf("find legacy msg: %v", err)
	}

	for _, id := range []string{gMsg.ID, wMsg1.ID, lMsg.ID} {
		if _, err := engine.RequestArchive(ctx, archive.ArchiveRequest{MessageID: id}); err != nil {
			t.Fatalf("RequestArchive %s: %v", id, err)
		}
	}

	// Start background scheduler and verify all 3 transition cleanly to REMOTE_REMOVED.
	if err := syncMgr.Start(ctx); err != nil {
		t.Fatalf("syncMgr.Start: %v", err)
	}
	defer syncMgr.Stop()
	syncMgr.TriggerRemoteRemoval()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		m1, _ := db.GetMessageByID(ctx, store.DB(), gMsg.ID)
		m2, _ := db.GetMessageByID(ctx, store.DB(), wMsg1.ID)
		m3, _ := db.GetMessageByID(ctx, store.DB(), lMsg.ID)
		if m1.State == db.StateRemoteRemoved && m2.State == db.StateRemoteRemoved && m3.State == db.StateRemoteRemoved {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Assertions:
	// 1) Gmail: ONLY called Gmail REST API modify removing INBOX; ZERO IMAP \Deleted/EXPUNGE/MOVE!
	wantHex, _ := FormatGmailMessageIDHex(gMsg.RemoteMsgID)
	gmailModifyMu.Lock()
	calls := append([]string(nil), gmailModifyCalls...)
	gmailModifyMu.Unlock()
	if len(calls) != 1 || calls[0] != "/gmail/v1/users/me/messages/"+wantHex+"/modify:INBOX" {
		t.Fatalf("unexpected Gmail REST API calls: %v", calls)
	}
	gmailSrv.mu.Lock()
	gmailExpunged := len(gmailSrv.expungedUIDs)
	gmailDeleted := len(gmailSrv.deletedUIDs)
	gmailMoved := len(gmailSrv.movedRecords)
	gmailSrv.mu.Unlock()
	if gmailExpunged != 0 || gmailDeleted != 0 || gmailMoved != 0 {
		t.Fatalf("Gmail remove_inbox_label MUST NEVER call IMAP STORE/EXPUNGE/MOVE: exp=%d del=%d mov=%d",
			gmailExpunged, gmailDeleted, gmailMoved)
	}

	// 2) WorkMail: UID 1 expunged, UID 2 strictly untouched!
	workSrv.mu.Lock()
	_, stillW1 := workSrv.mailboxes["INBOX"].Messages[workUID1]
	_, stillW2 := workSrv.mailboxes["INBOX"].Messages[workUID2]
	workExpunged := append([]uint32(nil), workSrv.expungedUIDs...)
	workSrv.mu.Unlock()
	if stillW1 || !stillW2 || len(workExpunged) != 1 || workExpunged[0] != workUID1 {
		t.Fatalf("Targeted UID EXPUNGE mismatch: stillW1=%v stillW2=%v expunged=%v", stillW1, stillW2, workExpunged)
	}

	// 3) Legacy without UIDPLUS: safely degraded to UID MOVE -> Trash (zero EXPUNGE calls!).
	legacySrv.mu.Lock()
	_, stillLegacy := legacySrv.mailboxes["INBOX"].Messages[legacyUID]
	trashCount := len(legacySrv.mailboxes["Trash"].Messages)
	legacyExpunged := len(legacySrv.expungedUIDs)
	legacyMoved := append([]string(nil), legacySrv.movedRecords...)
	legacySrv.mu.Unlock()
	if stillLegacy || trashCount != 1 || legacyExpunged != 0 || len(legacyMoved) != 1 {
		t.Fatalf("No-UIDPLUS degradation mismatch: stillInInbox=%v trash=%d expunged=%d moved=%v",
			stillLegacy, trashCount, legacyExpunged, legacyMoved)
	}

	// 4) Idempotency: calling cleaner again when target UID is already gone must succeed without error.
	if err := cleaner.RemoveFromInbox(ctx, workAcc, wMsg1); err != nil {
		t.Fatalf("expected idempotent nil when UID already absent, got %v", err)
	}
}

func TestSyncOAuthRefreshFailureTriggersAuthErrorAlert(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()

	store, err := db.Open(ctx, dataDir+"/db/mailhub.sqlite")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	storageMgr, _ := storage.NewManager(dataDir)
	defer storageMgr.Close()
	keyB64, _ := crypto.GenerateKeyBase64()
	cipher, _ := crypto.NewFromString(keyB64)

	var refreshCalls atomic.Int32
	fakeTokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCalls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error":             "invalid_grant",
			"error_description": "Token has been expired or revoked.",
		})
	}))
	defer fakeTokenSrv.Close()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	oauthMgr := oauth.NewManager(store, cipher, oauth.Config{
		Google: oauth.ProviderConfig{
			ClientID:     "google-id-test",
			ClientSecret: "google-secret-test",
			TokenURL:     fakeTokenSrv.URL,
		},
		HTTPClient: fakeTokenSrv.Client(),
		Clock:      func() time.Time { return now },
	})

	encExpired, _ := cipher.EncryptCredentials(&crypto.AccountCredentials{
		Username:     "gmail2@example.test",
		Provider:     oauth.ProviderGoogle,
		AccessToken:  "expired-access",
		RefreshToken: "revoked-refresh",
		Expiry:       now.Add(-5 * time.Minute),
	})
	acc := &db.Account{
		Name:                 "Google-2",
		Email:                "gmail2@example.test",
		ProviderType:         "google",
		IMAPHost:             "imap.gmail.com",
		AuthType:             "oauth2",
		EncryptedCredentials: encExpired,
		RemoteRemoveMode:     db.RemoteRemoveModeRemoveInboxLabel,
	}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	if err := db.CreateWebhookSubscription(ctx, store.DB(), &db.WebhookSubscription{
		Name:       "Auth Alert",
		URL:        "https://hooks.example.test/auth",
		Enabled:    true,
		EventsJSON: `["account.auth_error"]`,
	}); err != nil {
		t.Fatalf("CreateWebhookSubscription: %v", err)
	}

	dialer := newFakeDialer()
	resolver := NewCredentialResolver(cipher, oauthMgr)
	engine := archive.NewEngine(store, storageMgr, archive.WithRemoteCleaner(NewRemoteCleaner(dialer, resolver)))
	syncMgr := NewManager(store, engine, dialer, resolver, ManagerConfig{})

	err = syncMgr.SyncAccountOnce(ctx, acc.ID)
	if !errors.Is(err, oauth.ErrRefreshFailed) {
		t.Fatalf("expected ErrRefreshFailed on revoked refresh token, got %v", err)
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("expected 1 refresh attempt, got %d", refreshCalls.Load())
	}

	reloaded, _ := db.GetAccountByID(ctx, store.DB(), acc.ID)
	if reloaded.SyncStatus != "auth_error" {
		t.Fatalf("expected sync_status=auth_error, got %q", reloaded.SyncStatus)
	}
	deliveries, err := db.ListWebhookDeliveries(ctx, store.DB(), archive.EventAccountAuthError)
	if err != nil || len(deliveries) != 1 || deliveries[0].AccountID != acc.ID {
		t.Fatalf("expected 1 account.auth_error delivery for %s, got %+v err=%v", acc.ID, deliveries, err)
	}
}

func TestSentReflowDedupByMessageIDAndSHA256BackfillsIMAPCursor(t *testing.T) {
	ctx := context.Background()
	store, _, cipher, dialer, _, engine, syncMgr := setupSyncTestEnv(t)

	encPass, _ := cipher.EncryptCredentials(&crypto.AccountCredentials{
		Username: "owner@sample.test",
		Password: "synthetic-password",
	})
	acc := &db.Account{
		Name:                 "example.org",
		Email:                "owner@sample.test",
		ProviderType:         "purelymail",
		IMAPHost:             "imap.purelymail.com",
		SMTPHost:             "smtp.purelymail.com",
		AuthType:             "password",
		EncryptedCredentials: encPass,
		RemoteRemoveMode:     db.RemoteRemoveModeExpunge,
	}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	srv := newFakeIMAPServer(true, true, true, false)
	dialer.register(acc.Name, srv)

	// 1) Simulate two locally-sent emails archived immediately after SMTP delivery (imap_uid=0):
	//    - msgExact: provider remote Sent copy is byte-identical (hits content_sha256 dedup)
	//    - msgDKIM:  provider remote Sent copy adds DKIM-Signature header (different SHA-256, same Message-ID -> hits message_id dedup)
	rawExact := syntheticRawEmail("<sent-exact@sample.test>", "billing@sample.test", "vendor@example.com", "Exact Echo", "Same bytes")
	rawOrigDKIM := syntheticRawEmail("<sent-dkim@sample.test>", "billing@sample.test", "partner@example.com", "DKIM Echo", "Provider signs Sent")
	rawRemoteDKIM := "DKIM-Signature: v=1; a=rsa-sha256; d=sample.test; s=pm;\r\n" + rawOrigDKIM
	//    - Also simulate self-sent email arriving in INBOX with same Message-ID as rawOrigDKIM (different SHA-256):
	//      must NOT be swallowed by Sent dedup!
	rawSelfInbox := "Received: from mx.sample.test;\r\n" + rawOrigDKIM

	falseVal := false
	ingExact, err := engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID:          acc.ID,
		Raw:                strings.NewReader(rawExact),
		Category:           storage.CategorySent,
		IsSent:             true,
		IsRead:             true,
		InboxActive:        &falseVal,
		SkipTriage:         true,
		WebhookEvent:       archive.EventMailSent,
		FinalStateOverride: db.StateRemoteRemoved,
	})
	if err != nil {
		t.Fatalf("IngestLocal exact sent: %v", err)
	}
	ingDKIM, err := engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID:          acc.ID,
		Raw:                strings.NewReader(rawOrigDKIM),
		Category:           storage.CategorySent,
		IsSent:             true,
		IsRead:             true,
		InboxActive:        &falseVal,
		SkipTriage:         true,
		WebhookEvent:       archive.EventMailSent,
		FinalStateOverride: db.StateRemoteRemoved,
	})
	if err != nil {
		t.Fatalf("IngestLocal dkim sent: %v", err)
	}

	// Place provider Sent copies into remote Sent mailbox AND self-sent copy into remote INBOX.
	uidExact := srv.appendMessage("Sent", rawExact, true, false)
	uidDKIM := srv.appendMessage("Sent", rawRemoteDKIM, true, false)
	srv.appendMessage("INBOX", rawSelfInbox, false, false)

	// 2) Run IMAP sync -> MUST NOT duplicate either Sent record, MUST backfill imap_uid on BOTH,
	//    AND MUST still ingest the self-sent INBOX copy as a separate non-sent message!
	if err := syncMgr.SyncAccountOnce(ctx, acc.ID); err != nil {
		t.Fatalf("SyncAccountOnce: %v", err)
	}

	sentMsgs, err := db.SearchMessages(ctx, store.DB(), db.SearchFilter{AccountID: acc.ID, SentOnly: true})
	if err != nil || len(sentMsgs) != 2 {
		t.Fatalf("expected exactly 2 Sent messages (zero duplicates), got %d err=%v", len(sentMsgs), err)
	}

	reExact, _ := db.GetMessageByID(ctx, store.DB(), ingExact.Message.ID)
	if reExact.IMAPMailbox != "Sent" || reExact.IMAPUID != int64(uidExact) || reExact.IMAPUIDValidity != 2001 {
		t.Fatalf("expected exact Sent cursor backfilled (uid=%d), got %+v", uidExact, reExact)
	}
	reDKIM, _ := db.GetMessageByID(ctx, store.DB(), ingDKIM.Message.ID)
	if reDKIM.IMAPMailbox != "Sent" || reDKIM.IMAPUID != int64(uidDKIM) || reDKIM.IMAPUIDValidity != 2001 {
		t.Fatalf("expected DKIM Sent cursor backfilled (uid=%d), got %+v", uidDKIM, reDKIM)
	}

	inboxMsgs, err := db.SearchMessages(ctx, store.DB(), db.SearchFilter{AccountID: acc.ID, InboxOnly: true})
	if err != nil || len(inboxMsgs) != 1 || inboxMsgs[0].IsSent {
		t.Fatalf("expected self-sent INBOX message preserved independently, got %d err=%v", len(inboxMsgs), err)
	}

	// 3) Verify optional AppendSent uploads cleanly to remote Sent mailbox.
	appendedRaw := syntheticRawEmail("<appended-1@sample.test>", "owner@sample.test", "ext@example.com", "Appended", "IMAP APPEND test")
	if err := syncMgr.AppendSent(ctx, acc, []byte(appendedRaw), time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("AppendSent: %v", err)
	}
	srv.mu.Lock()
	sentCountRemote := len(srv.mailboxes["Sent"].Messages)
	srv.mu.Unlock()
	if sentCountRemote != 3 {
		t.Fatalf("expected 3 messages in remote Sent after AppendSent, got %d", sentCountRemote)
	}
}

func TestConnectionLogsExcludeAccountAndUpstreamError(t *testing.T) {
	ctx := context.Background()
	store, _, cipher, _, _, _, mgr := setupSyncTestEnv(t)
	var output bytes.Buffer
	mgr.logger = slog.New(slog.NewTextHandler(&output, nil))
	const marker = "synthetic-private-marker"
	enc, err := cipher.EncryptCredentials(&crypto.AccountCredentials{Username: "user@example.org", Password: marker})
	if err != nil {
		t.Fatal(err)
	}
	acc := &db.Account{Name: marker, Email: "user@example.org", ProviderType: "generic", IMAPHost: "imap.example.org", IMAPPort: 993, AuthType: "password", EncryptedCredentials: enc}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatal(err)
	}
	// Missing fake registration deliberately includes the private name in the error.
	err = mgr.runConnectedCycle(ctx, acc.ID, nil)
	if err == nil || !strings.Contains(err.Error(), marker) {
		t.Fatal("did not reach the expected failure")
	}
	if strings.Contains(output.String(), marker) || !strings.Contains(output.String(), acc.ID) || !strings.Contains(output.String(), "error_type") {
		t.Fatal("connection log redaction failed")
	}
	if strings.Contains(output.String(), "*fmt.wrapError") {
		t.Fatalf("connection log must classify error instead of printing *fmt.wrapError: %s", output.String())
	}
}

func TestClassifyIMAPError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "wrapped_imap_no",
			err:  fmt.Errorf("select INBOX: %w", &imap.Error{Type: imap.StatusResponseTypeNo, Text: "mailbox unavailable"}),
			want: "imap_no",
		},
		{
			name: "wrapped_imap_bad",
			err:  fmt.Errorf("select INBOX: %w", &imap.Error{Type: imap.StatusResponseTypeBad, Text: "syntax error"}),
			want: "imap_bad",
		},
		{
			name: "wrapped_imap_unsafe_login",
			err:  fmt.Errorf("select INBOX: %w", &imap.Error{Type: imap.StatusResponseTypeNo, Text: "Unsafe Login. Please contact kefu"}),
			want: "imap_unsafe_login",
		},
		{
			name: "imap_auth_failed_code",
			err:  fmt.Errorf("dial/auth: %w", &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeAuthenticationFailed, Text: "bad credentials"}),
			want: "auth_failed",
		},
		{
			name: "wrapped_eof",
			err:  fmt.Errorf("select INBOX: %w", io.EOF),
			want: "eof",
		},
		{
			name: "wrapped_timeout",
			err:  fmt.Errorf("select INBOX: %w", context.DeadlineExceeded),
			want: "timeout",
		},
		{
			name: "wrapped_tls",
			err:  fmt.Errorf("dial/auth: %w", tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}),
			want: "tls",
		},
		{
			name: "wrapped_network",
			err:  fmt.Errorf("dial/auth: %w", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}),
			want: "network",
		},
		{
			name: "oauth_refresh",
			err:  fmt.Errorf("resolve: %w", oauth.ErrRefreshFailed),
			want: "oauth_refresh_failed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyIMAPError(tc.err); got != tc.want {
				t.Fatalf("classifyIMAPError(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

func TestRunAccountLoopResetsBackoffAfterSuccessfulSync(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	store, _, cipher, dialer, oauthMgr, engine, _ := setupSyncTestEnv(t)
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&syncWriter{mu: &logMu, w: &logBuf}, nil))

	srv := newFakeIMAPServer(true, true, true, false)
	dialer.register("HealthyIdle", srv)

	enc, err := cipher.EncryptCredentials(&crypto.AccountCredentials{Username: "u@example.org", Password: "p"})
	if err != nil {
		t.Fatal(err)
	}
	acc := &db.Account{
		Name:                 "HealthyIdle",
		Email:                "u@example.org",
		ProviderType:         "generic",
		IMAPHost:             "imap.example.org",
		AuthType:             "password",
		EncryptedCredentials: enc,
	}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(store, engine, dialer, NewCredentialResolver(cipher, oauthMgr), ManagerConfig{
		PollInterval:          10 * time.Second,
		ReconnectInitialDelay: 15 * time.Millisecond,
		ReconnectMaxDelay:     200 * time.Millisecond,
		Logger:                logger,
	})
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer mgr.Stop()

	// Trigger 4 separate IDLE disconnects after successful initial syncs.
	for i := 1; i <= 4; i++ {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			srv.mu.Lock()
			dials := srv.dialCount
			waiters := len(srv.idleWaiters)
			srv.mu.Unlock()
			if dials >= i && waiters > 0 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		srv.forceIdleDisconnect()
	}

	// Wait for 5th reconnect to confirm loop ran cleanly without sticking at max backoff.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		srv.mu.Lock()
		dials := srv.dialCount
		srv.mu.Unlock()
		if dials >= 5 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mgr.Stop()

	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()

	if strings.Contains(logs, "backoff=30ms") || strings.Contains(logs, "backoff=60ms") || strings.Contains(logs, "backoff=200ms") {
		t.Fatalf("expected backoff to reset to 15ms after each successful sync, logs:\n%s", logs)
	}
	if strings.Count(logs, "backoff=15ms") < 3 {
		t.Fatalf("expected repeated 15ms initial backoff after successful syncs, logs:\n%s", logs)
	}
}

type syncWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

type selectFailDialer struct {
	err   error
	calls atomic.Int32
}

func (d *selectFailDialer) Dial(_ context.Context, _ *db.Account, _ AuthCredentials) (IMAPSession, error) {
	d.calls.Add(1)
	return &selectFailSession{err: d.err}, nil
}

type selectFailSession struct {
	err error
}

func (s *selectFailSession) HasUIDPlus() bool                                     { return false }
func (s *selectFailSession) HasMove() bool                                        { return false }
func (s *selectFailSession) HasIdle() bool                                        { return false }
func (s *selectFailSession) ListMailboxes(context.Context) ([]MailboxInfo, error) { return nil, nil }
func (s *selectFailSession) Select(context.Context, string, bool) (*MailboxStatus, error) {
	return nil, s.err
}
func (s *selectFailSession) UIDSearchSince(context.Context, uint32) ([]uint32, error) {
	return nil, nil
}
func (s *selectFailSession) UIDExists(context.Context, uint32) (bool, error) { return false, nil }
func (s *selectFailSession) FetchRawPeek(context.Context, uint32, func(MessageMeta, io.Reader) error) error {
	return nil
}
func (s *selectFailSession) StoreDeleted(context.Context, uint32) error { return nil }
func (s *selectFailSession) UIDExpunge(context.Context, uint32) error   { return nil }
func (s *selectFailSession) UIDMove(context.Context, uint32, string) error {
	return nil
}
func (s *selectFailSession) Append(context.Context, string, io.Reader, int64, []string, time.Time) error {
	return nil
}
func (s *selectFailSession) Idle(context.Context) (<-chan IdleEvent, func() error, error) {
	return nil, nil, errors.New("not supported")
}
func (s *selectFailSession) Noop(context.Context) error { return nil }
func (s *selectFailSession) Close() error               { return nil }

func TestRunAccountLoopPersistentUnsafeLoginEscalatesBackoffAndDedupesAuthAlerts(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	store, _, cipher, _, oauthMgr, engine, _ := setupSyncTestEnv(t)
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&syncWriter{mu: &logMu, w: &logBuf}, nil))

	enc, err := cipher.EncryptCredentials(&crypto.AccountCredentials{Username: "u@163.test", Password: "p"})
	if err != nil {
		t.Fatal(err)
	}
	acc := &db.Account{
		Name:                 "PolicyBox",
		Email:                "u@163.test",
		ProviderType:         "generic",
		IMAPHost:             "imap.163.test",
		AuthType:             "password",
		EncryptedCredentials: enc,
	}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatal(err)
	}

	sub := &db.WebhookSubscription{
		Name:       "Auth Alert",
		URL:        "https://hooks.example.test/auth",
		Enabled:    true,
		EventsJSON: `["account.auth_error"]`,
	}
	if err := db.CreateWebhookSubscription(ctx, store.DB(), sub); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	var clkMu sync.Mutex
	clock := func() time.Time {
		clkMu.Lock()
		defer clkMu.Unlock()
		return now
	}

	failDialer := &selectFailDialer{
		err: &imap.Error{Type: imap.StatusResponseTypeNo, Text: "Unsafe Login. Please contact support"},
	}

	mgr := NewManager(store, engine, failDialer, NewCredentialResolver(cipher, oauthMgr), ManagerConfig{
		ReconnectInitialDelay:    10 * time.Millisecond,
		ReconnectMaxDelay:        30 * time.Millisecond,
		PersistentErrorMaxDelay:  120 * time.Millisecond,
		PersistentErrorThreshold: 3,
		AuthErrorAlertCooldown:   24 * time.Hour,
		Logger:                   logger,
		Clock:                    clock,
	})
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Wait for 5 failed attempts so tiered backoff crosses ReconnectMaxDelay (30ms) toward PersistentErrorMaxDelay (120ms).
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && failDialer.calls.Load() < 5 {
		time.Sleep(10 * time.Millisecond)
	}
	mgr.Stop()

	if failDialer.calls.Load() < 4 {
		t.Fatalf("expected at least 4 sync attempts, got %d", failDialer.calls.Load())
	}

	gotAcc, err := db.GetAccountByID(ctx, store.DB(), acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotAcc.SyncStatus != "auth_error" {
		t.Fatalf("expected sync_status=auth_error for Unsafe Login, got %q", gotAcc.SyncStatus)
	}

	deliveries, err := db.ListWebhookDeliveries(ctx, store.DB(), archive.EventAccountAuthError)
	if err != nil {
		t.Fatal(err)
	}
	if len(deliveries) != 1 {
		t.Fatalf("expected exactly 1 deduplicated account.auth_error alert across %d failures, got %d", failDialer.calls.Load(), len(deliveries))
	}

	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()
	if strings.Contains(logs, "*fmt.wrapError") {
		t.Fatalf("logs must never contain *fmt.wrapError:\n%s", logs)
	}
	if !strings.Contains(logs, "error_type=imap_unsafe_login") {
		t.Fatalf("expected error_type=imap_unsafe_login in logs:\n%s", logs)
	}
	if !strings.Contains(logs, "backoff=60ms") && !strings.Contains(logs, "backoff=120ms") {
		t.Fatalf("expected persistent error backoff escalation beyond ReconnectMaxDelay (30ms), logs:\n%s", logs)
	}

	// Verify 24h cooldown allows a reminder alert, and recovery -> re-failure alerts immediately.
	clkMu.Lock()
	now = now.Add(23 * time.Hour)
	clkMu.Unlock()
	if err := mgr.recordIMAPAuthError(ctx, acc.ID, "still unsafe"); err != nil {
		t.Fatal(err)
	}
	if dels, _ := db.ListWebhookDeliveries(ctx, store.DB(), archive.EventAccountAuthError); len(dels) != 1 {
		t.Fatalf("expected alert suppressed at 23h (<24h cooldown), got %d", len(dels))
	}

	clkMu.Lock()
	now = now.Add(1 * time.Hour)
	clkMu.Unlock()
	if err := mgr.recordIMAPAuthError(ctx, acc.ID, "still unsafe at 24h"); err != nil {
		t.Fatal(err)
	}
	if dels, _ := db.ListWebhookDeliveries(ctx, store.DB(), archive.EventAccountAuthError); len(dels) != 2 {
		t.Fatalf("expected reminder alert at 24h cooldown, got %d", len(dels))
	}

	// Recover account to ok -> next auth failure alerts immediately even within 24h.
	if err := db.UpdateAccountStatus(ctx, store.DB(), acc.ID, "ok", ""); err != nil {
		t.Fatal(err)
	}
	clkMu.Lock()
	now = now.Add(5 * time.Minute)
	clkMu.Unlock()
	if err := mgr.recordIMAPAuthError(ctx, acc.ID, "new failure after recovery"); err != nil {
		t.Fatal(err)
	}
	if dels, _ := db.ListWebhookDeliveries(ctx, store.DB(), archive.EventAccountAuthError); len(dels) != 3 {
		t.Fatalf("expected immediate alert on transition from ok -> auth_error, got %d", len(dels))
	}
}
