# Step 15a — Disk safety and retention (plan)

Status: implemented 2026-12-06 with the decisions below (uncommitted; nothing run in production).
Date: 2026-12-06. Out of scope: 15c (Timescale job health, storage alerts), D1/D2 (outage handling).

## Decisions (2026-12-06)

| Q | Decision | Where it landed |
|---|---|---|
| Q1 | The rebuild is approved, but as a separate later step. The 12-07 maintenance only drops `_hyper_3_2`. | `docs/operations/runbooks/1m-chunk-rebuild.md`, tested end to end on scratch, including the rollback. Not in 0027. |
| Q2 | Skip the `retention.go` refactor. | No change. |
| Q3 | Coverage comes from the chunk catalog with a 5-minute cache. | `internal/storage/metric/coverage.go` |
| Q4 | No fallback for an explicit `resolution=`. Auto mode only; the response reports the tier used. | `metric.Repository.Query` |
| Q5 | `temp_file_limit=5GB`. | `docker-compose.prod.yml`; proof below. |
| Q6 | Decision C: seven dumps on the same disk. Off-host backup is a follow-up. | `deploy/ops/backup.sh` |
| Q7 | The timer is installed by hand, using runbook commands. | `docs/operations/runbooks/disk-space.md` |
| Q8 | Daily dumps exclude raw, 1m and 1h data. | `deploy/ops/backup.sh`; restore proven below. |
| Q9 | Policies stay as they are; the differences are listed below. | This section. |

**Q5 proof** (scratch 2.17.2):
- A one-day raw chunk of 2.57 GB, with 10.4 M rows and production-shaped series, compressed to
  90 MB in 10–27 s under `temp_file_limit=5GB`.
- It wrote 1.21 GB of temporary files, about 47 % of the chunk. The amount was the same with
  `maintenance_work_mem` at 1 GB and at 64 MB.
- So 5 GB leaves about 4× headroom over the largest legitimate sort.
- **Interaction with the 2 GiB free-space guard:**
  - The limit is per process and blind to free disk.
  - Under about 1.5 GB free, a raw compression can fill the disk before the limit applies.
  - The deploy guard checks free space only at deploy time.
  - The runbook therefore pauses raw compression below 5 GB free; 15c should alert well before
    that.

**Q8 proof** (scratch):
- **Test database:** 260 MB, with 1.15 M raw rows, 288 k 1m rows, 4.8 k 1h rows, 1 500 events,
  500 heartbeats, 30 alert-history rows, users, nodes, monitors and notification rules.
- **Dump size:** 211 KB.
- **Restore:** `timescaledb_pre_restore` → `pg_restore --exit-on-error` → `timescaledb_post_restore`
  into an empty database.
  - Every non-metric table matched row for row.
  - Raw, 1m and 1h came back empty.
  - All 17 policy jobs were present.
  - New samples materialized into both rollups.
  - `drop_chunks` and the compression jobs ran.
- **Production dump size is not known.** It is dominated by events, alert history and
  heartbeats. Measure it with the first manual run (runbook, "Install the daily backup").

**Q9: retention that differs from the 180-day business rule (2026-11-27). Follow-up, not changed
here:**

| Data | Current | Rule |
|---|---|---|
| `metric_samples_1h` | 2 years | 180 days |
| `alert_history` | 1 year | 180 days |
| `monitor_heartbeats_1h` | 365 days | 180 days |
| `monitor_events` (app prune) | 365 days | 180 days |
| `notification_deliveries` failed (app sweep) | 90 days | within the rule |
| `user_audit_log`, `incidents`, `incident_members` | no retention | 180 days |

**Follow-ups:**
- Off-host copy of the daily backup (Q6).
- 180-day alignment (Q9).
- `metric_latest` is pruned only when Fleet is enabled (found in §2; Q2 deferred).

## 0. Findings that change the plan

These were checked on a scratch `timescale/timescaledb:2.17.2-pg17` container, the image production
uses, with migrations 0001–0002 applied and synthetic data.

