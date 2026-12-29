package imapsync

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/oauth"
	"github.com/nil-err/letterroost/internal/storage"
)

const (
	DefaultPollInterval             = 3 * time.Minute
	DefaultRemovalInterval          = 5 * time.Second
	DefaultReconnectInitialDelay    = 5 * time.Second
	DefaultReconnectMaxDelay        = 5 * time.Minute
	DefaultPersistentErrorMaxDelay  = 60 * time.Minute
	DefaultPersistentErrorThreshold = 3
	DefaultAuthErrorAlertCooldown   = archive.DefaultAuthErrorAlertCooldown
)

// ManagerConfig configures the multi-account IMAP sync engine and remote removal scheduler.
type ManagerConfig struct {
	PollInterval             time.Duration
	RemovalInterval          time.Duration
	ReconnectInitialDelay    time.Duration
	ReconnectMaxDelay        time.Duration
	PersistentErrorMaxDelay  time.Duration
	PersistentErrorThreshold int
	AuthErrorAlertCooldown   time.Duration
	Logger                   *slog.Logger
	Clock                    func() time.Time
}

type accountWorker struct {
	cancel    context.CancelFunc
	triggerCh chan struct{}
	doneCh    chan struct{}
}

// Manager supervises per-account IMAP IDLE/polling sync loops and background remote inbox removals.
type Manager struct {
	store    *db.Store
	engine   *archive.Engine
	dialer   Dialer
	resolver *CredentialResolver
	cfg      ManagerConfig
	logger   *slog.Logger
	now      func() time.Time

	mu            sync.Mutex
	rootCtx       context.Context
	rootCancel    context.CancelFunc
	started       bool
	workers       map[string]*accountWorker
	failures      map[mailboxKey]fetchFailure
	skipped       map[string]int
	removalWakeCh chan struct{}
	removalDoneCh chan struct{}
}

// NewManager creates a multi-account IMAP sync Manager.
func NewManager(store *db.Store, engine *archive.Engine, dialer Dialer, resolver *CredentialResolver, cfg ManagerConfig) *Manager {
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = DefaultPollInterval
	}
	if cfg.RemovalInterval <= 0 {
		cfg.RemovalInterval = DefaultRemovalInterval
	}
	if cfg.ReconnectInitialDelay <= 0 {
		cfg.ReconnectInitialDelay = DefaultReconnectInitialDelay
	}
	if cfg.ReconnectMaxDelay <= 0 {
		cfg.ReconnectMaxDelay = DefaultReconnectMaxDelay
	}
	if cfg.PersistentErrorMaxDelay <= 0 {
		cfg.PersistentErrorMaxDelay = DefaultPersistentErrorMaxDelay
	}
	if cfg.PersistentErrorMaxDelay < cfg.ReconnectMaxDelay {
		cfg.PersistentErrorMaxDelay = cfg.ReconnectMaxDelay
	}
	if cfg.PersistentErrorThreshold <= 0 {
		cfg.PersistentErrorThreshold = DefaultPersistentErrorThreshold
	}
	if cfg.AuthErrorAlertCooldown <= 0 {
		cfg.AuthErrorAlertCooldown = DefaultAuthErrorAlertCooldown
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &Manager{
		store:         store,
		engine:        engine,
		dialer:        dialer,
		resolver:      resolver,
		cfg:           cfg,
		logger:        logger,
		now:           clock,
		workers:       make(map[string]*accountWorker),
		failures:      make(map[mailboxKey]fetchFailure),
		skipped:       make(map[string]int),
		removalWakeCh: make(chan struct{}, 1),
	}
}

// Start launches the remote removal scheduler and sync loops for all configured accounts.
func (m *Manager) Start(ctx context.Context) error {
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return nil
	}
	m.rootCtx, m.rootCancel = context.WithCancel(ctx)
	m.started = true
	m.removalDoneCh = make(chan struct{})
	m.mu.Unlock()

	go m.runRemovalLoop(m.rootCtx, m.removalDoneCh)
	return m.ReloadAccounts(m.rootCtx)
}

// Stop gracefully cancels all account sync loops and the remote removal worker and waits for completion.
func (m *Manager) Stop() {
	m.mu.Lock()
	if !m.started {
		m.mu.Unlock()
		return
	}
	cancel := m.rootCancel
	workers := make([]*accountWorker, 0, len(m.workers))
	for _, w := range m.workers {
		workers = append(workers, w)
	}
	m.workers = make(map[string]*accountWorker)
	removalDone := m.removalDoneCh
	m.started = false
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	for _, w := range workers {
		w.cancel()
		<-w.doneCh
	}
	if removalDone != nil {
		<-removalDone
	}
}

