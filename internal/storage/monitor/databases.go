package monitor

import (
	"context"
	"errors"

	coremonitor "github.com/hexane/atlas/internal/core/monitor"
	"github.com/hexane/atlas/internal/platform/errs"
	"github.com/hexane/atlas/internal/platform/id"
	"github.com/hexane/atlas/internal/platform/secretbox"
	"github.com/jackc/pgx/v5"
)

// Databases is r over the database monitor types.
func (r *Repository) Databases() *Repository {
	return r.ForTypes(coremonitor.TypePostgres, coremonitor.TypeRedis)
}

// sealCredentials seals a database monitor's credentials, bound to its id
// like every monitor secret. Errors carry no credential.
func (r *Repository) sealCredentials(op string, m coremonitor.Monitor, c coremonitor.Credentials) (*secretbox.Sealed, error) {
	if c.Type() != m.Type {
		return nil, errs.New(errs.CodeInvalidArgument, "the connection string does not match the database type").
			WithOp(op).WithDetail("field", "connection_string")
	}
	if r.key == nil {
		return nil, errNoKey.WithOp(op)
	}
	plain, err := coremonitor.EncodeCredentials(c)
	if err != nil {
		return nil, err
	}
	sealed, err := r.key.Seal(plain, aad(m.ID))
	if err != nil {
		return nil, errs.New(errs.CodeInternal, "could not encrypt the database credentials").WithOp(op)
	}
	return &sealed, nil
}

// openCredentials decrypts a database monitor's credentials; ok is false
// when they are missing, unreadable with the configured key, or not of the
// monitor's type.
func (r *Repository) openCredentials(m coremonitor.Monitor, ciphertext []byte, keyID *string) (coremonitor.Credentials, bool) {
	plain, ok := r.openPlain(m.ID, ciphertext, keyID)
	if !ok || plain == nil {
		return coremonitor.Credentials{}, false
	}
	c, err := coremonitor.DecodeCredentials(plain)
	if err != nil || c.Type() != m.Type {
		return coremonitor.Credentials{}, false
	}
	return c, true
}

var errCredentialsUnreadable = errs.New(errs.CodeFailedPrecondition,
	"the database's stored credentials cannot be decrypted with the configured key; enter the connection string again")

