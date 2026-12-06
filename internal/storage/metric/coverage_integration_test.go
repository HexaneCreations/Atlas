//go:build integration

package metric_test

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/hexane/atlas/internal/storage/metric"
	"github.com/jackc/pgx/v5/pgxpool"
)

// seedMinutes writes one sample a minute for hours starting at start, then
// materializes both rollups.
func seedMinutes(t *testing.T, repo *metric.Repository, pool *pgxpool.Pool, start time.Time, hours int) {
	t.Helper()
	ctx := context.Background()
	values := make([]float64, 0, 60)
	for i := range 60 {
		values = append(values, float64(i))
	}
	for h := range hours {
		at := start.Add(time.Duration(h) * time.Hour)
		for m := range 60 {
			env := envelope("node-a", "system.memory", "system.memory.used_percent", at.Add(time.Duration(m)*time.Minute), values[m])
			env.ID = at.Add(time.Duration(m) * time.Minute).Format(time.RFC3339Nano)
			if err := insertBatch(t, repo, ctx, env); err != nil {
				t.Fatalf("InsertBatch: %v", err)
			}
		}
	}
	for _, sql := range []string{
		`CALL refresh_continuous_aggregate('metric_samples_1m', NULL, now() - INTERVAL '1 minute')`,
		`CALL refresh_continuous_aggregate('metric_samples_1h', NULL, now() - INTERVAL '1 hour')`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
}

func pointCount(r metric.Result) int {
	n := 0
	for _, s := range r.Series {
		n += len(s.Points)
	}
	return n
}

// After the one-minute rollup lost its older chunks, an auto-selected 7-day
// query reads the hourly rollup instead of returning a range with nothing at
// its start; an explicit 1m request is honoured and reported as 1m.
func TestQueryFallsBackToACoarserTierOnlyWhenAutoSelected(t *testing.T) {
	repo, pool := newRepository(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Hour)

	seedMinutes(t, repo, pool, now.Add(-6*24*time.Hour), 2)
	seedMinutes(t, repo, pool, now.Add(-3*time.Hour), 1)
	if _, err := pool.Exec(ctx, `SELECT drop_chunks('metric_samples_1m', older_than => now() - INTERVAL '3 days')`); err != nil {
		t.Fatalf("drop 1m chunks: %v", err)
	}

	from, to := now.Add(-7*24*time.Hour), now
	auto, err := repo.Query(ctx, metric.Query{NodeID: "node-a", From: from, To: to})
	if err != nil {
		t.Fatalf("auto Query: %v", err)
	}
	if auto.Resolution != metric.ResolutionHour {
		t.Fatalf("auto resolution = %s, want 1h", auto.Resolution)
	}
	if len(auto.Series) == 0 || auto.Series[0].Points[0].Time.After(now.Add(-5*24*time.Hour)) {
		t.Errorf("auto result does not reach the 6-day-old samples: %+v", auto.Series)
	}

	explicit, err := repo.Query(ctx, metric.Query{NodeID: "node-a", From: from, To: to, Resolution: metric.ResolutionMinute})
	if err != nil {
		t.Fatalf("explicit Query: %v", err)
	}
	if explicit.Resolution != metric.ResolutionMinute {
		t.Errorf("explicit resolution = %s, want the requested 1m", explicit.Resolution)
	}

	short, err := repo.Query(ctx, metric.Query{NodeID: "node-a", From: now.Add(-4 * time.Hour), To: now})
	if err != nil {
		t.Fatalf("short Query: %v", err)
	}
	if short.Resolution != metric.ResolutionRaw || pointCount(short) == 0 {
		t.Errorf("short query = %s with %d points, want raw with data", short.Resolution, pointCount(short))
	}
}

// The one-minute compression policy from migration 0027 compresses an eligible
// chunk, and the rollup reads back the same series afterwards.
func TestMinuteRollupCompressionKeepsQueryResults(t *testing.T) {
	repo, pool := newRepository(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Hour)

	seedMinutes(t, repo, pool, now.Add(-5*24*time.Hour), 3)
	q := metric.Query{NodeID: "node-a", From: now.Add(-6 * 24 * time.Hour), To: now.Add(-4 * 24 * time.Hour),
		Resolution: metric.ResolutionMinute}
	before, err := repo.Query(ctx, q)
	if err != nil {
		t.Fatalf("Query before: %v", err)
	}
	if pointCount(before) != 180 {
		t.Fatalf("points before = %d, want 180", pointCount(before))
	}

	var job int
	if err := pool.QueryRow(ctx, `
		SELECT j.job_id FROM timescaledb_information.jobs j
		  JOIN timescaledb_information.continuous_aggregates a
		    ON a.materialization_hypertable_name = j.hypertable_name
		 WHERE a.view_name = 'metric_samples_1m' AND j.proc_name = 'policy_compression'`).Scan(&job); err != nil {
		t.Fatalf("find the compression job: %v", err)
	}
	if _, err := pool.Exec(ctx, `CALL run_job($1)`, job); err != nil {
		t.Fatalf("run compression: %v", err)
	}
	var compressed int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM timescaledb_information.chunks c
		  JOIN timescaledb_information.continuous_aggregates a
		    ON a.materialization_hypertable_name = c.hypertable_name
		 WHERE a.view_name = 'metric_samples_1m' AND c.is_compressed`).Scan(&compressed); err != nil {
		t.Fatalf("count compressed chunks: %v", err)
	}
	if compressed == 0 {
		t.Fatal("the policy compressed no one-minute chunk")
	}

	after, err := repo.Query(ctx, q)
	if err != nil {
		t.Fatalf("Query after: %v", err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Errorf("series changed by compression")
	}
}
