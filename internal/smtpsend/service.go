package smtpsend

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/mimeparse"
	"github.com/nil-err/letterroost/internal/storage"
)

// SentAppender optionally appends a sent RFC 5322 message to remote IMAP Sent for servers
// that do not automatically save SMTP submissions (best-effort async only).
type SentAppender interface {
	AppendSent(ctx context.Context, account *db.Account, raw []byte, date time.Time) error
}

// ForwardAttachmentRef identifies an attachment on an existing archived message to include when forwarding.
type ForwardAttachmentRef struct {
	MessageID    string
	AttachmentID string
}

// ImmutableAttachment is a pre-read, content-locked attachment payload carried inside ImmutableSendSnapshot.
// SendImmutableSnapshot NEVER re-queries draft_attachments, disk paths, or archived messages after snapshot creation.
type ImmutableAttachment struct {
	Filename      string
	ContentType   string
	Data          []byte
	ContentSHA256 string
	SourcePath    string
}

// ImmutableSendSnapshot freezes every security-relevant send attribute inside an atomic approval boundary
// so concurrent draft edits or account switches can never alter what reaches SMTP.
type ImmutableSendSnapshot struct {
	DraftID          string
	Account          db.Account
	Identities       []*db.AccountIdentity
	FromAddress      string
	FromName         string
	ReplyTo          string
	To               []mimeparse.Address
	Cc               []mimeparse.Address
	Bcc              []mimeparse.Address
	Subject          string
	TextBody         string
	HTMLBody         string
	ReplyToMessageID string
	InReplyTo        string
	References       []string
	Attachments      []ImmutableAttachment
	IdempotencyKey   string
}

// SendRequest represents a direct outbound send request (used by POST /api/send and shared with SendDraft).
type SendRequest struct {
	AccountID          string
	FromAddress        string
	FromName           string
	ReplyTo            string
	To                 []mimeparse.Address
	Cc                 []mimeparse.Address
	Bcc                []mimeparse.Address
	Subject            string
	TextBody           string
	HTMLBody           string
	InReplyTo          string
	References         []string
	ForwardAttachments []ForwardAttachmentRef
	ExtraAttachments   []AttachmentPayload
	IdempotencyKey     string
}

// SendResult describes a completed (or idempotently deduplicated) outbound send.
type SendResult struct {
	Message         *db.Message
	Deduplicated    bool
	FromAddress     string
	MessageIDHeader string
}

// ServiceOption customizes smtpsend.Service.
type ServiceOption func(*Service)

// WithClock overrides the clock used for message Date headers and timestamps.
func WithClock(fn func() time.Time) ServiceOption {
	return func(s *Service) {
		if fn != nil {
			s.now = fn
		}
	}
}

// WithLogger sets the structured logger for Service.
func WithLogger(l *slog.Logger) ServiceOption {
	return func(s *Service) {
		if l != nil {
			s.logger = l
		}
	}
}

// WithSentAppender configures an optional async IMAP Sent appender for accounts with AppendSentIMAP=true.
func WithSentAppender(a SentAppender) ServiceOption {
	return func(s *Service) {
		s.sentAppender = a
	}
}

// WithSentIngestFunc overrides the local Sent archival hook (primarily for deterministic failure/recovery tests).
func WithSentIngestFunc(fn func(ctx context.Context, req archive.IngestRequest) (*archive.IngestResult, error)) ServiceOption {
	return func(s *Service) {
		s.ingestSentFn = fn
	}
}

// Service orchestrates identity resolution, RFC 5322 composition, SMTP delivery,
// atomic Sent archival + mail.sent Outbox emission, idempotency protection, and draft cleanup.
type Service struct {
	store        *db.Store
	storage      *storage.Manager
	archive      *archive.Engine
	dialer       SMTPDialer
	resolver     *CredentialResolver
	sentAppender SentAppender
	logger       *slog.Logger
	now          func() time.Time
	appendWG     sync.WaitGroup
	recoveryMu   sync.Mutex
	ingestSentFn func(ctx context.Context, req archive.IngestRequest) (*archive.IngestResult, error)
}