// ReloadAccounts reconciles running account sync goroutines with the accounts table.
func (m *Manager) ReloadAccounts(ctx context.Context) error {
	accounts, err := db.ListAccounts(ctx, m.store.DB())
	if err != nil {
		return fmt.Errorf("list accounts for sync reload: %w", err)
	}

	desired := make(map[string]*db.Account, len(accounts))
	for _, acc := range accounts {
		if strings.TrimSpace(acc.IMAPHost) != "" &&
			strings.TrimSpace(acc.EncryptedCredentials) != "" &&
			!strings.EqualFold(strings.TrimSpace(acc.SyncStatus), "disabled") {
			desired[acc.ID] = acc
		}
	}

	m.mu.Lock()
	if !m.started {
		m.mu.Unlock()
		return nil
	}
	var toStop []*accountWorker
	for id, w := range m.workers {
		if _, keep := desired[id]; !keep {
			delete(m.workers, id)
			toStop = append(toStop, w)
		}
	}
	for id := range desired {
		if _, exists := m.workers[id]; !exists {
			m.startWorkerLocked(id)
		}
	}
	m.mu.Unlock()

	for _, w := range toStop {
		w.cancel()
		<-w.doneCh
	}
	return nil
}

// RestartAccount restarts (or starts) the background worker for a single account after credential/config edits.
func (m *Manager) RestartAccount(accountID string) {
	m.mu.Lock()
	if !m.started {
		m.mu.Unlock()
		return
	}
	old, exists := m.workers[accountID]
	if exists {
		delete(m.workers, accountID)
	}
	m.mu.Unlock()

	if exists {
		old.cancel()
		<-old.doneCh
	}

	acc, err := db.GetAccountByID(context.Background(), m.store.DB(), accountID)
	if err != nil {
		return
	}
	if strings.TrimSpace(acc.IMAPHost) == "" ||
		strings.TrimSpace(acc.EncryptedCredentials) == "" ||
		strings.EqualFold(strings.TrimSpace(acc.SyncStatus), "disabled") {
		return
	}

	m.mu.Lock()
	if m.started {
		if _, already := m.workers[accountID]; !already {
			m.startWorkerLocked(accountID)
		}
	}
	m.mu.Unlock()
}

// StopAccount stops the sync worker for a deleted account.
func (m *Manager) StopAccount(accountID string) {
	m.mu.Lock()
	w, ok := m.workers[accountID]
	if ok {
		delete(m.workers, accountID)
	}
	m.mu.Unlock()

	if ok {
		w.cancel()
		<-w.doneCh
	}
}

// TriggerSync nudges an account's worker to run an immediate sync pass (restarting if newly configured).
func (m *Manager) TriggerSync(accountID string) {
	m.mu.Lock()
	w, ok := m.workers[accountID]
	started := m.started
	m.mu.Unlock()

	if ok {
		select {
		case w.triggerCh <- struct{}{}:
		default:
		}
		return
	}
	if started {
		m.RestartAccount(accountID)
	}
}

// TriggerRemoteRemoval wakes the background remote inbox removal worker immediately.
func (m *Manager) TriggerRemoteRemoval() {
	select {
	case m.removalWakeCh <- struct{}{}:
	default:
	}
}

func (m *Manager) startWorkerLocked(accountID string) {
	wctx, cancel := context.WithCancel(m.rootCtx)
	w := &accountWorker{
		cancel:    cancel,
		triggerCh: make(chan struct{}, 1),
		doneCh:    make(chan struct{}),
	}
	m.workers[accountID] = w
	go m.runAccountLoop(wctx, accountID, w.triggerCh, w.doneCh)
}

func (m *Manager) runRemovalLoop(ctx context.Context, doneCh chan struct{}) {
	defer close(doneCh)
	ticker := time.NewTicker(m.cfg.RemovalInterval)
	defer ticker.Stop()

	runOnce := func() {
		report, err := m.engine.ProcessPendingRemoteRemovals(ctx, 50)
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, archive.ErrNoRemoteCleaner) {
			m.logger.Warn("pending remote removals pass failed", "error_type", classifyIMAPError(err))
			return
		}
		if report != nil && (report.Succeeded > 0 || report.Failed > 0 || report.VerifyBlocked > 0) {
			m.logger.Info("processed pending remote removals",
				"claimed", report.Claimed,
				"succeeded", report.Succeeded,
				"failed", report.Failed,
				"verify_blocked", report.VerifyBlocked,
			)
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-m.removalWakeCh:
			runOnce()
		case <-ticker.C:
			runOnce()
		}
	}
}