1. **The 1m cagg's chunks span 70 days.** A continuous aggregate's materialized hypertable gets
   10 × the source chunk interval when it is created, and `metric_samples` was 7 days then. The
   chunk boundaries are aligned to the epoch, so production has exactly these chunks:
   - `2026-09-24 → 2026-12-03`: the "old 70-day chunk" being dropped on 2026-12-07.
   - `2026-12-03 → 2027-02-11`: the **current** chunk. It keeps growing, about 420 MB a day.

   A retention or compression policy only acts on whole chunks, using the chunk's `range_end`:
   - Retention of 15 days drops the current chunk on 2027-02-26 at the earliest.
   - Compression (compress_after 2 days) touches it on 2027-02-13 at the earliest.

   By then it is about 70 × 420 MB ≈ **29 GB**. After the 12-07 drop there are roughly 24 GB free,
   so the disk fills around the start of February 2027 (see §1.6). **Settings alone do not fix
   the 1m growth.** Two things are also needed:
   - `set_chunk_time_interval('metric_samples_1m', '1 day')` (in 0027);
   - a one-time rebuild of the current chunk (§1.6, a manual step like the 12-07 drop).
2. **Compression of this cagg is supported on 2.17.2.** All of the following were verified:
   - `ALTER MATERIALIZED VIEW metric_samples_1m SET (timescaledb.compress = true, …)` plus
     `add_compression_policy('metric_samples_1m', …)` run inside one transaction (the migrator
     wraps every migration in one).
   - The policy compresses eligible chunks. Querying through the view and refreshing the 1h cagg
     on top still work, and the 1h values were unchanged.
   - Re-applying the same settings while compressed chunks exist also works.
3. **The size of compression's temporary space was measured.** `compress_chunk` sorts in memory
   up to `maintenance_work_mem` and spills to temp files beyond that.
   - The spill was about **40 % of the chunk size**: a 300 MB chunk with 64 MB of
     maintenance_work_mem spilled 123 MB. With 1 GB of memory it spilled nothing.
   - With `temp_file_limit` lower than that, `compress_chunk` fails cleanly. The chunk stays
     uncompressed and nothing else is affected.
4. **Compression ratio on the 1m data was about 9–10×** on synthetic random data: 305 MB became
   29 MB, and 64 MB became 7 MB. Explicit `segmentby node_id, metric` and the default (all
   group-by columns) gave the same ratio within 2 %. Real data usually compresses better; raw
   compressed about 95×.
5. **First policy run can race retention.** The retention and compression jobs started in the
   same second, and one compression run logged `Failed` with the detail "chunk deleted by other
   transaction". It does no harm, but 15c will count it as a job error, so 0027 delays the first
   compression run.
6. **pgx drops Postgres NOTICE and WARNING messages by default.** Timescale reports chosen
   defaults that way (for example `defaulting compress_segmentby to …`), and so does any
   `RAISE WARNING` in a migration. See §3.
7. **There is no `retention.go`** in the repo. Retention is spread over three loops; see §2.
8. **The UI does not choose the resolution; the server does.** `metric.autoResolution` in
   `internal/storage/metric/model.go` picks from the span: 6 h or less is raw, 14 d or less is 1m,
   anything longer is 1h. The web app never sends `resolution`.

## 1. Migration 0027 (settings only)

### 1.1 Design

New file `migrations/0027_metric_1m_retention_compression.sql`, which runs in the migrator's single
transaction. Every statement is idempotent and does no data work:

```sql
-- 1m rollups: 15 days (the API reads 1m for spans up to 14 days), 1-day chunks so
-- retention and compression act daily, and compression after 2 days.
SELECT remove_retention_policy('metric_samples_1m', if_exists => TRUE);
SELECT add_retention_policy('metric_samples_1m', INTERVAL '15 days');

-- New chunks only; the existing 70-day chunk is handled by the runbook (§1.6).
SELECT set_chunk_time_interval('metric_samples_1m', INTERVAL '1 day');

ALTER MATERIALIZED VIEW metric_samples_1m SET (
    timescaledb.compress           = true,
    timescaledb.compress_segmentby = 'node_id, metric',
    timescaledb.compress_orderby   = 'collector_id, unit, kind, labels, bucket DESC');

-- remove+add so a re-run (or a hand-made policy from 12-07) converges on these values;
-- initial_start avoids racing the retention job on the first run.
SELECT remove_compression_policy('metric_samples_1m', if_exists => TRUE);
SELECT add_compression_policy('metric_samples_1m', compress_after => INTERVAL '2 days',
    initial_start => now() + INTERVAL '1 hour');

-- Guard (see 1.2): DO block that pauses the new compression job and RAISEs WARNING
-- if an eligible uncompressed 1m chunk is larger than the threshold.
```

