package imapsync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"

	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/oauth"
)

var (
	// ErrAccountUnconfigured is returned when an account has no stored credentials or IMAP host.
	ErrAccountUnconfigured = errors.New("account credentials or IMAP host not configured")
	// ErrAccountDisabled is returned when an account has been disabled and credentials cleared.
	ErrAccountDisabled = errors.New("account is disabled")
	// ErrBindingGenMismatch blocks stale removal tasks if an account binding generation changed.
	ErrBindingGenMismatch = errors.New("message remote binding generation does not match account")
	// ErrBindingEmailMismatch blocks remote operations when resolved credentials disagree with account email.
	ErrBindingEmailMismatch = errors.New("resolved credential email does not match account email")
)

// CredentialResolver decrypts password credentials or obtains fresh OAuth2 access tokens for an account.
type CredentialResolver struct {
	cipher *crypto.Cipher
	oauth  *oauth.Manager
}

// NewCredentialResolver creates a resolver backed by AES-256-GCM cipher and OAuth2 manager.
func NewCredentialResolver(cipher *crypto.Cipher, oauthMgr *oauth.Manager) *CredentialResolver {
	return &CredentialResolver{
		cipher: cipher,
		oauth:  oauthMgr,
	}
}

// Resolve decrypts or refreshes runtime IMAP/API credentials for account.
func (r *CredentialResolver) Resolve(ctx context.Context, account *db.Account) (AuthCredentials, error) {
	if account == nil || strings.TrimSpace(account.IMAPHost) == "" || strings.TrimSpace(account.EncryptedCredentials) == "" {
		return AuthCredentials{}, ErrAccountUnconfigured
	}
	if strings.EqualFold(strings.TrimSpace(account.SyncStatus), "disabled") {
		return AuthCredentials{}, ErrAccountDisabled
	}

	authType := strings.ToLower(strings.TrimSpace(account.AuthType))
	if authType == "oauth2" {
		if r.oauth == nil {
			return AuthCredentials{}, errors.New("oauth manager is not configured")
		}
		tok, username, err := r.oauth.EnsureAccessToken(ctx, account.ID)
		if err != nil {
			return AuthCredentials{}, err
		}
		return AuthCredentials{
			AuthType:    "oauth2",
			Username:    username,
			AccessToken: tok,
		}, nil
	}

	if r.cipher == nil {
		return AuthCredentials{}, errors.New("credential cipher is not configured")
	}
	creds, err := r.cipher.DecryptCredentials(account.EncryptedCredentials)
	if err != nil {
		return AuthCredentials{}, fmt.Errorf("decrypt password credentials: %w", err)
	}
	username := strings.TrimSpace(creds.Username)
	if username == "" {
		username = strings.TrimSpace(account.Email)
	}
	if username == "" || creds.Password == "" {
		return AuthCredentials{}, ErrAccountUnconfigured
	}
	return AuthCredentials{
		AuthType: "password",
		Username: username,
		Password: creds.Password,
	}, nil
}

// RemoteCleaner implements archive.RemoteCleaner against real/fake IMAP sessions and Gmail REST API.
//   - Gmail remove_inbox_label uses ONLY Gmail REST API modify (removeLabelIds: ["INBOX"]) to preserve All Mail;
//     if X-GM-MSGID or OAuth2 token is unavailable, it strictly errors without falling back to EXPUNGE/Trash.
//   - Non-Gmail accounts use targeted UID EXPUNGE <uid> (or UID MOVE Trash when UIDPLUS is absent), NEVER parameterless EXPUNGE.
type RemoteCleaner struct {
	dialer        Dialer
	resolver      *CredentialResolver
	gmailModifier GmailLabelModifier
	messageDB     db.DBTX
}

// CleanerOption customizes a RemoteCleaner.
type CleanerOption func(*RemoteCleaner)

// WithMessageDB enables persistence of recovered Gmail message IDs.
func WithMessageDB(q db.DBTX) CleanerOption {
	return func(c *RemoteCleaner) { c.messageDB = q }
}

// WithGmailLabelModifier injects a custom Gmail REST API modifier (primarily for httptest.Server testing).
func WithGmailLabelModifier(m GmailLabelModifier) CleanerOption {
	return func(c *RemoteCleaner) {
		if m != nil {
			c.gmailModifier = m
		}
	}
}

