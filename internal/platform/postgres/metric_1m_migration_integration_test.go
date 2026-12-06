//go:build integration

package postgres

import (
	"context"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

const metric1mVersion = 27

// policyJob is one Timescale policy as the comparisons below see it.
type policyJob struct {
	Proc       string
	Hypertable string
	Config     string
	Scheduled  bool
}

// policyJobs lists every policy job keyed by its target, with the
// materialization hypertables named by their view so the keys are stable
// across databases.
func policyJobs(t *testing.T, pool *pgxpool.Pool) map[string]policyJob {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT j.proc_name,
		       coalesce(a.view_name, j.hypertable_name, ''),
		       coalesce((j.config - 'hypertable_id' - 'mat_hypertable_id')::text, ''),
		       j.scheduled
		  FROM timescaledb_information.jobs j
		  LEFT JOIN timescaledb_information.continuous_aggregates a
		    ON a.materialization_hypertable_schema = j.hypertable_schema
		   AND a.materialization_hypertable_name   = j.hypertable_name
		 WHERE j.proc_name LIKE 'policy_%'`)
	if err != nil {
		t.Fatalf("list jobs: %v", err)
	}
	defer rows.Close()
	out := map[string]policyJob{}
	for rows.Next() {
		var j policyJob
		if err := rows.Scan(&j.Proc, &j.Hypertable, &j.Config, &j.Scheduled); err != nil {
			t.Fatalf("scan job: %v", err)
		}
		key := j.Proc + " " + j.Hypertable
		if _, dup := out[key]; dup {
			t.Fatalf("duplicate policy %s", key)
		}
		out[key] = j
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read jobs: %v", err)
	}
	return out
}

func minuteRollupHypertable(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var name string
	err := pool.QueryRow(context.Background(), `
		SELECT format('%I.%I', materialization_hypertable_schema, materialization_hypertable_name)
		  FROM timescaledb_information.continuous_aggregates WHERE view_name = 'metric_samples_1m'`).Scan(&name)
	if err != nil {
		t.Fatalf("find the 1m materialization hypertable: %v", err)
	}
	return name
}

func migrationSQL(t *testing.T, version int64) string {
	t.Helper()
	all, err := NewMigrator(nil, embeddedMigrations(t), nil).Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, m := range all {
		if m.Version == version {
			return m.SQL
		}
	}
	t.Fatalf("migration %d not found", version)
	return ""
}

// 0027 changes only the one-minute rollup's retention, chunk interval and
// compression, leaves every other policy as it was, and converges when its
// SQL runs again.
func TestMigration0027BoundsTheMinuteRollupOnly(t *testing.T) {
	pool := freshDatabase(t)
	ctx := context.Background()

	if _, err := NewMigrator(pool, migrationsBefore(t, metric1mVersion), nil).Apply(ctx); err != nil {
		t.Fatalf("Apply before 0027: %v", err)
	}
	before := policyJobs(t, pool)

	if _, err := NewMigrator(pool, embeddedMigrations(t), nil).Apply(ctx); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	after := policyJobs(t, pool)

	retention := after["policy_retention metric_samples_1m"]
	if !strings.Contains(retention.Config, `"drop_after": "15 days"`) {
		t.Errorf("1m retention config = %s, want drop_after 15 days", retention.Config)
	}
	compression, ok := after["policy_compression metric_samples_1m"]
	if !ok {
		t.Fatal("no compression policy on metric_samples_1m")
	}
	if !strings.Contains(compression.Config, `"compress_after": "2 days"`) || !compression.Scheduled {
		t.Errorf("1m compression = %+v, want compress_after 2 days and scheduled", compression)
	}

	for key, job := range before {
		if key == "policy_retention metric_samples_1m" {
			continue
		}
		if !reflect.DeepEqual(after[key], job) {
			t.Errorf("%s changed: before %+v, after %+v", key, job, after[key])
		}
	}
	if len(after) != len(before)+1 {
		t.Errorf("job count went from %d to %d, want one compression policy added", len(before), len(after))
	}

	mat := minuteRollupHypertable(t, pool)
	var interval string
	if err := pool.QueryRow(ctx, `
		SELECT time_interval::text FROM timescaledb_information.dimensions
		 WHERE format('%I.%I', hypertable_schema, hypertable_name) = $1`, mat).Scan(&interval); err != nil {
		t.Fatalf("read chunk interval: %v", err)
	}
	if interval != "1 day" {
		t.Errorf("1m chunk interval = %s, want 1 day", interval)
	}
	var segmentby string
	if err := pool.QueryRow(ctx, `
		SELECT replace(segmentby, ' ', '') FROM timescaledb_information.hypertable_compression_settings
		 WHERE hypertable::text = $1`, mat).Scan(&segmentby); err != nil {
		t.Fatalf("read compression settings: %v", err)
	}
	if segmentby != "node_id,metric" {
		t.Errorf("1m segmentby = %s, want node_id,metric", segmentby)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.Exec(ctx, migrationSQL(t, metric1mVersion)); err != nil {
		t.Fatalf("re-running 0027: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	again := policyJobs(t, pool)
	if len(again) != len(after) {
		t.Fatalf("re-run left %d jobs, want %d", len(again), len(after))
	}
	for key, job := range after {
		got := again[key]
		if got.Config != job.Config || got.Scheduled != job.Scheduled {
			t.Errorf("re-run changed %s: %+v, want %+v", key, got, job)
		}
	}
}

// An uncompressed one-minute chunk above the guard threshold, which the new
// policy would compress first, leaves the policy paused and logs a WARNING
// through the pool's notice handler; the rest of the migration applies.
func TestMigration0027GuardPausesCompressionForAnOversizedChunk(t *testing.T) {
	seed := freshDatabase(t)
	ctx := context.Background()

	if _, err := NewMigrator(seed, migrationsBefore(t, metric1mVersion), nil).Apply(ctx); err != nil {
		t.Fatalf("Apply before 0027: %v", err)
	}
	// One-day chunks, so the seeded day ends inside the policy's window.
	if _, err := seed.Exec(ctx, `SELECT set_chunk_time_interval('metric_samples_1m', INTERVAL '1 day')`); err != nil {
		t.Fatalf("set interval: %v", err)
	}
	if _, err := seed.Exec(ctx, `
		INSERT INTO metric_samples (time, node_id, collector_id, metric, value, unit, kind)
		SELECT date_trunc('day', now()) - INTERVAL '5 days' + make_interval(mins => m),
		       'node-1', 'system.memory', 'system.memory.used_percent', 50, 'percent', 'gauge'
		  FROM generate_series(0, 120) m`); err != nil {
		t.Fatalf("seed samples: %v", err)
	}
	if _, err := seed.Exec(ctx, `CALL refresh_continuous_aggregate('metric_samples_1m', NULL, now() - INTERVAL '1 minute')`); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	var db string
	if err := seed.QueryRow(ctx, `SELECT current_database()`).Scan(&db); err != nil {
		t.Fatalf("database name: %v", err)
	}
	if _, err := seed.Exec(ctx, `ALTER DATABASE `+db+` SET atlas.compress_guard_bytes = '1'`); err != nil {
		t.Fatalf("lower the guard: %v", err)
	}

	// A new pool, so its sessions pick up the database setting, with the
	// notice handler Pool.Start installs.
	cfg := seed.Config().Copy()
	rec := &recordingHandler{}
	cfg.ConnConfig.OnNotice = newNoticeHandler(slog.New(rec))
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()

	if _, err := NewMigrator(pool, embeddedMigrations(t), nil).Apply(ctx); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	jobs := policyJobs(t, pool)
	if job := jobs["policy_compression metric_samples_1m"]; job.Scheduled {
		t.Errorf("compression policy is scheduled; want it paused by the guard")
	}
	if !strings.Contains(jobs["policy_retention metric_samples_1m"].Config, `"drop_after": "15 days"`) {
		t.Error("retention was not applied alongside the paused policy")
	}

	var warned bool
	for _, r := range rec.snapshot() {
		attrs := recordAttrs(r)
		if r.Level == slog.LevelWarn && strings.Contains(attrs["message"], "compression policy") &&
			strings.Contains(attrs["message"], "is paused") && strings.Contains(attrs["hint"], "scheduled => true") {
			warned = true
		}
	}
	if !warned {
		t.Error("the guard's WARNING was not logged")
	}
}
