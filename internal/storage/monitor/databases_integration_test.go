//go:build integration

package monitor_test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	coremonitor "github.com/hexane/atlas/internal/core/monitor"
	"github.com/hexane/atlas/internal/platform/errs"
	"github.com/hexane/atlas/internal/storage/monitor"
	"github.com/jackc/pgx/v5/pgxpool"
)

func databaseDraft(t *testing.T, name, raw string) coremonitor.DatabaseDraft {
	t.Helper()
	target, c, err := coremonitor.ParseConnString(raw)
	if err != nil {
		t.Fatal(err)
	}
	m := coremonitor.DatabaseDefaults()
	m.Name, m.Type, m.URL = name, target.Type, coremonitor.DatabaseURL(target)
	return coremonitor.DatabaseDraft{Monitor: m, Credentials: c}
}

func sameCredentials(t *testing.T, a, b coremonitor.Credentials) bool {
	t.Helper()
	x, err1 := coremonitor.EncodeCredentials(a)
	y, err2 := coremonitor.EncodeCredentials(b)
	return err1 == nil && err2 == nil && bytes.Equal(x, y)
}

func execOK(t *testing.T, pool *pgxpool.Pool, q string, args ...any) error {
	t.Helper()
	_, err := pool.Exec(context.Background(), q, args...)
	return err
}

func TestDatabaseMigrationConstraints(t *testing.T) {
	pool := newDatabase(t)
	ctx := context.Background()
	insert := func(id, typ string, retry int, secret bool) error {
		var ct []byte
		var kid *string
		if secret {
			k := "k"
			ct, kid = []byte{1}, &k
		}
		return execOK(t, pool, `INSERT INTO monitors (id, name, url, type, retry_interval_seconds, secret_ciphertext, secret_key_id)
			VALUES ($1, $1, 'x://h:1', $2, $3, $4, $5)`, id, typ, retry, ct, kid)
	}
	for _, c := range []struct {
		id, typ string
		retry   int
		secret  bool
		ok      bool
	}{
		{"pg", "postgres", 10, true, true},
		{"rd", "redis", 10, true, true},
		{"pg9", "postgres", 9, true, false},
		{"web10", "http", 10, false, false},
		{"web20", "http", 20, false, true},
		{"mysql", "mysql", 30, true, false},
		{"nosecret", "redis", 30, false, false},
	} {
		if err := insert(c.id, c.typ, c.retry, c.secret); (err == nil) != c.ok {
			t.Errorf("%s: err %v, want ok=%v", c.id, err, c.ok)
		}
	}
	var unencrypted bool
	if err := pool.QueryRow(ctx, `SELECT allow_unencrypted FROM monitors WHERE id = 'pg'`).Scan(&unencrypted); err != nil || unencrypted {
		t.Errorf("allow_unencrypted default = %v, %v", unencrypted, err)
	}

	// Every failure class goes in, also into a compressed chunk.
	if err := execOK(t, pool, `INSERT INTO monitor_heartbeats (monitor_id, time, status, failure)
		VALUES ('pg', now() - interval '5 days', 'up', '')`); err != nil {
		t.Fatal(err)
	}
	if err := execOK(t, pool, `SELECT compress_chunk(c) FROM show_chunks('monitor_heartbeats', older_than => interval '3 days') c`); err != nil {
		t.Fatal(err)
	}
	for _, f := range []coremonitor.Failure{coremonitor.FailureAuth, coremonitor.FailureSaturated, coremonitor.FailureDatabaseNotFound,
		coremonitor.FailureUnknown, coremonitor.FailureCredentials} {
		for _, at := range []string{"now()", "now() - interval '5 days' + interval '1 minute'"} {
			if err := execOK(t, pool, `INSERT INTO monitor_heartbeats (monitor_id, time, status, failure)
				VALUES ('pg', `+at+`, 'down', $1)`, string(f)); err != nil {
				t.Errorf("heartbeat failure %s at %s: %v", f, at, err)
			}
		}
	}

	var forSeconds, cooldown int
	var enabled, recovery bool
	if err := pool.QueryRow(ctx, `SELECT enabled, for_seconds, cooldown_seconds, send_recovery FROM notification_rules
		WHERE trigger = 'database_down' AND node_id IS NULL AND monitor_id IS NULL`).Scan(&enabled, &forSeconds, &cooldown, &recovery); err != nil ||
		!enabled || forSeconds != 0 || !recovery {
		t.Errorf("database_down global rule = %v %d %d %v, %v", enabled, forSeconds, cooldown, recovery, err)
	}
	var roles []string
	if err := pool.QueryRow(ctx, `SELECT ARRAY(SELECT role_name FROM role_permissions WHERE permission_key = 'databases.manage' ORDER BY 1)`).
		Scan(&roles); err != nil || len(roles) != 1 || roles[0] != "superadmin" {
		t.Errorf("databases.manage roles = %v, %v", roles, err)
	}
	var fleetOnly bool
	if err := pool.QueryRow(ctx, `SELECT fleet_only FROM pages WHERE key = 'databases'`).Scan(&fleetOnly); err != nil || !fleetOnly {
		t.Errorf("databases page = %v, %v", fleetOnly, err)
	}
}