func (m *Manager) runAccountLoop(ctx context.Context, accountID string, triggerCh <-chan struct{}, doneCh chan struct{}) {
	defer close(doneCh)

	backoff := m.cfg.ReconnectInitialDelay
	consecutiveFailures := 0
	lastErrClass := ""

	resetBackoff := func() {
		backoff = m.cfg.ReconnectInitialDelay
		consecutiveFailures = 0
		lastErrClass = ""
	}

	for {
		if ctx.Err() != nil {
			return
		}

		err := m.runConnectedCycleWithReset(ctx, accountID, triggerCh, resetBackoff)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			resetBackoff()
			continue
		}

		// Record error status unless OAuth refresh already recorded auth_error + Outbox event or account was disabled.
		if errors.Is(err, ErrAccountDisabled) {
			return
		}

		errClass := classifyIMAPError(err)
		if errClass != "" && errClass == lastErrClass {
			consecutiveFailures++
		} else {
			lastErrClass = errClass
			consecutiveFailures = 1
		}

		if !errors.Is(err, oauth.ErrRefreshFailed) {
			status := "error"
			safeReason := formatSafeIMAPError(err)
			if errors.Is(err, ErrAccountUnconfigured) {
				status = "idle"
			} else if isAuthInterventionError(err, errClass) {
				status = "auth_error"
				_ = m.recordIMAPAuthError(ctx, accountID, safeReason)
			}
			if status != "auth_error" {
				_ = db.UpdateAccountStatus(ctx, m.store.DB(), accountID, status, safeReason)
			}
		}

		maxDelay := m.cfg.ReconnectMaxDelay
		waitDelay := backoff
		if isPersistentIMAPError(errClass) && consecutiveFailures >= m.cfg.PersistentErrorThreshold {
			if m.cfg.PersistentErrorMaxDelay > maxDelay {
				maxDelay = m.cfg.PersistentErrorMaxDelay
			}
			if waitDelay < m.cfg.ReconnectMaxDelay {
				waitDelay = m.cfg.ReconnectMaxDelay
			}
		}
		if waitDelay > maxDelay {
			waitDelay = maxDelay
		}

		m.logger.Warn("imap sync worker disconnected; backing off",
			"account_id", accountID,
			"backoff", waitDelay,
			"error_type", errClass,
			"consecutive_failures", consecutiveFailures,
		)

		timer := time.NewTimer(waitDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-triggerCh:
			timer.Stop()
			resetBackoff()
		case <-timer.C:
			nextBackoff := waitDelay * 2
			if nextBackoff > maxDelay {
				nextBackoff = maxDelay
			}
			backoff = nextBackoff
		}
	}
}

func (m *Manager) recordIMAPAuthError(ctx context.Context, accountID, reason string) error {
	return m.store.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := archive.RecordAccountAuthErrorTx(ctx, tx, accountID, reason, m.now().UTC(), m.cfg.AuthErrorAlertCooldown)
		return err
	})
}

func (m *Manager) runConnectedCycle(ctx context.Context, accountID string, triggerCh <-chan struct{}) error {
	return m.runConnectedCycleWithReset(ctx, accountID, triggerCh, nil)
}

