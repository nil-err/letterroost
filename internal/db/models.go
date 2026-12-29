package db

import (
	"fmt"
	"time"
)

// Fixed-width UTC RFC3339 timestamp layout so SQLite lexicographical comparisons
// (ORDER BY date_utc DESC, next_retry_at <= ?) match chronological order exactly.
const TimeFormat = "2006-01-02T15:04:05.000000Z"

func FormatTime(t time.Time) string {
	return t.UTC().Format(TimeFormat)
}

func ParseTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(TimeFormat, s); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("parse timestamp %q: invalid RFC3339 format", s)
}

// Account sensitivity levels.
const (
	SensitivityPersonal = "personal"
	SensitivityWork     = "work"
)

// Archive trigger modes.
const (
	ArchiveTriggerManual = "manual"
	ArchiveTriggerAuto   = "auto"
)

// Remote inbox removal strategies per account.
const (
	RemoteRemoveModeRemoveInboxLabel = "remove_inbox_label"
	RemoteRemoveModeExpunge          = "expunge"
	RemoteRemoveModeMoveTrash        = "move_trash"
)

// 6-state anti-loss archive state machine values (plus failure retry state).
const (
	StateDiscovered         = "DISCOVERED"
	StateFetchedTemp        = "FETCHED_TEMP"
	StateArchivedLocal      = "ARCHIVED_LOCAL"
	StateArchiveRequested   = "ARCHIVE_REQUESTED"
	StateRemoteRemoving     = "REMOTE_REMOVING"
	StateRemoteRemoved      = "REMOTE_REMOVED"
	StateRemoteRemoveFailed = "REMOTE_REMOVE_FAILED"
)

// Folder kinds.
const (
	FolderKindSystem     = "system"
	FolderKindCollection = "collection"
	FolderKindLegacy     = "legacy"
)

// Webhook body redaction modes.
const (
	WebhookTargetTypeGeneric = "generic"
	WebhookTargetTypeSCMax   = "scmax"

	WebhookBodyModeFull         = "full"
	WebhookBodyModeSnippet200   = "snippet_200"
	WebhookBodyModeMetadataOnly = "metadata_only"
)

// Webhook Outbox delivery statuses.
const (
	DeliveryStatusPending    = "pending"
	DeliveryStatusDelivering = "delivering"
	DeliveryStatusDelivered  = "delivered"
	DeliveryStatusFailed     = "failed"
	DeliveryStatusDeadLetter = "dead_letter"
)

// Draft composition modes.
const (
	DraftModeCompose  = "compose"
	DraftModeReply    = "reply"
	DraftModeReplyAll = "reply_all"
	DraftModeForward  = "forward"
)

// Send idempotency states.
// Only 'failed' (definitive pre-DATA rejection/failure) may be reclaimed for a fresh SMTP send.
// Once SMTP DATA succeeds ('delivered_pending_archive') or its outcome is uncertain ('delivery_uncertain'),
// the idempotency key MUST NEVER trigger another SMTP delivery.
const (
	SendIdempotencySending                 = "sending"
	SendIdempotencyDeliveredPendingArchive = "delivered_pending_archive"
	SendIdempotencyDeliveryUncertain       = "delivery_uncertain"
	SendIdempotencySent                    = "sent"
	SendIdempotencyFailed                  = "failed"
)

// MCP outbound send quota states (decoupled from best-effort audit logs).
const (
	MCPSendQuotaReserved  = "reserved"
	MCPSendQuotaCommitted = "committed"
	MCPSendQuotaReleased  = "released"
)

// MigrationRecord represents a row in schema_migrations.
type MigrationRecord struct {
	Version   int
	Name      string
	AppliedAt time.Time
}

// Account represents a configured email account.
type Account struct {
	ID                     string
	Name                   string
	Email                  string
	ProviderType           string
	IMAPHost               string
	IMAPPort               int
	SMTPHost               string
	SMTPPort               int
	AuthType               string
	EncryptedCredentials   string
	Sensitivity            string
	ArchiveTrigger         string
	RemoteRemoveMode       string
	AllowCustomFrom        bool
	AllowedFromDomainsJSON string
	AppendSentIMAP         bool
	UIDValidity            int64
	LastUID                int64
	SentUIDValidity        int64
	SentLastUID            int64
	RemoteBindingGen       int64
	SyncStatus             string
	LastSyncAt             *time.Time
	LastError              string
	CreatedAt              time.Time
	UpdatedAt              time.Time
}

// AccountIdentity represents a configured sender identity or alias on an account.
type AccountIdentity struct {
	ID          string
	AccountID   string
	Email       string
	DisplayName string
	ReplyTo     string
	Signature   string
	IsDefault   bool
	CreatedAt   time.Time
}

