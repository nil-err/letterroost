package imapsync

import (
	"context"
	"io"
	"strings"
	"time"

	"github.com/nil-err/letterroost/internal/db"
)

// AuthCredentials holds decrypted runtime authentication parameters for dialing an IMAP server.
type AuthCredentials struct {
	AuthType    string // "password" or "oauth2"
	Username    string
	Password    string
	AccessToken string
}

// MailboxInfo describes a remote IMAP mailbox and its SPECIAL-USE / RFC attributes.
type MailboxInfo struct {
	Name  string
	Attrs []string
}

// MailboxStatus describes the selected state of a remote IMAP mailbox.
type MailboxStatus struct {
	Name        string
	UIDValidity uint32
	UIDNext     uint32
	NumMessages uint32
}

// MessageMeta holds IMAP envelope/flag metadata returned alongside BODY.PEEK[].
type MessageMeta struct {
	UID          uint32
	RemoteMsgID  string // Gmail X-GM-MSGID (64-bit unsigned decimal string) when available
	Seen         bool
	Flagged      bool
	InternalDate time.Time
}

// IdleEvent signals a unilateral mailbox change or error while idling.
type IdleEvent struct {
	MailboxUpdated bool
	Err            error
}

// IMAPSession abstracts a single authenticated IMAP connection.
// Both the production go-imap/v2 adapter and high-fidelity fake sessions implement this interface.
type IMAPSession interface {
	HasUIDPlus() bool
	HasMove() bool
	HasIdle() bool
	ListMailboxes(ctx context.Context) ([]MailboxInfo, error)
	Select(ctx context.Context, mailbox string, readOnly bool) (*MailboxStatus, error)
	UIDSearchSince(ctx context.Context, minUID uint32) ([]uint32, error)
	UIDExists(ctx context.Context, uid uint32) (bool, error)
	// FetchRawPeek MUST fetch strictly using BODY.PEEK[] (never setting \Seen) and stream bytes to handle.
	FetchRawPeek(ctx context.Context, uid uint32, handle func(meta MessageMeta, raw io.Reader) error) error
	// StoreDeleted executes UID STORE <uid> +FLAGS.SILENT (\Deleted).
	StoreDeleted(ctx context.Context, uid uint32) error
	// UIDExpunge executes targeted UID EXPUNGE <uid> (never parameterless EXPUNGE).
	UIDExpunge(ctx context.Context, uid uint32) error
	// UIDMove executes UID MOVE <uid> <destMailbox>.
	UIDMove(ctx context.Context, uid uint32, destMailbox string) error
	// Append uploads a message literal to mailbox (used only for opt-in Sent IMAP APPEND).
	Append(ctx context.Context, mailbox string, r io.Reader, size int64, flags []string, date time.Time) error
	// Idle enters IMAP IDLE and returns a notification channel plus a stop function.
	Idle(ctx context.Context) (<-chan IdleEvent, func() error, error)
	Noop(ctx context.Context) error
	Close() error
}

// Dialer establishes and authenticates an IMAPSession for an account.
type Dialer interface {
	Dial(ctx context.Context, account *db.Account, auth AuthCredentials) (IMAPSession, error)
}

func mailboxHasAttr(mb MailboxInfo, want string) bool {
	for _, a := range mb.Attrs {
		if strings.EqualFold(strings.TrimSpace(a), want) {
			return true
		}
	}
	return false
}

func mailboxSelectable(mb MailboxInfo) bool {
	return !mailboxHasAttr(mb, `\Noselect`) && !mailboxHasAttr(mb, `\NonExistent`)
}

// FindSentMailbox identifies the remote Sent mailbox using \Sent SPECIAL-USE attribute first,
// then falling back to well-known Gmail / QQMail / Outlook / Purelymail names.
func FindSentMailbox(mailboxes []MailboxInfo) (string, bool) {
	for _, mb := range mailboxes {
		if mailboxSelectable(mb) && mailboxHasAttr(mb, `\Sent`) {
			return mb.Name, true
		}
	}
	candidates := []string{
		"[Gmail]/Sent Mail",
		"Sent",
		"Sent Messages",
		"Sent Items",
		"已发送",
		"INBOX.Sent",
		"INBOX/Sent",
	}
	for _, cand := range candidates {
		for _, mb := range mailboxes {
			if mailboxSelectable(mb) && strings.EqualFold(strings.TrimSpace(mb.Name), cand) {
				return mb.Name, true
			}
		}
	}
	return "", false
}

// FindTrashMailbox identifies the remote Trash mailbox using \Trash SPECIAL-USE attribute first,
// then falling back to standard Trash mailbox names across providers.
func FindTrashMailbox(mailboxes []MailboxInfo) (string, bool) {
	for _, mb := range mailboxes {
		if mailboxSelectable(mb) && mailboxHasAttr(mb, `\Trash`) {
			return mb.Name, true
		}
	}
	candidates := []string{
		"[Gmail]/Trash",
		"[Gmail]/Bin",
		"Trash",
		"Deleted Messages",
		"Deleted Items",
		"已删除",
		"INBOX.Trash",
		"INBOX/Trash",
	}
	for _, cand := range candidates {
		for _, mb := range mailboxes {
			if mailboxSelectable(mb) && strings.EqualFold(strings.TrimSpace(mb.Name), cand) {
				return mb.Name, true
			}
		}
	}
	return "", false
}