func (m *Manager) runConnectedCycleWithReset(ctx context.Context, accountID string, triggerCh <-chan struct{}, onSyncOK func()) error {
	acc, err := db.GetAccountByID(ctx, m.store.DB(), accountID)
	if err != nil {
		return err
	}
	creds, err := m.resolver.Resolve(ctx, acc)
	if err != nil {
		return err
	}

	if !strings.EqualFold(strings.TrimSpace(acc.SyncStatus), "auth_error") {
		_ = db.UpdateAccountStatus(ctx, m.store.DB(), acc.ID, "syncing", "")
	}

	dialStart := time.Now()
	m.logger.Info("imap sync stage",
		"account_id", acc.ID,
		"stage", "dial/auth",
	)
	sess, err := m.dialer.Dial(ctx, acc, creds)
	if err != nil {
		dialErr := wrapIMAPStage("dial/auth", err)
		m.logger.Warn("imap sync stage failed",
			"account_id", acc.ID,
			"stage", "dial/auth",
			"duration_ms", time.Since(dialStart).Milliseconds(),
			"error_type", classifyIMAPError(dialErr),
		)
		return dialErr
	}
	m.logger.Info("imap sync stage",
		"account_id", acc.ID,
		"stage", "dial/auth ok",
		"duration_ms", time.Since(dialStart).Milliseconds(),
	)
	defer sess.Close()

	// Initial full sync pass (INBOX + read-only Sent) before entering IDLE/poll loop.
	if err := m.syncSessionOnce(ctx, sess, acc.ID); err != nil {
		return err
	}
	if onSyncOK != nil {
		onSyncOK()
	}

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		// Re-select INBOX before IDLE so unilateral EXISTS updates refer to INBOX.
		selStart := time.Now()
		if _, err := sess.Select(ctx, "INBOX", false); err != nil {
			selErr := wrapIMAPStage("select INBOX", err)
			m.logger.Warn("imap sync stage failed",
				"account_id", acc.ID,
				"stage", "select INBOX",
				"mailbox", "INBOX",
				"duration_ms", time.Since(selStart).Milliseconds(),
				"error_type", classifyIMAPError(selErr),
			)
			return selErr
		}

		if sess.HasIdle() {
			idleStart := time.Now()
			events, stopIdle, err := sess.Idle(ctx)
			if err != nil {
				idleStartErr := wrapIMAPStage("idle INBOX", err)
				m.logger.Warn("imap sync stage failed",
					"account_id", acc.ID,
					"stage", "idle",
					"mailbox", "INBOX",
					"duration_ms", time.Since(idleStart).Milliseconds(),
					"error_type", classifyIMAPError(idleStartErr),
				)
				return idleStartErr
			}

			pollTimer := time.NewTimer(m.cfg.PollInterval)
			var idleErr error
			select {
			case <-ctx.Done():
				pollTimer.Stop()
				_ = stopIdle()
				return ctx.Err()
			case ev, ok := <-events:
				pollTimer.Stop()
				stopErr := stopIdle()
				if !ok {
					// Idle ended unexpectedly -> reconnect cleanly.
					closeErr := wrapIMAPStage("idle INBOX", errors.New("imap IDLE stream closed"))
					m.logger.Warn("imap sync stage failed",
						"account_id", acc.ID,
						"stage", "idle",
						"mailbox", "INBOX",
						"duration_ms", time.Since(idleStart).Milliseconds(),
						"error_type", classifyIMAPError(closeErr),
					)
					return closeErr
				}
				if ev.Err != nil {
					idleErr = wrapIMAPStage("idle INBOX", ev.Err)
				} else if stopErr != nil {
					idleErr = wrapIMAPStage("idle INBOX", stopErr)
				}
			case <-triggerCh:
				pollTimer.Stop()
				if stopErr := stopIdle(); stopErr != nil {
					idleErr = wrapIMAPStage("idle INBOX", stopErr)
				}
			case <-pollTimer.C:
				if stopErr := stopIdle(); stopErr != nil {
					idleErr = wrapIMAPStage("idle INBOX", stopErr)
				}
			}
			if idleErr != nil {
				m.logger.Warn("imap sync stage failed",
					"account_id", acc.ID,
					"stage", "idle",
					"mailbox", "INBOX",
					"duration_ms", time.Since(idleStart).Milliseconds(),
					"error_type", classifyIMAPError(idleErr),
				)
				return idleErr
			}
		} else {
			pollTimer := time.NewTimer(m.cfg.PollInterval)
			select {
			case <-ctx.Done():
				pollTimer.Stop()
				return ctx.Err()
			case <-triggerCh:
				pollTimer.Stop()
			case <-pollTimer.C:
			}
			noopStart := time.Now()
			if err := sess.Noop(ctx); err != nil {
				noopErr := wrapIMAPStage("noop", err)
				m.logger.Warn("imap sync stage failed",
					"account_id", acc.ID,
					"stage", "noop",
					"duration_ms", time.Since(noopStart).Milliseconds(),
					"error_type", classifyIMAPError(noopErr),
				)
				return noopErr
			}
		}

		// If OAuth token is approaching expiry, break out to reconnect with freshly refreshed XOAUTH2 token.
		latestAcc, err := db.GetAccountByID(ctx, m.store.DB(), accountID)
		if err != nil {
			return err
		}
		if strings.EqualFold(latestAcc.AuthType, "oauth2") {
			if _, _, err := m.resolver.oauth.EnsureAccessToken(ctx, latestAcc.ID); err != nil {
				return err
			}
		}

		if err := m.syncSessionOnce(ctx, sess, accountID); err != nil {
			return err
		}
		if onSyncOK != nil {
			onSyncOK()
		}
	}
}

// SyncAccountOnce performs a single synchronous INBOX + Sent sync pass for accountID.
func (m *Manager) SyncAccountOnce(ctx context.Context, accountID string) error {
	acc, err := db.GetAccountByID(ctx, m.store.DB(), accountID)
	if err != nil {
		return err
	}
	creds, err := m.resolver.Resolve(ctx, acc)
	if err != nil {
		if !errors.Is(err, oauth.ErrRefreshFailed) && !errors.Is(err, ErrAccountUnconfigured) {
			_ = db.UpdateAccountStatus(ctx, m.store.DB(), acc.ID, "error", formatSafeIMAPError(wrapIMAPStage("resolve credentials", err)))
		}
		return err
	}
	sess, err := m.dialer.Dial(ctx, acc, creds)
	if err != nil {
		dialErr := wrapIMAPStage("dial/auth", err)
		errClass := classifyIMAPError(dialErr)
		safeReason := formatSafeIMAPError(dialErr)
		if isAuthInterventionError(dialErr, errClass) {
			_ = m.recordIMAPAuthError(ctx, acc.ID, safeReason)
		} else {
			_ = db.UpdateAccountStatus(ctx, m.store.DB(), acc.ID, "error", safeReason)
		}
		return dialErr
	}
	defer sess.Close()
	if err := m.syncSessionOnce(ctx, sess, acc.ID); err != nil {
		if !errors.Is(err, context.Canceled) {
			errClass := classifyIMAPError(err)
			safeReason := formatSafeIMAPError(err)
			if isAuthInterventionError(err, errClass) {
				_ = m.recordIMAPAuthError(ctx, acc.ID, safeReason)
			} else {
				_ = db.UpdateAccountStatus(ctx, m.store.DB(), acc.ID, "error", safeReason)
			}
		}
		return err
	}
	return nil
}