// NewRemoteCleaner constructs an IMAP + Gmail API backed archive.RemoteCleaner.
func NewRemoteCleaner(dialer Dialer, resolver *CredentialResolver, opts ...CleanerOption) *RemoteCleaner {
	c := &RemoteCleaner{
		dialer:        dialer,
		resolver:      resolver,
		gmailModifier: NewHTTPGmailClient(nil, DefaultGmailAPIBaseURL),
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// RemoveFromInbox removes a locally verified archived message from the remote inbox
// according to account.RemoteRemoveMode (remove_inbox_label / expunge / move_trash).
func (c *RemoteCleaner) RemoveFromInbox(ctx context.Context, account *db.Account, msg *db.Message) error {
	if account == nil || msg == nil {
		return errors.New("account and message are required")
	}
	if msg.IsSent {
		return errors.New("refusing to remove Sent message from remote mailbox")
	}
	// P0-4 binding safety gates: refuse removal if account is disabled or binding generation changed.
	if strings.EqualFold(strings.TrimSpace(account.SyncStatus), "disabled") {
		return ErrAccountDisabled
	}
	if msg.RemoteBindingGen > 0 && account.RemoteBindingGen > 0 && msg.RemoteBindingGen != account.RemoteBindingGen {
		return fmt.Errorf("%w: msg_gen=%d account_gen=%d", ErrBindingGenMismatch, msg.RemoteBindingGen, account.RemoteBindingGen)
	}

	mode := strings.ToLower(strings.TrimSpace(account.RemoteRemoveMode))
	if mode == "" {
		mode = db.RemoteRemoveModeExpunge
	}

	// P0-2: Gmail remove_inbox_label MUST remove only INBOX via Gmail REST API modify,
	// NEVER falling back to \Deleted + EXPUNGE or MOVE Trash.
	if mode == db.RemoteRemoveModeRemoveInboxLabel {
		// Historical local-only Thunderbird mbox import (never had IMAP UID or remote_msg_id).
		id := strings.TrimSpace(msg.RemoteMsgID)
		if msg.IMAPUID <= 0 && strings.TrimSpace(msg.IMAPMailbox) == "" && id == "" {
			return nil
		}
		if id == "" && (msg.IMAPUID <= 0 || msg.IMAPUID > math.MaxUint32) {
			return ErrMissingGmailMsgID
		}
		if !strings.EqualFold(strings.TrimSpace(account.AuthType), "oauth2") {
			return fmt.Errorf("%w: account %q auth_type=%q", ErrGmailOAuthUnavailable, account.Name, account.AuthType)
		}
		authCreds, err := c.resolver.Resolve(ctx, account)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrGmailOAuthUnavailable, err)
		}
		if strings.TrimSpace(authCreds.AccessToken) == "" {
			return ErrGmailOAuthUnavailable
		}
		if err := verifyBindingEmailMatch(account, authCreds); err != nil {
			return err
		}
		if c.gmailModifier == nil {
			return errors.New("gmail label modifier is not configured")
		}
		if id == "" {
			id, err = c.recoverGmailID(ctx, account, msg, authCreds)
			if err != nil || id == "" {
				return err // Empty ID without an error means the UID is already absent.
			}
			if c.messageDB != nil {
				if err := db.BackfillRemoteMsgID(ctx, c.messageDB, msg, id); err != nil {
					slog.Warn("could not persist recovered X-GM-MSGID", "mailbox", msg.IMAPMailbox, "uid", msg.IMAPUID)
				}
			}
		}
		return c.gmailModifier.RemoveInboxLabel(ctx, authCreds.AccessToken, id)
	}

	// Historical locally-imported messages (e.g. Thunderbird mbox) have no IMAP UID -> nothing to remove remotely.
	if msg.IMAPUID <= 0 {
		return nil
	}

	authCreds, err := c.resolver.Resolve(ctx, account)
	if err != nil {
		return fmt.Errorf("resolve imap credentials for %s: %w", account.Name, err)
	}
	if err := verifyBindingEmailMatch(account, authCreds); err != nil {
		return err
	}

	sess, err := c.dialer.Dial(ctx, account, authCreds)
	if err != nil {
		return fmt.Errorf("dial imap for removal (%s): %w", account.Name, err)
	}
	defer sess.Close()

	mailbox := strings.TrimSpace(msg.IMAPMailbox)
	if mailbox == "" {
		mailbox = "INBOX"
	}
	status, err := sess.Select(ctx, mailbox, false)
	if err != nil {
		return fmt.Errorf("select mailbox %q: %w", mailbox, err)
	}
	if msg.IMAPUIDValidity > 0 && status.UIDValidity > 0 && int64(status.UIDValidity) != msg.IMAPUIDValidity {
		return fmt.Errorf("mailbox %q uidvalidity changed (expected %d, remote %d); refusing UID removal",
			mailbox, msg.IMAPUIDValidity, status.UIDValidity)
	}

	uid := uint32(msg.IMAPUID)
	exists, err := sess.UIDExists(ctx, uid)
	if err != nil {
		return fmt.Errorf("check UID %d existence: %w", uid, err)
	}
	if !exists {
		// Target UID already absent remotely -> idempotent success.
		return nil
	}

	switch mode {
	case db.RemoteRemoveModeExpunge:
		// Standard accounts (QQMail / Outlook / Purelymail):
		// Prefer targeted UID EXPUNGE <uid>; NEVER call parameterless EXPUNGE.
		// Safely degrade to UID MOVE to Trash when server lacks UIDPLUS.
		if sess.HasUIDPlus() {
			if err := sess.StoreDeleted(ctx, uid); err != nil {
				return err
			}
			return sess.UIDExpunge(ctx, uid)
		}
		return moveUIDToTrash(ctx, sess, uid)

	case db.RemoteRemoveModeMoveTrash:
		return moveUIDToTrash(ctx, sess, uid)

	default:
		return fmt.Errorf("unsupported remote_remove_mode %q", account.RemoteRemoveMode)
	}
}

