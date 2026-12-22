// Package secretshare is the Secrets page domain: one Atlas user hands one
// or more files, or a folder, to one other Atlas user, who can open it
// exactly once before it expires.
//
// A folder or several files arrive as one stored (uncompressed) zip built in
// the browser. The server never extracts it: [CheckArchive] reads only the
// zip's directory structure to enforce the limits, and the bytes are kept
// and served as they came.
package secretshare

import (
	"context"
	"time"

	"github.com/hexane/atlas/internal/platform/errs"
)

// Kind is the shape of a secret's bytes.
type Kind string

const (
	// KindFile is one file, stored as is.
	KindFile Kind = "file"
	// KindArchive is a stored zip of several files or a folder.
	KindArchive Kind = "archive"
)

// Limits on one secret. The database enforces the same bounds
// (migrations/0029_secret_shares.sql).
const (
	MaxEntries   = 256
	MaxDepth     = 8
	MaxPathBytes = 255
	// MaxNameBytes bounds a sanitised download name.
	MaxNameBytes = 128
)

// Quotas on pending secrets.
const (
	MaxPendingPerSender    = 10
	MaxPendingPerRecipient = 20
	MaxPendingTotal        = 200
	MaxStoredBytesTotal    = 500 << 20
)

// Lifetimes a sender may choose.
const (
	DefaultTTL = 24 * time.Hour
	MaxTTL     = 7 * 24 * time.Hour
)

// AllowedTTLs are the expiry choices: 1 h, 24 h, 3 d and 7 d.
var AllowedTTLs = []time.Duration{time.Hour, 24 * time.Hour, 72 * time.Hour, MaxTTL}

// AuditSystemActor is the actor recorded for an expiry.
const AuditSystemActor = "system"

// Audit actions.
const (
	AuditCreated  = "created"
	AuditRevealed = "revealed"
	AuditRevoked  = "revoked"
	AuditExpired  = "expired"
)

// ErrNotAvailable is the single answer for a secret the caller cannot open
// or revoke: unknown, someone else's, already revealed, revoked or expired.
// One error, so the response never tells which.
var ErrNotAvailable = errs.New(errs.CodeNotFound, "This secret is not available")

// ErrDisabled means no encryption key is configured.
var ErrDisabled = errs.New(errs.CodeUnavailable, "secret sharing is disabled: no encryption key is configured")

// Quota errors carry a "reason" detail the UI can branch on.
var (
	ErrSenderQuota    = errs.New(errs.CodeFailedPrecondition, "you already have %d secrets waiting to be opened", MaxPendingPerSender).WithDetail("reason", "sender_quota")
	ErrRecipientQuota = errs.New(errs.CodeFailedPrecondition, "this person already has %d secrets waiting to be opened", MaxPendingPerRecipient).WithDetail("reason", "recipient_quota")
	ErrGlobalQuota    = errs.New(errs.CodeFailedPrecondition, "Atlas is holding too many unopened secrets; try again later").WithDetail("reason", "global_quota")
	ErrNoRecipient    = errs.New(errs.CodeInvalidArgument, "that person cannot receive secrets").WithDetail("reason", "recipient")
)

// Share is a pending secret's metadata, as its sender or recipient sees it.
type Share struct {
	ID                string
	SenderUserID      string
	SenderUsername    string
	RecipientUserID   string
	RecipientUsername string
	Kind              Kind
	Name              string
	EntryCount        int
	ContentBytes      int64
	RiskyType         bool
	CreatedAt         time.Time
	ExpiresAt         time.Time
}

// NewShare is a checked secret ready to store.
type NewShare struct {
	ID              string
	SenderUserID    string
	RecipientUserID string
	Kind            Kind
	Name            string
	EntryCount      int
	ContentBytes    int64
	RiskyType       bool
	Content         []byte
	CreatedAt       time.Time
	ExpiresAt       time.Time
}

// Revealed is an opened secret. Its row is already gone.
type Revealed struct {
	Share   Share
	Content []byte
}

// AuditEntry is one audit row: metadata only.
type AuditEntry struct {
	ID              string
	ShareID         string
	Action          string
	ActorUserID     string
	SenderUserID    string
	RecipientUserID string
	Kind            Kind
	EntryCount      int
	ContentBytes    int64
	ExpiresAt       time.Time
	CreatedAt       time.Time
}

// SweepResult reports one sweep.
type SweepResult struct {
	Expired      int64
	AuditDeleted int64
}

// AuditRetention is how long audit rows are kept.
const AuditRetention = 180 * 24 * time.Hour

// Store persists secrets. Implemented by internal/storage/secretshare.
type Store interface {
	// Create stores s and its 'created' audit row in one transaction,
	// enforcing the quotas and that the recipient exists and is enabled.
	Create(ctx context.Context, s NewShare) (Share, error)
	// Inbox lists the pending secrets sent to userID, newest first.
	Inbox(ctx context.Context, userID string, now time.Time) ([]Share, error)
	// Sent lists the pending secrets userID sent, newest first.
	Sent(ctx context.Context, userID string, now time.Time) ([]Share, error)
	// Reveal returns the secret and deletes it in the same transaction. Of
	// two concurrent calls exactly one succeeds; the other gets
	// [ErrNotAvailable].
	Reveal(ctx context.Context, shareID, recipientUserID string, now time.Time) (Revealed, error)
	// Revoke deletes a pending secret its sender sent.
	Revoke(ctx context.Context, shareID, senderUserID string, now time.Time) error
	// Sweep deletes expired secrets, recording each, and audit rows older
	// than [AuditRetention].
	Sweep(ctx context.Context, now time.Time) (SweepResult, error)
	// History lists userID's audit rows as sender or recipient, newest first.
	History(ctx context.Context, userID string, limit int) ([]AuditEntry, error)
	// Recipients lists the enabled users other than userID who hold
	// secrets.share, by username.
	Recipients(ctx context.Context, userID string) ([]Recipient, error)
}

// Recipient is a user a secret can be sent to.
type Recipient struct {
	UserID   string
	Username string
}