const maxMessageFailures = 5

type mailboxKey struct{ account, mailbox string }
type fetchFailure struct {
	validity, generation int64
	uid                  uint32
	attempts             int
}

// Only count errors tied to a particular message. Connection, disk and
// database failures must never advance a cursor past unarchived mail.
func (m *Manager) shouldSkip(acc *db.Account, mailbox string, validity int64, uid uint32, err error) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := mailboxKey{acc.ID, mailbox}
	if !errors.Is(err, errEmptyBody) && !errors.Is(err, ErrTruncatedFetch) {
		delete(m.failures, key)
		return false
	}
	f := m.failures[key]
	if f.uid != uid || f.validity != validity || f.generation != acc.RemoteBindingGen {
		f = fetchFailure{uid: uid, validity: validity, generation: acc.RemoteBindingGen}
	}
	f.attempts++
	m.failures[key] = f
	return f.attempts >= maxMessageFailures
}

func (m *Manager) recordSkip(account, mailbox string, validity int64, uid uint32, err error) {
	m.mu.Lock()
	delete(m.failures, mailboxKey{account, mailbox})
	m.skipped[account]++
	m.mu.Unlock()
	m.logger.Error("imap message skipped after repeated failures", "account_id", account, "mailbox", mailbox,
		"uid_validity", validity, "uid", uid, "attempts", maxMessageFailures, "error_type", classifyIMAPError(err))
}

// SkippedCount reports messages skipped since this manager started.
func (m *Manager) SkippedCount(account string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.skipped[account]
}

