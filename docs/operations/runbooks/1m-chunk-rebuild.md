# Rebuild the one-minute rollup's 70-day chunk

**Trigger:** migration 0027 is applied, and `metric_samples_1m` still has a chunk longer than one day
that ends in the future. Production has one: `2026-12-03 → 2027-02-11`.

**Why it matters:** retention (15 days) and compression (after 2 days) act on whole chunks, and only
once a chunk's end has passed. The chunk grows about 420 MB a day until 2027-02-11, about 29 GB in
total, and nothing can reclaim it before then. 0027 makes new chunks one day long. This procedure
replaces the existing long chunk with one-day chunks that hold the same rows.

**How it works:**
- Rows that still have raw samples behind them are rebuilt from raw.
- Rows older than the oldest raw sample are copied aside and put back unchanged.
- TimescaleDB 2.17 has no forced refresh, so marker rows invalidate the rebuilt range.

**Duration:** about 15–30 minutes, with 1m and 1h charts lagging during it. Ingest continues. Do it
in a quiet hour.

**Needs:**
- free disk of at least the database size + 3 × the chunk's size + 2 GiB, for the full dump, the
  export, the rebuilt rows and WAL;
- a shell on the host as root.

**Abort points:**
- **Before step 6:** steps 1–5 only read data, pause jobs or write files, and step 4's interval
  change is what 0027 already did. Run step 9 (resume jobs) and stop.
- **In step 6:** it is one transaction. Any error rolls all of it back; run step 9 and stop.
- **From step 7 on:** if a step fails or step 8's checks show differences, roll back (below).

Run every block from the same shell, in order. `ON_ERROR_STOP` makes a failing block stop with an
error.

## 0. Session variables

<!-- run -->
```bash
PG=${PG:-atlas-postgres-prod}
DB=${DB:-atlas}
BK=${BK:-/var/backups/atlas}
STAMP=$(date -u +%Y%m%dT%H%M%SZ)
PSQL="docker exec -i $PG psql -X -v ON_ERROR_STOP=1 -U atlas -d $DB"
# Each SQL block starts by reading these from the catalog, so they cannot drift.
PREAMBLE="
SELECT format('%I.%I', materialization_hypertable_schema, materialization_hypertable_name) AS mat
  FROM timescaledb_information.continuous_aggregates WHERE view_name = 'metric_samples_1m' \gset
"
umask 077; mkdir -p "$BK"; chmod 0700 "$BK"
```

## 1. Pre-checks (read only)

Stop here if the chunk query returns no row (nothing to do) or more than one, or if free space is
below the line it prints.

<!-- run -->
```bash
$PSQL <<SQL
$PREAMBLE
SELECT c.chunk_name, c.range_start, c.range_end, c.is_compressed,
       pg_size_pretty(d.total_bytes) AS size, d.total_bytes
  FROM timescaledb_information.chunks c
  JOIN chunks_detailed_size(:'mat') d USING (chunk_schema, chunk_name)
 WHERE format('%I.%I', c.hypertable_schema, c.hypertable_name) = :'mat'
   AND c.range_end - c.range_start > INTERVAL '1 day' AND c.range_end > now();
SELECT time_interval AS new_chunk_interval FROM timescaledb_information.dimensions
 WHERE format('%I.%I', hypertable_schema, hypertable_name) = :'mat';
SELECT min(time) AS oldest_raw_sample FROM metric_samples;
SELECT pg_size_pretty(pg_database_size(current_database())) AS database_size,
       pg_size_pretty(pg_database_size(current_database())
         + 3 * (SELECT d.total_bytes FROM timescaledb_information.chunks c
                  JOIN chunks_detailed_size(:'mat') d USING (chunk_schema, chunk_name)
                 WHERE format('%I.%I', c.hypertable_schema, c.hypertable_name) = :'mat'
                   AND c.range_end - c.range_start > INTERVAL '1 day' AND c.range_end > now())
         + 2147483648) AS free_space_needed;
SELECT j.job_id, j.proc_name, coalesce(a.view_name, j.hypertable_name) AS target, j.scheduled
  FROM timescaledb_information.jobs j
  JOIN timescaledb_information.continuous_aggregates a
    ON a.materialization_hypertable_schema = j.hypertable_schema
   AND a.materialization_hypertable_name   = j.hypertable_name
 ORDER BY j.job_id;
SQL
VOL=$(docker volume inspect -f '{{ .Mountpoint }}' atlas-postgres-data-prod 2>/dev/null || true)
df -h "$BK" ${VOL:+"$VOL"}
```

The `new_chunk_interval` must be `1 day`. If it is not, 0027 is not applied: stop.