// Message represents an archived or active email message indexed in SQLite.
type Message struct {
	ID                       string
	AccountID                string
	MessageIDHeader          string
	ThreadID                 string
	InReplyTo                string
	ReferencesJSON           string
	DeliveredTo              string
	XOriginalTo              string
	EnvelopeTo               string
	FromJSON                 string
	FromText                 string
	ToJSON                   string
	ToText                   string
	CCJSON                   string
	BCCJSON                  string
	Subject                  string
	Snippet                  string
	TextBody                 string
	TextBodyDerived          bool
	HTMLBody                 string
	DateUTC                  time.Time
	ReceivedAt               time.Time
	IsSent                   bool
	IsRead                   bool
	IsStarred                bool
	ArchiveRelPath           string
	ContentSHA256            string
	RawSize                  int64
	ParseWarning             string
	State                    string
	InboxActive              bool
	IMAPMailbox              string
	IMAPUIDValidity          int64
	IMAPUID                  int64
	RemoteMsgID              string
	RemoteBindingGen         int64
	RemoteRemovedAt          *time.Time
	RemoteRemoveError        string
	RemoteRemoveAttempts     int
	RemoteRemoveClaimToken   string
	RemoteRemoveClaimedUntil *time.Time
	NextRetryAt              *time.Time
	CreatedAt                time.Time
	UpdatedAt                time.Time
}

// Attachment represents metadata of a MIME attachment (binary remains in .eml).
type Attachment struct {
	ID            string
	MessageID     string
	PartID        string
	Filename      string
	ContentType   string
	Size          int64
	ContentID     string
	IsInline      bool
	ContentSHA256 string
}

// Folder represents a system, collection, or legacy folder in LetterRoost.
type Folder struct {
	ID         string
	Path       string
	Kind       string
	ParentPath string
	CreatedAt  time.Time
}

// FolderItem links a message to a processing/collection folder with its physical link path.
type FolderItem struct {
	FolderID          string
	MessageID         string
	CollectionRelPath string
	CopiedAt          time.Time
	Note              string
}

// TriageRule defines an automated rule applied during message ingestion.
type TriageRule struct {
	ID                   string
	Name                 string
	Enabled              bool
	Priority             int
	AccountID            string
	MatchFrom            string
	MatchTo              string
	MatchSubject         string
	ActionCopyFolderPath string
	ActionAutoArchive    bool
	CreatedAt            time.Time
}

// Draft represents an outbound draft message (supports two-phase approval for MCP).
type Draft struct {
	ID                     string
	AccountID              string
	FromAddress            string
	FromName               string
	ReplyTo                string
	Mode                   string
	ToJSON                 string
	CCJSON                 string
	BCCJSON                string
	Subject                string
	TextBody               string
	HTMLBody               string
	ReplyToMessageID       string
	InReplyTo              string
	ReferencesJSON         string
	ForwardSourceMessageID string
	ApprovalTokenHash      string
	ApprovalExpiresAt      *time.Time
	ApprovalContentDigest  string
	ApprovalApprovedAt     *time.Time
	CreatedBy              string
	CreatedAt              time.Time
	UpdatedAt              time.Time
}

// DraftAttachment represents an uploaded file or forwarded original attachment on a Draft.
type DraftAttachment struct {
	ID                 string
	DraftID            string
	Filename           string
	ContentType        string
	Size               int64
	StorageRelPath     string
	SourceMessageID    string
	SourceAttachmentID string
	ContentSHA256      string
	CreatedAt          time.Time
}

// SendIdempotencyRecord tracks in-flight, pending-archive, uncertain, and completed sends keyed by client idempotency_key.
type SendIdempotencyRecord struct {
	IdempotencyKey        string
	AccountID             string
	DraftID               string
	Status                string
	MessageID             string
	FromAddress           string
	MessageIDHeader       string
	PendingArchiveTmpPath string
	PendingBCCJSON        string
	PendingDateUTC        time.Time
	ErrorMessage          string
	CreatedAt             time.Time
	UpdatedAt             time.Time
}

