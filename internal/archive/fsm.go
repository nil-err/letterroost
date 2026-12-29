package archive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/mimeparse"
	"github.com/nil-err/letterroost/internal/storage"
)

var (
	ErrInvalidTransition = errors.New("invalid archive state transition")
	ErrNoRemoteCleaner   = errors.New("remote cleaner is not configured")
)

// DefaultClaimLease is the default lease duration for a REMOTE_REMOVING worker claim.
// If a process crashes or cancels before settling, expired leases are safely reclaimed
// and re-verified before touching the remote mailbox.
const DefaultClaimLease = 2 * time.Minute

// DefaultRetryBackoffs matches the exponential retry schedule for failed remote inbox removals.
var DefaultRetryBackoffs = []time.Duration{
	5 * time.Second,
	30 * time.Second,
	2 * time.Minute,
	10 * time.Minute,
	1 * time.Hour,
	3 * time.Hour,
}

// RemoteCleaner abstracts provider-specific removal of a verified archived message from the remote inbox.
// Implementations inspect account.RemoteRemoveMode (remove_inbox_label / expunge / move_trash).
type RemoteCleaner interface {
	RemoveFromInbox(ctx context.Context, account *db.Account, msg *db.Message) error
}

// CanTransition validates monotonic state transitions in the 6-state anti-loss archive FSM.
func CanTransition(from, to string) bool {
	switch from {
	case db.StateDiscovered:
		return to == db.StateFetchedTemp
	case db.StateFetchedTemp:
		return to == db.StateArchivedLocal
	case db.StateArchivedLocal:
		return to == db.StateArchiveRequested
	case db.StateArchiveRequested:
		return to == db.StateRemoteRemoving
	case db.StateRemoteRemoving:
		return to == db.StateRemoteRemoved || to == db.StateRemoteRemoveFailed
	case db.StateRemoteRemoveFailed:
		return to == db.StateRemoteRemoving || to == db.StateArchiveRequested
	case db.StateRemoteRemoved:
		return false
	default:
		return false
	}
}

// Engine coordinates local atomic archival, triage rules, collection links, and verified remote removal.
type Engine struct {
	store          *db.Store
	storage        *storage.Manager
	cleaner        RemoteCleaner
	now            func() time.Time
	retryBackoffs  []time.Duration
	claimLease     time.Duration
	webhookTrigger func()
}

// Option customizes an Engine instance.
type Option func(*Engine)

// WithWebhookTrigger registers a non-blocking notification callback invoked after Outbox events commit.
func WithWebhookTrigger(fn func()) Option {
	return func(e *Engine) { e.webhookTrigger = fn }
}

// WithRemoteCleaner sets the provider-specific remote inbox cleaner.
func WithRemoteCleaner(c RemoteCleaner) Option {
	return func(e *Engine) { e.cleaner = c }
}

// WithClock overrides the clock used for timestamps, leases, and retry scheduling.
func WithClock(fn func() time.Time) Option {
	return func(e *Engine) {
		if fn != nil {
			e.now = fn
		}
	}
}

// WithRetryBackoffs overrides the retry backoff schedule for failed remote removals.
func WithRetryBackoffs(backoffs []time.Duration) Option {
	return func(e *Engine) {
		if len(backoffs) > 0 {
			e.retryBackoffs = backoffs
		}
	}
}

// WithClaimLease overrides the lease duration for REMOTE_REMOVING claims.
func WithClaimLease(d time.Duration) Option {
	return func(e *Engine) {
		if d > 0 {
			e.claimLease = d
		}
	}
}

// NewEngine constructs an archive state machine engine.
func NewEngine(store *db.Store, storageMgr *storage.Manager, opts ...Option) *Engine {
	e := &Engine{
		store:         store,
		storage:       storageMgr,
		now:           func() time.Time { return time.Now().UTC() },
		retryBackoffs: DefaultRetryBackoffs,
		claimLease:    DefaultClaimLease,
	}
	for _, opt := range opts {
		opt(e)
	}
	return e
}

// IngestRequest describes a raw RFC 5322 email stream to ingest locally.
type IngestRequest struct {
	AccountID                 string
	Raw                       io.Reader
	Category                  storage.ArchiveCategory
	IsSent                    bool
	IsRead                    bool
	IsStarred                 bool
	InboxActive               *bool
	IMAPMailbox               string
	IMAPUIDValidity           int64
	IMAPUID                   int64
	RemoteMsgID               string
	FallbackDateUTC           time.Time
	SkipTriage                bool
	SkipWebhook               bool
	WebhookEvent              string // defaults to EventMailReceived when empty
	SkipMessageIDDedup        bool
	BackfillIMAPCursorOnDedup bool
	BCCOverrideJSON           string // optional DB-only BCC metadata for locally archived Sent messages
	FinalStateOverride        string
}

// IngestResult reports the outcome of IngestLocal.
type IngestResult struct {
	Message        *db.Message
	Deduplicated   bool
	DedupReason    string
	MatchedFolders []string
	AutoArchived   bool
}