// CreateDatabases stores every draft, or none: one transaction, so a
// failure on any draft saves nothing.
func (r *Repository) CreateDatabases(ctx context.Context, drafts []coremonitor.DatabaseDraft, by string) ([]coremonitor.View, error) {
	const op = "monitor.Repository.CreateDatabases"
	sealed := make([]*secretbox.Sealed, len(drafts))
	for i := range drafts {
		if !drafts[i].Monitor.Type.Database() {
			return nil, errs.New(errs.CodeInvalidArgument, "type must be postgres or redis").WithOp(op).WithDetail("field", "type")
		}
		drafts[i].Monitor.ID = id.New()
		s, err := r.sealCredentials(op, drafts[i].Monitor, drafts[i].Credentials)
		if err != nil {
			return nil, err
		}
		sealed[i] = s
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, errs.Wrap(err, errs.CodeUnavailable, "could not begin creating the databases").WithOp(op)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	out := make([]coremonitor.View, 0, len(drafts))
	for i, d := range drafts {
		v, err := insertMonitor(ctx, tx, op, d.Monitor, sealed[i], by)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, errs.Wrap(err, errs.CodeUnavailable, "could not create the databases").WithOp(op)
	}
	return out, nil
}

// CreateDatabase stores one database monitor.
func (r *Repository) CreateDatabase(ctx context.Context, m coremonitor.Monitor, c coremonitor.Credentials, by string) (coremonitor.View, error) {
	views, err := r.CreateDatabases(ctx, []coremonitor.DatabaseDraft{{Monitor: m, Credentials: c}}, by)
	if err != nil {
		return coremonitor.View{}, err
	}
	return views[0], nil
}

// StoredDatabase returns a database monitor's configuration and decrypted
// credentials, for an on-demand test. It only reads.
func (r *Repository) StoredDatabase(ctx context.Context, monitorID string) (coremonitor.Monitor, coremonitor.Credentials, error) {
	const op = "monitor.Repository.StoredDatabase"
	m, ciphertext, keyID, err := r.lockedOrPlain(ctx, r.pool, op, monitorID, "")
	if err != nil {
		return coremonitor.Monitor{}, coremonitor.Credentials{}, err
	}
	c, ok := r.openCredentials(m, ciphertext, keyID)
	if !ok {
		return coremonitor.Monitor{}, coremonitor.Credentials{}, errCredentialsUnreadable.WithOp(op)
	}
	return m, c, nil
}

// UpdateDatabase replaces a database monitor's configuration and
// credentials with what apply returns, under a row lock.
func (r *Repository) UpdateDatabase(ctx context.Context, monitorID string, apply coremonitor.DatabaseUpdateFunc, by string) (coremonitor.View, error) {
	const op = "monitor.Repository.UpdateDatabase"
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return coremonitor.View{}, errs.Wrap(err, errs.CodeUnavailable, "could not begin updating the database").WithOp(op)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	stored, ciphertext, keyID, err := r.lockedOrPlain(ctx, tx, op, monitorID, " FOR UPDATE")
	if err != nil {
		return coremonitor.View{}, err
	}
	// Unreadable credentials are passed on empty: an update that enters a
	// new connection string replaces them, any other is refused below.
	c, _ := r.openCredentials(stored, ciphertext, keyID)
	next, nextCred, err := apply(stored, c)
	if err != nil {
		return coremonitor.View{}, err
	}
	if !nextCred.Type().Database() {
		return coremonitor.View{}, errCredentialsUnreadable.WithOp(op)
	}
	next.ID = monitorID
	sealed, err := r.sealCredentials(op, next, nextCred)
	if err != nil {
		return coremonitor.View{}, err
	}
	if next.Type != stored.Type || next.URL != stored.URL {
		// A different endpoint: its history says nothing about the new one.
		if _, err := tx.Exec(ctx, `UPDATE monitors SET type = $2 WHERE id = $1`, monitorID, string(next.Type)); err != nil {
			return coremonitor.View{}, writeError(op, err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE monitor_status SET status = 'unknown', consecutive_failures = 0, consecutive_successes = 0,
				status_since = now(), down_since = NULL, last_check_at = NULL, last_response_ms = NULL,
				last_failure = '', updated_at = now()
			WHERE monitor_id = $1`, monitorID); err != nil {
			return coremonitor.View{}, writeError(op, err)
		}
	}
	v, err := updateMonitorRow(ctx, tx, op, monitorID, next, sealed, by)
	if err != nil {
		return coremonitor.View{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return coremonitor.View{}, errs.Wrap(err, errs.CodeUnavailable, "could not update the database").WithOp(op)
	}
	return v, nil
}

// lockedOrPlain reads one monitor of r's types with its sealed secret,
// suffix being " FOR UPDATE" inside a transaction or "".
func (r *Repository) lockedOrPlain(ctx context.Context, q queryRower, op, monitorID, suffix string) (coremonitor.Monitor, []byte, *string, error) {
	var m coremonitor.Monitor
	var method, bodyEncoding, authType string
	var ciphertext []byte
	var keyID *string
	dest := append(monitorDest(&m, &method, &bodyEncoding, &authType), &ciphertext, &keyID)
	err := q.QueryRow(ctx, `SELECT `+monitorColumns+`, m.secret_ciphertext, m.secret_key_id
		FROM monitors m WHERE m.id = $1 AND m.type = ANY($2)`+suffix, monitorID, r.types).Scan(dest...)
	if errors.Is(err, pgx.ErrNoRows) {
		return coremonitor.Monitor{}, nil, nil, notFound(op, monitorID)
	}
	if err != nil {
		return coremonitor.Monitor{}, nil, nil, errs.Wrap(err, errs.CodeUnavailable, "could not read the monitor").WithOp(op)
	}
	finishMonitor(&m, method, bodyEncoding, authType)
	return m, ciphertext, keyID, nil
}