Choices:
- **compress_after 2 days.** It is longer than the 1m refresh window (start_offset 2 h), so
  refreshes never write into a compressed chunk. The 1h cagg's 3-day refresh reads compressed 1m
  data, which was verified.
- **segmentby `node_id, metric`.** It is the same as raw and matches the query filter
  (`node_id = $1 AND metric = ANY($4)`). An explicit setting also avoids relying on a default
  that is only announced by a NOTICE.
- **Left unchanged:** raw retention, raw compression and raw chunk interval; events; heartbeats;
  alert_history; the 1h cagg (70-day chunks, 198 MB); every refresh policy.

### 1.2 Free-disk guard

The migration cannot see free disk space. Postgres has no SQL function for it; the only way is
`COPY … FROM PROGRAM 'df'`, which needs superuser and runs a shell inside the database. I reject
that.

I verified that the migration itself needs no temporary space: it is catalog changes only and runs
in milliseconds. The only work that needs temp space is the **compression job, later**. So the
guard has three layers:

| Layer | Where | Trips when | What happens |
|---|---|---|---|
| A. Host free space | ci.yml deploy script, **first line, before `docker compose pull`** | Free space on the filesystem holding the `atlas-postgres-data-prod` volume is < 2 GiB | The deploy job prints the free space and the runbook link, then `exit 1`. Nothing is pulled and no container is recreated, so **0027 is not applied**. The running version keeps serving. Re-run the deploy after freeing space. |
| B. Big-chunk guard | DO block at the end of 0027 | Any uncompressed 1m chunk with `range_end` between now − 15 d and now − 2 d is > 1 GiB. Compressing it would need ≈ 40 % of its size as temp. | The migration **still commits**, so retention and chunk-interval changes take effect. The compression job is created **paused** (`alter_job(…, scheduled => false)`) and the block does `RAISE WARNING` naming the chunk, its size, and a HINT with the exact `alter_job(…, scheduled => true)` to run. The warning reaches atlas-server's log through OnNotice (§3). atlas-server starts normally; no crash loop. |
| C. Postgres temp cap | compose `-c temp_file_limit` (§5) | Any single process, including a Timescale job, would exceed the cap | That statement fails with `temporary file size exceeds temp_file_limit`. A compression run leaves its chunk uncompressed. The job is marked failed and retries on its next schedule. |

Notes on layer B:
- The threshold is `coalesce(current_setting('atlas.compress_guard_bytes', true)::bigint,
  1073741824)`, so the integration test can lower it with `SET` without seeding gigabytes.
- Once the old 70-day chunk is gone (12-07), only 1-day chunks of about 420 MB exist, so in
  steady state B never trips.
- If 0027 runs **before** the 12-07 drop, the 09-24 → 12-03 chunk (about 9 GB) is eligible and B
  trips. That is exactly when it should.
- B was tested on scratch both ways: it trips with the old chunk present and passes after the
  drop. Applying the migration twice converges both times.

### 1.3 Files

- `migrations/0027_metric_1m_retention_compression.sql` (new).
- `.github/workflows/ci.yml` (layer A, shared with §6).
- `docker-compose.prod.yml` (layer C, shared with §5).

### 1.4 Risks

- **Brief lock.** `ALTER MATERIALIZED VIEW … SET` and `set_chunk_time_interval` take short
  catalog locks on the cagg, and the 1m refresh job (every minute) waits a moment. It is
  milliseconds on scratch.
- **Late data is not materialized in 1m.** If spooled agent data older than 2 days arrives, it
  lands in raw but is not in 1m. That is already the case today because the refresh window is
  2 h. Unchanged; noted for D1/D2.
- **Shrinking 1m loses detail for older 1m queries.** Spans of 14 days or less read 1m, and with
  15 days kept that is covered. For explicit `resolution=1m` API calls older than 15 days, see §4.
- **Rollback.** Migrations are forward-only, and the previous release runs fine against the new
  settings. To undo the policy values, add a later migration; none of this changes data.

### 1.5 Tests

Integration tests use the throwaway Timescale container on port 55432 and the `integration` tag.
They live in `internal/platform/postgres/` (next to the existing migration integration tests) or
`internal/storage/metric/`.