// IngestLocal executes DISCOVERED -> FETCHED_TEMP -> ARCHIVED_LOCAL (and optionally ARCHIVE_REQUESTED):
//   - Three-level deduplication (IMAP cursor, account+SHA256, Message-ID);
//   - Atomic .eml write (tmp fsync -> archive link + bottom-up ancestor dir fsync);
//   - Triage rule evaluation: per-message isolated collections/ link created & verified BEFORE DB insert or auto-archive;
//   - Single SQLite transaction persisting message, attachments, folder_items, and mail.received Outbox rows.
func (e *Engine) IngestLocal(ctx context.Context, req IngestRequest) (*IngestResult, error) {
	if req.AccountID == "" {
		return nil, errors.New("account_id is required")
	}
	if req.Raw == nil {
		return nil, errors.New("raw message reader is required")
	}

	account, err := db.GetAccountByID(ctx, e.store.DB(), req.AccountID)
	if err != nil {
		return nil, fmt.Errorf("load account %q: %w", req.AccountID, err)
	}

	// Level-1 dedup: IMAP cursor (account_id, imap_mailbox, imap_uidvalidity, imap_uid).
	if req.IMAPMailbox != "" && req.IMAPUID > 0 {
		if existing, err := db.FindMessageByIMAPCursor(ctx, e.store.DB(), account.ID, req.IMAPMailbox, req.IMAPUIDValidity, req.IMAPUID); err == nil {
			return &IngestResult{Message: existing, Deduplicated: true, DedupReason: "imap_cursor"}, nil
		} else if !errors.Is(err, db.ErrNotFound) {
			return nil, fmt.Errorf("check imap cursor dedup: %w", err)
		}
	}

	// State: DISCOVERED -> FETCHED_TEMP (stream to tmp/ with fsync + SHA-256).
	state := db.StateDiscovered
	tmp, err := e.storage.WriteTemp(req.Raw)
	if err != nil {
		return nil, fmt.Errorf("stage temp eml: %w", err)
	}
	if !CanTransition(state, db.StateFetchedTemp) {
		_ = e.storage.DiscardTemp(tmp.TmpPath)
		return nil, fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, state, db.StateFetchedTemp)
	}
	state = db.StateFetchedTemp

	committed := false
	defer func() {
		if !committed {
			_ = e.storage.DiscardTemp(tmp.TmpPath)
		}
	}()

	// Level-2 dedup: exact content SHA-256 within account.
	if existing, err := db.FindMessageByAccountSHA256(ctx, e.store.DB(), account.ID, tmp.SHA256); err == nil {
		if req.BackfillIMAPCursorOnDedup && req.IMAPMailbox != "" && req.IMAPUID > 0 && (existing.IMAPUID == 0 || existing.IMAPMailbox == "") {
			if updated, berr := db.BackfillMessageIMAPCursor(ctx, e.store.DB(), existing.ID, req.IMAPMailbox, req.IMAPUIDValidity, req.IMAPUID); berr == nil && updated {
				existing.IMAPMailbox = req.IMAPMailbox
				existing.IMAPUIDValidity = req.IMAPUIDValidity
				existing.IMAPUID = req.IMAPUID
			}
		}
		return &IngestResult{Message: existing, Deduplicated: true, DedupReason: "content_sha256"}, nil
	} else if !errors.Is(err, db.ErrNotFound) {
		return nil, fmt.Errorf("check content sha256 dedup: %w", err)
	}

	// Parse staged RFC 5322 file directly from disk to keep memory footprint minimal.
	tmpFile, err := os.Open(tmp.TmpPath)
	if err != nil {
		return nil, fmt.Errorf("open staged temp eml: %w", err)
	}
	parsed := mimeparse.Parse(tmpFile)
	_ = tmpFile.Close()

	category := req.Category
	if category == "" {
		if req.IsSent {
			category = storage.CategorySent
		} else {
			category = storage.CategoryNormal
		}
	}
	isSent := req.IsSent || category == storage.CategorySent

	// Level-3 dedup: Message-ID header within account scoped by is_sent (so Sent reflow
	// matches existing Sent records cleanly and self-sent emails do not collide across INBOX & Sent).
	if !req.SkipMessageIDDedup && parsed.MessageID != "" {
		if existing, err := db.FindMessageByMessageIDHeaderScoped(ctx, e.store.DB(), account.ID, parsed.MessageID, isSent); err == nil {
			if req.BackfillIMAPCursorOnDedup && req.IMAPMailbox != "" && req.IMAPUID > 0 && (existing.IMAPUID == 0 || existing.IMAPMailbox == "") {
				if updated, berr := db.BackfillMessageIMAPCursor(ctx, e.store.DB(), existing.ID, req.IMAPMailbox, req.IMAPUIDValidity, req.IMAPUID); berr == nil && updated {
					existing.IMAPMailbox = req.IMAPMailbox
					existing.IMAPUIDValidity = req.IMAPUIDValidity
					existing.IMAPUID = req.IMAPUID
				}
			}
			return &IngestResult{Message: existing, Deduplicated: true, DedupReason: "message_id"}, nil
		} else if !errors.Is(err, db.ErrNotFound) {
			return nil, fmt.Errorf("check message-id dedup: %w", err)
		}
	}

	now := e.now().UTC()
	dateUTC := now
	if parsed.HasDate {
		dateUTC = parsed.DateUTC.UTC()
	} else if !req.FallbackDateUTC.IsZero() {
		dateUTC = req.FallbackDateUTC.UTC()
	}

	// State: FETCHED_TEMP -> ARCHIVED_LOCAL (atomic non-overwriting publish + ancestor dir fsync).
	archiveRelPath, err := e.storage.CommitArchive(tmp.TmpPath, account.Name, category, dateUTC, tmp.SHA256)
	if err != nil {
		return nil, fmt.Errorf("commit immutable archive: %w", err)
	}
	committed = true

	if !CanTransition(state, db.StateArchivedLocal) {
		return nil, fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, state, db.StateArchivedLocal)
	}
	state = db.StateArchivedLocal

	inboxActive := category == storage.CategoryNormal && !isSent
	if req.InboxActive != nil {
		inboxActive = *req.InboxActive
	}

	msgID := "msg_" + uuid.NewString()

	// Evaluate triage rules for normal inbox mail.
	type verifiedCopy struct {
		folderPath        string
		collectionRelPath string
		ruleName          string
	}
	var verifiedCopies []verifiedCopy
	var matchedFolders []string
	autoArchive := false

	if !req.SkipTriage && category == storage.CategoryNormal {
		rules, err := db.ListEnabledTriageRules(ctx, e.store.DB(), account.ID)
		if err != nil {
			return nil, fmt.Errorf("load triage rules: %w", err)
		}
		seenFolders := make(map[string]bool)
		for _, r := range rules {
			if !matchesTriageRule(r, parsed) {
				continue
			}
			if r.ActionAutoArchive {
				autoArchive = true
			}
			if fp := strings.TrimSpace(r.ActionCopyFolderPath); fp != "" {
				cleanFP, err := db.CleanFolderPath(fp)
				if err != nil {
					return nil, fmt.Errorf("triage rule %q invalid folder %q: %w", r.Name, fp, err)
				}
				if !seenFolders[cleanFP] {
					// Mandatory invariant: create & verify per-message isolated collections/ copy BEFORE writing folder_items or auto-archiving.
					linkName := storage.CollectionLinkFilename(account.Name, msgID, archiveRelPath)
					colRel, err := e.storage.EnsureCollectionLink(archiveRelPath, cleanFP, linkName)
					if err != nil {
						return nil, fmt.Errorf("triage rule %q verify collection copy %q: %w", r.Name, cleanFP, err)
					}
					seenFolders[cleanFP] = true
					verifiedCopies = append(verifiedCopies, verifiedCopy{
						folderPath:        cleanFP,
						collectionRelPath: colRel,
						ruleName:          r.Name,
					})
					matchedFolders = append(matchedFolders, cleanFP)
				}
			}
		}

		if account.ArchiveTrigger == db.ArchiveTriggerAuto {
			autoArchive = true
		}
		if autoArchive {
			if !CanTransition(state, db.StateArchiveRequested) {
				return nil, fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, state, db.StateArchiveRequested)
			}
			state = db.StateArchiveRequested
			inboxActive = false
		}
	} else if req.FinalStateOverride != "" {
		state = req.FinalStateOverride
	}

	threadID := e.resolveThreadID(ctx, account.ID, parsed)
	bccJSON := mimeparse.FormatAddressesJSON(parsed.BCC)
	if strings.TrimSpace(req.BCCOverrideJSON) != "" && (bccJSON == "" || bccJSON == "[]") {
		bccJSON = req.BCCOverrideJSON
	}
	msg := &db.Message{
		ID:               msgID,
		AccountID:        account.ID,
		MessageIDHeader:  parsed.MessageID,
		ThreadID:         threadID,
		InReplyTo:        parsed.InReplyTo,
		ReferencesJSON:   mimeparse.FormatStringsJSON(parsed.References),
		DeliveredTo:      parsed.DeliveredTo,
		XOriginalTo:      parsed.XOriginalTo,
		EnvelopeTo:       parsed.EnvelopeTo,
		FromJSON:         mimeparse.FormatAddressesJSON(parsed.From),
		FromText:         parsed.FromText,
		ToJSON:           mimeparse.FormatAddressesJSON(parsed.To),
		ToText:           parsed.ToText,
		CCJSON:           mimeparse.FormatAddressesJSON(parsed.CC),
		BCCJSON:          bccJSON,
		Subject:          parsed.Subject,
		Snippet:          parsed.Snippet,
		TextBody:         parsed.TextBody,
		TextBodyDerived:  parsed.TextBodyDerivedFromHTML,
		HTMLBody:         "", // Migration v11: HTML is rendered on demand from immutable .eml.
		DateUTC:          dateUTC,
		ReceivedAt:       now,
		IsSent:           isSent,
		IsRead:           req.IsRead,
		IsStarred:        req.IsStarred,
		ArchiveRelPath:   archiveRelPath,
		ContentSHA256:    tmp.SHA256,
		RawSize:          tmp.Size,
		ParseWarning:     parsed.ParseWarning,
		State:            state,
		InboxActive:      inboxActive,
		IMAPMailbox:      req.IMAPMailbox,
		IMAPUIDValidity:  req.IMAPUIDValidity,
		IMAPUID:          req.IMAPUID,
		RemoteMsgID:      strings.TrimSpace(req.RemoteMsgID),
		RemoteBindingGen: account.RemoteBindingGen,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if state == db.StateArchiveRequested {
		t := now
		msg.NextRetryAt = &t
	}

	atts := make([]*db.Attachment, 0, len(parsed.Attachments))
	for _, a := range parsed.Attachments {
		atts = append(atts, &db.Attachment{
			PartID:        a.PartID,
			Filename:      a.Filename,
			ContentType:   a.ContentType,
			Size:          a.Size,
			ContentID:     a.ContentID,
			IsInline:      a.IsInline,
			ContentSHA256: a.SHA256,
		})
	}

	// Single SQLite transaction: message + attachments + verified folder_items + mail.received Outbox.
	err = e.store.WithTx(ctx, func(tx *sql.Tx) error {
		if err := db.InsertMessage(ctx, tx, msg); err != nil {
			return err
		}
		if len(atts) > 0 {
			if err := db.InsertAttachments(ctx, tx, msg.ID, atts); err != nil {
				return err
			}
		}
		for _, vc := range verifiedCopies {
			folder, err := db.EnsureFolder(ctx, tx, vc.folderPath, db.FolderKindCollection)
			if err != nil {
				return err
			}
			item := &db.FolderItem{
				FolderID:          folder.ID,
				MessageID:         msg.ID,
				CollectionRelPath: vc.collectionRelPath,
				CopiedAt:          now,
				Note:              "triage:" + vc.ruleName,
			}
			if err := db.UpsertFolderItem(ctx, tx, item); err != nil {
				return err
			}
		}
		if !req.SkipWebhook {
			evType := strings.TrimSpace(req.WebhookEvent)
			if evType == "" {
				evType = EventMailReceived
			}
			if err := e.enqueueWebhookEventsTx(ctx, tx, evType, account, msg, matchedFolders, now); err != nil {
				return err
			}
			if len(matchedFolders) > 0 {
				if err := e.enqueueWebhookEventsTx(ctx, tx, EventMailCollected, account, msg, matchedFolders, now); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("persist ingested message: %w", err)
	}
	if !req.SkipWebhook && e.webhookTrigger != nil {
		e.webhookTrigger()
	}

	return &IngestResult{
		Message:        msg,
		MatchedFolders: matchedFolders,
		AutoArchived:   autoArchive,
	}, nil
}

// CopyToFolder creates and verifies a per-message isolated hard link (or verified copy)
// in collections/<folderPath>/<account>_<msgID>_<basename> and persists folder_items
// without modifying archive/ or archive state.
func (e *Engine) CopyToFolder(ctx context.Context, messageID, folderPath, note string) (*db.FolderItem, error) {
	cleanFP, err := db.CleanFolderPath(folderPath)
	if err != nil {
		return nil, err
	}
	msg, err := db.GetMessageByID(ctx, e.store.DB(), messageID)
	if err != nil {
		return nil, err
	}
	account, err := db.GetAccountByID(ctx, e.store.DB(), msg.AccountID)
	if err != nil {
		return nil, err
	}

	// Verify archive exists and create + verify isolated collection copy BEFORE DB write.
	if err := e.storage.VerifyArchive(msg.ArchiveRelPath, msg.ContentSHA256, msg.RawSize); err != nil {
		return nil, fmt.Errorf("verify archive before copy: %w", err)
	}
	linkName := storage.CollectionLinkFilename(account.Name, msg.ID, msg.ArchiveRelPath)
	colRel, err := e.storage.EnsureCollectionLink(msg.ArchiveRelPath, cleanFP, linkName)
	if err != nil {
		return nil, fmt.Errorf("ensure collection link: %w", err)
	}

	now := e.now().UTC()
	var item *db.FolderItem
	err = e.store.WithTx(ctx, func(tx *sql.Tx) error {
		folder, err := db.EnsureFolder(ctx, tx, cleanFP, db.FolderKindCollection)
		if err != nil {
			return err
		}
		item = &db.FolderItem{
			FolderID:          folder.ID,
			MessageID:         msg.ID,
			CollectionRelPath: colRel,
			CopiedAt:          now,
			Note:              note,
		}
		if err := db.UpsertFolderItem(ctx, tx, item); err != nil {
			return err
		}
		folders, err := db.ListFoldersForMessage(ctx, tx, msg.ID)
		if err != nil {
			return err
		}
		folderPaths := make([]string, 0, len(folders))
		for _, fl := range folders {
			folderPaths = append(folderPaths, fl.Path)
		}
		return e.enqueueWebhookEventsTx(ctx, tx, EventMailCollected, account, msg, folderPaths, now)
	})
	if err != nil {
		return nil, err
	}
	if e.webhookTrigger != nil {
		e.webhookTrigger()
	}
	return item, nil
}

// ReplayCopyToFolder idempotently links an existing archived message into folderPath for historical
// triage rule replay, creating the physical collections/ hard link and optionally enqueuing replay=true
// mail.collected webhooks with deterministic idempotent event_ids.
func (e *Engine) ReplayCopyToFolder(ctx context.Context, messageID, folderPath, note string, emitWebhooks bool) (bool, int, error) {
	cleanFP, err := db.CleanFolderPath(folderPath)
	if err != nil {
		return false, 0, err
	}
	msg, err := db.GetMessageByID(ctx, e.store.DB(), messageID)
	if err != nil {
		return false, 0, err
	}
	account, err := db.GetAccountByID(ctx, e.store.DB(), msg.AccountID)
	if err != nil {
		return false, 0, err
	}

	alreadyInFolder := false
	if existingFolder, ferr := db.GetFolderByPath(ctx, e.store.DB(), cleanFP); ferr == nil {
		if _, ierr := db.GetFolderItem(ctx, e.store.DB(), existingFolder.ID, msg.ID); ierr == nil {
			alreadyInFolder = true
		}
	}

	var colRel string
	if !alreadyInFolder {
		if err := e.storage.VerifyArchive(msg.ArchiveRelPath, msg.ContentSHA256, msg.RawSize); err != nil {
			return false, 0, fmt.Errorf("verify archive before replay copy: %w", err)
		}
		linkName := storage.CollectionLinkFilename(account.Name, msg.ID, msg.ArchiveRelPath)
		colRel, err = e.storage.EnsureCollectionLink(msg.ArchiveRelPath, cleanFP, linkName)
		if err != nil {
			return false, 0, fmt.Errorf("ensure collection link: %w", err)
		}
	}

	now := e.now().UTC()
	enqueuedCount := 0
	err = e.store.WithTx(ctx, func(tx *sql.Tx) error {
		if !alreadyInFolder {
			folder, err := db.EnsureFolder(ctx, tx, cleanFP, db.FolderKindCollection)
			if err != nil {
				return err
			}
			item := &db.FolderItem{
				FolderID:          folder.ID,
				MessageID:         msg.ID,
				CollectionRelPath: colRel,
				CopiedAt:          now,
				Note:              note,
			}
			if err := db.UpsertFolderItem(ctx, tx, item); err != nil {
				return err
			}
		}
		if !emitWebhooks {
			return nil
		}
		folders, err := db.ListFoldersForMessage(ctx, tx, msg.ID)
		if err != nil {
			return err
		}
		folderPaths := make([]string, 0, len(folders))
		for _, fl := range folders {
			folderPaths = append(folderPaths, fl.Path)
		}
		atts, err := db.ListAttachmentsByMessage(ctx, tx, msg.ID)
		if err != nil {
			return err
		}
		subs, err := db.ListEnabledWebhookSubscriptions(ctx, tx)
		if err != nil {
			return err
		}
		for _, sub := range subs {
			ok, err := e.EnqueueReplayWebhookEventTx(ctx, tx, sub, EventMailCollected, account, msg, folderPaths, atts, now)
			if err != nil {
				return err
			}
			if ok {
				enqueuedCount++
			}
		}
		return nil
	})
	if err != nil {
		return false, 0, err
	}
	if enqueuedCount > 0 && e.webhookTrigger != nil {
		e.webhookTrigger()
	}
	return !alreadyInFolder, enqueuedCount, nil
}

// RemoveFromFolder removes the folder_items record and deletes ONLY the collections/ link.
// The immutable archive/ original is never touched.
func (e *Engine) RemoveFromFolder(ctx context.Context, messageID, folderPath string) error {
	cleanFP, err := db.CleanFolderPath(folderPath)
	if err != nil {
		return err
	}
	folder, err := db.GetFolderByPath(ctx, e.store.DB(), cleanFP)
	if err != nil {
		return err
	}
	item, err := db.GetFolderItem(ctx, e.store.DB(), folder.ID, messageID)
	if err != nil {
		return err
	}

	err = e.store.WithTx(ctx, func(tx *sql.Tx) error {
		return db.DeleteFolderItem(ctx, tx, folder.ID, messageID)
	})
	if err != nil {
		return err
	}

	if item.CollectionRelPath != "" {
		if err := e.storage.RemoveCollectionLink(item.CollectionRelPath); err != nil {
			return fmt.Errorf("remove collection link: %w", err)
		}
	}
	return nil
}

// ArchiveRequest requests archiving a locally-stored message (and optionally copying it to a folder first).
type ArchiveRequest struct {
	MessageID    string
	CopyToFolder string
	Note         string
}

// RequestArchive conditionally advances an ARCHIVED_LOCAL or REMOTE_REMOVE_FAILED message to ARCHIVE_REQUESTED.
// State checks and transitions execute atomically inside a transaction with WHERE state IN (...),
// so stale requests can never regress REMOTE_REMOVING or REMOTE_REMOVED back into the queue.
// When CopyToFolder is non-empty, the physical isolated collections/ copy MUST be created and verified
// BEFORE the state transitions to ARCHIVE_REQUESTED.
func (e *Engine) RequestArchive(ctx context.Context, req ArchiveRequest) (*db.Message, error) {
	msg, err := db.GetMessageByID(ctx, e.store.DB(), req.MessageID)
	if err != nil {
		return nil, err
	}
	account, err := db.GetAccountByID(ctx, e.store.DB(), msg.AccountID)
	if err != nil {
		return nil, err
	}

	var cleanFP string
	var colRel string
	if strings.TrimSpace(req.CopyToFolder) != "" {
		cleanFP, err = db.CleanFolderPath(req.CopyToFolder)
		if err != nil {
			return nil, err
		}
		if err := e.storage.VerifyArchive(msg.ArchiveRelPath, msg.ContentSHA256, msg.RawSize); err != nil {
			return nil, fmt.Errorf("verify archive before copy-and-archive: %w", err)
		}
		linkName := storage.CollectionLinkFilename(account.Name, msg.ID, msg.ArchiveRelPath)
		colRel, err = e.storage.EnsureCollectionLink(msg.ArchiveRelPath, cleanFP, linkName)
		if err != nil {
			return nil, fmt.Errorf("verify collection copy before archive: %w", err)
		}
	}

	now := e.now().UTC()
	err = e.store.WithTx(ctx, func(tx *sql.Tx) error {
		curMsg, err := db.GetMessageByID(ctx, tx, req.MessageID)
		if err != nil {
			return err
		}

		alreadyQueuedOrDone := curMsg.State == db.StateArchiveRequested ||
			curMsg.State == db.StateRemoteRemoving ||
			curMsg.State == db.StateRemoteRemoved

		if !alreadyQueuedOrDone && !CanTransition(curMsg.State, db.StateArchiveRequested) {
			return fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, curMsg.State, db.StateArchiveRequested)
		}

		if cleanFP != "" {
			folder, err := db.EnsureFolder(ctx, tx, cleanFP, db.FolderKindCollection)
			if err != nil {
				return err
			}
			item := &db.FolderItem{
				FolderID:          folder.ID,
				MessageID:         curMsg.ID,
				CollectionRelPath: colRel,
				CopiedAt:          now,
				Note:              req.Note,
			}
			if err := db.UpsertFolderItem(ctx, tx, item); err != nil {
				return err
			}
			folders, err := db.ListFoldersForMessage(ctx, tx, curMsg.ID)
			if err != nil {
				return err
			}
			folderPaths := make([]string, 0, len(folders))
			for _, fl := range folders {
				folderPaths = append(folderPaths, fl.Path)
			}
			if err := e.enqueueWebhookEventsTx(ctx, tx, EventMailCollected, account, curMsg, folderPaths, now); err != nil {
				return err
			}
		}

		if !alreadyQueuedOrDone {
			res, err := tx.ExecContext(ctx, `
UPDATE messages
SET state = ?, inbox_active = 0, remote_remove_error = '',
    remote_remove_claim_token = '', remote_remove_claimed_until = NULL,
    next_retry_at = ?, updated_at = ?
WHERE id = ? AND state IN (?, ?)`,
				db.StateArchiveRequested, db.FormatTime(now), db.FormatTime(now),
				curMsg.ID, db.StateArchivedLocal, db.StateRemoteRemoveFailed,
			)
			if err != nil {
				return fmt.Errorf("request archive state update: %w", err)
			}
			if n, _ := res.RowsAffected(); n == 0 {
				// State transitioned concurrently; re-read to ensure it is already queued/removing/removed.
				latest, lerr := db.GetMessageByID(ctx, tx, curMsg.ID)
				if lerr != nil {
					return lerr
				}
				if latest.State != db.StateArchiveRequested &&
					latest.State != db.StateRemoteRemoving &&
					latest.State != db.StateRemoteRemoved {
					return fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, latest.State, db.StateArchiveRequested)
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if cleanFP != "" && e.webhookTrigger != nil {
		e.webhookTrigger()
	}
	return db.GetMessageByID(ctx, e.store.DB(), msg.ID)
}

// RemoteRemovalReport summarizes one batch execution of ProcessPendingRemoteRemovals.
type RemoteRemovalReport struct {
	Claimed        int
	LeaseReclaimed int
	Succeeded      int
	Failed         int
	VerifyBlocked  int
	StaleSkipped   int
}

type claimedRemoval struct {
	msg        *db.Message
	claimToken string
}

// ProcessPendingRemoteRemovals claims eligible ARCHIVE_REQUESTED, due REMOTE_REMOVE_FAILED,
// and expired-lease REMOTE_REMOVING messages under a fresh claim token + lease expiry.
// Every claimed (or lease-reclaimed) message MUST pass VerifyArchive BEFORE invoking RemoteCleaner.
// Final settlement (REMOTE_REMOVED / REMOTE_REMOVE_FAILED) uses conditional CAS matching both
// state='REMOTE_REMOVING' and the worker's claim token so stale workers never clobber newer states.
func (e *Engine) ProcessPendingRemoteRemovals(ctx context.Context, limit int) (*RemoteRemovalReport, error) {
	if e.cleaner == nil {
		return nil, ErrNoRemoteCleaner
	}
	if limit <= 0 {
		limit = 50
	}

	now := e.now().UTC()
	nowStr := db.FormatTime(now)
	claimedUntil := now.Add(e.claimLease)
	claimedUntilStr := db.FormatTime(claimedUntil)

	var claimed []claimedRemoval
	report := &RemoteRemovalReport{}

	// Step 1: Atomically claim due pending tasks and expired REMOTE_REMOVING leases via CAS.
	err := e.store.WithTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
SELECT id, state
FROM messages
WHERE state = ?
   OR (state = ? AND (next_retry_at IS NULL OR next_retry_at <= ?))
   OR (state = ? AND (remote_remove_claimed_until IS NULL OR remote_remove_claimed_until <= ?))
ORDER BY updated_at ASC, id ASC
LIMIT ?`,
			db.StateArchiveRequested,
			db.StateRemoteRemoveFailed, nowStr,
			db.StateRemoteRemoving, nowStr,
			limit,
		)
		if err != nil {
			return fmt.Errorf("select pending remote removals: %w", err)
		}
		type cand struct {
			id        string
			prevState string
		}
		var cands []cand
		for rows.Next() {
			var c cand
			if err := rows.Scan(&c.id, &c.prevState); err != nil {
				_ = rows.Close()
				return err
			}
			cands = append(cands, c)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		for _, c := range cands {
			token := "clm_" + uuid.NewString()
			res, err := tx.ExecContext(ctx, `
UPDATE messages
SET state = ?, remote_remove_claim_token = ?, remote_remove_claimed_until = ?, updated_at = ?
WHERE id = ?
  AND (
    state = ?
    OR (state = ? AND (next_retry_at IS NULL OR next_retry_at <= ?))
    OR (state = ? AND (remote_remove_claimed_until IS NULL OR remote_remove_claimed_until <= ?))
  )`,
				db.StateRemoteRemoving, token, claimedUntilStr, nowStr,
				c.id,
				db.StateArchiveRequested,
				db.StateRemoteRemoveFailed, nowStr,
				db.StateRemoteRemoving, nowStr,
			)
			if err != nil {
				return fmt.Errorf("claim REMOTE_REMOVING for %q: %w", c.id, err)
			}
			if n, _ := res.RowsAffected(); n != 1 {
				continue
			}
			msg, err := db.GetMessageByID(ctx, tx, c.id)
			if err != nil {
				return err
			}
			if c.prevState == db.StateRemoteRemoving {
				report.LeaseReclaimed++
			}
			claimed = append(claimed, claimedRemoval{msg: msg, claimToken: token})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	report.Claimed = len(claimed)

	// Step 2: Process each claimed message with strict Verify-Before-Expunge and lease-guarded settlement.
	for _, item := range claimed {
		msg := item.msg
		claimToken := item.claimToken

		account, err := db.GetAccountByID(ctx, e.store.DB(), msg.AccountID)
		if err != nil {
			updated, markErr := e.markRemoteRemoveFailed(ctx, msg, claimToken, fmt.Errorf("load account: %w", err))
			if markErr != nil {
				return report, markErr
			}
			if !updated {
				report.StaleSkipped++
			} else {
				report.Failed++
			}
			continue
		}

		// HARD SAFETY GATE (P0-4): abort if account was disabled or rebound to a different binding generation.
		if strings.EqualFold(account.SyncStatus, "disabled") {
			updated, markErr := e.markRemoteRemoveFailed(ctx, msg, claimToken, errors.New("account is disabled; skipping remote inbox removal"))
			if markErr != nil {
				return report, markErr
			}
			if !updated {
				report.StaleSkipped++
			} else {
				report.VerifyBlocked++
				report.Failed++
			}
			continue
		}
		if msg.RemoteBindingGen > 0 && account.RemoteBindingGen > 0 && msg.RemoteBindingGen != account.RemoteBindingGen {
			updated, markErr := e.markRemoteRemoveFailed(ctx, msg, claimToken,
				fmt.Errorf("remote binding generation mismatch (message gen=%d, account gen=%d); refusing remote removal",
					msg.RemoteBindingGen, account.RemoteBindingGen))
			if markErr != nil {
				return report, markErr
			}
			if !updated {
				report.StaleSkipped++
			} else {
				report.VerifyBlocked++
				report.Failed++
			}
			continue
		}

		// HARD SAFETY GATE: mandatory second integrity verification of local .eml BEFORE touching remote!
		if err := e.storage.VerifyArchive(msg.ArchiveRelPath, msg.ContentSHA256, msg.RawSize); err != nil {
			updated, markErr := e.markRemoteRemoveFailed(ctx, msg, claimToken, fmt.Errorf("local archive integrity check failed: %w", err))
			if markErr != nil {
				return report, markErr
			}
			if !updated {
				report.StaleSkipped++
			} else {
				report.VerifyBlocked++
				report.Failed++
			}
			continue
		}

		// Local archive is verified byte-for-byte intact; execute provider-specific remote removal.
		if err := e.cleaner.RemoveFromInbox(ctx, account, msg); err != nil {
			updated, markErr := e.markRemoteRemoveFailed(ctx, msg, claimToken, fmt.Errorf("remote inbox removal failed: %w", err))
			if markErr != nil {
				return report, markErr
			}
			if !updated {
				report.StaleSkipped++
			} else {
				report.Failed++
			}
			continue
		}

		// Finalize REMOTE_REMOVED with strict CAS on state + claim_token, and enqueue mail.archived Outbox atomically.
		doneAt := e.now().UTC()
		settled := false
		err = e.store.WithTx(ctx, func(tx *sql.Tx) error {
			res, err := tx.ExecContext(ctx, `
UPDATE messages
SET state = ?, inbox_active = 0, remote_removed_at = ?, remote_remove_error = '',
    remote_remove_claim_token = '', remote_remove_claimed_until = NULL,
    next_retry_at = NULL, updated_at = ?
WHERE id = ? AND state = ? AND remote_remove_claim_token = ?`,
				db.StateRemoteRemoved, db.FormatTime(doneAt), db.FormatTime(doneAt),
				msg.ID, db.StateRemoteRemoving, claimToken,
			)
			if err != nil {
				return fmt.Errorf("mark REMOTE_REMOVED for %q: %w", msg.ID, err)
			}
			if n, _ := res.RowsAffected(); n != 1 {
				// Claim lease was superseded by another worker; do not overwrite or emit duplicate event.
				return nil
			}
			settled = true
			msg.State = db.StateRemoteRemoved
			msg.InboxActive = false
			msg.RemoteRemovedAt = &doneAt
			msg.RemoteRemoveError = ""
			msg.RemoteRemoveClaimToken = ""
			msg.RemoteRemoveClaimedUntil = nil
			msg.NextRetryAt = nil

			folders, err := db.ListFoldersForMessage(ctx, tx, msg.ID)
			if err != nil {
				return err
			}
			folderPaths := make([]string, 0, len(folders))
			for _, fl := range folders {
				folderPaths = append(folderPaths, fl.Path)
			}
			return e.enqueueWebhookEventsTx(ctx, tx, EventMailArchived, account, msg, folderPaths, doneAt)
		})
		if err != nil {
			return report, err
		}
		if !settled {
			report.StaleSkipped++
			continue
		}
		if e.webhookTrigger != nil {
			e.webhookTrigger()
		}
		report.Succeeded++
	}

	return report, nil
}

func (e *Engine) markRemoteRemoveFailed(ctx context.Context, msg *db.Message, claimToken string, cause error) (bool, error) {
	now := e.now().UTC()
	attempts := msg.RemoteRemoveAttempts + 1
	delay := e.backoffForAttempt(attempts)
	nextRetry := now.Add(delay)

	var updated bool
	err := e.store.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
UPDATE messages
SET state = ?, remote_remove_error = ?, remote_remove_attempts = remote_remove_attempts + 1,
    remote_remove_claim_token = '', remote_remove_claimed_until = NULL,
    next_retry_at = ?, updated_at = ?
WHERE id = ? AND state = ? AND remote_remove_claim_token = ?`,
			db.StateRemoteRemoveFailed, cause.Error(), db.FormatTime(nextRetry), db.FormatTime(now),
			msg.ID, db.StateRemoteRemoving, claimToken,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		updated = n == 1
		return nil
	})
	return updated, err
}

func (e *Engine) backoffForAttempt(attempt int) time.Duration {
	if attempt <= 0 {
		attempt = 1
	}
	idx := attempt - 1
	if idx >= len(e.retryBackoffs) {
		idx = len(e.retryBackoffs) - 1
	}
	return e.retryBackoffs[idx]
}

func matchesTriageRuleFields(
	r *db.TriageRule,
	fromText string,
	from []mimeparse.Address,
	toText, deliveredTo, xOriginalTo, envelopeTo string,
	to, cc []mimeparse.Address,
	subject string,
) bool {
	if r == nil {
		return false
	}
	mf := strings.TrimSpace(r.MatchFrom)
	mt := strings.TrimSpace(r.MatchTo)
	ms := strings.TrimSpace(r.MatchSubject)
	if mf == "" && mt == "" && ms == "" {
		return false
	}
	if mf != "" {
		haystack := strings.ToLower(fromText)
		for _, a := range from {
			haystack += " " + strings.ToLower(a.Address) + " " + strings.ToLower(a.Name)
		}
		if !strings.Contains(haystack, strings.ToLower(mf)) {
			return false
		}
	}
	if mt != "" {
		haystack := strings.ToLower(toText + " " + deliveredTo + " " + xOriginalTo + " " + envelopeTo)
		for _, a := range to {
			haystack += " " + strings.ToLower(a.Address) + " " + strings.ToLower(a.Name)
		}
		for _, a := range cc {
			haystack += " " + strings.ToLower(a.Address)
		}
		if !strings.Contains(haystack, strings.ToLower(mt)) {
			return false
		}
	}
	if ms != "" {
		if !strings.Contains(strings.ToLower(subject), strings.ToLower(ms)) {
			return false
		}
	}
	return true
}

func matchesTriageRule(r *db.TriageRule, p *mimeparse.ParsedMessage) bool {
	if p == nil {
		return false
	}
	return matchesTriageRuleFields(
		r,
		p.FromText, p.From,
		p.ToText, p.DeliveredTo, p.XOriginalTo, p.EnvelopeTo,
		p.To, p.CC,
		p.Subject,
	)
}

func parseStoredAddresses(rawJSON string) []mimeparse.Address {
	rawJSON = strings.TrimSpace(rawJSON)
	if rawJSON == "" || rawJSON == "[]" {
		return nil
	}
	var addrs []mimeparse.Address
	if err := json.Unmarshal([]byte(rawJSON), &addrs); err != nil {
		return nil
	}
	return addrs
}

// MatchesTriageRuleMessage evaluates a triage rule against a persisted db.Message by unmarshaling
// structured address lists and delegating directly to the canonical live-ingest rule matcher.
func MatchesTriageRuleMessage(r *db.TriageRule, m *db.Message) bool {
	if r == nil || m == nil {
		return false
	}
	if strings.TrimSpace(r.AccountID) != "" && r.AccountID != m.AccountID {
		return false
	}
	return matchesTriageRuleFields(
		r,
		m.FromText, parseStoredAddresses(m.FromJSON),
		m.ToText, m.DeliveredTo, m.XOriginalTo, m.EnvelopeTo,
		parseStoredAddresses(m.ToJSON), parseStoredAddresses(m.CCJSON),
		m.Subject,
	)
}

func (e *Engine) resolveThreadID(ctx context.Context, accountID string, p *mimeparse.ParsedMessage) string {
	candidates := make([]string, 0, len(p.References)+1)
	if p.InReplyTo != "" {
		candidates = append(candidates, p.InReplyTo)
	}
	for i := len(p.References) - 1; i >= 0; i-- {
		candidates = append(candidates, p.References[i])
	}
	for _, ref := range candidates {
		if existing, err := db.FindMessageByMessageIDHeader(ctx, e.store.DB(), accountID, ref); err == nil && existing.ThreadID != "" {
			return existing.ThreadID
		}
	}
	return "thr_" + uuid.NewString()
}