## 2. Fresh full dump

A complete `pg_dump`, including all metric data, is the last-resort rollback.

<!-- run -->
```bash
docker exec "$PG" pg_dump -U atlas -d "$DB" --format=custom --compress=6 > "$BK/pre-1m-rebuild-$STAMP.dump.partial"
docker exec -i "$PG" pg_restore --list < "$BK/pre-1m-rebuild-$STAMP.dump.partial" > /dev/null
mv "$BK/pre-1m-rebuild-$STAMP.dump.partial" "$BK/pre-1m-rebuild-$STAMP.dump"
ls -l "$BK/pre-1m-rebuild-$STAMP.dump"
```

It is named `pre-1m-rebuild-*`, so the daily backup's rotation never deletes it. Delete it by hand
once the rebuild has been checked for a few days.

## 3. Pause the jobs and snapshot the values

Pause the 1m and 1h refresh jobs and the 1m compression job. Refreshing 1h while 1m is half rebuilt
would recompute hours from missing minutes.

The snapshot tables hold per-day totals of both rollups for the comparison in step 8. The export
holds every row of the long chunk, for the rollback.

<!-- run -->
```bash
$PSQL <<SQL
$PREAMBLE
SELECT j.job_id, j.proc_name, (alter_job(j.job_id, scheduled => false)).scheduled
  FROM timescaledb_information.jobs j
  JOIN timescaledb_information.continuous_aggregates a
    ON a.materialization_hypertable_schema = j.hypertable_schema
   AND a.materialization_hypertable_name   = j.hypertable_name
 WHERE a.view_name IN ('metric_samples_1m', 'metric_samples_1h')
   AND j.proc_name IN ('policy_refresh_continuous_aggregate', 'policy_compression');

SELECT c.range_start AS rebuild_from FROM timescaledb_information.chunks c
 WHERE format('%I.%I', c.hypertable_schema, c.hypertable_name) = :'mat'
   AND c.range_end - c.range_start > INTERVAL '1 day' AND c.range_end > now() \gset

CREATE TABLE ops_1m_rebuild_meta AS SELECT now() AS snapshot_at, :'rebuild_from'::timestamptz AS rebuild_from;
CREATE TABLE ops_1m_rebuild_check_1m AS
SELECT date_trunc('day', bucket) AS day, count(*) AS rows, sum(sample_count) AS samples,
       sum(avg_value * sample_count) AS weighted_sum, min(min_value) AS min_value, max(max_value) AS max_value
  FROM metric_samples_1m WHERE bucket >= :'rebuild_from' GROUP BY 1;
CREATE TABLE ops_1m_rebuild_check_1h AS
SELECT date_trunc('day', bucket) AS day, count(*) AS rows, sum(sample_count) AS samples,
       sum(avg_value * sample_count) AS weighted_sum, min(min_value) AS min_value, max(max_value) AS max_value
  FROM metric_samples_1h WHERE bucket >= :'rebuild_from' GROUP BY 1;
SELECT * FROM ops_1m_rebuild_meta;
SQL
$PSQL -At -c "SELECT format('%I.%I', materialization_hypertable_schema, materialization_hypertable_name)
                FROM timescaledb_information.continuous_aggregates WHERE view_name = 'metric_samples_1m'" > "$BK/1m-rebuild-$STAMP.mat"
$PSQL -c "COPY (SELECT * FROM $(cat "$BK/1m-rebuild-$STAMP.mat")
                 WHERE bucket >= (SELECT rebuild_from FROM ops_1m_rebuild_meta)) TO STDOUT (FORMAT binary)" \
  > "$BK/1m-rebuild-$STAMP.export"
ls -l "$BK/1m-rebuild-$STAMP.export"
```

## 4. One-day chunks for new data

0027 already did this. Repeating it is harmless and makes sure the rebuilt rows land in one-day
chunks.

<!-- run -->
```bash
$PSQL -c "SELECT set_chunk_time_interval('metric_samples_1m', INTERVAL '1 day')"
```

## 5. Find where raw data starts

Rows before `keep_until` have no raw samples behind them, so they are copied aside and restored
unchanged.

<!-- run -->
```bash
$PSQL <<'SQL'
ALTER TABLE ops_1m_rebuild_meta ADD COLUMN keep_until timestamptz;
UPDATE ops_1m_rebuild_meta
   SET keep_until = greatest(rebuild_from, coalesce((SELECT min(time) FROM metric_samples), now()));
SELECT * FROM ops_1m_rebuild_meta;
SQL
```

## 6. Replace the chunk (one transaction)