1. **Fresh migrate.** The 1m job config has `drop_after = 15 days`, a compression job with
   `compress_after = 2 days` that is scheduled, a 1-day dimension interval, and
   `segmentby = node_id, metric`.
2. **Unchanged policies.** Raw (30 d, compress 1 d), 1h (2 y), events (180 d, compress 1 d),
   monitor_heartbeats (30 d, compress 2 d), heartbeats_1h (365 d) and alert_history (1 y) are
   unchanged; snapshot `timescaledb_information.jobs` before and after.
3. **Idempotent.** Run the 0027 SQL a second time in a transaction; the job set and values are
   identical and there are no duplicate jobs.
4. **After the drop.** Seed 1m, `drop_chunks` the old chunk, then migrate: compression is
   scheduled and there is no warning.
5. **Guard trips.** Seed an eligible uncompressed chunk, `SET atlas.compress_guard_bytes = 1`,
   then migrate. The migration commits, the compression job has `scheduled = false`, and the
   WARNING is captured by the OnNotice log handler (§3).
6. **Compression works.** `CALL run_job(<compression job>)` compresses eligible 1-day chunks.
   `metric.Repository.Query` at 1m returns identical series before and after.

### 1.6 The current 70-day chunk: amend the 12-07 manual procedure (open question Q1)

**Recommended:** do it on 12-07 together with the planned drop. It was tested end to end on
scratch, including a raw gap like production's, and gave identical 1m values and 1-day chunks
afterwards.

1. **Read-only checks:**
   - `df -h` on the volume's filesystem;
   - the 1m chunk list with sizes;
   - `SELECT min(time) FROM metric_samples` (call it `raw_min`; raw before about 12-04 was
     dropped earlier).
2. **Pause both refresh jobs:** `alter_job(<1m refresh>, scheduled => false)` and the same for
   `<1h refresh>`.
3. `SELECT set_chunk_time_interval('metric_samples_1m', INTERVAL '1 day');`
4. **Planned drop:** `SELECT drop_chunks('metric_samples_1m', older_than => '2026-12-03 00:00+00');`
5. **One transaction:**
   1. copy the 1m rows in `[2026-12-03, raw_min)` into `ops_keep_1m` (they have no raw behind
      them and cannot be rebuilt);
   2. `drop_chunks(…, newer_than => '2026-12-03', older_than => '2027-03-01')`, which drops the
      current 70-day chunk;
   3. insert `ops_keep_1m` back into the materialized hypertable; this creates 1-day chunks;
   4. insert two marker rows into `metric_samples` (node `__invalidate__`, at `raw_min` and at
      now − 2 min), then delete them. This logs a cagg invalidation over `[raw_min, now]`, which
      2.17 needs because `refresh_continuous_aggregate` has no `force` and skips a dropped region.
6. `CALL refresh_continuous_aggregate('metric_samples_1m', raw_min, now() - '1 minute');`
   This rebuilds about 3 days, roughly 1.3 GB plus WAL.
7. **Resume both refresh jobs.** Then run
   `CALL refresh_continuous_aggregate('metric_samples_1h', '2026-12-03', now() - '1 hour')`.
8. **Verify:** the 1m chunks are 1 day each; a spot query matches the counts from before; drop
   `ops_keep_1m`.

**Why pause 1h:** on scratch, refreshing 1h between the drop and the rebuild recomputed its
recently invalidated hours from an empty 1m, which emptied them. After the rebuild and a 1h
refresh, all 1h rows matched the earlier snapshot (0 mismatches).

**Alternatives:**
- (b) Skip the rebuild and only drop the current chunk. You lose 1m for 12-03 → 12-07; 1h keeps
  it.
- (c) Do nothing, and the disk fills about February 2027.

## 2. retention.go cleanup

**No `retention.go` exists** (open question Q2: did you mean a file from another branch, or the
retention code in general?). The retention code that does exist:

| What | Where | Cadence / retention |
|---|---|---|
| `ingested_envelopes` | `internal/app/fleet.go` `pruneLoop` → `fleet.Repository.PruneIngestedEnvelopes` | hourly / 48 h |
| `metric_latest` | same `pruneLoop` → `metric.Repository.PruneLatest` | hourly / 24 h |
| `notification_deliveries` | `notification.Engine` retention ticker → `SweepDeliveries` | hourly / delivered 30 d, failed 90 d |
| `monitor_events` | `monitor.Scheduler.prune` | daily / 365 d |
| Hypertables and caggs | Timescale policies (0002, 0005, 0006, 0025) | — |

