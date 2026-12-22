package app

import (
	"context"
	"log/slog"
	"sync"
	"time"

	coresecretshare "github.com/hexane/atlas/internal/core/secretshare"
	"github.com/hexane/atlas/internal/platform/postgres"
	"github.com/hexane/atlas/internal/platform/secretbox"
	storagesecretshare "github.com/hexane/atlas/internal/storage/secretshare"
)

// secretSweepInterval is how often expired secrets are deleted. A secret is
// unreadable from the moment it expires; the sweep removes its bytes.
const secretSweepInterval = 5 * time.Minute

// secretVacuumInterval is how often the secret tables are vacuumed, so
// deleted ciphertext does not linger in dead rows.
const secretVacuumInterval = time.Hour

// lazySecretStore builds the repository per call: the pool is only usable
// after it starts.
type lazySecretStore struct {
	pool *postgres.Pool
	key  *secretbox.Key
}

func (l lazySecretStore) repo() *storagesecretshare.Repository {
	return storagesecretshare.NewRepository(l.pool.DB(), l.key)
}

func (l lazySecretStore) Create(ctx context.Context, s coresecretshare.NewShare) (coresecretshare.Share, error) {
	return l.repo().Create(ctx, s)
}
func (l lazySecretStore) Inbox(ctx context.Context, userID string, now time.Time) ([]coresecretshare.Share, error) {
	return l.repo().Inbox(ctx, userID, now)
}
func (l lazySecretStore) Sent(ctx context.Context, userID string, now time.Time) ([]coresecretshare.Share, error) {
	return l.repo().Sent(ctx, userID, now)
}
func (l lazySecretStore) Reveal(ctx context.Context, shareID, userID string, now time.Time) (coresecretshare.Revealed, error) {
	return l.repo().Reveal(ctx, shareID, userID, now)
}
func (l lazySecretStore) Revoke(ctx context.Context, shareID, userID string, now time.Time) error {
	return l.repo().Revoke(ctx, shareID, userID, now)
}
func (l lazySecretStore) Sweep(ctx context.Context, now time.Time) (coresecretshare.SweepResult, error) {
	return l.repo().Sweep(ctx, now)
}
func (l lazySecretStore) History(ctx context.Context, userID string, limit int) ([]coresecretshare.AuditEntry, error) {
	return l.repo().History(ctx, userID, limit)
}
func (l lazySecretStore) Recipients(ctx context.Context, userID string) ([]coresecretshare.Recipient, error) {
	return l.repo().Recipients(ctx, userID)
}

// secretSweeper deletes expired secrets and old audit rows on a timer, and
// vacuums the secret tables. It starts only when a key is configured.
type secretSweeper struct {
	svc    *coresecretshare.Service
	vacuum func(context.Context) error
	logger *slog.Logger
	every  time.Duration

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newSecretSweeper(svc *coresecretshare.Service, store lazySecretStore, logger *slog.Logger) *secretSweeper {
	return &secretSweeper{
		svc: svc, logger: logger, every: secretSweepInterval,
		vacuum: func(ctx context.Context) error { return store.repo().Vacuum(ctx) },
	}
}

func (s *secretSweeper) Name() string { return "secretshare.sweeper" }

func (s *secretSweeper) Start(context.Context) error {
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.run(ctx)
	}()
	return nil
}

func (s *secretSweeper) Stop(context.Context) error {
	if s.cancel != nil {
		s.cancel()
	}
	s.wg.Wait()
	return nil
}

func (s *secretSweeper) run(ctx context.Context) {
	ticker := time.NewTicker(s.every)
	defer ticker.Stop()
	var lastVacuum time.Time
	for {
		s.sweep(ctx)
		if time.Since(lastVacuum) >= secretVacuumInterval {
			if err := s.vacuum(ctx); err != nil && ctx.Err() == nil {
				s.logger.WarnContext(ctx, "could not vacuum the secret tables", slog.String("error", err.Error()))
			}
			lastVacuum = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *secretSweeper) sweep(ctx context.Context) {
	res, err := s.svc.Sweep(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.logger.ErrorContext(ctx, "could not sweep expired secrets", slog.String("error", err.Error()))
		}
		return
	}
	if res.Expired > 0 || res.AuditDeleted > 0 {
		s.logger.InfoContext(ctx, "swept secrets", slog.Int64("expired", res.Expired), slog.Int64("audit_deleted", res.AuditDeleted))
	}
}
