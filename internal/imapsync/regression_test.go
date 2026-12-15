package imapsync

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/oauth"
	"github.com/nil-err/letterroost/internal/storage"
)

// runWireFetchServer spins up a minimal raw IMAP wire responder over net.Pipe() to exercise
// the real goIMAPSession.FetchRawPeek + go-imap/v2 LiteralReader against wire-level faults.
func runWireFetchServer(t *testing.T, onFetch func(tag string, w io.Writer)) (*goIMAPSession, func()) {
	t.Helper()
	return runWireFetchCommands(t, func(tag, _ string, w io.Writer) bool {
		onFetch(tag, w)
		return false
	})
}

func runWireFetchCommands(t *testing.T, onFetch func(tag, command string, w io.Writer) bool) (*goIMAPSession, func()) {
	t.Helper()
	clientConn, serverConn := net.Pipe()

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer serverConn.Close()
		_, _ = io.WriteString(serverConn, "* OK [CAPABILITY IMAP4rev1 UIDPLUS IDLE] Wire IMAP Ready\r\n")
		br := bufio.NewReader(serverConn)
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimSpace(line)
			parts := strings.SplitN(line, " ", 2)
			if len(parts) < 2 {
				return
			}
			tag := parts[0]
			upper := strings.ToUpper(parts[1])
			switch {
			case strings.HasPrefix(upper, "UID FETCH "), strings.HasPrefix(upper, "FETCH "):
				if !onFetch(tag, upper, serverConn) {
					return
				}
			case strings.HasPrefix(upper, "LOGOUT"):
				_, _ = io.WriteString(serverConn, "* BYE\r\n"+tag+" OK Logout\r\n")
				return
			default:
				_, _ = io.WriteString(serverConn, tag+" OK\r\n")
			}
		}
	}()

	c := imapclient.New(clientConn, nil)
	if err := c.WaitGreeting(); err != nil {
		t.Fatalf("WaitGreeting: %v", err)
	}
	sess := &goIMAPSession{
		conn:     clientConn,
		client:   c,
		updateCh: make(chan struct{}, 4),
		tempDir:  t.TempDir(),
	}
	cleanup := func() {
		_ = clientConn.Close()
		<-done
	}
	return sess, cleanup
}

// P0-1 Regression #1: Early EOF before declared literal size MUST fail without calling handle/IngestLocal.
func TestP01FetchRawPeekRejectsTruncatedEarlyEOF(t *testing.T) {
	fullBody := syntheticRawEmail("<trunc@example.test>", "a@example.com", "b@example.com", "Truncated", strings.Repeat("A", 400))
	partialBody := fullBody[:120]

	sess, cleanup := runWireFetchServer(t, func(tag string, w io.Writer) {
		// Announce full length, send only 120 bytes, then drop TCP connection immediately!
		_, _ = fmt.Fprintf(w, "* 1 FETCH (UID 7 FLAGS () BODY[] {%d}\r\n%s", len(fullBody), partialBody)
		if closer, ok := w.(io.Closer); ok {
			_ = closer.Close()
		}
	})
	defer cleanup()

	var handleCalls atomic.Int32
	err := sess.FetchRawPeek(context.Background(), 7, func(meta MessageMeta, raw io.Reader) error {
		handleCalls.Add(1)
		return nil
	})
	if err == nil {
		t.Fatal("expected FetchRawPeek to fail on truncated early EOF")
	}
	if handleCalls.Load() != 0 {
		t.Fatalf("CRITICAL P0-1: handle/IngestLocal MUST NOT be called on truncated literal; calls=%d", handleCalls.Load())
	}
	// Verify ephemeral temp file was cleaned up.
	entries, _ := os.ReadDir(sess.tempDir)
	if len(entries) != 0 {
		t.Fatalf("expected temp dir cleaned up after truncation, found %d files", len(entries))
	}
}