Proposal (small, no behaviour change in production):
- **Move `pruneLoop` out of the fleet pipeline** into a new `internal/app/retention.go` component
  that always starts.
  - Today `metric_latest` is written by every ingest path (`metric.Repository.InsertBatch`) but
    pruned only when Fleet is enabled. Production has Fleet on, so it does not show there, but a
    local-only install grows `metric_latest` without bound.
  - The component also runs one prune at start, instead of waiting an hour, and logs the row
    counts it removed.
- **Keep** the delivery sweep in the notification engine, because it is tied to the lease and
  leaving it there is simpler. Keep the monitor prune in the scheduler for the same reason.
- **Remove nothing else.**
- **Files:**
  - `internal/app/fleet.go` (delete `pruneLoop` and its `wg.Add`);
  - new `internal/app/retention.go`;
  - `internal/app/app.go` (register the component);
  - test `internal/app/retention_test.go`, an integration test showing that both tables are
    pruned with Fleet disabled.
- **Risk:** low. Same SQL, same intervals.

If Q2 means something else, this section is replaced.

## 3. OnNotice

**Why it is needed:**
- pgx discards server NOTICE and WARNING messages unless `ConnConfig.OnNotice` is set.
- 0027's guard (§1.2 B) speaks only through `RAISE WARNING`. Without a handler, a paused
  compression job would be invisible.
- Timescale also reports chosen defaults and skipped actions that way, for example "defaulting
  compress_segmentby" and "policy not found, skipping".

**Design:**
- In `internal/platform/postgres/pool.go`, set `poolCfg.ConnConfig.OnNotice` to a handler that
  logs through the pool's `slog` logger, message `postgres notice`, with the attributes
  `severity`, `code`, `message`, `detail`, `hint` and `where`.
- **Log levels:**
  - `WARNING` → Warn;
  - `NOTICE` → Info;
  - `DEBUG`, `LOG` and `INFO` → Debug.
- The migrator uses the same pool, so migration notices are covered.
- No rate limit: Atlas's own queries emit none in normal operation. On a re-run, migrations emit
  some "already exists, skipping" notices at Info.
- **Files:**
  - `internal/platform/postgres/pool.go`;
  - a small `notice.go` holding the handler and the level mapping;
  - tests: a unit test for the mapping, and an integration test in which
    `DO $$ BEGIN RAISE WARNING 'x' USING HINT='h'; END $$` produces one Warn record with
    code/hint, captured by a test `slog` handler.
- **Risk:** log noise if some later code emits many notices. Watch for it; the level mapping
  keeps it at Info or below.

## 4. Resolution-by-age fallback

**Design:** in `internal/storage/metric/model.go`:
- `autoResolution(span)` becomes `autoResolution(from, to, now, coverage)`.
- First pick the tier by span, exactly as today.
- Then, if that tier's earliest available time is after `from`, step to the next coarser tier:
  raw → 1m → 1h. 1h is the floor and always answers.

Raw keeps 30 d and 1m keeps 15 d, so raw covers further back than 1m. Stepping goes coarser,
never finer, so the point budget holds.

**Coverage, where each tier's data starts (open question Q3):**
- **(a) Recommended:** read it from the catalog. Use
  `SELECT min(range_start) FROM timescaledb_information.chunks` per hypertable, cached for
  10 minutes in the repository, and fall back to (b) on error. This also covers manual drops
  such as 12-07: until about 12-18, a 7-day query that starts before 12-03 should go to 1h.
  Retention-based coverage would wrongly say 1m covers it.
- **(b)** Fixed constants that mirror the policies: raw 30 d, 1m 15 d.

**Rules:**
- **Explicit `resolution=`** from an API caller is honoured as today, with no fallback (open
  question Q4).
- `Result.Resolution` already reports the tier that answered, so the UI labels stay correct.

**Files:**
- `internal/storage/metric/model.go` (`Normalize`, `autoResolution`);
- `internal/storage/metric/query.go` (the coverage lookup, cache and `Normalize` call);
- tests in `model_test.go` (table test of span × age × coverage) and an integration test: seed 1m
  only from a later start, query a 7-day span starting earlier, expect `resolution = 1h` and
  non-empty data.