func (m *Manager) syncSessionOnce(ctx context.Context, sess IMAPSession, accountID string) error {
	acc, err := db.GetAccountByID(ctx, m.store.DB(), accountID)
	if err != nil {
		return err
	}

	passStart := time.Now()
	uidValidity := acc.UIDValidity
	lastUID := acc.LastUID
	sentUIDValidity := acc.SentUIDValidity
	sentLastUID := acc.SentLastUID
	autoArchivedAny := false

	// 1) Sync INBOX using BODY.PEEK[] (never alters remote \Seen).
	inboxSelectStart := time.Now()
	inboxStatus, err := sess.Select(ctx, "INBOX", false)
	if err != nil {
		stageErr := wrapIMAPStage("select INBOX", err)
		m.logger.Warn("imap sync stage failed",
			"account_id", acc.ID,
			"stage", "select INBOX",
			"mailbox", "INBOX",
			"duration_ms", time.Since(inboxSelectStart).Milliseconds(),
			"error_type", classifyIMAPError(stageErr),
		)
		return stageErr
	}
	m.logger.Info("imap sync stage",
		"account_id", acc.ID,
		"stage", "select INBOX",
		"mailbox", "INBOX",
		"num_messages", inboxStatus.NumMessages,
		"duration_ms", time.Since(inboxSelectStart).Milliseconds(),
	)
	if uidValidity != 0 && int64(inboxStatus.UIDValidity) != uidValidity {
		// UIDVALIDITY rolled over: reset cursor and rely on 3-level dedup (SHA-256 / Message-ID).
		lastUID = 0
	}
	uidValidity = int64(inboxStatus.UIDValidity)

	minUID := uint32(lastUID + 1)
	if minUID == 0 {
		minUID = 1
	}
	if inboxStatus.NumMessages == 0 {
		m.logger.Info("imap sync stage",
			"account_id", acc.ID,
			"stage", "search INBOX skipped",
			"mailbox", "INBOX",
			"num_messages", 0,
			"uid_count", 0,
		)
	} else if inboxStatus.UIDNext == 0 || minUID < inboxStatus.UIDNext {
		inboxSearchStart := time.Now()
		uids, err := sess.UIDSearchSince(ctx, minUID)
		if err != nil {
			stageErr := wrapIMAPStage("search INBOX", err)
			m.logger.Warn("imap sync stage failed",
				"account_id", acc.ID,
				"stage", "search INBOX",
				"mailbox", "INBOX",
				"num_messages", inboxStatus.NumMessages,
				"duration_ms", time.Since(inboxSearchStart).Milliseconds(),
				"error_type", classifyIMAPError(stageErr),
			)
			return stageErr
		}
		m.logger.Info("imap sync stage",
			"account_id", acc.ID,
			"stage", "search INBOX",
			"mailbox", "INBOX",
			"num_messages", inboxStatus.NumMessages,
			"uid_count", len(uids),
			"duration_ms", time.Since(inboxSearchStart).Milliseconds(),
		)
		for _, uid := range uids {
			if int64(uid) <= lastUID {
				continue
			}
			fetchStart := time.Now()
			var res *archive.IngestResult
			err := sess.FetchRawPeek(ctx, uid, func(meta MessageMeta, raw io.Reader) error {
				r, ierr := m.engine.IngestLocal(ctx, archive.IngestRequest{
					AccountID:       acc.ID,
					Raw:             raw,
					Category:        storage.CategoryNormal,
					IsSent:          false,
					IsRead:          meta.Seen,
					IsStarred:       meta.Flagged,
					IMAPMailbox:     "INBOX",
					IMAPUIDValidity: uidValidity,
					IMAPUID:         int64(uid),
					RemoteMsgID:     meta.RemoteMsgID,
					FallbackDateUTC: meta.InternalDate,
				})
				if ierr != nil {
					return ierr
				}
				res = r
				return nil
			})
			skip := m.shouldSkip(acc, "INBOX", uidValidity, uid, err)
			if err != nil && !skip {
				stageErr := wrapIMAPStage("fetch INBOX", err)
				m.logger.Warn("imap sync stage failed",
					"account_id", acc.ID,
					"stage", "fetch INBOX",
					"mailbox", "INBOX",
					"duration_ms", time.Since(fetchStart).Milliseconds(),
					"error_type", classifyIMAPError(stageErr),
				)
				return stageErr
			}
			if res != nil && res.AutoArchived {
				autoArchivedAny = true
			}
			lastUID = int64(uid)
			now := m.now().UTC()
			if err := db.UpdateAccountSyncCursor(ctx, m.store.DB(), acc.ID, uidValidity, lastUID, sentUIDValidity, sentLastUID, &now); err != nil {
				return err
			}
			if skip {
				m.recordSkip(acc.ID, "INBOX", uidValidity, uid, err)
			}
		}
	}

	// 2) Read-only sync of remote Sent mailbox into archive/<Account>/Sent/<YYYY>/<YYYY-MM>/ (NEVER deletes remote Sent).
	listStart := time.Now()
	mailboxes, err := sess.ListMailboxes(ctx)
	if err != nil {
		stageErr := wrapIMAPStage("list mailboxes", err)
		m.logger.Warn("imap sync stage failed",
			"account_id", acc.ID,
			"stage", "list mailboxes",
			"duration_ms", time.Since(listStart).Milliseconds(),
			"error_type", classifyIMAPError(stageErr),
		)
		return stageErr
	}
	m.logger.Info("imap sync stage",
		"account_id", acc.ID,
		"stage", "list mailboxes",
		"duration_ms", time.Since(listStart).Milliseconds(),
	)

	if sentName, ok := FindSentMailbox(mailboxes); ok {
		sentSelectStart := time.Now()
		sentStatus, serr := sess.Select(ctx, sentName, true) // strictly readOnly=true (EXAMINE)
		if serr != nil {
			stageErr := wrapIMAPStage("select Sent", serr)
			m.logger.Warn("imap sync stage failed",
				"account_id", acc.ID,
				"stage", "select Sent",
				"mailbox", "Sent",
				"duration_ms", time.Since(sentSelectStart).Milliseconds(),
				"error_type", classifyIMAPError(stageErr),
			)
			return stageErr
		}
		m.logger.Info("imap sync stage",
			"account_id", acc.ID,
			"stage", "select Sent",
			"mailbox", "Sent",
			"num_messages", sentStatus.NumMessages,
			"duration_ms", time.Since(sentSelectStart).Milliseconds(),
		)
		if sentUIDValidity != 0 && int64(sentStatus.UIDValidity) != sentUIDValidity {
			sentLastUID = 0
		}
		sentUIDValidity = int64(sentStatus.UIDValidity)
		minSentUID := uint32(sentLastUID + 1)
		if minSentUID == 0 {
			minSentUID = 1
		}
		if sentStatus.NumMessages == 0 {
			m.logger.Info("imap sync stage",
				"account_id", acc.ID,
				"stage", "search Sent skipped",
				"mailbox", "Sent",
				"num_messages", 0,
				"uid_count", 0,
			)
		} else if sentStatus.UIDNext == 0 || minSentUID < sentStatus.UIDNext {
			sentSearchStart := time.Now()
			sentUIDs, uerr := sess.UIDSearchSince(ctx, minSentUID)
			if uerr != nil {
				stageErr := wrapIMAPStage("search Sent", uerr)
				m.logger.Warn("imap sync stage failed",
					"account_id", acc.ID,
					"stage", "search Sent",
					"mailbox", "Sent",
					"num_messages", sentStatus.NumMessages,
					"duration_ms", time.Since(sentSearchStart).Milliseconds(),
					"error_type", classifyIMAPError(stageErr),
				)
				return stageErr
			}
			m.logger.Info("imap sync stage",
				"account_id", acc.ID,
				"stage", "search Sent",
				"mailbox", "Sent",
				"num_messages", sentStatus.NumMessages,
				"uid_count", len(sentUIDs),
				"duration_ms", time.Since(sentSearchStart).Milliseconds(),
			)
			falseVal := false
			for _, uid := range sentUIDs {
				if int64(uid) <= sentLastUID {
					continue
				}
				fetchStart := time.Now()
				err := sess.FetchRawPeek(ctx, uid, func(meta MessageMeta, raw io.Reader) error {
					_, ierr := m.engine.IngestLocal(ctx, archive.IngestRequest{
						AccountID:                 acc.ID,
						Raw:                       raw,
						Category:                  storage.CategorySent,
						IsSent:                    true,
						IsRead:                    true,
						IsStarred:                 meta.Flagged,
						InboxActive:               &falseVal,
						IMAPMailbox:               sentName,
						IMAPUIDValidity:           sentUIDValidity,
						IMAPUID:                   int64(uid),
						FallbackDateUTC:           meta.InternalDate,
						SkipTriage:                true,
						SkipWebhook:               true,
						BackfillIMAPCursorOnDedup: true,
						FinalStateOverride:        db.StateArchivedLocal,
					})
					return ierr
				})
				skip := m.shouldSkip(acc, sentName, sentUIDValidity, uid, err)
				if err != nil && !skip {
					stageErr := wrapIMAPStage("fetch Sent", err)
					m.logger.Warn("imap sync stage failed",
						"account_id", acc.ID,
						"stage", "fetch Sent",
						"mailbox", "Sent",
						"duration_ms", time.Since(fetchStart).Milliseconds(),
						"error_type", classifyIMAPError(stageErr),
					)
					return stageErr
				}
				sentLastUID = int64(uid)
				now := m.now().UTC()
				if err := db.UpdateAccountSyncCursor(ctx, m.store.DB(), acc.ID, uidValidity, lastUID, sentUIDValidity, sentLastUID, &now); err != nil {
					return err
				}
				if skip {
					m.recordSkip(acc.ID, sentName, sentUIDValidity, uid, err)
				}
			}
		}
	}

	now := m.now().UTC()
	if err := db.UpdateAccountSyncState(ctx, m.store.DB(), acc.ID, uidValidity, lastUID, sentUIDValidity, sentLastUID, "ok", &now, ""); err != nil {
		return err
	}
	m.logger.Info("imap sync stage",
		"account_id", acc.ID,
		"stage", "complete",
		"duration_ms", time.Since(passStart).Milliseconds(),
	)
	if autoArchivedAny {
		m.TriggerRemoteRemoval()
	}
	return nil
}