// NewService creates an outbound SMTP send Service.
func NewService(
	store *db.Store,
	storageMgr *storage.Manager,
	archiveEngine *archive.Engine,
	dialer SMTPDialer,
	resolver *CredentialResolver,
	opts ...ServiceOption,
) *Service {
	s := &Service{
		store:    store,
		storage:  storageMgr,
		archive:  archiveEngine,
		dialer:   dialer,
		resolver: resolver,
		logger:   slog.Default(),
		now:      func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// WaitBackground waits for any in-flight optional async IMAP Sent APPEND goroutines to complete.
func (s *Service) WaitBackground() {
	s.appendWG.Wait()
}

// SendDraft validates, sends, and archives an existing draft, then atomically removes the draft
// and cleans up its temporary attachment files on disk. Supports idempotencyKey to prevent double sends.
func (s *Service) SendDraft(ctx context.Context, draftID, idempotencyKey string) (*SendResult, error) {
	return s.SendReviewedDraft(ctx, draftID, idempotencyKey, "")
}

var ErrDraftContentChanged = errors.New("draft changed; reopen and review it before sending")

// SendReviewedDraft binds a new delivery to the draft and attachment metadata
// the editor reviewed. A retry of an existing delivery only recovers its status.
func (s *Service) SendReviewedDraft(ctx context.Context, draftID, idempotencyKey, expectedDigest string) (*SendResult, error) {
	idempotencyKey = strings.TrimSpace(idempotencyKey)

	// Fast-path: inspect existing idempotency state (even after draft deletion!) BEFORE loading draft or dialing SMTP.
	if idempotencyKey != "" {
		if existing, err := db.GetSendIdempotency(ctx, s.store.DB(), idempotencyKey); err == nil {
			if existing.DraftID != draftID {
				return nil, fmt.Errorf("%w: idempotency_key already bound to another request", ErrSendInProgress)
			}
			if res, handled, herr := s.handleExistingIdempotency(ctx, existing); handled {
				return res, herr
			}
		} else if !errors.Is(err, db.ErrNotFound) {
			return nil, fmt.Errorf("check send idempotency: %w", err)
		}
	}

	if existing, err := db.GetActiveDraftSend(ctx, s.store.DB(), draftID); err == nil {
		if res, handled, herr := s.handleExistingIdempotency(ctx, existing); handled {
			return res, herr
		}
	} else if !errors.Is(err, db.ErrNotFound) {
		return nil, fmt.Errorf("check draft delivery status: %w", err)
	}

	var draft *db.Draft
	var draftAtts []*db.DraftAttachment
	if err := s.store.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		draft, err = db.GetDraftByID(ctx, tx, draftID)
		if err != nil {
			return err
		}
		draftAtts, err = db.ListDraftAttachments(ctx, tx, draft.ID)
		if err != nil {
			return fmt.Errorf("load draft attachments: %w", err)
		}
		if expectedDigest != "" && db.ComputeDraftContentDigest(draft, draftAtts) != expectedDigest {
			return ErrDraftContentChanged
		}
		return nil
	}); err != nil {
		return nil, err
	}

	req := SendRequest{
		AccountID:      draft.AccountID,
		FromAddress:    draft.FromAddress,
		FromName:       draft.FromName,
		ReplyTo:        draft.ReplyTo,
		To:             parseJSONAddresses(draft.ToJSON),
		Cc:             parseJSONAddresses(draft.CCJSON),
		Bcc:            parseJSONAddresses(draft.BCCJSON),
		Subject:        draft.Subject,
		TextBody:       draft.TextBody,
		HTMLBody:       draft.HTMLBody,
		InReplyTo:      draft.InReplyTo,
		References:     parseJSONStringSlice(draft.ReferencesJSON),
		IdempotencyKey: idempotencyKey,
	}

	// Build attachment payloads from uploaded draft files and forwarded original message attachments.
	for _, da := range draftAtts {
		if strings.TrimSpace(da.StorageRelPath) != "" {
			relPath := da.StorageRelPath
			req.ExtraAttachments = append(req.ExtraAttachments, AttachmentPayload{
				Filename:    da.Filename,
				ContentType: da.ContentType,
				Open: func() (io.ReadCloser, error) {
					return s.storage.OpenDraftAttachment(relPath)
				},
			})
		} else if strings.TrimSpace(da.SourceMessageID) != "" && strings.TrimSpace(da.SourceAttachmentID) != "" {
			req.ForwardAttachments = append(req.ForwardAttachments, ForwardAttachmentRef{
				MessageID:    da.SourceMessageID,
				AttachmentID: da.SourceAttachmentID,
			})
		}
	}

	return s.executeSend(ctx, req, draft.ID)
}