The `DO` block aborts the whole transaction unless exactly one chunk is dropped.

The two marker rows on the node `__invalidate__` exist only inside this transaction. They log an
invalidation over `[keep_until, now]`, which step 7's refresh then rebuilds from raw.

<!-- run -->
```bash
$PSQL <<SQL
$PREAMBLE
SELECT rebuild_from, keep_until FROM ops_1m_rebuild_meta \gset
BEGIN;
CREATE TABLE ops_1m_rebuild_keep AS
  SELECT * FROM :mat WHERE bucket >= :'rebuild_from' AND bucket < :'keep_until';
DO \$\$
DECLARE dropped integer;
BEGIN
  SELECT count(*) INTO dropped FROM drop_chunks('metric_samples_1m',
      newer_than => (SELECT rebuild_from FROM ops_1m_rebuild_meta),
      older_than => now() + INTERVAL '400 days');
  IF dropped <> 1 THEN
    RAISE EXCEPTION 'expected to drop exactly one chunk, dropped %', dropped;
  END IF;
END
\$\$;
INSERT INTO :mat SELECT * FROM ops_1m_rebuild_keep;
INSERT INTO metric_samples (time, node_id, collector_id, metric, value, unit, kind)
VALUES (:'keep_until', '__invalidate__', 'ops', 'ops', 0, 'ops', 'ops'),
       (now() - INTERVAL '2 minutes', '__invalidate__', 'ops', 'ops', 0, 'ops', 'ops');
DELETE FROM metric_samples WHERE node_id = '__invalidate__';
COMMIT;
SQL
```

## 7. Rebuild from raw

<!-- run -->
```bash
$PSQL <<'SQL'
SELECT rebuild_from, keep_until FROM ops_1m_rebuild_meta \gset
CALL refresh_continuous_aggregate('metric_samples_1m', :'keep_until'::timestamptz, now() - INTERVAL '1 minute');
CALL refresh_continuous_aggregate('metric_samples_1h', :'rebuild_from'::timestamptz, now() - INTERVAL '1 hour');
SQL
```

## 8. Post-checks

Expected results:
- **Chunk layout:** `long_chunks` is 0, and the new chunks are one day each.
- **Comparison:** both lists show no differing day.

The comparison covers whole days that ended at least two hours before the snapshot. The current day
keeps changing, because ingest continued while the jobs were paused.

<!-- run -->
```bash
$PSQL <<SQL
$PREAMBLE
SELECT count(*) FILTER (WHERE range_end - range_start > INTERVAL '1 day') AS long_chunks,
       count(*) AS chunks, min(range_start), max(range_end)
  FROM timescaledb_information.chunks
 WHERE format('%I.%I', hypertable_schema, hypertable_name) = :'mat';
\echo 1m days that differ:
SELECT s.day, s.rows, n.rows AS rows_now, s.samples, n.samples AS samples_now
  FROM ops_1m_rebuild_check_1m s
  LEFT JOIN (SELECT date_trunc('day', bucket) AS day, count(*) AS rows, sum(sample_count) AS samples,
                    sum(avg_value * sample_count) AS weighted_sum, min(min_value) AS min_value, max(max_value) AS max_value
               FROM metric_samples_1m GROUP BY 1) n USING (day)
 WHERE s.day + INTERVAL '1 day' <= (SELECT snapshot_at - INTERVAL '2 hours' FROM ops_1m_rebuild_meta)
   AND (n.rows IS DISTINCT FROM s.rows OR n.samples IS DISTINCT FROM s.samples
        OR abs(n.weighted_sum - s.weighted_sum) > 1e-6 * greatest(abs(s.weighted_sum), 1)
        OR n.min_value IS DISTINCT FROM s.min_value OR n.max_value IS DISTINCT FROM s.max_value);
\echo 1h days that differ:
SELECT s.day, s.rows, n.rows AS rows_now, s.samples, n.samples AS samples_now
  FROM ops_1m_rebuild_check_1h s
  LEFT JOIN (SELECT date_trunc('day', bucket) AS day, count(*) AS rows, sum(sample_count) AS samples,
                    sum(avg_value * sample_count) AS weighted_sum, min(min_value) AS min_value, max(max_value) AS max_value
               FROM metric_samples_1h GROUP BY 1) n USING (day)
 WHERE s.day + INTERVAL '1 day' <= (SELECT snapshot_at - INTERVAL '2 hours' FROM ops_1m_rebuild_meta)
   AND (n.rows IS DISTINCT FROM s.rows OR n.samples IS DISTINCT FROM s.samples
        OR abs(n.weighted_sum - s.weighted_sum) > 1e-6 * greatest(abs(s.weighted_sum), 1)
        OR n.min_value IS DISTINCT FROM s.min_value OR n.max_value IS DISTINCT FROM s.max_value);
SQL
```

