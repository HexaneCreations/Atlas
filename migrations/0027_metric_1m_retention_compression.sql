-- 0027_metric_1m_retention_compression.sql
--
-- Bounds the one-minute rollup, which was the largest relation in the
-- database: 90 days, uncompressed, in 70-day chunks (a continuous aggregate's
-- materialization hypertable gets ten times the source chunk interval, and
-- metric_samples was seven days when 0002 created it).
--
-- Settings only. Nothing here reads or rewrites data, so it needs no
-- temporary space and holds catalog locks for milliseconds. The policies do
-- the work later, in the background. Every statement converges when run
-- again, including on a database where chunks were dropped by hand.
--
-- The chunk interval affects new chunks only. A 70-day chunk that already
-- exists is left alone; docs/operations/runbooks/1m-chunk-rebuild.md replaces
-- it by hand.
--
-- Every other hypertable and policy is unchanged.

-- The API reads one-minute rollups for spans up to 14 days; 15 covers that.
SELECT remove_retention_policy('metric_samples_1m', if_exists => TRUE);
SELECT add_retention_policy('metric_samples_1m', INTERVAL '15 days');

-- One-day chunks, so retention and compression act a day at a time, and a
-- chunk being compressed is small (about 420 MB uncompressed in production).
SELECT set_chunk_time_interval('metric_samples_1m', INTERVAL '1 day');

-- Same layout as raw samples: the read path filters on node and metric.
ALTER MATERIALIZED VIEW metric_samples_1m SET (
    timescaledb.compress           = true,
    timescaledb.compress_segmentby = 'node_id, metric',
    timescaledb.compress_orderby   = 'collector_id, unit, kind, labels, bucket DESC'
);

-- Two days is past the refresh policy's two-hour window, so a refresh never
-- writes into a compressed chunk. The first run waits an hour, so it does not
-- race the retention job for the same chunk. remove-then-add makes a re-run
-- (or a policy added by hand) converge on these values.
SELECT remove_compression_policy('metric_samples_1m', if_exists => TRUE);
SELECT add_compression_policy('metric_samples_1m',
    compress_after => INTERVAL '2 days',
    initial_start  => now() + INTERVAL '1 hour');

-- Guard. Compressing a chunk sorts it, and a sort larger than
-- maintenance_work_mem spills about 40% of the chunk's size to temporary
-- files. If an uncompressed chunk the policy would pick up is larger than the
-- threshold (1 GiB, or the atlas.compress_guard_bytes setting), the policy is
-- left paused and a WARNING names the chunk; atlas-server logs it. The rest
-- of this migration still applies.
DO $$
DECLARE
    threshold  bigint := coalesce(
        nullif(current_setting('atlas.compress_guard_bytes', true), '')::bigint,
        1073741824);
    big_chunk  text;
    big_bytes  bigint;
    policy_job integer;
BEGIN
    SELECT format('%I.%I', c.chunk_schema, c.chunk_name), d.total_bytes
      INTO big_chunk, big_bytes
      FROM timescaledb_information.continuous_aggregates a
      JOIN timescaledb_information.chunks c
        ON c.hypertable_schema = a.materialization_hypertable_schema
       AND c.hypertable_name   = a.materialization_hypertable_name
      JOIN chunks_detailed_size(format('%I.%I',
               a.materialization_hypertable_schema, a.materialization_hypertable_name)::regclass) d
        ON d.chunk_schema = c.chunk_schema AND d.chunk_name = c.chunk_name
     WHERE a.view_name = 'metric_samples_1m'
       AND NOT c.is_compressed
       AND c.range_end < now() - INTERVAL '2 days'
       AND c.range_end >= now() - INTERVAL '15 days'
       AND d.total_bytes > threshold
     ORDER BY d.total_bytes DESC
     LIMIT 1;

    IF big_chunk IS NULL THEN
        RETURN;
    END IF;

    SELECT j.job_id INTO policy_job
      FROM timescaledb_information.jobs j
      JOIN timescaledb_information.continuous_aggregates a
        ON a.materialization_hypertable_schema = j.hypertable_schema
       AND a.materialization_hypertable_name   = j.hypertable_name
     WHERE a.view_name = 'metric_samples_1m' AND j.proc_name = 'policy_compression';

    PERFORM alter_job(policy_job, scheduled => false);
    RAISE WARNING 'metric_samples_1m compression policy (job %) is paused: chunk % is % uncompressed, and compressing it needs large temporary space',
        policy_job, big_chunk, pg_size_pretty(big_bytes)
        USING HINT = format('Drop or rebuild that chunk (docs/operations/runbooks/disk-space.md), then run SELECT alter_job(%s, scheduled => true);', policy_job);
END
$$;