// SendDirect validates, sends, and archives an outbound email directly without a persisted draft.
func (s *Service) SendDirect(ctx context.Context, req SendRequest) (*SendResult, error) {
	return s.executeSend(ctx, req, "")
}

// RecoverSendByIdempotency inspects an existing send_idempotency record for (idempotencyKey, expectedAccountID, expectedDraftID)
// and executes local Sent archival recovery or status reporting without EVER dialing SMTP.
// Returns (nil, false, nil) if no record exists or the prior attempt definitively failed before SMTP DATA.
func (s *Service) RecoverSendByIdempotency(ctx context.Context, idempotencyKey, expectedAccountID, expectedDraftID string) (*SendResult, bool, error) {
	idemKey := strings.TrimSpace(idempotencyKey)
	if idemKey == "" {
		return nil, false, nil
	}
	existing, err := db.GetSendIdempotency(ctx, s.store.DB(), idemKey)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil, false, nil
		}
		return nil, true, fmt.Errorf("check send idempotency: %w", err)
	}
	if (expectedAccountID != "" && existing.AccountID != expectedAccountID) || existing.DraftID != expectedDraftID {
		return nil, true, fmt.Errorf("%w: idempotency_key belongs to another request", ErrSendInProgress)
	}
	return s.handleExistingIdempotency(ctx, existing)
}

// SendImmutableSnapshot delivers a pre-validated, content-frozen snapshot without re-reading
// drafts, accounts, identities, draft_attachments, or archived source messages from DB or disk.
func (s *Service) SendImmutableSnapshot(ctx context.Context, snap ImmutableSendSnapshot) (*SendResult, error) {
	if s.dialer == nil || s.resolver == nil {
		return nil, errors.New("smtp dialer and credential resolver are required")
	}
	if strings.TrimSpace(snap.Account.ID) == "" {
		return nil, errors.New("snapshot account is required")
	}

	account := snap.Account
	idemKey := strings.TrimSpace(snap.IdempotencyKey)
	if idemKey != "" {
		if res, handled, herr := s.RecoverSendByIdempotency(ctx, idemKey, account.ID, snap.DraftID); handled {
			return res, herr
		}
	}

	if strings.EqualFold(strings.TrimSpace(account.SyncStatus), "disabled") {
		return nil, ErrAccountDisabled
	}

	identities := make([]*db.AccountIdentity, 0, len(snap.Identities))
	for _, idn := range snap.Identities {
		if idn == nil {
			continue
		}
		cp := *idn
		identities = append(identities, &cp)
	}

	resolvedFrom, err := ResolveFrom(&account, identities, snap.FromAddress, snap.FromName, snap.ReplyTo)
	if err != nil {
		return nil, err
	}

	allAttachments := make([]AttachmentPayload, 0, len(snap.Attachments))
	for _, att := range snap.Attachments {
		dataCopy := append([]byte(nil), att.Data...)
		if wantHash := strings.TrimSpace(att.ContentSHA256); wantHash != "" {
			sum := sha256.Sum256(dataCopy)
			gotHash := hex.EncodeToString(sum[:])
			if subtle.ConstantTimeCompare([]byte(gotHash), []byte(strings.ToLower(wantHash))) != 1 {
				return nil, fmt.Errorf("immutable attachment %q failed sha256 integrity verification", att.Filename)
			}
		}
		allAttachments = append(allAttachments, AttachmentPayload{
			Filename:    att.Filename,
			ContentType: att.ContentType,
			Data:        dataCopy,
		})
	}

	return s.executePreparedSend(ctx, preparedSend{
		account:        &account,
		resolvedFrom:   resolvedFrom,
		to:             append([]mimeparse.Address(nil), snap.To...),
		cc:             append([]mimeparse.Address(nil), snap.Cc...),
		bcc:            append([]mimeparse.Address(nil), snap.Bcc...),
		subject:        snap.Subject,
		textBody:       snap.TextBody,
		htmlBody:       snap.HTMLBody,
		inReplyTo:      snap.InReplyTo,
		references:     append([]string(nil), snap.References...),
		attachments:    allAttachments,
		draftID:        snap.DraftID,
		idempotencyKey: idemKey,
	})
}