func TestDatabaseCredentialsAreSealedAndBound(t *testing.T) {
	pool := newDatabase(t)
	ctx := context.Background()
	key := newKey(t)
	repo := monitor.NewRepository(pool, key).Databases()
	raw := "postgres://app:" + sentinel + "@orders.example.com:6543/" + sentinel + "db?sslmode=verify-full"
	views, err := repo.CreateDatabases(ctx, []coremonitor.DatabaseDraft{
		databaseDraft(t, "Orders", raw),
		databaseDraft(t, "Cache", "rediss://default:"+sentinel+"@cache.example.com"),
	}, "alice")
	if err != nil || len(views) != 2 {
		t.Fatalf("CreateDatabases = %v, %v", views, err)
	}
	orders := views[0]
	if orders.URL != "postgres://orders.example.com:6543" || !orders.SecretConfigured || orders.Live.Status != coremonitor.StatusUnknown {
		t.Fatalf("stored = %+v", orders)
	}
	noSentinelAnywhere(t, pool)

	m, c, err := repo.StoredDatabase(ctx, orders.ID)
	_, want, _ := coremonitor.ParseConnString(raw)
	if err != nil || m.Name != "Orders" || !sameCredentials(t, c, want) {
		t.Fatalf("StoredDatabase = %+v, %v", m, err)
	}
	if name, host, err := repo.MonitorInfo(ctx, orders.ID); err != nil || name != "Orders" || host != "postgres://orders.example.com:6543" {
		t.Errorf("MonitorInfo = %q %q %v", name, host, err)
	}

	// The ciphertext is bound to its monitor: moved to another, it does not open.
	if err := execOK(t, pool, `UPDATE monitors SET secret_ciphertext = (SELECT secret_ciphertext FROM monitors WHERE id = $1),
		secret_key_id = (SELECT secret_key_id FROM monitors WHERE id = $1), type = 'postgres', url = 'postgres://cache.example.com:6379'
		WHERE id = $2`, orders.ID, views[1].ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repo.StoredDatabase(ctx, views[1].ID); code(err) != errs.CodeFailedPrecondition || strings.Contains(err.Error(), sentinel) {
		t.Errorf("moved ciphertext = %v", err)
	}

	// Another key: unreadable everywhere, the check turns unknown.
	other := monitor.NewRepository(pool, newKey(t)).Databases()
	if _, _, err := other.StoredDatabase(ctx, orders.ID); code(err) != errs.CodeFailedPrecondition {
		t.Errorf("other key = %v", err)
	}
	makeDue(t, pool)
	due, err := other.ClaimDue(ctx, 10, time.Minute)
	if err != nil || len(due) != 2 || !due[0].SecretUnreadable || !due[1].SecretUnreadable {
		t.Errorf("other key claim = %+v, %v", due, err)
	}
	makeDue(t, pool)
	due, err = repo.ClaimDue(ctx, 10, time.Minute)
	if err != nil || len(due) != 2 {
		t.Fatalf("claim = %v, %v", due, err)
	}
	for _, d := range due {
		if d.Monitor.ID == orders.ID && (d.SecretUnreadable || !sameCredentials(t, d.Credentials, want)) {
			t.Error("the claimed database did not carry its credentials")
		}
	}

	if _, err := monitor.NewRepository(pool, nil).Databases().CreateDatabase(ctx, databaseDraft(t, "X", raw).Monitor,
		databaseDraft(t, "X", raw).Credentials, "alice"); code(err) != errs.CodeUnavailable {
		t.Errorf("no key = %v", err)
	}
}

func TestCreateDatabasesIsAllOrNothing(t *testing.T) {
	pool := newDatabase(t)
	ctx := context.Background()
	repo := monitor.NewRepository(pool, newKey(t)).Databases()
	bad := databaseDraft(t, "B", "redis://b.example.com")
	bad.Monitor.ChannelIDs = []string{"no-such-channel"}
	_, err := repo.CreateDatabases(ctx, []coremonitor.DatabaseDraft{databaseDraft(t, "A", "redis://a.example.com"), bad}, "alice")
	if code(err) != errs.CodeInvalidArgument {
		t.Fatalf("a bad second draft = %v", err)
	}
	mismatch := databaseDraft(t, "C", "redis://c.example.com")
	mismatch.Monitor.Type = coremonitor.TypePostgres
	if _, err := repo.CreateDatabases(ctx, []coremonitor.DatabaseDraft{databaseDraft(t, "A", "redis://a.example.com"), mismatch}, "alice"); code(err) != errs.CodeInvalidArgument {
		t.Errorf("credentials of another type = %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM monitors`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d monitors stored after a failed import (%v)", n, err)
	}
}

func TestUpdateDatabase(t *testing.T) {
	pool := newDatabase(t)
	ctx := context.Background()
	repo := monitor.NewRepository(pool, newKey(t)).Databases()
	v, err := repo.CreateDatabase(ctx, databaseDraft(t, "Orders", "postgres://app:"+sentinel+"@db.example.com/app").Monitor,
		databaseDraft(t, "Orders", "postgres://app:"+sentinel+"@db.example.com/app").Credentials, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if err := execOK(t, pool, `UPDATE monitor_status SET status = 'down', last_check_at = now(), down_since = now(), consecutive_failures = 2`); err != nil {
		t.Fatal(err)
	}
	// Settings only: the credentials and the status stay.
	v, err = repo.UpdateDatabase(ctx, v.ID, func(m coremonitor.Monitor, c coremonitor.Credentials) (coremonitor.Monitor, coremonitor.Credentials, error) {
		m.Name, m.TimeoutSeconds, m.AllowUnencrypted = "Orders 2", 5, true
		return m, c, nil
	}, "bob")
	if err != nil || v.Name != "Orders 2" || v.TimeoutSeconds != 5 || !v.AllowUnencrypted || v.Live.Status != coremonitor.StatusDown {
		t.Fatalf("settings update = %+v, %v", v, err)
	}
	_, c, err := repo.StoredDatabase(ctx, v.ID)
	_, want, _ := coremonitor.ParseConnString("postgres://app:" + sentinel + "@db.example.com/app")
	if err != nil || !sameCredentials(t, c, want) {
		t.Fatalf("credentials after a settings update: %v", err)
	}
	// A new endpoint, of another type: new credentials, a clean status.
	next := databaseDraft(t, "x", "redis://:"+sentinel+"@cache.example.com:6380")
	v, err = repo.UpdateDatabase(ctx, v.ID, func(m coremonitor.Monitor, _ coremonitor.Credentials) (coremonitor.Monitor, coremonitor.Credentials, error) {
		m.Type, m.URL = next.Monitor.Type, next.Monitor.URL
		return m, next.Credentials, nil
	}, "bob")
	if err != nil || v.Type != coremonitor.TypeRedis || v.URL != "redis://cache.example.com:6380" ||
		v.Live.Status != coremonitor.StatusUnknown || v.Live.LastCheckAt != nil || v.Live.DownSince != nil {
		t.Fatalf("endpoint update = %+v %+v, %v", v.Monitor, v.Live, err)
	}
	noSentinelAnywhere(t, pool)
}

func TestDatabaseCheckThatSaysNothingKeepsTheLastCheckTime(t *testing.T) {
	pool := newDatabase(t)
	ctx := context.Background()
	repo := monitor.NewRepository(pool, newKey(t)).Databases()
	v, err := repo.CreateDatabase(ctx, databaseDraft(t, "Orders", "redis://db.example.com").Monitor,
		databaseDraft(t, "Orders", "redis://db.example.com").Credentials, "alice")
	if err != nil {
		t.Fatal(err)
	}
	first := time.Now().Add(-time.Minute).Truncate(time.Microsecond)
	rec := coremonitor.CheckRecord{MonitorID: v.ID, At: first, Counters: coremonitor.Counters{Status: coremonitor.StatusUp, StatusSince: first},
		Heartbeat: coremonitor.StatusUp, Result: coremonitor.Result{Up: true, ResponseMS: 3}, NextCheckAt: first.Add(30 * time.Second)}
	if err := repo.RecordCheck(ctx, rec); err != nil {
		t.Fatal(err)
	}
	rec.At, rec.Heartbeat, rec.KeepLastCheck = time.Now(), coremonitor.StatusUnknown, true
	rec.Result = coremonitor.Result{Failure: coremonitor.FailureTimeout}
	if err := repo.RecordCheck(ctx, rec); err != nil {
		t.Fatal(err)
	}
	got, err := repo.GetMonitor(ctx, v.ID)
	if err != nil || got.Live.LastCheckAt == nil || !got.Live.LastCheckAt.Equal(first) {
		t.Errorf("last check = %v, want %v (%v)", got.Live.LastCheckAt, first, err)
	}
	if got.CurrentStatus(first.Add(got.FreshFor()+time.Second)) != coremonitor.StatusUnknown {
		t.Error("an old result kept fresh by checks that said nothing")
	}
}