// AppendSent uploads a sent RFC 5322 message to the account's remote Sent mailbox via IMAP APPEND.
// Intended for optional, async, best-effort use on SMTP servers that do not auto-save Sent copies.
func (m *Manager) AppendSent(ctx context.Context, account *db.Account, raw []byte, date time.Time) error {
	if account == nil {
		return errors.New("account is required")
	}
	creds, err := m.resolver.Resolve(ctx, account)
	if err != nil {
		return err
	}
	sess, err := m.dialer.Dial(ctx, account, creds)
	if err != nil {
		return fmt.Errorf("dial imap for sent append: %w", err)
	}
	defer sess.Close()

	mailboxes, err := sess.ListMailboxes(ctx)
	if err != nil {
		return fmt.Errorf("list mailboxes for sent append: %w", err)
	}
	sentName, ok := FindSentMailbox(mailboxes)
	if !ok {
		return errors.New("remote Sent mailbox not found")
	}
	return sess.Append(ctx, sentName, bytes.NewReader(raw), int64(len(raw)), []string{`\Seen`}, date)
}

func isAuthInterventionError(err error, errClass string) bool {
	return errClass == "auth_failed" || errClass == "imap_unsafe_login" || isLikelyAuthError(err)
}

func isPersistentIMAPError(errClass string) bool {
	switch errClass {
	case "imap_no", "imap_bad", "imap_unsafe_login", "auth_failed", "oauth_refresh_failed":
		return true
	default:
		return false
	}
}

type imapStageError struct {
	stage string
	err   error
}

func (e *imapStageError) Error() string {
	if e == nil || e.err == nil {
		return ""
	}
	return fmt.Sprintf("%s: %v", e.stage, e.err)
}