type preparedSend struct {
	account        *db.Account
	resolvedFrom   *ResolvedIdentity
	to             []mimeparse.Address
	cc             []mimeparse.Address
	bcc            []mimeparse.Address
	subject        string
	textBody       string
	htmlBody       string
	inReplyTo      string
	references     []string
	attachments    []AttachmentPayload
	draftID        string
	idempotencyKey string
}

func (s *Service) executeSend(ctx context.Context, req SendRequest, draftID string) (*SendResult, error) {
	if s.dialer == nil || s.resolver == nil {
		return nil, errors.New("smtp dialer and credential resolver are required")
	}
	if strings.TrimSpace(req.AccountID) == "" {
		return nil, errors.New("account_id is required")
	}

	account, err := db.GetAccountByID(ctx, s.store.DB(), req.AccountID)
	if err != nil {
		return nil, err
	}

	// Fast-path for already-settled / pending-archive / uncertain idempotency keys:
	// never re-dial SMTP or even refresh OAuth credentials when a prior attempt already passed DATA.
	idemKey := strings.TrimSpace(req.IdempotencyKey)
	if idemKey != "" {
		if res, handled, herr := s.RecoverSendByIdempotency(ctx, idemKey, account.ID, draftID); handled {
			return res, herr
		}
	}

	if strings.EqualFold(strings.TrimSpace(account.SyncStatus), "disabled") {
		return nil, ErrAccountDisabled
	}

	identities, err := db.ListIdentitiesByAccount(ctx, s.store.DB(), account.ID)
	if err != nil {
		return nil, fmt.Errorf("load account identities: %w", err)
	}

	// 1) Resolve and strictly validate From identity & domain whitelist BEFORE touching idempotency or SMTP.
	resolvedFrom, err := ResolveFrom(account, identities, req.FromAddress, req.FromName, req.ReplyTo)
	if err != nil {
		return nil, err
	}

	// 2) Resolve forwarded original message attachments into payloads.
	allAttachments := make([]AttachmentPayload, 0, len(req.ExtraAttachments)+len(req.ForwardAttachments))
	allAttachments = append(allAttachments, req.ExtraAttachments...)
	for _, ref := range req.ForwardAttachments {
		payload, err := s.loadForwardedAttachment(ctx, ref)
		if err != nil {
			return nil, err
		}
		allAttachments = append(allAttachments, payload)
	}

	return s.executePreparedSend(ctx, preparedSend{
		account:        account,
		resolvedFrom:   resolvedFrom,
		to:             req.To,
		cc:             req.Cc,
		bcc:            req.Bcc,
		subject:        req.Subject,
		textBody:       req.TextBody,
		htmlBody:       req.HTMLBody,
		inReplyTo:      req.InReplyTo,
		references:     req.References,
		attachments:    allAttachments,
		draftID:        draftID,
		idempotencyKey: idemKey,
	})
}

