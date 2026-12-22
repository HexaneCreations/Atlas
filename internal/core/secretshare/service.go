package secretshare

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/hexane/atlas/internal/platform/errs"
	"github.com/hexane/atlas/internal/platform/id"
)

// Service applies the rules around a [Store].
type Service struct {
	store    Store
	maxBytes int64
	now      func() time.Time
}

// NewService builds a service. A nil store means secret sharing is
// disabled: every call answers [ErrDisabled].
func NewService(store Store, maxBytes int64) *Service {
	return &Service{store: store, maxBytes: maxBytes, now: time.Now}
}

// MaxBytes is the configured limit on one secret's total size.
func (s *Service) MaxBytes() int64 { return s.maxBytes }

// SendInput is a secret as the sender submits it.
type SendInput struct {
	SenderUserID    string
	RecipientUserID string
	Kind            Kind
	// Name is the file's name, or the folder's for an archive. Sanitised.
	Name    string
	TTL     time.Duration
	Content []byte
}

// Send checks in and stores it.
func (s *Service) Send(ctx context.Context, in SendInput) (Share, error) {
	const op = "secretshare.Service.Send"
	if s.store == nil {
		return Share{}, ErrDisabled
	}
	if in.SenderUserID == "" || in.RecipientUserID == "" {
		return Share{}, errs.New(errs.CodeInvalidArgument, "a secret needs a sender and a recipient").WithOp(op)
	}
	if in.SenderUserID == in.RecipientUserID {
		return Share{}, errs.New(errs.CodeInvalidArgument, "you cannot send a secret to yourself").WithOp(op)
	}
	ttl := in.TTL
	if ttl == 0 {
		ttl = DefaultTTL
	}
	if !slices.Contains(AllowedTTLs, ttl) {
		return Share{}, errs.New(errs.CodeInvalidArgument, "the secret must expire after 1 hour, 24 hours, 3 days or 7 days").WithOp(op)
	}

	n := NewShare{
		ID: id.New(), SenderUserID: in.SenderUserID, RecipientUserID: in.RecipientUserID,
		Kind: in.Kind, Content: in.Content,
	}
	switch in.Kind {
	case KindFile:
		if int64(len(in.Content)) > s.maxBytes {
			return Share{}, ErrTooLarge(s.maxBytes)
		}
		n.Name = SanitizeName(in.Name, DefaultFileName)
		n.EntryCount, n.ContentBytes, n.RiskyType = 1, int64(len(in.Content)), IsRiskyName(n.Name)
	case KindArchive:
		// The zip framing adds well under 1 KiB per file on top of content.
		if int64(len(in.Content)) > s.maxBytes+int64(MaxEntries)*(2*MaxPathBytes+128)+eocdLen {
			return Share{}, ErrTooLarge(s.maxBytes)
		}
		info, err := CheckArchive(in.Content, s.maxBytes)
		if err != nil {
			return Share{}, err
		}
		name := SanitizeName(in.Name, DefaultArchiveName)
		if len(name) < 4 || !equalFoldSuffix(name, ".zip") {
			name = truncateUTF8(name, MaxNameBytes-4) + ".zip"
		}
		n.Name, n.EntryCount, n.ContentBytes, n.RiskyType = name, info.Files, info.ContentBytes, info.RiskyType
	default:
		return Share{}, errs.New(errs.CodeInvalidArgument, "kind must be file or archive").WithOp(op)
	}
	now := s.now().UTC()
	n.CreatedAt, n.ExpiresAt = now, now.Add(ttl)
	return s.store.Create(ctx, n)
}

func equalFoldSuffix(s, suffix string) bool {
	return len(s) >= len(suffix) && strings.EqualFold(s[len(s)-len(suffix):], suffix)
}

// Inbox lists the pending secrets sent to userID.
func (s *Service) Inbox(ctx context.Context, userID string) ([]Share, error) {
	if s.store == nil {
		return nil, ErrDisabled
	}
	return s.store.Inbox(ctx, userID, s.now().UTC())
}

// Sent lists the pending secrets userID sent.
func (s *Service) Sent(ctx context.Context, userID string) ([]Share, error) {
	if s.store == nil {
		return nil, ErrDisabled
	}
	return s.store.Sent(ctx, userID, s.now().UTC())
}

// Reveal opens a secret sent to userID, deleting it.
func (s *Service) Reveal(ctx context.Context, shareID, userID string) (Revealed, error) {
	if s.store == nil {
		return Revealed{}, ErrDisabled
	}
	if !validID(shareID) {
		return Revealed{}, ErrNotAvailable
	}
	return s.store.Reveal(ctx, shareID, userID, s.now().UTC())
}

// Revoke deletes a pending secret userID sent.
func (s *Service) Revoke(ctx context.Context, shareID, userID string) error {
	if s.store == nil {
		return ErrDisabled
	}
	if !validID(shareID) {
		return ErrNotAvailable
	}
	return s.store.Revoke(ctx, shareID, userID, s.now().UTC())
}

// History lists userID's audit rows, newest first.
func (s *Service) History(ctx context.Context, userID string, limit int) ([]AuditEntry, error) {
	if s.store == nil {
		return nil, ErrDisabled
	}
	return s.store.History(ctx, userID, limit)
}

// Recipients lists who userID can send a secret to.
func (s *Service) Recipients(ctx context.Context, userID string) ([]Recipient, error) {
	if s.store == nil {
		return nil, ErrDisabled
	}
	return s.store.Recipients(ctx, userID)
}

// Enabled reports whether secret sharing is configured.
func (s *Service) Enabled() bool { return s.store != nil }

// Sweep deletes expired secrets and old audit rows.
func (s *Service) Sweep(ctx context.Context) (SweepResult, error) {
	if s.store == nil {
		return SweepResult{}, nil
	}
	return s.store.Sweep(ctx, s.now().UTC())
}

func validID(v string) bool {
	if len(v) != id.Length {
		return false
	}
	for i := range len(v) {
		c := v[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