// P0-1 Regression #2: Complete literal followed by tagged FETCH NO/BAD MUST fail without calling handle/IngestLocal.
func TestP01FetchRawPeekRejectsFailedFetchCommandAfterFullLiteral(t *testing.T) {
	fullBody := syntheticRawEmail("<failcmd@example.test>", "a@example.com", "b@example.com", "Server NO", "Complete literal bytes")

	sess, cleanup := runWireFetchServer(t, func(tag string, w io.Writer) {
		// Send exact declared byte count, then reject the FETCH command with tagged NO!
		_, _ = fmt.Fprintf(w, "* 1 FETCH (UID 8 FLAGS () BODY[] {%d}\r\n%s)\r\n%s NO backend read error\r\n",
			len(fullBody), fullBody, tag)
	})
	defer cleanup()

	var handleCalls atomic.Int32
	err := sess.FetchRawPeek(context.Background(), 8, func(meta MessageMeta, raw io.Reader) error {
		handleCalls.Add(1)
		return nil
	})
	if err == nil {
		t.Fatal("expected FetchRawPeek to fail when FETCH command finishes with tagged NO")
	}
	if handleCalls.Load() != 0 {
		t.Fatalf("CRITICAL P0-1: handle/IngestLocal MUST NOT be called when FETCH command fails; calls=%d", handleCalls.Load())
	}
	entries, _ := os.ReadDir(sess.tempDir)
	if len(entries) != 0 {
		t.Fatalf("expected temp dir cleaned up after FETCH NO, found %d files", len(entries))
	}
}

// P0-1 Positive sanity check: Complete literal + tagged OK delivers exact bytes to handle.
func TestP01FetchRawPeekDeliversExactVerifiedBytesOnOK(t *testing.T) {
	fullBody := syntheticRawEmail("<ok@example.test>", "a@example.com", "b@example.com", "Valid", "Exact complete bytes")

	sess, cleanup := runWireFetchServer(t, func(tag string, w io.Writer) {
		_, _ = fmt.Fprintf(w, "* 1 FETCH (UID 9 FLAGS (\\Flagged) BODY[] {%d}\r\n%s)\r\n%s OK FETCH completed\r\n",
			len(fullBody), fullBody, tag)
	})
	defer cleanup()

	var got string
	var gotFlagged bool
	err := sess.FetchRawPeek(context.Background(), 9, func(meta MessageMeta, raw io.Reader) error {
		b, err := io.ReadAll(raw)
		if err != nil {
			return err
		}
		got = string(b)
		gotFlagged = meta.Flagged
		return nil
	})
	if err != nil {
		t.Fatalf("FetchRawPeek valid OK failed: %v", err)
	}
	if got != fullBody || !gotFlagged {
		t.Fatalf("unexpected fetched payload or flags: flagged=%v len=%d want=%d", gotFlagged, len(got), len(fullBody))
	}
}

func TestFetchRawPeekBodyBeforeUIDAndFlags(t *testing.T) {
	fullBody := syntheticRawEmail("<out-of-order@example.invalid>", "sender@example.invalid", "recipient@example.invalid", "Fixture", "Exact bytes")
	for _, tc := range []struct {
		name     string
		wrongUID bool
	}{{name: "matching UID"}, {name: "sequence reassigned", wrongUID: true}} {
		t.Run(tc.name, func(t *testing.T) {
			sess, cleanup := runWireFetchCommands(t, func(tag, command string, w io.Writer) bool {
				switch {
				case strings.HasPrefix(command, "UID FETCH 9 ") && !strings.Contains(command, "BODY.PEEK[]"):
					_, _ = fmt.Fprintf(w, "* 4 FETCH (UID 9)\r\n%s OK lookup\r\n", tag)
				case strings.HasPrefix(command, "UID FETCH 9 "), strings.HasPrefix(command, "FETCH 4 "):
					uid := 9
					if tc.wrongUID && strings.HasPrefix(command, "FETCH ") {
						uid = 10
					}
					_, _ = fmt.Fprintf(w, "* 4 FETCH (BODY[] {%d}\r\n%s UID %d FLAGS (\\Seen \\Flagged) INTERNALDATE \"12-Dec-2026 10:30:00 +0000\")\r\n%s OK complete\r\n", len(fullBody), fullBody, uid, tag)
				default:
					t.Errorf("unexpected command %q", command)
					return false
				}
				return true
			})
			defer cleanup()
			called := false
			err := sess.FetchRawPeek(context.Background(), 9, func(meta MessageMeta, raw io.Reader) error {
				called = true
				got, err := io.ReadAll(raw)
				if err != nil {
					return err
				}
				if string(got) != fullBody || meta.UID != 9 || !meta.Seen || !meta.Flagged ||
					!meta.InternalDate.Equal(time.Date(2026, 12, 12, 10, 30, 0, 0, time.UTC)) {
					t.Errorf("unexpected literal or metadata: bytes=%d meta=%+v", len(got), meta)
				}
				return nil
			})
			if tc.wrongUID {
				if called || err == nil || !strings.Contains(err.Error(), "UID mismatch") {
					t.Fatalf("wrong UID was not explicitly rejected: called=%v err=%v", called, err)
				}
			} else if !called || err != nil {
				t.Fatalf("body-first delivery: called=%v err=%v", called, err)
			}
		})
	}
}