// Only Gmail sessions need this extension. No body download or IMAP mutation is required.
type gmailIDFetcher interface {
	gmailMessageID(context.Context, uint32) (string, error)
}

func (c *RemoteCleaner) recoverGmailID(ctx context.Context, account *db.Account, msg *db.Message, auth AuthCredentials) (string, error) {
	sess, err := c.dialer.Dial(ctx, account, auth)
	if err != nil {
		return "", fmt.Errorf("%w: dial: %s", ErrMissingGmailMsgID, gmailLookupError(err))
	}
	defer sess.Close()

	mailbox := strings.TrimSpace(msg.IMAPMailbox)
	if mailbox == "" {
		mailbox = "INBOX"
	}
	status, err := sess.Select(ctx, mailbox, true)
	if err != nil {
		return "", fmt.Errorf("%w: examine: %s", ErrMissingGmailMsgID, gmailLookupError(err))
	}
	if msg.IMAPUIDValidity <= 0 || int64(status.UIDValidity) != msg.IMAPUIDValidity {
		return "", fmt.Errorf("%w (expected %d, remote %d)", errGmailUIDValidity, msg.IMAPUIDValidity, status.UIDValidity)
	}
	uid := uint32(msg.IMAPUID)
	exists, err := sess.UIDExists(ctx, uid)
	if err != nil {
		return "", fmt.Errorf("%w: UID search: %s", ErrMissingGmailMsgID, gmailLookupError(err))
	}
	if !exists {
		return "", nil
	}
	fetcher, ok := sess.(gmailIDFetcher)
	if !ok {
		return "", ErrMissingGmailMsgID
	}
	id, err := fetcher.gmailMessageID(ctx, uid)
	if errors.Is(err, errGmailUIDValidity) {
		return "", errGmailUIDValidity
	}
	if err != nil {
		return "", fmt.Errorf("%w: %s", ErrMissingGmailMsgID, gmailLookupError(err))
	}
	if _, err := FormatGmailMessageIDHex(id); err != nil {
		return "", ErrMissingGmailMsgID
	}
	return strings.TrimSpace(id), nil
}

func verifyBindingEmailMatch(account *db.Account, creds AuthCredentials) error {
	accEmail := strings.TrimSpace(account.Email)
	credUser := strings.TrimSpace(creds.Username)
	if accEmail != "" && credUser != "" && strings.Contains(credUser, "@") && !strings.EqualFold(accEmail, credUser) {
		return fmt.Errorf("%w: account=%s credential=%s", ErrBindingEmailMismatch, accEmail, credUser)
	}
	return nil
}

func moveUIDToTrash(ctx context.Context, sess IMAPSession, uid uint32) error {
	mailboxes, err := sess.ListMailboxes(ctx)
	if err != nil {
		return fmt.Errorf("list mailboxes to find Trash: %w", err)
	}
	trashName, ok := FindTrashMailbox(mailboxes)
	if !ok {
		return errors.New("cannot degrade to UID MOVE: remote Trash mailbox not found")
	}
	return sess.UIDMove(ctx, uid, trashName)
}