func (s *Service) executePreparedSend(ctx context.Context, p preparedSend) (*SendResult, error) {
	account := p.account
	resolvedFrom := p.resolvedFrom
	draftID := p.draftID
	idemKey := p.idempotencyKey
	// Draft sends must record delivery even when the client omits a request key.
	if idemKey == "" && draftID != "" {
		idemKey = "draft-send-" + uuid.NewString()
	}

	// 3) Compose complete RFC 5322 MIME byte stream (strictly rejecting CRLF injection & guaranteeing zero Bcc header).
	now := s.now().UTC()
	composed, err := ComposeMIME(ComposeInput{
		From: mimeparse.Address{
			Name:    resolvedFrom.DisplayName,
			Address: resolvedFrom.Address,
		},
		ReplyTo:     resolvedFrom.ReplyTo,
		To:          p.to,
		Cc:          p.cc,
		Bcc:         p.bcc,
		Subject:     p.subject,
		TextBody:    p.textBody,
		HTMLBody:    p.htmlBody,
		InReplyTo:   p.inReplyTo,
		References:  p.references,
		Date:        now,
		Attachments: p.attachments,
	})
	if err != nil {
		return nil, err
	}

	// 4) Resolve SMTP auth credentials before acquiring idempotency lock so unconfigured accounts fail fast.
	smtpAuth, err := s.resolver.Resolve(ctx, account)
	if err != nil {
		return nil, err
	}

	// 5) Atomically claim idempotency key in 'sending' state BEFORE dialing SMTP.
	if idemKey != "" {
		existing, claimed, cerr := db.ClaimSendIdempotency(ctx, s.store, idemKey, account.ID, draftID, now)
		if cerr != nil {
			return nil, fmt.Errorf("claim send idempotency: %w", cerr)
		}
		if !claimed && existing != nil {
			if existing.AccountID != account.ID || (draftID != "" && existing.DraftID != draftID) || (draftID == "" && existing.DraftID != "") {
				return nil, fmt.Errorf("%w: idempotency_key belongs to another request", ErrSendInProgress)
			}
			if res, handled, herr := s.handleExistingIdempotency(ctx, existing); handled {
				return res, herr
			}
			return nil, ErrSendInProgress
		}
	}

	// Helper to settle idempotency key as failed ONLY on definitive pre-DATA failures.
	failIdem := func(cause error) error {
		if idemKey != "" {
			safeErr := sanitizeAuthError(cause, smtpAuth.Password, smtpAuth.AccessToken).Error()
			_ = db.FailSendIdempotency(ctx, s.store.DB(), idemKey, safeErr, s.now().UTC())
		}
		return cause
	}

	// 5.5) Stage raw RFC 5322 payload in tmp/ before dialing SMTP so if SMTP DATA succeeds
	//      and local archival transiently fails, retries can recover Sent archival without re-sending SMTP.
	var stagedTmpPath string
	if idemKey != "" && s.storage != nil {
		tmpRes, werr := s.storage.WriteTemp(bytes.NewReader(composed.Raw))
		if werr != nil {
			return nil, failIdem(fmt.Errorf("stage outbound message before smtp send: %w", werr))
		}
		stagedTmpPath = tmpRes.TmpPath
	}

	// 6) Dial SMTP and deliver with MAIL FROM == resolved From address (Purelymail SPF/DKIM/DMARC alignment).
	client, err := s.dialer.Dial(ctx, account, smtpAuth)
	if err != nil {
		if stagedTmpPath != "" && s.storage != nil {
			_ = s.storage.DiscardTemp(stagedTmpPath)
		}
		safeErr := sanitizeAuthError(err, smtpAuth.Password, smtpAuth.AccessToken)
		return nil, failIdem(fmt.Errorf("%w: %v", ErrSMTPDeliveryFailed, safeErr))
	}
	sendErr := client.Send(ctx, composed.EnvelopeFrom, composed.RcptTo, bytes.NewReader(composed.Raw))
	_ = client.Close()
	if sendErr != nil {
		if stagedTmpPath != "" && s.storage != nil {
			_ = s.storage.DiscardTemp(stagedTmpPath)
		}
		safeErr := sanitizeAuthError(sendErr, smtpAuth.Password, smtpAuth.AccessToken)
		if errors.Is(sendErr, ErrSMTPDeliveryAmbiguous) {
			if idemKey != "" {
				_ = db.MarkSendDeliveryUncertain(ctx, s.store.DB(), idemKey, composed.EnvelopeFrom, composed.MessageID, safeErr.Error(), s.now().UTC())
			}
			return nil, fmt.Errorf("%w: %v", ErrSMTPDeliveryAmbiguous, safeErr)
		}
		return nil, failIdem(fmt.Errorf("%w: %v", ErrSMTPDeliveryFailed, safeErr))
	}

	// 6.5) IRREVERSIBLE DELIVERY BOUNDARY CROSSED: SMTP DATA succeeded (250 OK).
	//      Immediately advance idempotency state to 'delivered_pending_archive' BEFORE attempting
	//      local Sent archival so a subsequent archive failure can NEVER fall back to 'failed' or re-send SMTP.
	bccJSON := mimeparse.FormatAddressesJSON(composed.BCC)
	if idemKey != "" {
		// The SMTP result outlives a closed editor or HTTP connection.
		recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		merr := db.MarkSendDeliveredPendingArchive(
			recordCtx, s.store.DB(), idemKey,
			composed.EnvelopeFrom, composed.MessageID, stagedTmpPath, bccJSON,
			composed.Date, s.now().UTC(),
		)
		cancel()
		if merr != nil {
			s.logger.Warn("smtp DATA succeeded but failed to persist delivered_pending_archive marker",
				"draft_id", draftID, "error_type", fmt.Sprintf("%T", merr))
		}
	}

	// 7) SMTP delivery SUCCEEDED -> immediately persist immutable Sent .eml in archive/<Account>/Sent/<YYYY>/<YYYY-MM>/
	//    and index in SQLite (is_sent=true, state=REMOTE_REMOVED, inbox_active=false) + mail.sent Outbox atomically!
	falseVal := false
	ingRes, err := s.archiveSent(ctx, archive.IngestRequest{
		AccountID:          account.ID,
		Raw:                bytes.NewReader(composed.Raw),
		Category:           storage.CategorySent,
		IsSent:             true,
		IsRead:             true,
		InboxActive:        &falseVal,
		FallbackDateUTC:    composed.Date,
		SkipTriage:         true,
		SkipWebhook:        false,
		WebhookEvent:       archive.EventMailSent,
		BCCOverrideJSON:    bccJSON,
		FinalStateOverride: db.StateRemoteRemoved,
	})
	if err != nil {
		// Mail was ALREADY delivered over SMTP; NEVER mark idempotency 'failed'!
		// Keep the delivery record and staged tmp file so retry recovers archival only.
		if idemKey != "" {
			_ = db.UpdateSendPendingArchiveError(ctx, s.store.DB(), idemKey, "sent via smtp but local archive failed: "+err.Error(), s.now().UTC())
		}
		return nil, fmt.Errorf("%w: %v", ErrSentArchivePending, err)
	}

	sentMsg := ingRes.Message

	// 8) Atomically mark idempotency key as 'sent' and delete the draft record (cascading draft_attachments).
	doneAt := s.now().UTC()
	err = s.store.WithTx(ctx, func(tx *sql.Tx) error {
		if idemKey != "" {
			if err := db.CompleteSendIdempotency(ctx, tx, idemKey, sentMsg.ID, doneAt); err != nil {
				return err
			}
		}
		if draftID != "" {
			if err := db.DeleteDraft(ctx, tx, draftID); err != nil && !errors.Is(err, db.ErrNotFound) {
				return err
			}
		}
		return nil
	})
	if err != nil {
		s.logger.Warn("sent message archived but post-send draft/idempotency finalize failed",
			"message_id", sentMsg.ID, "draft_id", draftID, "error_type", fmt.Sprintf("%T", err))
		return nil, fmt.Errorf("%w: finalize archived send: %v", ErrSentArchivePending, err)
	}

	// 9) Clean up staged tmp file and temporary draft attachment directory on disk (never touches archive/).
	if stagedTmpPath != "" && s.storage != nil {
		_ = s.storage.DiscardTemp(stagedTmpPath)
	}
	if draftID != "" && s.storage != nil {
		if rerr := s.storage.RemoveDraftDir(draftID); rerr != nil {
			s.logger.Warn("failed to clean up draft temp dir after send", "draft_id", draftID, "error_type", fmt.Sprintf("%T", rerr))
		}
	}

	// 10) Optional async best-effort IMAP APPEND for accounts configured with AppendSentIMAP=true.
	if account.AppendSentIMAP && s.sentAppender != nil {
		accCopy := *account
		rawCopy := append([]byte(nil), composed.Raw...)
		sentDate := composed.Date
		s.appendWG.Add(1)
		go func() {
			defer s.appendWG.Done()
			appendCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if aerr := s.sentAppender.AppendSent(appendCtx, &accCopy, rawCopy, sentDate); aerr != nil {
				s.logger.Warn("optional async IMAP APPEND to Sent failed (send already succeeded)",
					"account_id", accCopy.ID, "message_id", sentMsg.ID, "error_type", fmt.Sprintf("%T", aerr))
			}
		}()
	}

	return &SendResult{
		Message:         sentMsg,
		Deduplicated:    false,
		FromAddress:     composed.EnvelopeFrom,
		MessageIDHeader: composed.MessageID,
	}, nil
}