func TestFetchRawPeekGmailRetry(t *testing.T) {
	for _, tc := range []struct {
		name                string
		succeedAt, attempts int
		wantID              string
	}{
		{"transient", 2, 2, "123"},
		{"exhausted", 0, 3, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, _, _, _, _, engine, _ := setupSyncTestEnv(t)
			account := &db.Account{Name: "test", Email: "owner@example.test"}
			if err := db.CreateAccount(ctx, store.DB(), account); err != nil {
				t.Fatal(err)
			}
			body := syntheticRawEmail("<retry@example.test>", "sender@example.test", account.Email, "Retry", "Body")
			sess, cleanup := runWireFetchServer(t, func(tag string, w io.Writer) {
				fmt.Fprintf(w, "* 1 FETCH (UID 42 FLAGS () BODY[] {%d}\r\n%s)\r\n%s OK done\r\n", len(body), body, tag)
			})
			defer cleanup()
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			defer slog.SetDefault(prev)
			sess.selectedMailbox = "INBOX"
			calls := 0
			sess.xgmFetcher = func(_ context.Context, mailbox string, uid uint32) (string, error) {
				calls++
				if mailbox != "INBOX" || uid != 42 {
					t.Fatal("unexpected lookup target")
				}
				if calls == tc.succeedAt {
					return "123", nil
				}
				return "", errors.New("fixture-private-server-response")
			}
			var storedID string
			err := sess.FetchRawPeek(ctx, 42, func(meta MessageMeta, raw io.Reader) error {
				result, err := engine.IngestLocal(ctx, archive.IngestRequest{
					AccountID: account.ID, Raw: raw, IMAPMailbox: "INBOX", IMAPUID: int64(meta.UID),
					IMAPUIDValidity: 1001, RemoteMsgID: meta.RemoteMsgID,
				})
				if err == nil {
					storedID = result.Message.ID
				}
				return err
			})
			if err != nil || calls != tc.attempts {
				t.Fatalf("attempts=%d err=%v", calls, err)
			}
			msg, err := db.GetMessageByID(ctx, store.DB(), storedID)
			if err != nil || msg.RemoteMsgID != tc.wantID || msg.RawSize != int64(len(body)) {
				t.Fatalf("unexpected archived message or ID, err=%v", err)
			}
			if tc.wantID == "" {
				for _, want := range []string{"level=WARN", "mailbox=INBOX", "uid=42", "error="} {
					if !strings.Contains(logs.String(), want) {
						t.Errorf("missing log field %s", want)
					}
				}
				if strings.Contains(logs.String(), "fixture-private") {
					t.Error("logged upstream error")
				}
			} else if strings.Contains(logs.String(), "level=WARN") {
				t.Error("warned after successful retry")
			}
		})
	}
}

func TestGmailRetryCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	s := &goIMAPSession{xgmFetcher: func(context.Context, string, uint32) (string, error) {
		calls++
		cancel()
		return "", errors.New("interrupted")
	}}
	if _, err := s.fetchGmailIDWithRetry(ctx, 42); !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func (fs *fakeIMAPSession) gmailMessageID(_ context.Context, uid uint32) (string, error) {
	fs.srv.mu.Lock()
	defer fs.srv.mu.Unlock()
	if !fs.readOnly {
		return "", errors.New("expected EXAMINE")
	}
	msg := fs.srv.mailboxes[fs.selected].Messages[uid]
	if msg == nil || msg.RemoteMsgID == "" {
		return "", ErrMissingGmailMsgID
	}
	return msg.RemoteMsgID, nil
}

