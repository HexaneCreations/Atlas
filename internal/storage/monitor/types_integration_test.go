//go:build integration

package monitor_test

import (
	"context"
	"testing"
	"time"

	coremonitor "github.com/hexane/atlas/internal/core/monitor"
	"github.com/hexane/atlas/internal/platform/errs"
	"github.com/hexane/atlas/internal/storage/monitor"
	"github.com/jackc/pgx/v5/pgxpool"
)

func nextCheck(t *testing.T, pool *pgxpool.Pool, monitorID string) time.Time {
	t.Helper()
	var at time.Time
	if err := pool.QueryRow(context.Background(), `SELECT next_check_at FROM monitor_status WHERE monitor_id = $1`, monitorID).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

func TestMonitorTypesAreKeptApart(t *testing.T) {
	pool := newDatabase(t)
	ctx := context.Background()
	key := newKey(t)
	websites := monitor.NewRepository(pool, key)
	databases := websites.ForTypes(coremonitor.TypePostgres, coremonitor.TypeRedis)

	site, err := websites.CreateMonitor(ctx, newMonitor("Shop"), sentinelSecret(), "alice")
	if err != nil || site.Type != coremonitor.TypeHTTP {
		t.Fatalf("website = %q, %v", site.Type, err)
	}
	untyped := newMonitor("Plain")
	untyped.Type = ""
	if v, createErr := websites.CreateMonitor(ctx, untyped, coremonitor.Secret{}, "alice"); createErr != nil || v.Type != coremonitor.TypeHTTP {
		t.Fatalf("a monitor with no type = %q, %v; want a website", v.Type, createErr)
	}

	db := newMonitor("Orders")
	db.Type, db.URL, db.IntervalSeconds, db.TimeoutSeconds = coremonitor.TypePostgres, "postgres://db.example.com:5432", 30, 5
	db.RetryIntervalSeconds = 20
	if _, err = databases.CreateMonitor(ctx, db, coremonitor.Secret{}, "alice"); code(err) != errs.CodeInvalidArgument {
		t.Fatalf("a database monitor under today's schema: %v, want it refused", err)
	}
	// What the databases migration will relax, on this throwaway database only.
	for _, q := range []string{
		`ALTER TABLE monitors DROP CONSTRAINT monitors_type_check`,
		`ALTER TABLE monitor_heartbeats DROP CONSTRAINT monitor_heartbeats_failure_check`,
	} {
		if _, err = pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	orders, err := databases.CreateMonitor(ctx, db, sentinelSecret(), "alice")
	if err != nil || orders.Type != coremonitor.TypePostgres {
		t.Fatalf("database monitor = %q, %v", orders.Type, err)
	}

	// Every website path treats the database monitor as absent.
	list, err := websites.ListMonitors(ctx)
	if err != nil || len(list) != 2 {
		t.Errorf("websites list = %d monitors, %v; want the 2 websites", len(list), err)
	}
	for _, v := range list {
		if v.ID == orders.ID {
			t.Error("a database monitor is listed as a website")
		}
	}
	keep := func(m coremonitor.Monitor, s coremonitor.Secret) (coremonitor.Monitor, coremonitor.Secret, error) {
		return m, s, nil
	}
	refused := map[string]func() error{
		"get":      func() error { _, e := websites.GetMonitor(ctx, orders.ID); return e },
		"stored":   func() error { _, _, e := websites.StoredMonitor(ctx, orders.ID); return e },
		"update":   func() error { _, e := websites.UpdateMonitor(ctx, orders.ID, keep, "bob"); return e },
		"pause":    func() error { _, e := websites.SetMonitorActive(ctx, orders.ID, false, "bob"); return e },
		"channels": func() error { _, e := websites.SetMonitorChannels(ctx, orders.ID, nil); return e },
		"delete":   func() error { return websites.DeleteMonitor(ctx, orders.ID) },
	}
	for name, call := range refused {
		if e := call(); code(e) != errs.CodeNotFound {
			t.Errorf("website %s of a database monitor: %v, want not_found", name, e)
		}
	}
	if eval, e := websites.ListEvalMonitors(ctx); e != nil || len(eval) != 2 || eval[0].Database || eval[1].Database {
		t.Errorf("websites for evaluation = %+v, %v", eval, e)
	}

	// Nor does the website prober claim or reschedule it.
	makeDue(t, pool)
	overdue := nextCheck(t, pool, orders.ID)
	if n, e := websites.SpreadOverdue(ctx, time.Minute); e != nil || n != 2 {
		t.Errorf("SpreadOverdue = %d, %v; want the 2 websites", n, e)
	}
	if _, err = pool.Exec(ctx, `UPDATE monitor_status SET next_check_at = now() - interval '1 second' WHERE monitor_id <> $1`, orders.ID); err != nil {
		t.Fatal(err)
	}
	due, err := websites.ClaimDue(ctx, 10, time.Minute)
	if err != nil || len(due) != 2 {
		t.Errorf("website claim = %d, %v; want the 2 websites", len(due), err)
	}
	if got := nextCheck(t, pool, orders.ID); !got.Equal(overdue) {
		t.Errorf("the website prober moved a database check from %v to %v", overdue, got)
	}

	// The other way round, with a key that cannot read its credentials: the
	// status becomes unknown, with the reason.
	blind := monitor.NewRepository(pool, newKey(t)).ForTypes(coremonitor.TypePostgres, coremonitor.TypeRedis)
	s := coremonitor.NewScheduler(coremonitor.SchedulerOptions{Store: blind})
	s.RunDue(ctx)
	s.Wait()
	got, err := databases.GetMonitor(ctx, orders.ID)
	if err != nil || got.Live.Status != coremonitor.StatusUnknown || got.Live.LastFailure != coremonitor.FailureCredentials ||
		got.Live.LastCheckAt == nil {
		t.Errorf("after an unreadable check = %+v, %v", got.Live, err)
	}
	eval, err := databases.ListEvalMonitors(ctx)
	if err != nil || len(eval) != 1 || !eval[0].Database || eval[0].FreshFor != 95*time.Second || eval[0].LastCheckAt == nil {
		t.Errorf("databases for evaluation = %+v, %v", eval, err)
	}
	noSentinelAnywhere(t, pool)

	if _, err = databases.GetMonitor(ctx, site.ID); code(err) != errs.CodeNotFound {
		t.Errorf("a website through the database repository: %v", err)
	}
	if err = databases.DeleteMonitor(ctx, orders.ID); err != nil {
		t.Errorf("delete: %v", err)
	}
}