func (s *Service) archiveSent(ctx context.Context, req archive.IngestRequest) (*archive.IngestResult, error) {
	if s.ingestSentFn != nil {
		return s.ingestSentFn(ctx, req)
	}
	return s.archive.IngestLocal(ctx, req)
}

func (s *Service) handleExistingIdempotency(ctx context.Context, existing *db.SendIdempotencyRecord) (*SendResult, bool, error) {
	if existing == nil {
		return nil, false, nil
	}
	switch existing.Status {
	case db.SendIdempotencySent:
		if existing.MessageID != "" {
			if sentMsg, merr := db.GetMessageByID(ctx, s.store.DB(), existing.MessageID); merr == nil {
				fromAddr := existing.FromAddress
				if fromAddr == "" {
					fromAddr = firstAddressOrText(sentMsg)
				}
				return &SendResult{
					Message:         sentMsg,
					Deduplicated:    true,
					FromAddress:     fromAddr,
					MessageIDHeader: sentMsg.MessageIDHeader,
				}, true, nil
			}
		}
		return nil, true, ErrSendInProgress
	case db.SendIdempotencyDeliveredPendingArchive:
		res, err := s.recoverPendingSentArchive(ctx, existing)
		return res, true, err
	case db.SendIdempotencyDeliveryUncertain:
		msg := strings.TrimSpace(existing.ErrorMessage)
		if msg != "" {
			return nil, true, fmt.Errorf("%w: %s", ErrSMTPDeliveryAmbiguous, msg)
		}
		return nil, true, ErrSMTPDeliveryAmbiguous
	case db.SendIdempotencySending:
		return nil, true, ErrSendInProgress
	default:
		// 'failed' (definitive pre-DATA rejection) may be reclaimed for a fresh send attempt.
		return nil, false, nil
	}
}