**Risk:**
- A query that straddles the boundary gets coarser points for its whole span. That is
  acceptable, because the alternative is a half-empty chart.
- The catalog query costs about 1 ms; with the cache it runs once per 10 minutes.

## 5. Docker log rotation, temp_file_limit and log_temp_files

**Log rotation:**
- In `docker-compose.prod.yml`, add an `x-logging: &default-logging` anchor
  (`driver: json-file`, `max-size: "10m"`, `max-file: "3"`) and `logging: *default-logging` on
  `postgres`, `atlas-server`, `atlas-ui` and `atlas-fleet-volume-init`.
- The same for `docker-compose.yml` (dev postgres).
- Ceiling: 30 MB per container.

**Postgres:** append to the existing `command:` list:
- `-c temp_file_limit=2GB` (open question Q5 on the value). It caps temp per process, so one
  runaway sort or compression cannot fill the disk.
  - A 1-day raw chunk is about 2 GB uncompressed, so its worst-case spill is about 0.8 GB, which
    fits.
  - A 1-day 1m chunk spills about 0.2 GB at most.
- `-c log_temp_files=64MB`: log every temp file of 64 MB or more, so large spills show up in
  `docker logs`.

**Risks:**
- **Brief Postgres restart.** Changing `logging`/`command` recreates the container on the next
  `docker compose up -d`, a restart of about 10–30 s. atlas-server reconnects, and agents spool
  during the gap (D1/D2). Deploy in a quiet window.
- **Rotation is not retroactive.** It applies only to recreated containers; the existing
  oversized logs are truncated by the runbook (§8).

**Tests:**
- `docker compose -f docker-compose.prod.yml --env-file .env.prod.example config` shows the
  logging block and the flags.
- On a local scratch run, `SHOW temp_file_limit` and `SHOW log_temp_files` return the new values.
- A sort above the cap fails with the expected error (the same behaviour as the compression test
  in §0.3).

## 6. prune-images.sh and the ci.yml step

**`deploy/ops/prune-images.sh`** (new, `bash`, `set -euo pipefail`):
- **Scope:** only `ghcr.io/hexanecreations/atlas-server` and `ghcr.io/hexanecreations/atlas-ui`.
- **Keep, per repository:**
  - every image used by any container, running or stopped (`docker ps -a --format '{{.Image}}'`
    resolved to IDs);
  - the newest 2 tagged versions by `Created`, which are the current release and the one before
    it. That keeps a rollback possible without a pull.
- **Remove:** other tags of those two repositories with `docker image rm` (no `-f`), then
  `docker image prune -f` for dangling layers only.
- **Never:** `-a` on prune, `docker system prune`, any volume or network command.
- **Flags and output:** `--dry-run` prints the plan. It prints the reclaimed bytes
  (`docker system df` before and after).
- **Failure:** removing an image that is in use fails on its own, is logged, and does not abort
  the rest.

**ci.yml:**
- Copy `deploy/ops/` to `/root/atlas/ops/` in the existing scp step (add it to `source:`).
- In "Configure and deploy", after `docker compose … up -d`:
  - wait for `atlas-server` to stay running for 30 s
    (`docker inspect -f '{{.State.Running}}'`);
  - then `bash ops/prune-images.sh || echo "image prune failed (non-fatal)"`.
- A prune failure never fails a deploy that has already succeeded.
- Layer A of §1.2 also lives in this script, at the top.

**Files:** `deploy/ops/prune-images.sh` (new), `.github/workflows/ci.yml`.

**Risks:**
- If the `Created` order differs from the release order (for example after a re-tag), the
  previous release could be removed; the image is still pullable from GHCR.
- The existing manual images on the host are covered, because they belong to the same
  repositories.

**Tests:**
- shellcheck.
- A local run against a Docker host holding 4 fake tags of each repository plus one stopped
  container on an old tag. Check that the 2 newest tags and the in-use one remain, and that a
  `--dry-run` removes nothing.

## 7. backup.sh and the systemd timer

**`deploy/ops/backup.sh`** (new):
- **Location:**
  - `BACKUP_DIR`, default `/var/backups/atlas`, on the same disk as you said; this is
    Decision C, to be confirmed in Q6;
  - directory `0700 root:root`, files `0600` (`umask 077`).