If anything differs, do not resume the jobs. Roll back (below).

## 9. Resume the jobs and clean up

<!-- run -->
```bash
$PSQL <<'SQL'
SELECT j.job_id, j.proc_name, (alter_job(j.job_id, scheduled => true)).scheduled
  FROM timescaledb_information.jobs j
  JOIN timescaledb_information.continuous_aggregates a
    ON a.materialization_hypertable_schema = j.hypertable_schema
   AND a.materialization_hypertable_name   = j.hypertable_name
 WHERE a.view_name IN ('metric_samples_1m', 'metric_samples_1h')
   AND j.proc_name IN ('policy_refresh_continuous_aggregate', 'policy_compression');
SELECT j.job_id, j.proc_name, a.view_name, j.scheduled
  FROM timescaledb_information.jobs j
  JOIN timescaledb_information.continuous_aggregates a
    ON a.materialization_hypertable_schema = j.hypertable_schema
   AND a.materialization_hypertable_name   = j.hypertable_name;
DROP TABLE IF EXISTS ops_1m_rebuild_keep;
SQL
```

**Keep for a few days, then remove by hand:**
- the tables `ops_1m_rebuild_meta`, `ops_1m_rebuild_check_1m` and `ops_1m_rebuild_check_1h`;
- `$BK/1m-rebuild-$STAMP.*` and `$BK/pre-1m-rebuild-$STAMP.dump`.

**Verify:**
- 1m and 1h charts in the UI show the past days.
- Over the next days, `timescaledb_information.chunks` for the 1m rollup shows one-day chunks;
  those older than two days are compressed, and those older than 15 days are gone.

## Rollback

### From the export (1m differs)

This puts the exported rows back, replaces the rebuilt ones, and rebuilds anything newer than the
snapshot from raw. Run it in the same shell; `STAMP` names the export from step 3.

<!-- rollback -->
```bash
$PSQL <<SQL
$PREAMBLE
SELECT rebuild_from, snapshot_at FROM ops_1m_rebuild_meta \gset
BEGIN;
SELECT drop_chunks('metric_samples_1m', newer_than => :'rebuild_from'::timestamptz,
                   older_than => now() + INTERVAL '400 days');
COMMIT;
SQL
$PSQL -c "COPY $(cat "$BK/1m-rebuild-$STAMP.mat") FROM STDIN (FORMAT binary)" < "$BK/1m-rebuild-$STAMP.export"
$PSQL <<'SQL'
SELECT rebuild_from, snapshot_at FROM ops_1m_rebuild_meta \gset
BEGIN;
INSERT INTO metric_samples (time, node_id, collector_id, metric, value, unit, kind)
VALUES (:'snapshot_at'::timestamptz - INTERVAL '2 hours', '__invalidate__', 'ops', 'ops', 0, 'ops', 'ops'),
       (now() - INTERVAL '2 minutes', '__invalidate__', 'ops', 'ops', 0, 'ops', 'ops');
DELETE FROM metric_samples WHERE node_id = '__invalidate__';
COMMIT;
CALL refresh_continuous_aggregate('metric_samples_1m', :'snapshot_at'::timestamptz - INTERVAL '2 hours', now() - INTERVAL '1 minute');
CALL refresh_continuous_aggregate('metric_samples_1h', :'rebuild_from'::timestamptz, now() - INTERVAL '1 hour');
SQL
```

Then run step 8's checks again, and step 9.

The rows are back in one-day chunks, not in the 70-day layout, which is the layout 0027 intends.

### From the full dump (last resort)

Use this when the database itself is damaged. Everything written after step 2 is lost; agents spool
during the outage.

1. `docker compose -f docker-compose.prod.yml stop atlas-server`.
2. Restore into a new database:
   - `CREATE DATABASE atlas_restore;`
   - in `atlas_restore`: `CREATE EXTENSION IF NOT EXISTS timescaledb; SELECT timescaledb_pre_restore();`
   - `docker exec -i $PG pg_restore -U atlas -d atlas_restore < $BK/pre-1m-rebuild-$STAMP.dump`
   - `SELECT timescaledb_post_restore();`
3. Swap the databases:
   - `ALTER DATABASE atlas RENAME TO atlas_broken;`
   - `ALTER DATABASE atlas_restore RENAME TO atlas;`

   Both statements run from the `postgres` database.
4. Start atlas-server. Then verify `/readyz` and that ingest resumes.
5. Drop `atlas_broken` once satisfied.