func (s *Service) recoverPendingSentArchive(ctx context.Context, rec *db.SendIdempotencyRecord) (*SendResult, error) {
	s.recoveryMu.Lock()
	defer s.recoveryMu.Unlock()

	latest, err := db.GetSendIdempotency(ctx, s.store.DB(), rec.IdempotencyKey)
	if err != nil {
		return nil, fmt.Errorf("reload pending send idempotency: %w", err)
	}
	if latest.Status == db.SendIdempotencySent && latest.MessageID != "" {
		if sentMsg, merr := db.GetMessageByID(ctx, s.store.DB(), latest.MessageID); merr == nil {
			fromAddr := latest.FromAddress
			if fromAddr == "" {
				fromAddr = firstAddressOrText(sentMsg)
			}
			return &SendResult{
				Message:         sentMsg,
				Deduplicated:    true,
				FromAddress:     fromAddr,
				MessageIDHeader: sentMsg.MessageIDHeader,
			}, nil
		}
	}
	if latest.Status != db.SendIdempotencyDeliveredPendingArchive {
		if latest.Status == db.SendIdempotencyDeliveryUncertain {
			return nil, ErrSMTPDeliveryAmbiguous
		}
		return nil, ErrSendInProgress
	}

	// First check whether local Sent archive already exists (e.g. crash occurred after IngestLocal
	// succeeded but before CompleteSendIdempotency committed).
	var sentMsg *db.Message
	if latest.MessageIDHeader != "" {
		if existingSent, ferr := db.FindMessageByMessageIDHeaderScoped(ctx, s.store.DB(), latest.AccountID, latest.MessageIDHeader, true); ferr == nil && existingSent != nil {
			sentMsg = existingSent
		}
	}

	if sentMsg == nil {
		if strings.TrimSpace(latest.PendingArchiveTmpPath) == "" || s.storage == nil {
			return nil, fmt.Errorf("%w: staged Sent payload unavailable (message already delivered via SMTP; do not re-send)", ErrSentArchivePending)
		}
		f, oerr := s.storage.OpenTemp(latest.PendingArchiveTmpPath)
		if oerr != nil {
			return nil, fmt.Errorf("%w: open staged Sent payload: %v", ErrSentArchivePending, oerr)
		}
		falseVal := false
		fallbackDate := latest.PendingDateUTC
		if fallbackDate.IsZero() {
			fallbackDate = latest.CreatedAt
		}
		bccJSON := latest.PendingBCCJSON
		if strings.TrimSpace(bccJSON) == "" {
			bccJSON = "[]"
		}
		ingRes, ierr := s.archiveSent(ctx, archive.IngestRequest{
			AccountID:          latest.AccountID,
			Raw:                f,
			Category:           storage.CategorySent,
			IsSent:             true,
			IsRead:             true,
			InboxActive:        &falseVal,
			FallbackDateUTC:    fallbackDate,
			SkipTriage:         true,
			SkipWebhook:        false,
			WebhookEvent:       archive.EventMailSent,
			BCCOverrideJSON:    bccJSON,
			FinalStateOverride: db.StateRemoteRemoved,
		})
		_ = f.Close()
		if ierr != nil {
			_ = db.UpdateSendPendingArchiveError(ctx, s.store.DB(), latest.IdempotencyKey, "sent via smtp but local archive recovery failed: "+ierr.Error(), s.now().UTC())
			return nil, fmt.Errorf("%w: %v", ErrSentArchivePending, ierr)
		}
		sentMsg = ingRes.Message
	}

	doneAt := s.now().UTC()
	if err := s.store.WithTx(ctx, func(tx *sql.Tx) error {
		if err := db.CompleteSendIdempotency(ctx, tx, latest.IdempotencyKey, sentMsg.ID, doneAt); err != nil {
			return err
		}
		if latest.DraftID != "" {
			if err := db.DeleteDraft(ctx, tx, latest.DraftID); err != nil && !errors.Is(err, db.ErrNotFound) {
				return err
			}
		}
		return nil
	}); err != nil {
		s.logger.Warn("recovered Sent archive but post-send draft/idempotency finalize failed",
			"message_id", sentMsg.ID, "draft_id", latest.DraftID, "error_type", fmt.Sprintf("%T", err))
		return nil, fmt.Errorf("%w: finalize recovered send: %v", ErrSentArchivePending, err)
	}

	if latest.PendingArchiveTmpPath != "" && s.storage != nil {
		_ = s.storage.DiscardTemp(latest.PendingArchiveTmpPath)
	}
	if latest.DraftID != "" && s.storage != nil {
		if rerr := s.storage.RemoveDraftDir(latest.DraftID); rerr != nil {
			s.logger.Warn("failed to clean up draft temp dir after recovery", "draft_id", latest.DraftID, "error_type", fmt.Sprintf("%T", rerr))
		}
	}

	fromAddr := latest.FromAddress
	if fromAddr == "" {
		fromAddr = firstAddressOrText(sentMsg)
	}
	msgIDHdr := latest.MessageIDHeader
	if msgIDHdr == "" {
		msgIDHdr = sentMsg.MessageIDHeader
	}
	return &SendResult{
		Message:         sentMsg,
		Deduplicated:    true,
		FromAddress:     fromAddr,
		MessageIDHeader: msgIDHdr,
	}, nil
}

