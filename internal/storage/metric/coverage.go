package metric

import (
	"context"
	"sync"
	"time"

	"github.com/hexane/atlas/internal/platform/errs"
	"github.com/jackc/pgx/v5/pgxpool"
)

// coverageTTL bounds how stale a tier's start may be. Chunks are added and
// dropped at most daily, so five minutes is fresh enough and keeps the
// catalog read off the per-query path.
const coverageTTL = 5 * time.Minute

// coverageSQL reads where each tier's oldest chunk begins. A chunk boundary
// can precede its first row, which only matters for a tier's very first
// chunk; retention and manual drops both act on whole chunks, which is what
// the fallback has to follow.
const coverageSQL = `
	SELECT 'raw', min(range_start)
	  FROM timescaledb_information.chunks
	 WHERE hypertable_name = 'metric_samples'
	UNION ALL
	SELECT CASE a.view_name WHEN 'metric_samples_1m' THEN '1m' ELSE '1h' END, min(c.range_start)
	  FROM timescaledb_information.continuous_aggregates a
	  LEFT JOIN timescaledb_information.chunks c
	    ON c.hypertable_schema = a.materialization_hypertable_schema
	   AND c.hypertable_name   = a.materialization_hypertable_name
	 WHERE a.view_name IN ('metric_samples_1m', 'metric_samples_1h')
	 GROUP BY a.view_name`

type coverageEntry struct {
	fetched time.Time
	cov     Coverage
}

// coverageCache is shared by every Repository on a pool, since several
// callers build a Repository per call.
var coverageCache = struct {
	sync.Mutex
	byPool map[*pgxpool.Pool]coverageEntry
}{byPool: map[*pgxpool.Pool]coverageEntry{}}

// coverage returns each tier's start, from the cache when fresh.
func (r *Repository) coverage(ctx context.Context, now time.Time) (Coverage, error) {
	coverageCache.Lock()
	entry, ok := coverageCache.byPool[r.pool]
	coverageCache.Unlock()
	if ok && now.Sub(entry.fetched) < coverageTTL {
		return entry.cov, nil
	}

	cov, err := r.readCoverage(ctx)
	if err != nil {
		return nil, err
	}
	coverageCache.Lock()
	coverageCache.byPool[r.pool] = coverageEntry{fetched: now, cov: cov}
	coverageCache.Unlock()
	return cov, nil
}

func (r *Repository) readCoverage(ctx context.Context) (Coverage, error) {
	const op = "metric.Repository.readCoverage"
	rows, err := r.pool.Query(ctx, coverageSQL)
	if err != nil {
		return nil, errs.Wrap(err, errs.CodeUnavailable, "could not read metric storage coverage").WithOp(op)
	}
	defer rows.Close()
	cov := Coverage{}
	for rows.Next() {
		var (
			tier  string
			start *time.Time
		)
		if err := rows.Scan(&tier, &start); err != nil {
			return nil, errs.Wrap(err, errs.CodeInternal, "could not read metric storage coverage").WithOp(op)
		}
		if start != nil {
			cov[Resolution(tier)] = *start
		}
	}
	if err := rows.Err(); err != nil {
		return nil, errs.Wrap(err, errs.CodeUnavailable, "could not read metric storage coverage").WithOp(op)
	}
	return cov, nil
}
