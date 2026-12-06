# Disk space on the Atlas host

For when the Atlas host's disk is filling, or is full. It also covers installing and restoring the
daily backup.

Commands assume a root shell in `/root/atlas` on the production host. They use:

```bash
PSQL="docker exec -i atlas-postgres-prod psql -X -v ON_ERROR_STOP=1 -U atlas -d atlas"
VOL=$(docker volume inspect -f '{{ .Mountpoint }}' atlas-postgres-data-prod)
```

## Never

These turn a full disk into data loss:

- Deleting anything under `pg_wal`, or any file inside the Postgres volume.
- `docker volume rm`, `docker volume prune`, `docker system prune --volumes`, or `docker compose down -v`.
- `VACUUM FULL` or `CLUSTER` while space is short. Both write a full copy of the table first.
- `DELETE` of old metric rows. It needs WAL and leaves the space allocated. Use `drop_chunks`.
- `compress_chunk` on a chunk larger than half the free space. Compression writes temporary files
  of about half the chunk's size, plus the compressed copy.
- `decompress_chunk`. It needs the chunk's full uncompressed size.

## What already protects the disk

| Guard | Where | What happens when it trips |
|---|---|---|
| **Deploy free-space check** | `.github/workflows/ci.yml`, before `docker compose pull` | Under 2 GiB free on the filesystem holding the Postgres volume, the deploy fails. Nothing is pulled or restarted, no migration runs, and the running release keeps serving. |
| **0027 compression guard** | `migrations/0027_metric_1m_retention_compression.sql` | If a one-minute chunk the new policy would compress first is over 1 GiB, the policy is created paused. atlas-server logs a `postgres notice` at warn level with the chunk, its size, and the `alter_job` that resumes it. |
| **`temp_file_limit=5GB`** | Postgres command in `docker-compose.prod.yml` | A statement that writes more than 5 GB of temporary files fails and rolls back. A compression job leaves that chunk uncompressed, marks the run failed, and retries on its next schedule. |
| **`log_temp_files=64MB`** | same | Every temporary file of 64 MB or more is logged with its statement (`docker logs atlas-postgres-prod`). |
| **Log rotation** | every compose service | At most three 10 MB json log files per container. |
| **Image prune** | after each deploy | Keeps the newest two Atlas images per repository and any image a container uses. |
| **Retention and compression policies** | migrations 0002, 0005, 0006, 0025, 0027 | Raw samples 30 days, compressed after 1 day. One-minute rollups 15 days, compressed after 2 days. |

**How `temp_file_limit` and the free-space check interact.** `temp_file_limit` is per process and
does not know how much disk is free. It stops one runaway statement, not a slow fill:

- **Measured on 2.17.2:** compressing a 2.5 GB one-day raw chunk wrote 1.2 GB of temporary files
  (also with `maintenance_work_mem` at 64 MB) and produced 90 MB compressed.
- **Under about 1.5 GB free,** that compression can fill the disk before the 5 GB limit applies.
- **Below 5 GB free:**
  - pause the raw compression job (see 90 %);
  - free space before resuming it;
  - do not deploy until the 2 GiB check would pass with room to spare.

## Look first (any level)

```bash
df -h / "$VOL"
docker system df
du -sh /var/lib/docker/containers/*/*-json.log 2>/dev/null | sort -h | tail -5
ls -lh /var/backups/atlas
$PSQL <<'SQL'
SELECT hypertable_name, pg_size_pretty(hypertable_size(format('%I.%I', hypertable_schema, hypertable_name)::regclass)) AS size
  FROM timescaledb_information.hypertables ORDER BY 2 DESC;
SELECT view_name, pg_size_pretty(hypertable_size(format('%I.%I', materialization_hypertable_schema, materialization_hypertable_name)::regclass)) AS size
  FROM timescaledb_information.continuous_aggregates;
SELECT j.job_id, j.proc_name, j.hypertable_name, j.scheduled, s.last_run_status, s.last_run_started_at, s.total_failures
  FROM timescaledb_information.jobs j LEFT JOIN timescaledb_information.job_stats s USING (job_id)
 WHERE j.proc_name LIKE 'policy_%' ORDER BY j.job_id;
SELECT job_id, start_time, err_message FROM timescaledb_information.job_errors
 WHERE start_time > now() - INTERVAL '3 days' ORDER BY start_time DESC LIMIT 20;
SELECT hypertable_name, chunk_name, range_start, range_end, is_compressed
  FROM timescaledb_information.chunks
 WHERE NOT is_compressed AND range_end < now() - INTERVAL '2 days' ORDER BY range_start;
SQL
```

