// Package secretshare is the PostgreSQL store for one-time secrets (see
// internal/core/secretshare and migrations/0029_secret_shares.sql).
package secretshare

import (
	"context"
	"errors"
	"fmt"
	"time"

	coresecretshare "github.com/hexane/atlas/internal/core/secretshare"
	"github.com/hexane/atlas/internal/platform/errs"
	"github.com/hexane/atlas/internal/platform/id"
	"github.com/hexane/atlas/internal/platform/secretbox"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// holdsSecretsShare is true when user u holds secrets.share through any
// active grant, fleet-wide or on a single node: sharing is between people,
// not about a node. EXISTS keeps a user with several grants to one row.
const holdsSecretsShare = `
	SELECT 1 FROM user_node_roles unr
	JOIN role_permissions rp ON rp.role_name = unr.role_name
	WHERE unr.user_id = u.id AND unr.revoked_at IS NULL
	  AND rp.permission_key = 'secrets.share'`

// recipientQuery matches user $1 if a secret may be sent to them.
const recipientQuery = `SELECT 1 FROM users u WHERE u.id = $1 AND u.disabled_at IS NULL AND EXISTS (` + holdsSecretsShare + `)`

// createLock serialises creates so the quota counts cannot race.
const createLock = "secretshare.create"

// Repository reads and writes the secret share tables. Names and bytes are
// sealed with key, bound to the share id, sender and recipient. A nil key
// refuses every call rather than storing plaintext. Rows sealed under
// another key are invisible until they expire.
type Repository struct {
	pool *pgxpool.Pool
	key  *secretbox.Key
}

// NewRepository builds a repository over a started pool.
func NewRepository(pool *pgxpool.Pool, key *secretbox.Key) *Repository {
	return &Repository{pool: pool, key: key}
}

func blobAAD(shareID, sender, recipient string) []byte {
	return []byte("secretshare:v1:" + shareID + ":" + sender + ":" + recipient)
}

func nameAAD(shareID string) []byte { return []byte("secretshare:name:v1:" + shareID) }

// Create implements [coresecretshare.Store].
func (r *Repository) Create(ctx context.Context, s coresecretshare.NewShare) (coresecretshare.Share, error) {
	const op = "secretshare.Repository.Create"
	if r.key == nil {
		return coresecretshare.Share{}, coresecretshare.ErrDisabled
	}
	unavailable := func(err error) error {
		return errs.Wrap(err, errs.CodeUnavailable, "could not store the secret").WithOp(op)
	}

	blob, err := r.key.Seal(s.Content, blobAAD(s.ID, s.SenderUserID, s.RecipientUserID))
	if err != nil {
		return coresecretshare.Share{}, errs.New(errs.CodeInternal, "could not encrypt the secret").WithOp(op)
	}
	name, err := r.key.Seal([]byte(s.Name), nameAAD(s.ID))
	if err != nil {
		return coresecretshare.Share{}, errs.New(errs.CodeInternal, "could not encrypt the secret").WithOp(op)
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return coresecretshare.Share{}, unavailable(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, createLock); err != nil {
		return coresecretshare.Share{}, unavailable(err)
	}

	var recipientOK bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (`+recipientQuery+`)`, s.RecipientUserID).Scan(&recipientOK); err != nil {
		return coresecretshare.Share{}, unavailable(err)
	}
	if !recipientOK {
		return coresecretshare.Share{}, coresecretshare.ErrNoRecipient
	}

	var bySender, byRecipient, total, storedBytes int64
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE sender_user_id = $1 AND key_id = $4),
		       count(*) FILTER (WHERE recipient_user_id = $2 AND key_id = $4),
		       count(*),
		       COALESCE(sum(stored_bytes), 0)
		FROM secret_shares WHERE expires_at > $3`,
		s.SenderUserID, s.RecipientUserID, s.CreatedAt, r.key.ID()).Scan(&bySender, &byRecipient, &total, &storedBytes); err != nil {
		return coresecretshare.Share{}, unavailable(err)
	}
	switch {
	case bySender >= coresecretshare.MaxPendingPerSender:
		return coresecretshare.Share{}, coresecretshare.ErrSenderQuota
	case byRecipient >= coresecretshare.MaxPendingPerRecipient:
		return coresecretshare.Share{}, coresecretshare.ErrRecipientQuota
	case total >= coresecretshare.MaxPendingTotal,
		storedBytes+int64(len(blob.Ciphertext)) > coresecretshare.MaxStoredBytesTotal:
		return coresecretshare.Share{}, coresecretshare.ErrGlobalQuota
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO secret_shares (id, sender_user_id, recipient_user_id, kind, entry_count, content_bytes,
			stored_bytes, risky_type, name_ciphertext, key_id, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		s.ID, s.SenderUserID, s.RecipientUserID, string(s.Kind), s.EntryCount, s.ContentBytes,
		len(blob.Ciphertext), s.RiskyType, name.Ciphertext, r.key.ID(), s.CreatedAt, s.ExpiresAt); err != nil {
		return coresecretshare.Share{}, unavailable(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO secret_share_blobs (share_id, ciphertext) VALUES ($1, $2)`,
		s.ID, blob.Ciphertext); err != nil {
		return coresecretshare.Share{}, unavailable(err)
	}
	if err := insertAudit(ctx, tx, coresecretshare.AuditCreated, s.SenderUserID, auditRow{
		shareID: s.ID, sender: s.SenderUserID, recipient: s.RecipientUserID, kind: string(s.Kind),
		entries: s.EntryCount, bytes: s.ContentBytes, expiresAt: s.ExpiresAt,
	}, s.CreatedAt); err != nil {
		return coresecretshare.Share{}, unavailable(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return coresecretshare.Share{}, unavailable(err)
	}
	return coresecretshare.Share{
		ID: s.ID, SenderUserID: s.SenderUserID, RecipientUserID: s.RecipientUserID, Kind: s.Kind, Name: s.Name,
		EntryCount: s.EntryCount, ContentBytes: s.ContentBytes, RiskyType: s.RiskyType,
		CreatedAt: s.CreatedAt, ExpiresAt: s.ExpiresAt,
	}, nil
}

type auditRow struct {
	shareID, sender, recipient, kind string
	entries                          int
	bytes                            int64
	expiresAt                        time.Time
}

func insertAudit(ctx context.Context, tx pgx.Tx, action, actor string, a auditRow, now time.Time) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO secret_share_audit (id, share_id, action, actor_user_id, sender_user_id, recipient_user_id,
			kind, entry_count, content_bytes, expires_at, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		id.New(), a.shareID, action, actor, a.sender, a.recipient, a.kind, a.entries, a.bytes, a.expiresAt, now)
	return err
}

const shareColumns = `s.id, s.sender_user_id, COALESCE(su.username, ''), s.recipient_user_id, COALESCE(ru.username, ''),
	s.kind, s.name_ciphertext, s.entry_count, s.content_bytes, s.risky_type, s.created_at, s.expires_at`

const shareFrom = ` FROM secret_shares s
	LEFT JOIN users su ON su.id = s.sender_user_id
	LEFT JOIN users ru ON ru.id = s.recipient_user_id`

func (r *Repository) scanShare(row pgx.Row) (coresecretshare.Share, error) {
	var s coresecretshare.Share
	var kind string
	var name []byte
	if err := row.Scan(&s.ID, &s.SenderUserID, &s.SenderUsername, &s.RecipientUserID, &s.RecipientUsername,
		&kind, &name, &s.EntryCount, &s.ContentBytes, &s.RiskyType, &s.CreatedAt, &s.ExpiresAt); err != nil {
		return s, err
	}
	s.Kind = coresecretshare.Kind(kind)
	plain, err := r.key.Open(secretbox.Sealed{KeyID: r.key.ID(), Ciphertext: name}, nameAAD(s.ID))
	if err != nil {
		return s, fmt.Errorf("open name: %w", err)
	}
	s.Name = string(plain)
	return s, nil
}

func (r *Repository) list(ctx context.Context, op, column, userID string, now time.Time) ([]coresecretshare.Share, error) {
	if r.key == nil {
		return nil, coresecretshare.ErrDisabled
	}
	rows, err := r.pool.Query(ctx, `SELECT `+shareColumns+shareFrom+`
		WHERE s.`+column+` = $1 AND s.expires_at > $2 AND s.key_id = $3
		ORDER BY s.created_at DESC, s.id DESC`, userID, now, r.key.ID())
	if err != nil {
		return nil, errs.Wrap(err, errs.CodeUnavailable, "could not list secrets").WithOp(op)
	}
	defer rows.Close()
	out := []coresecretshare.Share{}
	for rows.Next() {
		s, err := r.scanShare(rows)
		if err != nil {
			return nil, errs.Wrap(err, errs.CodeInternal, "could not read a secret").WithOp(op)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, errs.Wrap(err, errs.CodeUnavailable, "could not list secrets").WithOp(op)
	}
	return out, nil
}

// Inbox implements [coresecretshare.Store].
func (r *Repository) Inbox(ctx context.Context, userID string, now time.Time) ([]coresecretshare.Share, error) {
	return r.list(ctx, "secretshare.Repository.Inbox", "recipient_user_id", userID, now)
}

// Sent implements [coresecretshare.Store].
func (r *Repository) Sent(ctx context.Context, userID string, now time.Time) ([]coresecretshare.Share, error) {
	return r.list(ctx, "secretshare.Repository.Sent", "sender_user_id", userID, now)
}

// Reveal implements [coresecretshare.Store]. The row lock makes a second
// concurrent Reveal (or a Revoke) wait, then find no row. A secret that
// fails to decrypt is left in place.
func (r *Repository) Reveal(ctx context.Context, shareID, recipientUserID string, now time.Time) (coresecretshare.Revealed, error) {
	const op = "secretshare.Repository.Reveal"
	if r.key == nil {
		return coresecretshare.Revealed{}, coresecretshare.ErrDisabled
	}
	unavailable := func(err error) error {
		return errs.Wrap(err, errs.CodeUnavailable, "could not open the secret").WithOp(op)
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return coresecretshare.Revealed{}, unavailable(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	s, err := r.scanShare(tx.QueryRow(ctx, `SELECT `+shareColumns+shareFrom+`
		WHERE s.id = $1 AND s.recipient_user_id = $2 AND s.expires_at > $3 AND s.key_id = $4
		FOR UPDATE OF s`, shareID, recipientUserID, now, r.key.ID()))
	if errors.Is(err, pgx.ErrNoRows) {
		return coresecretshare.Revealed{}, coresecretshare.ErrNotAvailable
	}
	if err != nil {
		return coresecretshare.Revealed{}, errs.Wrap(err, errs.CodeInternal, "could not open the secret").WithOp(op)
	}

	var ciphertext []byte
	if err := tx.QueryRow(ctx, `SELECT ciphertext FROM secret_share_blobs WHERE share_id = $1`, shareID).Scan(&ciphertext); err != nil {
		return coresecretshare.Revealed{}, errs.Wrap(err, errs.CodeInternal, "could not open the secret").WithOp(op)
	}
	content, err := r.key.Open(secretbox.Sealed{KeyID: r.key.ID(), Ciphertext: ciphertext},
		blobAAD(s.ID, s.SenderUserID, s.RecipientUserID))
	if err != nil {
		return coresecretshare.Revealed{}, errs.Wrap(err, errs.CodeInternal, "could not decrypt the secret").WithOp(op)
	}

	if _, err := tx.Exec(ctx, `DELETE FROM secret_shares WHERE id = $1`, shareID); err != nil {
		return coresecretshare.Revealed{}, unavailable(err)
	}
	if err := insertAudit(ctx, tx, coresecretshare.AuditRevealed, recipientUserID, auditRowOf(s), now); err != nil {
		return coresecretshare.Revealed{}, unavailable(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return coresecretshare.Revealed{}, unavailable(err)
	}
	return coresecretshare.Revealed{Share: s, Content: content}, nil
}

func auditRowOf(s coresecretshare.Share) auditRow {
	return auditRow{shareID: s.ID, sender: s.SenderUserID, recipient: s.RecipientUserID, kind: string(s.Kind),
		entries: s.EntryCount, bytes: s.ContentBytes, expiresAt: s.ExpiresAt}
}

// Revoke implements [coresecretshare.Store].
func (r *Repository) Revoke(ctx context.Context, shareID, senderUserID string, now time.Time) error {
	const op = "secretshare.Repository.Revoke"
	if r.key == nil {
		return coresecretshare.ErrDisabled
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return errs.Wrap(err, errs.CodeUnavailable, "could not revoke the secret").WithOp(op)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	var a auditRow
	err = tx.QueryRow(ctx, `
		DELETE FROM secret_shares
		WHERE id = $1 AND sender_user_id = $2 AND expires_at > $3
		RETURNING id, sender_user_id, recipient_user_id, kind, entry_count, content_bytes, expires_at`,
		shareID, senderUserID, now).Scan(&a.shareID, &a.sender, &a.recipient, &a.kind, &a.entries, &a.bytes, &a.expiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return coresecretshare.ErrNotAvailable
	}
	if err != nil {
		return errs.Wrap(err, errs.CodeUnavailable, "could not revoke the secret").WithOp(op)
	}
	if err := insertAudit(ctx, tx, coresecretshare.AuditRevoked, senderUserID, a, now); err != nil {
		return errs.Wrap(err, errs.CodeUnavailable, "could not revoke the secret").WithOp(op)
	}
	if err := tx.Commit(ctx); err != nil {
		return errs.Wrap(err, errs.CodeUnavailable, "could not revoke the secret").WithOp(op)
	}
	return nil
}

// Sweep implements [coresecretshare.Store]. Expired secrets under any key
// are deleted, each with its 'expired' audit row in the same statement.
func (r *Repository) Sweep(ctx context.Context, now time.Time) (coresecretshare.SweepResult, error) {
	const op = "secretshare.Repository.Sweep"
	var res coresecretshare.SweepResult
	err := r.pool.QueryRow(ctx, `
		WITH gone AS (
			DELETE FROM secret_shares WHERE expires_at <= $1
			RETURNING id, sender_user_id, recipient_user_id, kind, entry_count, content_bytes, expires_at
		), logged AS (
			INSERT INTO secret_share_audit (id, share_id, action, actor_user_id, sender_user_id, recipient_user_id,
				kind, entry_count, content_bytes, expires_at, created_at)
			SELECT gen_random_uuid()::text, id, $2, $3, sender_user_id, recipient_user_id,
				kind, entry_count, content_bytes, expires_at, $1
			FROM gone
			ON CONFLICT DO NOTHING
			RETURNING 1
		)
		SELECT count(*) FROM gone`, now, coresecretshare.AuditExpired, coresecretshare.AuditSystemActor).Scan(&res.Expired)
	if err != nil {
		return res, errs.Wrap(err, errs.CodeUnavailable, "could not delete expired secrets").WithOp(op)
	}
	tag, err := r.pool.Exec(ctx, `DELETE FROM secret_share_audit WHERE created_at < $1`, now.Add(-coresecretshare.AuditRetention))
	if err != nil {
		return res, errs.Wrap(err, errs.CodeUnavailable, "could not delete old secret audit rows").WithOp(op)
	}
	res.AuditDeleted = tag.RowsAffected()
	return res, nil
}

// Vacuum reclaims the space deleted secrets leave behind, so their
// ciphertext does not linger in dead tuples. Must run outside a transaction.
func (r *Repository) Vacuum(ctx context.Context) error {
	if _, err := r.pool.Exec(ctx, `VACUUM secret_share_blobs, secret_shares`); err != nil {
		return errs.Wrap(err, errs.CodeUnavailable, "could not vacuum the secret tables").WithOp("secretshare.Repository.Vacuum")
	}
	return nil
}

// History implements [coresecretshare.Store].
func (r *Repository) History(ctx context.Context, userID string, limit int) ([]coresecretshare.AuditEntry, error) {
	const op = "secretshare.Repository.History"
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := r.pool.Query(ctx, `
		SELECT id, share_id, action, actor_user_id, sender_user_id, recipient_user_id, kind, entry_count,
			content_bytes, expires_at, created_at
		FROM secret_share_audit
		WHERE sender_user_id = $1 OR recipient_user_id = $1
		ORDER BY created_at DESC, id DESC LIMIT $2`, userID, limit)
	if err != nil {
		return nil, errs.Wrap(err, errs.CodeUnavailable, "could not list secret history").WithOp(op)
	}
	defer rows.Close()
	out := []coresecretshare.AuditEntry{}
	for rows.Next() {
		var e coresecretshare.AuditEntry
		var kind string
		if err := rows.Scan(&e.ID, &e.ShareID, &e.Action, &e.ActorUserID, &e.SenderUserID, &e.RecipientUserID,
			&kind, &e.EntryCount, &e.ContentBytes, &e.ExpiresAt, &e.CreatedAt); err != nil {
			return nil, errs.Wrap(err, errs.CodeUnavailable, "could not read secret history").WithOp(op)
		}
		e.Kind = coresecretshare.Kind(kind)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, errs.Wrap(err, errs.CodeUnavailable, "could not list secret history").WithOp(op)
	}
	return out, nil
}

// Recipients implements [coresecretshare.Store]: enabled users other than
// userID holding secrets.share fleet-wide, the same check the API applies.
func (r *Repository) Recipients(ctx context.Context, userID string) ([]coresecretshare.Recipient, error) {
	const op = "secretshare.Repository.Recipients"
	rows, err := r.pool.Query(ctx, `
		SELECT u.id, u.username FROM users u
		WHERE u.id <> $1 AND u.disabled_at IS NULL AND EXISTS (`+holdsSecretsShare+`)
		ORDER BY lower(u.username)`, userID)
	if err != nil {
		return nil, errs.Wrap(err, errs.CodeUnavailable, "could not list recipients").WithOp(op)
	}
	defer rows.Close()
	out := []coresecretshare.Recipient{}
	for rows.Next() {
		var rc coresecretshare.Recipient
		if err := rows.Scan(&rc.UserID, &rc.Username); err != nil {
			return nil, errs.Wrap(err, errs.CodeUnavailable, "could not read a recipient").WithOp(op)
		}
		out = append(out, rc)
	}
	if err := rows.Err(); err != nil {
		return nil, errs.Wrap(err, errs.CodeUnavailable, "could not list recipients").WithOp(op)
	}
	return out, nil
}

var _ coresecretshare.Store = (*Repository)(nil)