// WebhookSubscription configures an Agent webhook endpoint and redaction policy.
type WebhookSubscription struct {
	TargetType          string
	SCMaxTagsJSON       string
	ID                  string
	Name                string
	URL                 string
	EncryptedSecret     string
	Enabled             bool
	EventsJSON          string
	AccountFilterJSON   string
	AccountExcludeJSON  string
	FolderFilterJSON    string
	KeywordFilter       string
	BodyMode            string
	IncludeWorkAccounts bool
	WorkBodyMode        string
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// WebhookDelivery represents an Outbox delivery task for a webhook event.
type WebhookDelivery struct {
	ID               string
	SubscriptionID   string
	EventID          string
	EventType        string
	MessageID        string
	AccountID        string
	PayloadJSON      string
	Status           string
	Attempts         int
	LastStatusCode   int
	LastError        string
	LastResponseBody string
	ClaimToken       string
	ClaimedUntil     *time.Time
	NextRetryAt      *time.Time
	DeliveredAt      *time.Time
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// WebhookDeliveryFilter controls paginated queries over webhook_deliveries.
type WebhookDeliveryFilter struct {
	SubscriptionID string
	Status         string
	EventType      string
	Limit          int
	Offset         int
}

// MCPToken represents a scoped personal access token for the /mcp endpoint.
type MCPToken struct {
	ID                      string
	Name                    string
	TokenHash               string
	TokenPrefix             string
	ScopesJSON              string
	AccountScopesJSON       string
	Enabled                 bool
	RateLimitPerHour        int
	RateLimitPerDay         int
	MaxRecipientsPerMessage int
	LastUsedAt              *time.Time
	ExpiresAt               *time.Time
	RevokedAt               *time.Time
	CreatedAt               time.Time
}

// MCPAuditLog records every MCP tool invocation and authorization decision.
type MCPAuditLog struct {
	ID              string
	TokenID         string
	ToolName        string
	AccountID       string
	MessageID       string
	ArgsSummaryJSON string
	Outcome         string
	ErrorMessage    string
	CreatedAt       time.Time
}

// MCPAuditLogFilter controls paginated queries over mcp_audit_logs.
type MCPAuditLogFilter struct {
	TokenID   string
	ToolName  string
	AccountID string
	Outcome   string
	Limit     int
	Offset    int
}

// OAuthState stores ephemeral PKCE state for an in-flight OAuth2 authorization flow.
type OAuthState struct {
	State         string
	AccountID     string
	Provider      string
	CodeVerifier  string
	RedirectURI   string
	ReturnBaseURL string
	ExpiresAt     time.Time
	CreatedAt     time.Time
}

// UnifiedNavCounts aggregates counts for the global navigation views.
type UnifiedNavCounts struct {
	Inbox       int `json:"inbox"`
	InboxUnread int `json:"inbox_unread"`
	Starred     int `json:"starred"`
	Drafts      int `json:"drafts"`
	Sent        int `json:"sent"`
	All         int `json:"all"`
	LegacyTemp  int `json:"legacy_temp"`
}

// FolderWithCount pairs a Folder with its linked message count.
type FolderWithCount struct {
	Folder
	MessageCount int
}

// AccountMonthCount aggregates non-sent archive message counts per account and YYYY-MM month.
type AccountMonthCount struct {
	AccountID string
	YearMonth string
	Count     int
}

// AccountCounts aggregates per-account message counts for navigation.
type AccountCounts struct {
	AccountID   string
	InboxCount  int
	SentCount   int
	TotalCount  int
	UnreadCount int
}

// NavMessageAggregates holds unified, per-account, and per-month counts computed in a single messages scan.
type NavMessageAggregates struct {
	Unified       *UnifiedNavCounts
	AccountCounts map[string]*AccountCounts
	MonthCounts   []AccountMonthCount
}

// SearchFilter controls message queries across FTS5 trigram / LIKE fallback and metadata filters.
type SearchFilter struct {
	Query             string
	AccountID         string
	AccountName       string
	AllowedAccountIDs []string
	From              string
	To                string
	FolderPath        string
	State             string
	InboxOnly         bool
	StarredOnly       bool
	SentOnly          bool
	IsSent            *bool
	LegacyTempOnly    bool
	ExcludeLegacyTemp bool
	HasAttachment     bool
	UnreadOnly        bool
	Month             string // YYYY-MM UTC month filter
	After             *time.Time
	Before            *time.Time
	Limit             int
	Offset            int
}

// DateReparseCandidate holds the fields required to verify an archived .eml and re-parse its Date header.
type DateReparseCandidate struct {
	ID             string
	ArchiveRelPath string
	ContentSHA256  string
	RawSize        int64
	DateUTCRaw     string
	ParseWarning   string
}

// FTSBackfillCandidate holds the fields required to verify an archived .eml and backfill
// searchable plain text for historical HTML-only messages.
type FTSBackfillCandidate struct {
	ID             string
	ArchiveRelPath string
	ContentSHA256  string
	RawSize        int64
	Snippet        string
}