## 70 % — find the cause today

1. **Which relation grew?** Compare the sizes above with the steady state:
   - raw samples about 3 GB;
   - one-minute rollup about 2 GB;
   - hourly rollup under 0.5 GB;
   - events about 2 GB.
2. **Is a job not running?** Look for a job with `scheduled = f`, a `last_run_status` that is not
   `Success`, or recent `job_errors`.
   - **A paused 1m compression job** is the 0027 guard. Search atlas-server logs for
     `compression policy`. Deal with the named chunk, either by
     `docs/operations/runbooks/1m-chunk-rebuild.md` or by dropping it if it is past retention.
     Then resume the job with `SELECT alter_job(<job>, scheduled => true);`.
   - **A failed compression** naming `temp_file_limit` means a chunk is too large to compress in
     5 GB. Raw chunks should be one day; check `timescaledb_information.dimensions`.
3. **Are old chunks uncompressed?** An uncompressed chunk older than its policy's
   `compress_after` means compression failed. Check `job_errors` for it.
4. **Outside Postgres:** large container logs mean the container predates log rotation;
   recreate it on the next deploy.

## 80 % — act now

1. **Prune old Atlas images.** Preview with `bash deploy/ops/prune-images.sh --dry-run`, then run
   it without `--dry-run`.
2. **Empty oversized container logs.** This is safe; Docker keeps writing to the same file:
   `truncate -s 0 /var/lib/docker/containers/<id>/<id>-json.log`.
3. **Delete backups beyond the newest two:** `ls -1t /var/backups/atlas/atlas-*.dump | tail -n +3`,
   check the list, then remove those files.
4. **Compress an eligible chunk by hand,** only if free space is more than its size:
   `SELECT compress_chunk('<schema.chunk>');`.
5. **Drop chunks past their retention** if a retention job has fallen behind:
   - `SELECT drop_chunks('metric_samples', older_than => now() - INTERVAL '30 days');`
   - `SELECT drop_chunks('metric_samples_1m', older_than => now() - INTERVAL '15 days');`

## 90 % — stop the growth

1. Do everything in the 80 % section.
2. Pause the raw compression job, so it cannot write temporary files into the last of the space:
   `SELECT alter_job(job_id, scheduled => false) FROM timescaledb_information.jobs WHERE proc_name = 'policy_compression' AND hypertable_name = 'metric_samples';`
3. Drop the oldest data inside retention. **This loses data, but the hourly rollup keeps it.**
   - Raw first: `drop_chunks('metric_samples', older_than => now() - INTERVAL '14 days')`.
   - Then one-minute data: `older_than => now() - INTERVAL '7 days'`.
4. Still over 90 %? Stop atlas-server so ingest stops:
   `docker compose -f docker-compose.prod.yml stop atlas-server`. Agents spool while it is down.
5. Once below 80 %:
   - resume the compression job (`scheduled => true`);
   - start atlas-server.

## Disk full — Postgres in a crash loop

**Symptom:** `PANIC: could not write to file ... No space left on device`, and the container keeps
restarting.

1. **Stop the writers:** `docker compose -f docker-compose.prod.yml stop atlas-server`. Leave
   Postgres alone; restarting it changes nothing.
