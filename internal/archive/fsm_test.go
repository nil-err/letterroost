package archive

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/mimeparse"
	"github.com/nil-err/letterroost/internal/storage"
)

type fakeRemoteCall struct {
	AccountID  string
	RemoveMode string
	MessageID  string
	IMAPUID    int64
}

type fakeRemoteCleaner struct {
	mu    sync.Mutex
	calls []fakeRemoteCall
	errFn func(account *db.Account, msg *db.Message) error
}

func (f *fakeRemoteCleaner) RemoveFromInbox(ctx context.Context, account *db.Account, msg *db.Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fakeRemoteCall{
		AccountID:  account.ID,
		RemoveMode: account.RemoteRemoveMode,
		MessageID:  msg.ID,
		IMAPUID:    msg.IMAPUID,
	})
	if f.errFn != nil {
		return f.errFn(account, msg)
	}
	return nil
}

func (f *fakeRemoteCleaner) CallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeRemoteCleaner) Calls() []fakeRemoteCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]fakeRemoteCall, len(f.calls))
	copy(out, f.calls)
	return out
}

func setupArchiveTestEnv(t *testing.T, cleaner RemoteCleaner) (*db.Store, *storage.Manager, *Engine, *time.Time) {
	t.Helper()
	ctx := context.Background()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	mgr, err := storage.NewManager(dataDir)
	if err != nil {
		t.Fatalf("storage.NewManager: %v", err)
	}

	now := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	eng := NewEngine(store, mgr,
		WithRemoteCleaner(cleaner),
		WithClock(func() time.Time { return now }),
	)
	return store, mgr, eng, &now
}