- **Dump:** `docker exec atlas-postgres-prod pg_dump -U atlas -d atlas -Fc`, streamed to
  `atlas-<UTC timestamp>.dump.partial` and renamed only after it is verified.
  - Runs under `flock /run/atlas-backup.lock` so two runs never overlap.
  - `nice` and `ionice -c3`.
- **Space precheck:** require free space ≥ 1.2 × the last dump size + 2 GiB (2 GiB minimum if
  there is no earlier dump). Otherwise exit 1 without dumping, so the backup never takes the
  disk below the 2 GB guard.
- **Verification:**
  - `pg_restore --list` reads the whole table of contents;
  - the dump is non-empty;
  - the table of contents contains `atlas_schema_migrations` and `users`.
  - On failure the `.partial` file is deleted and the script exits 1.
- **Rotation:** after a verified dump, keep the 7 newest `atlas-*.dump` and delete the rest.
  Rotation runs only after a success, so a failing streak never deletes the last good backup.
- **Logging:** one line each for size, duration and kept count; it goes to the journal.

**Systemd units** (new):
- `deploy/ops/atlas-backup.service`: `Type=oneshot`,
  `ExecStart=/root/atlas/ops/backup.sh`, `Nice=10`, `IOSchedulingClass=idle`.
- `deploy/ops/atlas-backup.timer`: `OnCalendar=*-*-* 03:15:00 UTC`, `Persistent=true`,
  `RandomizedDelaySec=10m`.

**Installation:** open question Q7. Either:
- (a) the deploy job installs and runs `systemctl enable --now atlas-backup.timer`, which is
  idempotent; or
- (b) a one-time manual step in the runbook.

I recommend (b) for the first install. The deploy job only refreshes the script.

**Restore (in the runbook):**
- `timescaledb_pre_restore()`, then `pg_restore`, then `timescaledb_post_restore()` into a
  scratch container.
- A full restore test is a manual monthly drill; the nightly verification only reads the dump.

**Size (open question Q8):**
- Production dump size is unknown. Compressed chunks dump at their compressed size, so a full
  dump is probably 1.5–3 GB. 7 copies would be 10–21 GB on a 47 GB disk, too much on the same
  disk.
- **Option 1:** dump the time-series data in full only weekly (keep 1), and daily dump everything
  except chunk data, keeping 7. Daily uses
  `--exclude-table-data='_timescaledb_internal._hyper_*'` and
  `--exclude-table-data='_timescaledb_internal.compress_hyper_*'`; config, users and fleet come
  to a few MB.
- **Option 2:** keep 7 full dumps on a second disk or remote.
- Measure first: run one dump by hand (read-only) and look at its size.

**Risks:**
- Dumps on the same disk do not survive loss of that disk.
- `pg_dump` holds an `ACCESS SHARE` lock and a snapshot for its duration. A migration cannot
  take a conflicting lock until it ends, but normal ingest is unaffected.

**Tests:**
- shellcheck.
- Against a scratch container named like production:
  - a dump passes verification;
  - rotation keeps exactly 7 newest when there are 9;
  - a low-free-space simulation (`BACKUP_MIN_FREE_BYTES` override) exits 1 without writing;
  - permissions are 0600 and 0700;
  - one restore into a fresh container returns the expected row counts.
- `systemd-analyze verify` on both units.

## 8. Runbook

**`docs/operations/runbooks/disk-space.md`** (new), linked from the runbooks README. Same
format as the others: trigger, numbered steps, verification.

**Check (any level):**
- `df -h /`, `docker system df`;
- `du -sh` of the volume mountpoint;
- top relations (`pg_total_relation_size` over hypertables and caggs via
  `hypertable_size()`);
- `timescaledb_information.job_stats` / `job_errors`;
- Docker log sizes;
- `/var/backups/atlas`.

**70 % — investigate today:**
- find the grower (the queries above);
- check that the compression and retention jobs succeeded on their last run, and that no 1m or
  raw chunk is uncompressed past its compress_after;
- check whether the 0027 guard paused a job (`scheduled = false`, plus the WARNING in the
  atlas-server log).

**80 % — act now:**
- run `prune-images.sh`;
- truncate oversized container logs (`truncate -s 0` on the json log; it is safe, Docker keeps
  writing);