func (s *Service) loadForwardedAttachment(ctx context.Context, ref ForwardAttachmentRef) (AttachmentPayload, error) {
	msg, err := db.GetMessageByID(ctx, s.store.DB(), ref.MessageID)
	if err != nil {
		return AttachmentPayload{}, fmt.Errorf("load forward source message %q: %w", ref.MessageID, err)
	}
	att, err := db.GetAttachmentByID(ctx, s.store.DB(), ref.MessageID, ref.AttachmentID)
	if err != nil {
		return AttachmentPayload{}, fmt.Errorf("load forward attachment %q: %w", ref.AttachmentID, err)
	}
	f, err := s.storage.OpenArchive(msg.ArchiveRelPath)
	if err != nil {
		return AttachmentPayload{}, fmt.Errorf("open source archive for forward attachment %q: %w", ref.AttachmentID, err)
	}
	defer f.Close()

	var buf bytes.Buffer
	if _, err := mimeparse.ExtractPart(f, att.PartID, &buf); err != nil {
		return AttachmentPayload{}, fmt.Errorf("extract forward attachment %q (part %s): %w", att.Filename, att.PartID, err)
	}
	filename := strings.TrimSpace(att.Filename)
	if filename == "" {
		filename = fmt.Sprintf("attachment-%s.bin", att.ID)
	}
	if err := CheckNoCRLF("forward_attachment.filename", filename); err != nil {
		return AttachmentPayload{}, err
	}
	ct := strings.TrimSpace(att.ContentType)
	if ct == "" {
		ct = "application/octet-stream"
	}
	return AttachmentPayload{
		Filename:    filename,
		ContentType: ct,
		Data:        buf.Bytes(),
	}, nil
}

func firstAddressOrText(msg *db.Message) string {
	if msg == nil {
		return ""
	}
	var addrs []mimeparse.Address
	if msg.FromJSON != "" && json.Unmarshal([]byte(msg.FromJSON), &addrs) == nil && len(addrs) > 0 {
		return addrs[0].Address
	}
	return msg.FromText
}