func TestArchiveFullLifecycleTriageAndOutbox(t *testing.T) {
	ctx := context.Background()
	cleaner := &fakeRemoteCleaner{}
	store, mgr, eng, _ := setupArchiveTestEnv(t, cleaner)

	gmailAcc := &db.Account{
		Name:             "Google",
		Email:            "owner@gmail.test",
		ProviderType:     "gmail",
		Sensitivity:      db.SensitivityPersonal,
		ArchiveTrigger:   db.ArchiveTriggerManual,
		RemoteRemoveMode: db.RemoteRemoveModeRemoveInboxLabel,
	}
	if err := db.CreateAccount(ctx, store.DB(), gmailAcc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	// Register a webhook subscription capturing received/collected/archived events.
	sub := &db.WebhookSubscription{
		Name:       "agent-hook",
		URL:        "https://agent.example.test/webhook",
		Enabled:    true,
		EventsJSON: `["mail.received","mail.collected","mail.archived"]`,
		BodyMode:   db.WebhookBodyModeSnippet200,
	}
	if err := db.CreateWebhookSubscription(ctx, store.DB(), sub); err != nil {
		t.Fatalf("CreateWebhookSubscription: %v", err)
	}

	// Create a triage rule copying Stripe invoices to Collect and auto-archiving.
	rule := &db.TriageRule{
		Name:                 "Auto Collect Receipts",
		Enabled:              true,
		Priority:             10,
		AccountID:            gmailAcc.ID,
		MatchFrom:            "receipts@stripe.test",
		MatchSubject:         "Receipt",
		ActionCopyFolderPath: "Collect",
		ActionAutoArchive:    true,
	}
	if err := db.CreateTriageRule(ctx, store.DB(), rule); err != nil {
		t.Fatalf("CreateTriageRule: %v", err)
	}

	raw := strings.Join([]string{
		"Message-ID: <receipt-1@stripe.test>",
		"From: Stripe <receipts@stripe.test>",
		"To: owner@gmail.test",
		"Subject: Your Receipt #1001",
		"Date: Tue, 08 Dec 2026 07:30:00 +0000",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"Synthetic receipt payment confirmation.",
	}, "\r\n")

	res, err := eng.IngestLocal(ctx, IngestRequest{
		AccountID:       gmailAcc.ID,
		Raw:             strings.NewReader(raw),
		IMAPMailbox:     "INBOX",
		IMAPUIDValidity: 77,
		IMAPUID:         901,
	})
	if err != nil {
		t.Fatalf("IngestLocal: %v", err)
	}
	if res.Deduplicated || !res.AutoArchived {
		t.Fatalf("expected fresh auto-archived message, got %+v", res)
	}
	if res.Message.State != db.StateArchiveRequested || res.Message.InboxActive {
		t.Fatalf("expected ARCHIVE_REQUESTED & inbox_active=false, got state=%s inbox=%v", res.Message.State, res.Message.InboxActive)
	}
	if len(res.MatchedFolders) != 1 || res.MatchedFolders[0] != "Collect" {
		t.Fatalf("expected Collect triage match, got %v", res.MatchedFolders)
	}

	// Verify idempotent duplicate ingest does not create duplicates or re-trigger outbox.
	dupRes, err := eng.IngestLocal(ctx, IngestRequest{
		AccountID:       gmailAcc.ID,
		Raw:             strings.NewReader(raw),
		IMAPMailbox:     "INBOX",
		IMAPUIDValidity: 77,
		IMAPUID:         901,
	})
	if err != nil || !dupRes.Deduplicated || dupRes.DedupReason != "imap_cursor" {
		t.Fatalf("expected imap_cursor dedup, got %+v err=%v", dupRes, err)
	}
	dupSHA, err := eng.IngestLocal(ctx, IngestRequest{
		AccountID:       gmailAcc.ID,
		Raw:             strings.NewReader(raw),
		IMAPMailbox:     "INBOX",
		IMAPUIDValidity: 77,
		IMAPUID:         902,
	})
	if err != nil || !dupSHA.Deduplicated || dupSHA.DedupReason != "content_sha256" {
		t.Fatalf("expected content_sha256 dedup, got %+v err=%v", dupSHA, err)
	}

	// Run remote removal worker: must verify local .eml, invoke cleaner with Gmail policy, transition to REMOTE_REMOVED, and emit mail.archived.
	rep, err := eng.ProcessPendingRemoteRemovals(ctx, 10)
	if err != nil {
		t.Fatalf("ProcessPendingRemoteRemovals: %v", err)
	}
	if rep.Claimed != 1 || rep.Succeeded != 1 || rep.Failed != 0 || rep.VerifyBlocked != 0 {
		t.Fatalf("unexpected removal report: %+v", rep)
	}
	calls := cleaner.Calls()
	if len(calls) != 1 || calls[0].RemoveMode != db.RemoteRemoveModeRemoveInboxLabel || calls[0].IMAPUID != 901 {
		t.Fatalf("unexpected cleaner calls: %+v", calls)
	}

	finalMsg, err := db.GetMessageByID(ctx, store.DB(), res.Message.ID)
	if err != nil {
		t.Fatalf("GetMessageByID: %v", err)
	}
	if finalMsg.State != db.StateRemoteRemoved || finalMsg.RemoteRemovedAt == nil {
		t.Fatalf("expected REMOTE_REMOVED with timestamp, got %+v", finalMsg)
	}

	// Running worker again must be a no-op (strictly idempotent).
	rep2, err := eng.ProcessPendingRemoteRemovals(ctx, 10)
	if err != nil || rep2.Claimed != 0 || cleaner.CallCount() != 1 {
		t.Fatalf("expected second run no-op: rep2=%+v calls=%d err=%v", rep2, cleaner.CallCount(), err)
	}

	// Verify Outbox events (mail.received, mail.collected, mail.archived).
	deliveries, err := db.QueryWebhookDeliveries(ctx, store.DB(), db.WebhookDeliveryFilter{Limit: 200})
	if err != nil {
		t.Fatalf("QueryWebhookDeliveries: %v", err)
	}
	if len(deliveries) != 3 {
		t.Fatalf("expected 3 webhook deliveries (received+collected+archived), got %d", len(deliveries))
	}
	seenEvents := make(map[string]bool, 3)
	for _, d := range deliveries {
		seenEvents[d.EventType] = true
	}
	for _, want := range []string{EventMailReceived, EventMailCollected, EventMailArchived} {
		if !seenEvents[want] {
			t.Fatalf("missing expected webhook event %q in %+v", want, seenEvents)
		}
	}

	// Verify Collect copy survived remote removal, and removing Collect does NOT touch archive original!
	if err := eng.RemoveFromFolder(ctx, finalMsg.ID, "Collect"); err != nil {
		t.Fatalf("RemoveFromFolder: %v", err)
	}
	if err := mgr.VerifyArchive(finalMsg.ArchiveRelPath, finalMsg.ContentSHA256, finalMsg.RawSize); err != nil {
		t.Fatalf("archive original must stay intact after RemoveFromFolder: %v", err)
	}
	foldersAfter, err := db.ListFoldersForMessage(ctx, store.DB(), finalMsg.ID)
	if err != nil || len(foldersAfter) != 0 {
		t.Fatalf("expected 0 folders after removal, got %+v err=%v", foldersAfter, err)
	}
}

func TestTamperedOrMissingLocalArchiveHardBlocksRemoteDelete(t *testing.T) {
	ctx := context.Background()
	cleaner := &fakeRemoteCleaner{}
	store, mgr, eng, _ := setupArchiveTestEnv(t, cleaner)

	acc := &db.Account{
		Name:             "WorkMail",
		Email:            "worker@corp.test",
		Sensitivity:      db.SensitivityWork,
		ArchiveTrigger:   db.ArchiveTriggerManual,
		RemoteRemoveMode: db.RemoteRemoveModeExpunge,
	}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	// Message 1 will be tampered on disk; Message 2 will be deleted on disk.
	res1, err := eng.IngestLocal(ctx, IngestRequest{
		AccountID:   acc.ID,
		Raw:         strings.NewReader("Subject: Tamper Me\r\n\r\nBody one.\r\n"),
		IMAPMailbox: "INBOX", IMAPUIDValidity: 1, IMAPUID: 10,
	})
	if err != nil {
		t.Fatalf("IngestLocal 1: %v", err)
	}
	res2, err := eng.IngestLocal(ctx, IngestRequest{
		AccountID:   acc.ID,
		Raw:         strings.NewReader("Subject: Missing Me\r\n\r\nBody two.\r\n"),
		IMAPMailbox: "INBOX", IMAPUIDValidity: 1, IMAPUID: 11,
	})
	if err != nil {
		t.Fatalf("IngestLocal 2: %v", err)
	}

	if _, err := eng.RequestArchive(ctx, ArchiveRequest{MessageID: res1.Message.ID}); err != nil {
		t.Fatalf("RequestArchive 1: %v", err)
	}
	if _, err := eng.RequestArchive(ctx, ArchiveRequest{MessageID: res2.Message.ID}); err != nil {
		t.Fatalf("RequestArchive 2: %v", err)
	}

	// Corrupt message 1 on disk (same size, flipped byte).
	abs1, _ := mgr.ResolveArchivePath(res1.Message.ArchiveRelPath)
	data1, _ := os.ReadFile(abs1)
	data1[len(data1)-1] ^= 0xFF
	if err := os.WriteFile(abs1, data1, 0o640); err != nil {
		t.Fatalf("tamper file 1: %v", err)
	}

	// Remove message 2 on disk.
	abs2, _ := mgr.ResolveArchivePath(res2.Message.ArchiveRelPath)
	if err := os.Remove(abs2); err != nil {
		t.Fatalf("remove file 2: %v", err)
	}

	// Run remote removal worker: MUST block BOTH and make ZERO RemoteCleaner calls!
	rep, err := eng.ProcessPendingRemoteRemovals(ctx, 10)
	if err != nil {
		t.Fatalf("ProcessPendingRemoteRemovals: %v", err)
	}
	if rep.Claimed != 2 || rep.VerifyBlocked != 2 || rep.Failed != 2 || rep.Succeeded != 0 {
		t.Fatalf("expected 2 verify-blocked failures, got %+v", rep)
	}
	if cleaner.CallCount() != 0 {
		t.Fatalf("CRITICAL VIOLATION: RemoteCleaner was called %d times despite local verification failure", cleaner.CallCount())
	}

	m1, _ := db.GetMessageByID(ctx, store.DB(), res1.Message.ID)
	m2, _ := db.GetMessageByID(ctx, store.DB(), res2.Message.ID)
	if m1.State != db.StateRemoteRemoveFailed || m2.State != db.StateRemoteRemoveFailed {
		t.Fatalf("expected REMOTE_REMOVE_FAILED states, got %s and %s", m1.State, m2.State)
	}
	if !strings.Contains(m1.RemoteRemoveError, "integrity") || !strings.Contains(m2.RemoteRemoveError, "integrity") {
		t.Fatalf("expected integrity error details, got %q and %q", m1.RemoteRemoveError, m2.RemoteRemoveError)
	}
}

func TestRemoteFailureBackoffRetryAndComboCopyArchive(t *testing.T) {
	ctx := context.Background()
	failCount := 0
	cleaner := &fakeRemoteCleaner{
		errFn: func(account *db.Account, msg *db.Message) error {
			failCount++
			if failCount <= 2 {
				return errors.New("imap connection reset")
			}
			return nil
		},
	}
	store, mgr, eng, clock := setupArchiveTestEnv(t, cleaner)

	acc := &db.Account{
		Name:             "example.org",
		Email:            "owner@sample.test",
		Sensitivity:      db.SensitivityPersonal,
		ArchiveTrigger:   db.ArchiveTriggerManual,
		RemoteRemoveMode: db.RemoteRemoveModeExpunge,
	}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	res, err := eng.IngestLocal(ctx, IngestRequest{
		AccountID:   acc.ID,
		Raw:         strings.NewReader("Subject: Retry Flow\r\n\r\nSynthetic retry test.\r\n"),
		IMAPMailbox: "INBOX", IMAPUIDValidity: 2, IMAPUID: 44,
	})
	if err != nil {
		t.Fatalf("IngestLocal: %v", err)
	}
	if res.Message.State != db.StateArchivedLocal || !res.Message.InboxActive {
		t.Fatalf("expected manual account to stay ARCHIVED_LOCAL & inbox_active=true")
	}

	// Combo action: Copy to Collect AND request archive.
	reqMsg, err := eng.RequestArchive(ctx, ArchiveRequest{
		MessageID:    res.Message.ID,
		CopyToFolder: "Collect",
		Note:         "follow-up",
	})
	if err != nil {
		t.Fatalf("RequestArchive combo: %v", err)
	}
	if reqMsg.State != db.StateArchiveRequested {
		t.Fatalf("expected ARCHIVE_REQUESTED, got %s", reqMsg.State)
	}

	// Attempt 1 fails -> backoff 5s, local archive stays intact!
	rep1, err := eng.ProcessPendingRemoteRemovals(ctx, 10)
	if err != nil || rep1.Failed != 1 || rep1.Succeeded != 0 {
		t.Fatalf("attempt 1 unexpected: %+v err=%v", rep1, err)
	}
	mAfter1, _ := db.GetMessageByID(ctx, store.DB(), res.Message.ID)
	if mAfter1.State != db.StateRemoteRemoveFailed || mAfter1.RemoteRemoveAttempts != 1 || mAfter1.NextRetryAt == nil {
		t.Fatalf("unexpected state after fail 1: %+v", mAfter1)
	}
	if err := mgr.VerifyArchive(mAfter1.ArchiveRelPath, mAfter1.ContentSHA256, mAfter1.RawSize); err != nil {
		t.Fatalf("local archive must never roll back on remote failure: %v", err)
	}

	// Before backoff elapses (+2s), worker must NOT retry yet.
	*clock = clock.Add(2 * time.Second)
	repEarly, err := eng.ProcessPendingRemoteRemovals(ctx, 10)
	if err != nil || repEarly.Claimed != 0 {
		t.Fatalf("expected 0 claimed before retry deadline, got %+v err=%v", repEarly, err)
	}

	// After 5s backoff elapses (+4s more = +6s), Attempt 2 runs and fails -> backoff 30s.
	*clock = clock.Add(4 * time.Second)
	rep2, err := eng.ProcessPendingRemoteRemovals(ctx, 10)
	if err != nil || rep2.Claimed != 1 || rep2.Failed != 1 {
		t.Fatalf("attempt 2 unexpected: %+v err=%v", rep2, err)
	}

	// After 30s backoff elapses, Attempt 3 succeeds -> REMOTE_REMOVED!
	*clock = clock.Add(31 * time.Second)
	rep3, err := eng.ProcessPendingRemoteRemovals(ctx, 10)
	if err != nil || rep3.Claimed != 1 || rep3.Succeeded != 1 {
		t.Fatalf("attempt 3 unexpected: %+v err=%v", rep3, err)
	}

	mDone, _ := db.GetMessageByID(ctx, store.DB(), res.Message.ID)
	if mDone.State != db.StateRemoteRemoved || mDone.RemoteRemoveError != "" {
		t.Fatalf("expected REMOTE_REMOVED after retry success, got %+v", mDone)
	}

	// Verify Collect hard link is STILL present and readable after remote removal!
	fld, err := db.GetFolderByPath(ctx, store.DB(), "Collect")
	if err != nil {
		t.Fatalf("GetFolderByPath Collect: %v", err)
	}
	item, err := db.GetFolderItem(ctx, store.DB(), fld.ID, mDone.ID)
	if err != nil {
		t.Fatalf("GetFolderItem Collect: %v", err)
	}
	colAbs, err := mgr.ResolveCollectionPath(item.CollectionRelPath)
	if err != nil {
		t.Fatalf("ResolveCollectionPath: %v", err)
	}
	if _, err := os.Stat(colAbs); err != nil {
		t.Fatalf("Collect hard link missing after archive: %v", err)
	}

	// CopyToFolder on an already REMOTE_REMOVED message creates a second independent collection link.
	item2, err := eng.CopyToFolder(ctx, mDone.ID, "QQMail 分类/财务", "copied-after-archive")
	if err != nil {
		t.Fatalf("CopyToFolder: %v", err)
	}
	colAbs2, err := mgr.ResolveCollectionPath(item2.CollectionRelPath)
	if err != nil {
		t.Fatalf("ResolveCollectionPath 2: %v", err)
	}
	if _, err := os.Stat(colAbs2); err != nil {
		t.Fatalf("second collection hard link missing: %v", err)
	}
	if err := eng.RemoveFromFolder(ctx, mDone.ID, "QQMail 分类/财务"); err != nil {
		t.Fatalf("RemoveFromFolder 2: %v", err)
	}
	if err := mgr.VerifyArchive(mDone.ArchiveRelPath, mDone.ContentSHA256, mDone.RawSize); err != nil {
		t.Fatalf("archive original must remain intact after removing second collection link: %v", err)
	}
}

func TestWorkAccountWebhookDefaultRedaction(t *testing.T) {
	ctx := context.Background()
	store, _, eng, _ := setupArchiveTestEnv(t, &fakeRemoteCleaner{})

	workAcc := &db.Account{
		Name:        "WorkMail",
		Email:       "worker@corp.test",
		Sensitivity: db.SensitivityWork,
	}
	if err := db.CreateAccount(ctx, store.DB(), workAcc); err != nil {
		t.Fatalf("CreateAccount work: %v", err)
	}

	// Subscription 1: default (no work accounts).
	subDefault := &db.WebhookSubscription{
		Name:       "default-sub",
		URL:        "https://agent.test/default",
		Enabled:    true,
		EventsJSON: `["mail.received"]`,
		BodyMode:   db.WebhookBodyModeFull,
	}
	if err := db.CreateWebhookSubscription(ctx, store.DB(), subDefault); err != nil {
		t.Fatalf("create subDefault: %v", err)
	}

	// Subscription 2: explicitly filters WorkMail, but IncludeWorkAccounts=false -> metadata_only redaction.
	subRedacted := &db.WebhookSubscription{
		Name:              "work-metadata-sub",
		URL:               "https://agent.test/work-meta",
		Enabled:           true,
		EventsJSON:        `["mail.received"]`,
		AccountFilterJSON: `["WorkMail"]`,
		BodyMode:          db.WebhookBodyModeFull,
	}
	if err := db.CreateWebhookSubscription(ctx, store.DB(), subRedacted); err != nil {
		t.Fatalf("create subRedacted: %v", err)
	}

	_, err := eng.IngestLocal(ctx, IngestRequest{
		AccountID: workAcc.ID,
		Raw:       strings.NewReader("Subject: Internal Design Doc\r\nFrom: boss@corp.test\r\n\r\nConfidential work body.\r\n"),
	})
	if err != nil {
		t.Fatalf("IngestLocal work: %v", err)
	}

	deliveries, err := db.QueryWebhookDeliveries(ctx, store.DB(), db.WebhookDeliveryFilter{EventType: EventMailReceived, Limit: 200})
	if err != nil {
		t.Fatalf("QueryWebhookDeliveries: %v", err)
	}
	if len(deliveries) != 1 || deliveries[0].SubscriptionID != subRedacted.ID {
		t.Fatalf("expected only explicit work subscription to receive event, got %d deliveries", len(deliveries))
	}

	var p webhookEventPayload
	if err := json.Unmarshal([]byte(deliveries[0].PayloadJSON), &p); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if p.Message.BodyMode != db.WebhookBodyModeMetadataOnly || p.Message.TextBody != "" || p.Message.Snippet != "" {
		t.Fatalf("expected work email body redacted to metadata_only, got %+v", p.Message)
	}
	if p.Message.Subject != "Internal Design Doc" {
		t.Fatalf("expected subject metadata preserved, got %q", p.Message.Subject)
	}
}

func TestLeaseTimeoutRecoveryAndStaleUpdatesPreventRegression(t *testing.T) {
	ctx := context.Background()
	cleaner := &fakeRemoteCleaner{}
	store, mgr, eng, clock := setupArchiveTestEnv(t, cleaner)
	eng.claimLease = 2 * time.Minute

	acc := &db.Account{
		Name:             "example.org",
		Email:            "owner@sample.test",
		Sensitivity:      db.SensitivityPersonal,
		ArchiveTrigger:   db.ArchiveTriggerManual,
		RemoteRemoveMode: db.RemoteRemoveModeExpunge,
	}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	res, err := eng.IngestLocal(ctx, IngestRequest{
		AccountID:       acc.ID,
		Raw:             strings.NewReader("Subject: Lease Recovery\r\n\r\nSynthetic lease test.\r\n"),
		IMAPMailbox:     "INBOX",
		IMAPUIDValidity: 5,
		IMAPUID:         501,
	})
	if err != nil {
		t.Fatalf("IngestLocal: %v", err)
	}

	// Simulate a previous crashed worker leaving the message stuck in REMOTE_REMOVING with a 2-minute lease.
	leaseUntil := clock.Add(2 * time.Minute)
	if _, err := store.DB().ExecContext(ctx, `
UPDATE messages
SET state = ?, inbox_active = 0, remote_remove_claim_token = 'clm_crashed_worker',
    remote_remove_claimed_until = ?, updated_at = ?
WHERE id = ?`,
		db.StateRemoteRemoving, db.FormatTime(leaseUntil), db.FormatTime(*clock), res.Message.ID,
	); err != nil {
		t.Fatalf("simulate stuck REMOTE_REMOVING: %v", err)
	}

	// P1-1 Regression 1: RequestArchive while REMOTE_REMOVING MUST NOT regress state back to ARCHIVE_REQUESTED or clear the active claim!
	afterStaleReq, err := eng.RequestArchive(ctx, ArchiveRequest{MessageID: res.Message.ID})
	if err != nil {
		t.Fatalf("RequestArchive on REMOTE_REMOVING: %v", err)
	}
	if afterStaleReq.State != db.StateRemoteRemoving || afterStaleReq.RemoteRemoveClaimToken != "clm_crashed_worker" {
		t.Fatalf("RequestArchive regressed active REMOTE_REMOVING task: %+v", afterStaleReq)
	}

	// Before lease expiry (+1m), worker must NOT reclaim the active task.
	*clock = clock.Add(1 * time.Minute)
	repBefore, err := eng.ProcessPendingRemoteRemovals(ctx, 10)
	if err != nil || repBefore.Claimed != 0 {
		t.Fatalf("expected 0 claimed before lease expiry, got %+v err=%v", repBefore, err)
	}

	// After lease expiry (+2m01s total), worker safely reclaims it, runs VerifyArchive, and completes REMOTE_REMOVED!
	*clock = clock.Add(1*time.Minute + 1*time.Second)
	repAfter, err := eng.ProcessPendingRemoteRemovals(ctx, 10)
	if err != nil {
		t.Fatalf("ProcessPendingRemoteRemovals after lease expiry: %v", err)
	}
	if repAfter.Claimed != 1 || repAfter.LeaseReclaimed != 1 || repAfter.Succeeded != 1 {
		t.Fatalf("expected 1 lease-reclaimed success, got %+v", repAfter)
	}

	settled, err := db.GetMessageByID(ctx, store.DB(), res.Message.ID)
	if err != nil || settled.State != db.StateRemoteRemoved || settled.RemoteRemovedAt == nil || settled.RemoteRemoveClaimToken != "" {
		t.Fatalf("unexpected settled state after lease reclaim: %+v err=%v", settled, err)
	}
	origRemovedAt := *settled.RemoteRemovedAt

	// P1-1 Regression 2: Stale RequestArchive on already REMOTE_REMOVED message MUST NOT regress state or alter remote_removed_at!
	*clock = clock.Add(10 * time.Second)
	afterDoneReq, err := eng.RequestArchive(ctx, ArchiveRequest{MessageID: res.Message.ID, CopyToFolder: "Collect"})
	if err != nil {
		t.Fatalf("RequestArchive on REMOTE_REMOVED: %v", err)
	}
	if afterDoneReq.State != db.StateRemoteRemoved || afterDoneReq.RemoteRemovedAt == nil || !afterDoneReq.RemoteRemovedAt.Equal(origRemovedAt) {
		t.Fatalf("RequestArchive regressed REMOTE_REMOVED message: %+v", afterDoneReq)
	}

	// P1-1 Regression 3: Reclaimed expired-lease task STILL enforces VerifyArchive hard block if archive is corrupted!
	res2, err := eng.IngestLocal(ctx, IngestRequest{
		AccountID:       acc.ID,
		Raw:             strings.NewReader("Subject: Reclaimed Corrupted\r\n\r\nWill be deleted before reclaim.\r\n"),
		IMAPMailbox:     "INBOX",
		IMAPUIDValidity: 5,
		IMAPUID:         502,
	})
	if err != nil {
		t.Fatalf("IngestLocal 2: %v", err)
	}
	expiredAt := clock.Add(-1 * time.Second)
	if _, err := store.DB().ExecContext(ctx, `
UPDATE messages
SET state = ?, inbox_active = 0, remote_remove_claim_token = 'clm_expired',
    remote_remove_claimed_until = ?, updated_at = ?
WHERE id = ?`,
		db.StateRemoteRemoving, db.FormatTime(expiredAt), db.FormatTime(*clock), res2.Message.ID,
	); err != nil {
		t.Fatalf("set expired REMOTE_REMOVING: %v", err)
	}
	abs2, _ := mgr.ResolveArchivePath(res2.Message.ArchiveRelPath)
	if err := os.Remove(abs2); err != nil {
		t.Fatalf("delete archive 2: %v", err)
	}
	callsBefore := cleaner.CallCount()
	repBlocked, err := eng.ProcessPendingRemoteRemovals(ctx, 10)
	if err != nil {
		t.Fatalf("ProcessPendingRemoteRemovals blocked reclaim: %v", err)
	}
	if repBlocked.LeaseReclaimed != 1 || repBlocked.VerifyBlocked != 1 || cleaner.CallCount() != callsBefore {
		t.Fatalf("expected reclaimed corrupted archive hard-blocked without cleaner call: rep=%+v calls=%d/%d", repBlocked, cleaner.CallCount(), callsBefore)
	}

	// P1-1 Regression 4: Stale worker whose lease was superseded during RemoveFromInbox CANNOT overwrite REMOTE_REMOVED!
	res3, err := eng.IngestLocal(ctx, IngestRequest{
		AccountID:       acc.ID,
		Raw:             strings.NewReader("Subject: Stale Worker Race\r\n\r\nSimulates slow worker.\r\n"),
		IMAPMailbox:     "INBOX",
		IMAPUIDValidity: 5,
		IMAPUID:         503,
	})
	if err != nil {
		t.Fatalf("IngestLocal 3: %v", err)
	}
	if _, err := eng.RequestArchive(ctx, ArchiveRequest{MessageID: res3.Message.ID}); err != nil {
		t.Fatalf("RequestArchive 3: %v", err)
	}

	// Simulate worker 1 slowing down past lease while worker 2 reclaims and settles REMOTE_REMOVED.
	slowCleaner := &fakeRemoteCleaner{
		errFn: func(account *db.Account, msg *db.Message) error {
			*clock = clock.Add(3 * time.Minute)
			// Worker 2 reclaims expired lease and succeeds!
			fastEng := NewEngine(store, mgr, WithRemoteCleaner(&fakeRemoteCleaner{}), WithClock(func() time.Time { return *clock }))
			repFast, err := fastEng.ProcessPendingRemoteRemovals(ctx, 10)
			if err != nil || repFast.Succeeded != 1 {
				t.Fatalf("worker 2 reclaim failed: rep=%+v err=%v", repFast, err)
			}
			// Now slow worker 1 returns a transient error — CAS must reject overwriting worker 2's REMOTE_REMOVED!
			return errors.New("stale worker timeout")
		},
	}
	slowEng := NewEngine(store, mgr, WithRemoteCleaner(slowCleaner), WithClock(func() time.Time { return *clock }), WithClaimLease(2*time.Minute))
	repSlow, err := slowEng.ProcessPendingRemoteRemovals(ctx, 10)
	if err != nil {
		t.Fatalf("slow worker run: %v", err)
	}
	if repSlow.StaleSkipped != 1 || repSlow.Failed != 0 {
		t.Fatalf("expected slow worker settlement skipped as stale, got %+v", repSlow)
	}
	final3, _ := db.GetMessageByID(ctx, store.DB(), res3.Message.ID)
	if final3.State != db.StateRemoteRemoved {
		t.Fatalf("stale worker clobbered REMOTE_REMOVED state: %+v", final3)
	}
}

func TestCrossAccountIdenticalContentCollectionIsolation(t *testing.T) {
	ctx := context.Background()
	store, mgr, eng, _ := setupArchiveTestEnv(t, &fakeRemoteCleaner{})

	accA := &db.Account{Name: "School", Email: "a@school.test"}
	accB := &db.Account{Name: "QQMail", Email: "b@qq.test"}
	if err := db.CreateAccount(ctx, store.DB(), accA); err != nil {
		t.Fatalf("create accA: %v", err)
	}
	if err := db.CreateAccount(ctx, store.DB(), accB); err != nil {
		t.Fatalf("create accB: %v", err)
	}

	identicalRaw := "Message-ID: <shared-newsletter@list.test>\r\nFrom: list@example.com\r\nSubject: Shared Notice\r\nDate: Tue, 08 Dec 2026 08:00:00 +0000\r\n\r\nIdentical bytes.\r\n"

	resA, err := eng.IngestLocal(ctx, IngestRequest{AccountID: accA.ID, Raw: strings.NewReader(identicalRaw)})
	if err != nil {
		t.Fatalf("IngestLocal A: %v", err)
	}
	resB, err := eng.IngestLocal(ctx, IngestRequest{AccountID: accB.ID, Raw: strings.NewReader(identicalRaw)})
	if err != nil {
		t.Fatalf("IngestLocal B: %v", err)
	}

	itemA, err := eng.CopyToFolder(ctx, resA.Message.ID, "Collect", "from-school")
	if err != nil {
		t.Fatalf("CopyToFolder A: %v", err)
	}
	itemB, err := eng.CopyToFolder(ctx, resB.Message.ID, "Collect", "from-qq")
	if err != nil {
		t.Fatalf("CopyToFolder B: %v", err)
	}
	if itemA.CollectionRelPath == itemB.CollectionRelPath {
		t.Fatalf("cross-account messages collided on same collection path: %q", itemA.CollectionRelPath)
	}

	// Removing A from Collect must leave B's physical link in Collect intact!
	if err := eng.RemoveFromFolder(ctx, resA.Message.ID, "Collect"); err != nil {
		t.Fatalf("RemoveFromFolder A: %v", err)
	}
	colBAbs, err := mgr.ResolveCollectionPath(itemB.CollectionRelPath)
	if err != nil {
		t.Fatalf("ResolveCollectionPath B: %v", err)
	}
	if _, err := os.Stat(colBAbs); err != nil {
		t.Fatalf("message B collection link became dangling after removing A: %v", err)
	}
}

func TestMatchesTriageRuleMessageMatchesLiveMatcherAndIgnoresJSONKeys(t *testing.T) {
	ctx := context.Background()
	store, _, eng, _ := setupArchiveTestEnv(t, &fakeRemoteCleaner{})

	acc := &db.Account{Name: "Personal", Email: "bob@example.com", Sensitivity: db.SensitivityPersonal}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatal(err)
	}

	raw := strings.Join([]string{
		"Message-ID: <json-key-guard@example.com>",
		"From: Alice Zhang <alice@example.com>",
		"To: Bob Li <bob@example.com>",
		"Cc: Carol Wu <carol@example.com>",
		"Subject: Quarterly Budget Summary",
		"Date: Tue, 08 Dec 2026 08:00:00 +0000",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"Body text.",
	}, "\r\n")

	parsed := mimeparse.ParseBytes([]byte(raw))
	ing, err := eng.IngestLocal(ctx, IngestRequest{
		AccountID:   acc.ID,
		Raw:         strings.NewReader(raw),
		SkipTriage:  true,
		SkipWebhook: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := db.GetMessageByID(ctx, store.DB(), ing.Message.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stored.FromJSON, `"address"`) || !strings.Contains(stored.FromJSON, `"name"`) {
		t.Fatalf("test setup expected JSON keys in FromJSON, got %q", stored.FromJSON)
	}

	cases := []struct {
		name string
		rule db.TriageRule
		want bool
	}{
		{"ignore_json_key_address_in_from", db.TriageRule{MatchFrom: "address"}, false},
		{"ignore_json_key_name_in_from", db.TriageRule{MatchFrom: "name"}, false},
		{"ignore_json_key_address_in_to", db.TriageRule{MatchTo: "address"}, false},
		{"ignore_json_key_name_in_to", db.TriageRule{MatchTo: "name"}, false},
		{"match_real_from_address", db.TriageRule{MatchFrom: "alice@example.com"}, true},
		{"match_real_from_name", db.TriageRule{MatchFrom: "Alice Zhang"}, true},
		{"match_real_to_address", db.TriageRule{MatchTo: "bob@example.com"}, true},
		{"match_real_cc_address", db.TriageRule{MatchTo: "carol@example.com"}, true},
		{"match_real_subject", db.TriageRule{MatchSubject: "Budget"}, true},
		{"mismatch_other_account", db.TriageRule{AccountID: "acc_other", MatchFrom: "alice@example.com"}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotMsg := MatchesTriageRuleMessage(&tc.rule, stored)
			if gotMsg != tc.want {
				t.Fatalf("MatchesTriageRuleMessage = %v, want %v", gotMsg, tc.want)
			}
			// For rules without AccountID filter, live matcher and stored matcher MUST agree identically.
			if tc.rule.AccountID == "" {
				gotLive := matchesTriageRule(&tc.rule, parsed)
				if gotLive != gotMsg {
					t.Fatalf("drift between live matchesTriageRule (%v) and stored MatchesTriageRuleMessage (%v)", gotLive, gotMsg)
				}
			}
		})
	}
}

func TestFullWebhookBodyTruncation(t *testing.T) {
	ctx := context.Background()
	store, _, engine, now := setupArchiveTestEnv(t, nil)
	acc := &db.Account{Name: "Fixture", Email: "owner@example.invalid"}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, kind, body string
		truncated        bool
	}{
		{"short", "html", "<p>short</p>", false},
		{"exact", "html", strings.Repeat("a", mimeparse.MaxIndexedHTMLTextBytes), false},
		{"split-rune", "html", strings.Repeat("a", mimeparse.MaxIndexedHTMLTextBytes-1) + "末", true},
		{"plain", "plain", strings.Repeat("b", 70000), false},
		{"escaped", "plain", strings.Repeat("&", 400000), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := engine.IngestLocal(ctx, IngestRequest{AccountID: acc.ID, Raw: strings.NewReader("Content-Type: text/" + tc.kind + "; charset=utf-8\r\n\r\n" + tc.body)})
			if err != nil {
				t.Fatal(err)
			}
			for _, mode := range []string{db.WebhookBodyModeFull, db.WebhookBodyModeMetadataOnly, db.WebhookBodyModeSnippet200} {
				raw, err := engine.marshalWebhookEvent(ctx, store.DB(), "event", EventMailReceived, false, acc, res.Message, nil, nil, mode, *now)
				if err != nil {
					t.Fatal(err)
				}
				var p webhookEventPayload
				if err := json.Unmarshal(raw, &p); err != nil {
					t.Fatal(err)
				}
				want := tc.truncated && mode == db.WebhookBodyModeFull
				if len(raw) > 2<<20 || p.Message.TextBodyTruncated != want || strings.Contains(string(raw), `"text_body_truncated"`) != want {
					t.Fatalf("mode=%s size=%d truncated=%v", mode, len(raw), p.Message.TextBodyTruncated)
				}
			}
		})
	}
}