func (e *imapStageError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

func wrapIMAPStage(stage string, err error) error {
	if err == nil {
		return nil
	}
	return &imapStageError{stage: stage, err: err}
}

func extractIMAPStage(err error) string {
	var se *imapStageError
	if errors.As(err, &se) {
		switch se.stage {
		case "dial/auth", "select INBOX", "search INBOX", "fetch INBOX",
			"list mailboxes", "select Sent", "search Sent", "fetch Sent",
			"idle INBOX", "noop", "resolve credentials":
			return se.stage
		}
	}
	return ""
}

// formatSafeIMAPError maps any IMAP/sync error strictly to an allowlisted stage prefix
// plus a fixed diagnostic class and summary. It never embeds raw upstream err.Error()
// text, preventing credentials, Basic Auth headers, URL userinfo, or JSON secrets from
// entering accounts.last_error or webhook outbox payloads.
func formatSafeIMAPError(err error) string {
	errClass := classifyIMAPError(err)
	var summary string
	switch errClass {
	case "imap_unsafe_login":
		summary = "imap_unsafe_login: mailbox policy rejected login (unsafe login)"
	case "auth_failed":
		summary = "auth_failed: IMAP authentication failed"
	case "oauth_refresh_failed":
		summary = "oauth_refresh_failed: OAuth token refresh failed"
	case "timeout":
		summary = "timeout: IMAP operation timed out"
	case "eof":
		summary = "eof: IMAP connection closed unexpectedly"
	case "tls":
		summary = "tls: TLS handshake or certificate verification failed"
	case "network":
		summary = "network: IMAP network connection failed"
	case "imap_no":
		summary = "imap_no: IMAP server rejected command (NO)"
	case "imap_bad":
		summary = "imap_bad: IMAP server rejected command (BAD)"
	case "imap_bye":
		summary = "imap_bye: IMAP server terminated session (BYE)"
	case "imap_error":
		summary = "imap_error: IMAP protocol error"
	case "truncated_fetch":
		summary = "truncated_fetch: message fetch was truncated"
	case "account_unconfigured":
		summary = "account_unconfigured: account credentials not configured"
	case "account_disabled":
		summary = "account_disabled: account is disabled"
	case "canceled":
		summary = "canceled: sync operation canceled"
	default:
		summary = "unknown: IMAP sync failed"
	}
	if stage := extractIMAPStage(err); stage != "" {
		return stage + ": " + summary
	}
	return summary
}

// classifyIMAPError extracts a safe, secret-free diagnostic class label from err
// (never returning raw credentials, tokens, message bodies, or generic *fmt.wrapError).
func classifyIMAPError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	if errors.Is(err, oauth.ErrRefreshFailed) {
		return "oauth_refresh_failed"
	}
	if errors.Is(err, ErrAccountDisabled) {
		return "account_disabled"
	}
	if errors.Is(err, ErrAccountUnconfigured) {
		return "account_unconfigured"
	}
	if errors.Is(err, errEmptyBody) {
		return "empty_body"
	}
	if errors.Is(err, ErrTruncatedFetch) {
		return "truncated_fetch"
	}

	low := strings.ToLower(err.Error())

	var imapErr *imap.Error
	if errors.As(err, &imapErr) {
		imapText := strings.ToLower(strings.TrimSpace(imapErr.Text))
		if strings.Contains(imapText, "unsafe login") || strings.Contains(low, "unsafe login") {
			return "imap_unsafe_login"
		}
		if imapErr.Code == imap.ResponseCodeAuthenticationFailed ||
			imapErr.Code == imap.ResponseCodeAuthorizationFailed ||
			isLikelyAuthError(err) {
			return "auth_failed"
		}
		switch imapErr.Type {
		case imap.StatusResponseTypeNo:
			return "imap_no"
		case imap.StatusResponseTypeBad:
			return "imap_bad"
		case imap.StatusResponseTypeBye:
			return "imap_bye"
		default:
			return "imap_error"
		}
	}

	if strings.Contains(low, "unsafe login") {
		return "imap_unsafe_login"
	}
	if isLikelyAuthError(err) {
		return "auth_failed"
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return "eof"
	}

	var (
		tlsRecErr    tls.RecordHeaderError
		tlsAlertErr  tls.AlertError
		x509Unknown  x509.UnknownAuthorityError
		x509Hostname x509.HostnameError
		x509Invalid  x509.CertificateInvalidError
	)
	if errors.As(err, &tlsRecErr) || errors.As(err, &tlsAlertErr) ||
		errors.As(err, &x509Unknown) || errors.As(err, &x509Hostname) || errors.As(err, &x509Invalid) ||
		strings.Contains(low, "tls:") || strings.Contains(low, "x509:") {
		return "tls"
	}

	var opErr *net.OpError
	var dnsErr *net.DNSError
	if errors.As(err, &opErr) || errors.As(err, &dnsErr) {
		return "network"
	}
	if strings.Contains(low, "eof") || strings.Contains(low, "closed") ||
		strings.Contains(low, "broken pipe") || strings.Contains(low, "connection reset") {
		return "eof"
	}
	return "unknown"
}

func isLikelyAuthError(err error) bool {
	if err == nil ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return false
	}
	s := strings.ToLower(err.Error())
	s = strings.TrimPrefix(s, "dial/auth:")
	return strings.Contains(s, "xoauth2 auth failed") ||
		strings.Contains(s, "auth failed") ||
		strings.Contains(s, "authentication failed") ||
		strings.Contains(s, "authenticationfailed") ||
		strings.Contains(s, "login failed") ||
		strings.Contains(s, "invalid credentials") ||
		strings.Contains(s, "unauthorized")
}