// P0-2 Regression: Gmail remove_inbox_label removes ONLY INBOX via REST API, rejects missing X-GM-MSGID & missing OAuth without ever calling EXPUNGE/MOVE.
func TestP02GmailRemoveInboxLabelOnlyAndRejectsMissingXGMOrOAuth(t *testing.T) {
	fakeAccess := "fixture-access-" + t.Name()
	fakeRefresh := "fixture-refresh-" + t.Name()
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
	oauthMgr := oauth.NewManager(store, cipher, oauth.Config{})

	var apiHits atomic.Int32
	var gotPath, gotAuth string
	var gotBody map[string][]string
	gmailAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiHits.Add(1)
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"11be5d1c0c5a7991"}`))
	}))
	defer gmailAPI.Close()

	dialer := newFakeDialer()
	gmailIMAP := newFakeIMAPServer(true, true, true, true)
	dialer.register("Google", gmailIMAP)

	encOAuth, _ := cipher.EncryptCredentials(&crypto.AccountCredentials{
		Username:     "g1@example.test",
		Provider:     oauth.ProviderGoogle,
		AccessToken:  fakeAccess,
		RefreshToken: fakeRefresh,
		Expiry:       time.Now().UTC().Add(1 * time.Hour),
	})
	acc := &db.Account{
		Name:                 "Google",
		Email:                "g1@example.test",
		ProviderType:         "google",
		IMAPHost:             "imap.gmail.com",
		AuthType:             "oauth2",
		EncryptedCredentials: encOAuth,
		RemoteRemoveMode:     db.RemoteRemoveModeRemoveInboxLabel,
	}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	resolver := NewCredentialResolver(cipher, oauthMgr)
	cleaner := NewRemoteCleaner(dialer, resolver, WithMessageDB(store.DB()), WithGmailLabelModifier(NewHTTPGmailClient(gmailAPI.Client(), gmailAPI.URL)))
	engine := archive.NewEngine(store, storageMgr, archive.WithRemoteCleaner(cleaner))

	// Case 1: Message WITH X-GM-MSGID -> removes ONLY INBOX via Gmail API, ZERO IMAP dial/EXPUNGE!
	ingOK, err := engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID:       acc.ID,
		Raw:             strings.NewReader(syntheticRawEmail("<gm-ok@example.test>", "s@example.com", acc.Email, "Gmail OK", "Hello")),
		IMAPMailbox:     "INBOX",
		IMAPUIDValidity: 1001,
		IMAPUID:         50,
		RemoteMsgID:     "1278455344230334865", // hex: 11be5d1c0c5a7991
	})
	if err != nil {
		t.Fatalf("IngestLocal gm-ok: %v", err)
	}
	if _, err := engine.RequestArchive(ctx, archive.ArchiveRequest{MessageID: ingOK.Message.ID}); err != nil {
		t.Fatalf("RequestArchive gm-ok: %v", err)
	}
	rep, err := engine.ProcessPendingRemoteRemovals(ctx, 10)
	if err != nil || rep.Succeeded != 1 {
		t.Fatalf("expected Gmail API modify success: rep=%+v err=%v", rep, err)
	}
	if apiHits.Load() != 1 || gotPath != "/gmail/v1/users/me/messages/11bdfc5cae0c8191/modify" || gotAuth != "Bearer "+fakeAccess {
		t.Fatalf("unexpected Gmail API call: hits=%d path=%q auth=%q", apiHits.Load(), gotPath, gotAuth)
	}
	if len(gotBody["removeLabelIds"]) != 1 || gotBody["removeLabelIds"][0] != "INBOX" {
		t.Fatalf("expected exact removeLabelIds=[INBOX], got %+v", gotBody)
	}
	if gmailIMAP.dialCount != 0 || len(gmailIMAP.expungedUIDs) != 0 || len(gmailIMAP.movedRecords) != 0 {
		t.Fatalf("CRITICAL P0-2: Gmail remove_inbox_label must NEVER touch IMAP EXPUNGE/MOVE: dials=%d", gmailIMAP.dialCount)
	}

	// Case 2: The UID still exists, but the server cannot supply X-GM-MSGID yet.
	gmailIMAP.mailboxes["INBOX"].Messages[51] = &fakeMessage{UID: 51}
	ingNoID, err := engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID:       acc.ID,
		Raw:             strings.NewReader(syntheticRawEmail("<gm-noid@example.test>", "s@example.com", acc.Email, "No XGM", "Body")),
		IMAPMailbox:     "INBOX",
		IMAPUIDValidity: 1001,
		IMAPUID:         51,
		RemoteMsgID:     "", // missing!
	})
	if err != nil {
		t.Fatalf("IngestLocal gm-noid: %v", err)
	}
	if _, err := engine.RequestArchive(ctx, archive.ArchiveRequest{MessageID: ingNoID.Message.ID}); err != nil {
		t.Fatalf("RequestArchive gm-noid: %v", err)
	}
	rep2, err := engine.ProcessPendingRemoteRemovals(ctx, 10)
	if err != nil || rep2.Failed != 1 || rep2.Succeeded != 0 {
		t.Fatalf("expected failure when X-GM-MSGID missing: rep=%+v err=%v", rep2, err)
	}
	reloaded, _ := db.GetMessageByID(ctx, store.DB(), ingNoID.Message.ID)
	if reloaded.State != db.StateRemoteRemoveFailed || !strings.Contains(reloaded.RemoteRemoveError, "X-GM-MSGID") {
		t.Fatalf("unexpected state/error for missing X-GM-MSGID: state=%s err=%q", reloaded.State, reloaded.RemoteRemoveError)
	}
	if gmailIMAP.dialCount != 1 || apiHits.Load() != 1 {
		t.Fatal("expected only a read-only lookup")
	}

	// Retry the same failed archive task after the metadata becomes available.
	gmailIMAP.mailboxes["INBOX"].Messages[51].RemoteMsgID = "123"
	if _, err := engine.RequestArchive(ctx, archive.ArchiveRequest{MessageID: reloaded.ID}); err != nil {
		t.Fatal(err)
	}
	rep, err = engine.ProcessPendingRemoteRemovals(ctx, 10)
	if err != nil || rep.Succeeded != 1 {
		t.Fatalf("recovery failed: %+v %v", rep, err)
	}
	reloaded, err = db.GetMessageByID(ctx, store.DB(), reloaded.ID)
	if err != nil || reloaded.RemoteMsgID != "123" || reloaded.State != db.StateRemoteRemoved {
		t.Fatalf("recovery not persisted: %v", err)
	}
	if apiHits.Load() != 2 || gotPath != "/gmail/v1/users/me/messages/7b/modify" || gotAuth != "Bearer "+fakeAccess ||
		len(gotBody["removeLabelIds"]) != 1 || gotBody["removeLabelIds"][0] != "INBOX" {
		t.Fatal("expected only INBOX removal for the recovered ID")
	}
	if err := cleaner.RemoveFromInbox(ctx, acc, reloaded); err != nil || gmailIMAP.dialCount != 2 {
		t.Fatalf("persisted ID should bypass IMAP: %v", err)
	}

	// Case 3: Non-OAuth Gmail account -> MUST reject without falling back to EXPUNGE/MOVE!
	accPass := *acc
	accPass.AuthType = "password"
	if err := cleaner.RemoveFromInbox(ctx, &accPass, ingOK.Message); !errors.Is(err, ErrGmailOAuthUnavailable) {
		t.Fatalf("expected ErrGmailOAuthUnavailable for non-oauth Gmail account, got %v", err)
	}
	if len(gmailIMAP.deletedUIDs)+len(gmailIMAP.expungedUIDs)+len(gmailIMAP.movedRecords) != 0 {
		t.Fatal("Gmail recovery must never delete, expunge or move messages")
	}
}

func TestGmailRecoveryGuards(t *testing.T) {
	ctx := context.Background()
	store, _, cipher, dialer, oauthMgr, _, _ := setupSyncTestEnv(t)
	enc, err := cipher.EncryptCredentials(&crypto.AccountCredentials{
		Username: "owner@example.test", Provider: oauth.ProviderGoogle,
		AccessToken: "fixture-access-" + t.Name(), Expiry: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	acc := &db.Account{Name: "test", Email: "owner@example.test", IMAPHost: "imap.example.test",
		AuthType: "oauth2", EncryptedCredentials: enc, RemoteRemoveMode: db.RemoteRemoveModeRemoveInboxLabel}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatal(err)
	}
	gmailIMAP := newFakeIMAPServer(true, true, true, true)
	dialer.register(acc.Name, gmailIMAP)
	gmailIMAP.mailboxes["INBOX"].Messages[51] = &fakeMessage{UID: 51}
	var apiHits atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer api.Close()
	cleaner := NewRemoteCleaner(dialer, NewCredentialResolver(cipher, oauthMgr), WithMessageDB(store.DB()),
		WithGmailLabelModifier(NewHTTPGmailClient(api.Client(), api.URL)))
	accPass := *acc
	accPass.AuthType = "password"
	missing := db.Message{AccountID: acc.ID, IMAPUID: 51, IMAPUIDValidity: 1001}
	// Empty mailbox defaults to INBOX.
	badEmail := *acc
	badEmail.Email = "other@example.test"
	noToken := *acc
	noToken.EncryptedCredentials = ""
	for _, tc := range []struct {
		account *db.Account
		want    error
	}{{&accPass, ErrGmailOAuthUnavailable}, {&noToken, ErrGmailOAuthUnavailable}, {&badEmail, ErrBindingEmailMismatch}} {
		if err := cleaner.RemoveFromInbox(ctx, tc.account, &missing); !errors.Is(err, tc.want) {
			t.Fatalf("expected %v, got %v", tc.want, err)
		}
	}
	if err := cleaner.RemoveFromInbox(ctx, &accPass, &db.Message{}); err != nil {
		t.Fatal(err)
	}
	if gmailIMAP.dialCount != 0 {
		t.Fatal("IMAP used before credential checks")
	}

	// A missing UID is only conclusive within the same UIDValidity.
	missing.IMAPUID = 52
	if err := cleaner.RemoveFromInbox(ctx, acc, &missing); err != nil {
		t.Fatal(err)
	}
	for _, validity := range []int64{0, 1002} {
		missing.IMAPUIDValidity = validity
		if err := cleaner.RemoveFromInbox(ctx, acc, &missing); !errors.Is(err, errGmailUIDValidity) {
			t.Fatalf("expected UIDValidity rejection, got %v", err)
		}
	}
	missing.IMAPUID, missing.IMAPUIDValidity = 51, 1001
	for _, id := range []string{"", "0", "bad", "18446744073709551616"} {
		gmailIMAP.mailboxes["INBOX"].Messages[51].RemoteMsgID = id
		if err := cleaner.RemoveFromInbox(ctx, acc, &missing); !errors.Is(err, ErrMissingGmailMsgID) {
			t.Fatalf("expected missing ID error, got %v", err)
		}
	}
	if apiHits.Load() != 0 {
		t.Fatal("unexpected Gmail API call")
	}

	// Even if the conditional DB update finds no row, use the verified ID.
	missing.ID = "missing-row"
	gmailIMAP.mailboxes["INBOX"].Messages[51].RemoteMsgID = "123"
	if err := cleaner.RemoveFromInbox(ctx, acc, &missing); err != nil || apiHits.Load() != 1 {
		t.Fatalf("failed write should not block label removal: %v", err)
	}
	if len(gmailIMAP.deletedUIDs)+len(gmailIMAP.expungedUIDs)+len(gmailIMAP.movedRecords) != 0 {
		t.Fatal("Gmail recovery must never delete, expunge or move messages")
	}
}

// P0-2 Wire test: verify queryXGMMessageIDOverConn extracts X-GM-MSGID cleanly via read-only EXAMINE + UID FETCH.
func TestP02QueryXGMMessageIDOverConn(t *testing.T) {
	got, err := runXGMQuery(t, 1001)
	if err != nil || got != "1278455344230334865" {
		t.Fatalf("queryXGMMessageIDOverConn got=%q err=%v", got, err)
	}
	if got, err := runXGMQuery(t, 1002); !errors.Is(err, errGmailUIDValidity) || got != "" {
		t.Fatalf("expected UIDValidity refusal on second connection, got=%q err=%v", got, err)
	}
}

func runXGMQuery(t *testing.T, validity uint32) (string, error) {
	t.Helper()
	cConn, sConn := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer sConn.Close()
		_, _ = io.WriteString(sConn, "* OK Gimap ready\r\n")
		br := bufio.NewReader(sConn)
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			parts := strings.SplitN(strings.TrimSpace(line), " ", 2)
			tag, cmd := parts[0], parts[1]
			switch {
			case strings.HasPrefix(cmd, "AUTHENTICATE XOAUTH2"):
				_, _ = io.WriteString(sConn, tag+" OK authenticated\r\n")
			case strings.HasPrefix(cmd, "EXAMINE"):
				_, _ = io.WriteString(sConn, "* OK [UIDVALIDITY 1001] valid\r\n"+tag+" OK [READ-ONLY] INBOX selected\r\n")
			case strings.HasPrefix(cmd, "UID FETCH 42 (X-GM-MSGID)"):
				if validity != 1001 {
					t.Error("queried UID after validity changed")
				}
				_, _ = io.WriteString(sConn, "* 2 FETCH (UID 99 X-GM-MSGID 456)\r\n* 1 FETCH (X-GM-MSGID 1278455344230334865 UID 42)\r\n"+tag+" OK Success\r\n")
			case strings.HasPrefix(cmd, "LOGOUT"):
				_, _ = io.WriteString(sConn, "* BYE\r\n"+tag+" OK\r\n")
				return
			default:
				_, _ = io.WriteString(sConn, tag+" BAD unexpected "+cmd+"\r\n")
				return
			}
		}
	}()

	got, err := queryXGMMessageIDOverConn(context.Background(), cConn, AuthCredentials{
		AuthType:    "oauth2",
		Username:    "g1@example.test",
		AccessToken: "tok",
	}, "INBOX", 42, validity)
	_ = cConn.Close()
	<-done
	return got, err
}

// P0-4 Regression: Stale removal task with old remote_binding_gen MUST NEVER touch new mailbox UID!
func TestP04BindingGenerationMismatchBlocksRemoteRemoval(t *testing.T) {
	ctx := context.Background()
	store, _, cipher, dialer, _, engine, _ := setupSyncTestEnv(t)

	encPass, _ := cipher.EncryptCredentials(&crypto.AccountCredentials{
		Username: "newbox@example.test",
		Password: "synthetic-password",
	})
	acc := &db.Account{
		Name:                 "ReboundBox",
		Email:                "newbox@example.test",
		ProviderType:         "qqmail",
		IMAPHost:             "imap.qq.com",
		AuthType:             "password",
		EncryptedCredentials: encPass,
		RemoteBindingGen:     1,
		RemoteRemoveMode:     db.RemoteRemoveModeExpunge,
	}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	srv := newFakeIMAPServer(true, true, true, false)
	uid := srv.appendMessage("INBOX", syntheticRawEmail("<same-uid@newbox.test>", "vip@example.com", acc.Email, "New Mailbox UID 1", "Do NOT delete me"), false, false)
	dialer.register(acc.Name, srv)

	// Ingest message under generation 1 and queue for remote removal.
	ing, err := engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID:       acc.ID,
		Raw:             strings.NewReader(syntheticRawEmail("<old-uid@oldbox.test>", "old@example.com", "old@example.test", "Old UID 1", "Old")),
		IMAPMailbox:     "INBOX",
		IMAPUIDValidity: 1001,
		IMAPUID:         int64(uid),
	})
	if err != nil {
		t.Fatalf("IngestLocal: %v", err)
	}
	if _, err := engine.RequestArchive(ctx, archive.ArchiveRequest{MessageID: ing.Message.ID}); err != nil {
		t.Fatalf("RequestArchive: %v", err)
	}

	// Simulate account binding generation increment (gen 1 -> gen 2).
	acc.RemoteBindingGen = 2
	if err := db.UpdateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatalf("UpdateAccount gen=2: %v", err)
	}

	// Both engine.ProcessPendingRemoteRemovals AND direct cleaner call MUST refuse!
	rep, err := engine.ProcessPendingRemoteRemovals(ctx, 10)
	if err != nil || rep.VerifyBlocked != 1 || rep.Succeeded != 0 {
		t.Fatalf("expected binding gen mismatch blocked by engine: rep=%+v err=%v", rep, err)
	}
	cleaner := NewRemoteCleaner(dialer, NewCredentialResolver(cipher, nil))
	if err := cleaner.RemoveFromInbox(ctx, acc, ing.Message); !errors.Is(err, ErrBindingGenMismatch) {
		t.Fatalf("expected ErrBindingGenMismatch from cleaner, got %v", err)
	}

	srv.mu.Lock()
	_, stillPresent := srv.mailboxes["INBOX"].Messages[uid]
	dials := srv.dialCount
	srv.mu.Unlock()
	if !stillPresent || dials != 0 {
		t.Fatalf("CRITICAL P0-4: new mailbox UID=%d was touched! stillPresent=%v dials=%d", uid, stillPresent, dials)
	}
}