2. **Free space outside Postgres** until at least 2 GB is free:
   - `bash deploy/ops/prune-images.sh`;
   - truncate container logs (80 %, step 2);
   - delete old backups (80 %, step 3);
   - `journalctl --vacuum-size=200M`;
   - `apt-get clean`.
3. **Check that Postgres is up:** `docker logs --tail 50 atlas-postgres-prod` ends with
   `database system is ready to accept connections`, and `docker exec atlas-postgres-prod pg_isready`
   succeeds.
4. **Free space inside Postgres** with `drop_chunks` only (80 % and 90 % sections). Do not run
   `VACUUM FULL`.
5. **Start atlas-server:** `docker compose -f docker-compose.prod.yml up -d atlas-server`.
6. **Verify:**
   - `/readyz` is healthy;
   - samples are arriving (`SELECT max(time) FROM metric_samples;` is recent);
   - on the next run, every policy job shows `Success`;
   - free space is above 30 %.

## Install the daily backup (once, by hand)

The deploy copies `deploy/ops/` to `/root/atlas/deploy/ops/` but never installs or enables units.
To install:

```bash
chmod 0750 /root/atlas/deploy/ops/backup.sh
install -m 0644 /root/atlas/deploy/ops/atlas-backup.service /root/atlas/deploy/ops/atlas-backup.timer /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now atlas-backup.timer
systemctl start atlas-backup.service            # one run now
journalctl -u atlas-backup.service -n 20 --no-pager
ls -l /var/backups/atlas
systemctl list-timers atlas-backup.timer
```

**Verify:**
- the journal ends with `verified ... (N bytes ...)` and `done; 1 backup(s) kept`;
- `/var/backups/atlas` is `drwx------` and the dump is `-rw-------`;
- the timer lists a next run at 03:15 UTC.

Note the dump's size: it is the baseline for the free-space check.

**What a daily backup holds:**
- Included: schema, migration ledger, users, roles, sessions, nodes, fleet credentials,
  notification channels, rules and deliveries, monitors and heartbeats, events, alert history,
  incidents and the audit log.
- Excluded: rows of raw metric samples and of the one-minute and one-hour rollups. Those
  hypertables restore empty.
- Kept: seven, in `/var/backups/atlas` on the same disk. **This is not an off-host backup:** it
  does not survive loss of the disk.

The script refuses to dump (exit 1, nothing written) when free space would fall below 2 GiB plus
the last dump's size, and when another run holds `/var/backups/atlas/.lock`.

## Restore a daily backup

Restore into a new database, then swap it in. Metric charts start empty from the restore point.

```bash
DUMP=/var/backups/atlas/atlas-<stamp>.dump
docker compose -f docker-compose.prod.yml stop atlas-server
docker exec atlas-postgres-prod psql -U atlas -d postgres -c "CREATE DATABASE atlas_restore"
docker exec atlas-postgres-prod psql -U atlas -d atlas_restore -c "CREATE EXTENSION IF NOT EXISTS timescaledb" -c "SELECT timescaledb_pre_restore()"
docker exec -i atlas-postgres-prod pg_restore -U atlas -d atlas_restore --exit-on-error < "$DUMP"
docker exec atlas-postgres-prod psql -U atlas -d atlas_restore -c "SELECT timescaledb_post_restore()"
docker exec atlas-postgres-prod psql -U atlas -d postgres -c "ALTER DATABASE atlas RENAME TO atlas_before_restore" -c "ALTER DATABASE atlas_restore RENAME TO atlas"
docker compose -f docker-compose.prod.yml up -d atlas-server
```

**Verify:**
- `/readyz` is healthy;
- you can log in;
- nodes, monitors and notification rules are present;
- new samples arrive.

Drop `atlas_before_restore` once satisfied.

`pg_restore` prints warnings about circular foreign keys in the TimescaleDB catalog. They are
expected; `--exit-on-error` stops on a real error.

## Related

- `docs/operations/runbooks/1m-chunk-rebuild.md`: replace the one-minute rollup's 70-day chunk.
- `docs/plans/step-15a.md`: the design and the measurements behind these numbers.