- delete backups beyond the newest 2;
- compress an eligible chunk by hand **only if free space is more than 1.5 × its size**;
- otherwise drop chunks past their retention with `drop_chunks(older_than => …)`.

**90 % — stop growth:**
- everything at 80 %;
- drop the oldest 1m and raw chunks inside retention (data loss, rollups kept);
- if still above 90 %, stop `atlas-server` (agents spool) so ingest stops while you work.

**Full disk / Postgres crash loop (12-03 type):**
1. Do not restart in a loop. Stop the stack with `docker compose stop atlas-server`.
2. Free space **outside** Postgres first: Docker logs, unused images (prune script), old
   backups, `apt clean`, journal (`journalctl --vacuum-size=200M`).
3. Start Postgres and confirm it reaches `ready`.
4. Inside Postgres: `drop_chunks` (never `DELETE`, which needs temp space and WAL).
5. Start atlas-server.
6. Verify: `/readyz`, ingest resumes, jobs succeed on their next run.

**Never:**
- delete anything in `pg_wal`;
- delete or `rm` Docker volumes or their files;
- run `docker volume prune` or `docker system prune --volumes`;
- run `VACUUM FULL` at high usage (it needs a full copy);
- run `compress_chunk` on a large chunk with little free space;
- run `decompress_chunk` at all.

**Recovery checks at the end:**
- free space is above 30 %;
- all jobs succeeded on their last run;
- 1m and raw chunk lists look normal;
- the backup timer is active.

**Risk:** a runbook goes stale. Every SQL statement in it should be one that the §1.5 and §7
tests already run.

## Rollout order

1. **12-07 manual procedure** (§1.6), after a read-only check of free space and chunk list.
2. **Release with:**
   - 0027;
   - OnNotice;
   - the resolution fallback;
   - the retention component;
   - the compose changes (one Postgres restart);
   - the ci.yml guard and prune;
   - the ops scripts.

   0027 then finds no oversized chunk, and the compression policy starts scheduled.
3. **After the deploy:**
   - check the job list, and the first compression run one hour later;
   - check `SHOW temp_file_limit`;
   - install the backup timer (Q7);
   - run one backup by hand;
   - confirm 1m chunks are created daily.
4. **Day 3:** confirm the compressed 1m chunks and their ratio.
5. **Day 16:** confirm retention drops the first 1-day 1m chunk.

**Rollback:**
- Deploy the previous tag; it is kept by the prune script. The schema stays and is compatible.
- Policy values can be reverted with SQL by hand.
- Compose changes revert with the file.

## Steady-state estimate (1m)

- **Uncompressed:** 15 days kept, of which about 3 days are uncompressed: 1.3 GB.
- **Compressed:** 12 days at about 10× gives 0.5 GB.
- **Total:** about **1.8 GB**, against 11 GB today. Without the chunk change it would be about
  29 GB by February.
- Raw, 1h, events and heartbeats are unchanged.

## Open questions

- **Q1:** Should the 12-07 procedure include the rebuild of the current 70-day 1m chunk (§1.6)?
  Without it, retention and compression cannot act on that chunk until February 2027, and the
  disk fills before then. Option (b) loses 1m for 12-03 → 12-07.
- **Q2:** `retention.go` does not exist. Is §2 (moving `pruneLoop` into
  `internal/app/retention.go`) what you meant?
- **Q3:** Resolution coverage from the chunk catalog (recommended) or from fixed constants?
- **Q4:** Should an explicit `resolution=` from an API caller also fall back, or be honoured
  as-is?
- **Q5:** `temp_file_limit` value. 2 GB is proposed. What are production RAM and
  `maintenance_work_mem`? The image tunes them at initdb; the scratch container got 1 GB with
  8 GB RAM.
- **Q6:** Confirm Decision C: backups in `/var/backups/atlas` on the same disk, 7 daily.
- **Q7:** Should the backup timer be installed by the deploy job or by hand once?
- **Q8:** Full dumps ×7 may need 10–21 GB. Choose Option 1 (daily without metric data plus
  weekly full) or Option 2 (second disk or remote) after measuring one dump.
- **Q9:** Business rule from Step 15 (2026-11-27): 180 days for all history. These still differ:
  `monitor_events` 365 d, `alert_history` 1 y, `monitor_heartbeats_1h` 365 d, 1h cagg 2 y. You
  said to leave the other policies unchanged in 15a. Should they be handled in a later step?
