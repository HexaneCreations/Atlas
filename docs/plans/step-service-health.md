# Service health checks for Postgres and Redis (plan)

Status: replaced on 2026-12-18 by central Postgres and Redis monitoring from atlas-server. The agent-based
design below was not implemented.
Date: 2026-12-16. Code references are to `8dce822`.

## Summary

- The agent gets a new plugin that logs in to each declared Postgres or Redis every 30 s, runs
  `SELECT 1` or `PING`, and reports three numbers: up, latency and an error code.
- Those numbers travel and are stored like every other metric. **No new table, no protocol change.**
- The existing evaluator gets two triggers, `service_postgres_down` and `service_redis_down`, which
  reuse its state machine, rules, cooldown and Teams delivery.
- **One migration is needed**, and it only inserts two default rule rows. It needs your approval (Q1).
- A service's alert state moves only when a *new* check result arrives. A silent node therefore
  cannot cause a service alert.
- Credentials stay in one 0600 file on the node. Only numbers and a short name leave it.

Two existing behaviours would have caused false alerts if simply reused. §3 covers both:

1. A "pending" alert survives a gap in the data, so a node that reboots could fire on its first
   report.
2. Sample age is judged by the agent's clock, which may be up to 5 minutes off.

---

## 1. How it works today, and the smallest design

### What exists

| Part | Today | Where |
|---|---|---|
| Plugin lifecycle | Detect, Init, Collectors, Close. An absent or failed plugin never stops the agent. | `internal/core/plugin/plugin.go:114-137`, `registry.go:103-133` |
| Agent plugin list | Fixed list of six. Plugins get `plugin.NoConfig`, so the agent has no plugin configuration at all today. | `internal/agent/agent.go:198-212` |
| Agent configuration | Environment variables only. | `internal/agent/config.go:75-97` |
| Scheduling | Per-collector interval, random first delay, no overlapping runs, hard timeout, panic isolation. | `internal/core/scheduler/scheduler.go:199-209`, `286-337`, `415-424` |
| Transport | Metrics are spooled to disk, then sent. An envelope more than 5 min old or skewed is rejected. | `internal/core/transport/remote/remote.go:153-157`; `internal/api/agent/handler.go:39`, `297-306` |
| Storage | Each sample goes to `metric_samples` and replaces its row in `metric_latest`. Older samples never overwrite newer ones. | `internal/storage/metric/repository.go:108-125`; `latest.go:32-43` |
| Node liveness | `last_seen_at = now()` (server clock) on every stored envelope. | `internal/storage/metric/repository.go:172` |
| Trigger catalog | A new trigger is a catalog entry, an evaluator function, and a migration that seeds its global rule. | `internal/core/notification/catalog.go:36-38` |
| Rules | Global row plus per-node override, merged field by field, read once per tick. | `notification.go:236-276`; `evaluator.go:285-294` |
| State machine | ok, pending, firing, recovering, with `for`, recovery, hysteresis and cooldown. | `evaluator.go:785-895` |
| Silent node | Stale samples are never handed to the evaluator. Other triggers are skipped while `node_down` fires. | `evaluator.go:129-137`, `374-382` |
| Existing "Service down" | `service_failed`, for **systemd units**, reading `service.up`. | `catalog.go:76-80`; `evaluator_workloads.go:21`, `370-383` |
| Teams card | Title, facts (severity, trigger, node, address, subject, time) and a message. The hostname is looked up at send time. | `sender_teams.go:59-96`, `134-143`; `internal/app/notification.go:171-177` |
| Threshold editor | Memory and disk only. Other rules have just an on/off switch. | `thresholds.go:43-52`; `notification.go:135` |

### Proposed design

Your suggestion of a gauge per node and service, evaluated like the existing triggers, fits well:

- `service_check.up`: 1 or 0.
- `service_check.latency`: seconds, sent only when up.
- `service_check.error_code`: 0 none, 1 connection refused, 2 timeout, 3 login refused,
  4 TLS error, 5 other.

Labels are `service` (`postgres` or `redis`) and `name` (`main` by default).

- **Why the error is a number, not a label.** A label would start a new series each time the error
  changed and leave the old one behind. Container exit codes already use a number
  (`evaluator_workloads.go:20`).
- **Why not the name `service.up`.** It is already the systemd metric.
- **Why not `port.watched.up`.** It already covers 5432 and 6379
  (`internal/plugin/ports/plugin.go:46`, `290-297`), but only says the port is open, which you ruled out.
- **Why not the website monitor subsystem.** It probes from the server and has its own tables. Here
  the probe must run on the node.

---

## 2. Agent

New package `internal/plugin/servicecheck`.

### Configuration

One optional file, `/etc/atlas-agent/service-checks.yaml`. `ATLAS_AGENT_SERVICE_CHECKS_FILE` can point
elsewhere. No file means the feature is off.

```yaml
checks:
  - service: postgres
    name: main                  # optional; shown in Atlas, so never put a secret here
    address: 127.0.0.1:5432     # or unix:/var/run/postgresql/.s.PGSQL.5432
    user: atlas_check
    password: "..."
    database: postgres
    tls: disable                # disable | require | verify
  - service: redis
    address: 127.0.0.1:6379
    user: atlas_check           # leave out for a password-only Redis
    password: "..."
    tls: verify
    ca_file: /etc/atlas-agent/redis-ca.pem
    server_name: redis.internal
```

- **Why a file rather than the env file.** `atlas-agent.env` is installed 0640
  (`packaging/atlas-agent/install.sh:1227`), and environment variables are inherited by child
  processes. The new file is owned by `atlas`, mode 0600. The agent refuses it if group or others
  have any access.
- **Validation:** unknown keys rejected, at most 8 checks, names limited to
  `[a-z0-9-]`, `(service, name)` unique.
- **A bad file** disables only this plugin (`init_failed`); all other monitoring continues.
- **Changes** take effect after `systemctl restart atlas-agent`.

### Check behaviour

| Topic | Proposal |
|---|---|
| Interval | 30 s, **fixed**. The server needs it to decide when data is stale. Disk uses the same approach (`evaluator.go:25-30`). |
| Timeout | 5 s for the whole check: connect, TLS, login, query, close. |
| Jitter | Already provided: a random first delay within the interval. |
| Connections | Short-lived: open, check, close. At most **one per service at a time**, so at most 8 in total. |
| Why not keep one open | An open connection keeps working when Postgres refuses new ones, which would hide a real outage. |
| Slow | An answer within 5 s is **up**, with its latency shown. No "slow" alert in this step. |
| Down | No answer in 5 s is **down, timeout**. |
| Consecutive failures | The agent reports each result as it is. The server's 60 s hold does the counting (§3), so there is one place to tune. |
| Load | 2,880 short connections a day per service. With `log_connections=on`, Postgres logs each one. |

- **Postgres** uses `pgx`, already a dependency, with the simple query protocol so it also works
  through PgBouncer. The plugin sets every connection field itself, because `pgx` otherwise reads
  `PGPASSWORD`, `~/.pgpass` and similar.
- **Redis** needs only `AUTH` and `PING`, so I propose a small internal client instead of a new
  dependency (Q8).
- **Error mapping.** Postgres codes `28P01` and `28000`, and Redis `WRONGPASS`, `NOAUTH` and `NOPERM`,
  become "login refused". "Too many connections", "starting up" and Redis `LOADING` become "other".
- **The run always returns samples, never an error.** The scheduler logs a collector's error text
  (`scheduler.go:477-483`), which is a path driver errors must not reach.

### Suggesting candidates

If a node reports 5432 or 6379 listening and has no check, the Services tab shows a hint with a
link to the setup guide. It uses port data already stored and opens no connection.

For completeness: the existing ports plugin already attempts a TLS handshake, without credentials,
on up to 20 listening ports every 5 minutes, watched ports first
(`internal/plugin/ports/plugin.go:327-334`, `382-408`). This plan does not change that.

---

## 3. Server, database and the "unknown" rule

### Storage

| Data | Stored in | Kept |
|---|---|---|
| Latest result | `metric_latest` | 24 h after the last report (`latest.go:17`) |
| History | `metric_samples`, 1m and 1h rollups | 30 days, 15 days, 2 years (`migrations/0002:127`, `197`; `0027:21`) |
| Alert state | `notification_state` | Existing behaviour |

Each service adds up to 3 series and 8,640 raw rows a day.

**Migration 0028 (needs approval, Q1).** It inserts two rows into `notification_rules`. It creates no
table, column, role or user. Without those rows the triggers have no global rule, which is an error
(`catalog.go:225-229`) and fails an existing test
(`internal/storage/notification/noderules_integration_test.go:14-40`).

### States, defined precisely

"Now" is the server's clock. "Window" is 90 s: three check intervals, the factor already used
(`evaluator.go:39-42`).

| State | Condition |
|---|---|
| **Not set up** | No check result stored for this service in the last 24 h. |
| **Unknown** | The last result is older than the window, **or** the node has not been heard from within the window. |
| **Up / Down** | Neither of the above; the value of the last result. |

Unknown is worked out when read and never stored. It never sends anything.

### Alert rules

1. **Only a new result moves the state.** If the newest result is the one already judged, nothing
   happens. One failed check can never age into an alert by itself.
2. **Results older than the window are ignored**, including spooled results replayed after an outage.
3. **A gap restarts the timer.** If two judged results are more than 90 s apart, a pending alert
   starts its 60 s again and a recovery starts its 120 s again.
4. **Suppressed while `node_down` is active.** For these triggers, active means **firing or
   recovering**. Today's check covers firing only (`evaluator.go:506`), and the current triggers keep
   that behaviour.
5. **A firing alert stays firing through a gap.** Nothing is sent until the node reports again. Then
   it either continues silently or recovers after 120 s.

**Why rule 3 is needed.** On a reboot Postgres stops before the agent, so one "down" result is
recorded and the alert goes to pending. The node then returns minutes later while Postgres is still
starting. The current code compares against the original start time (`evaluator.go:827-837`) and would
fire at once.

**Why rule 1 is needed.** The age check compares the agent's timestamp with the database clock
(`internal/storage/metric/query.go:256-261`), and up to 5 minutes of skew is accepted. With a fast
clock, the last result of a dead node would look fresh for minutes.

Rules 1 and 3 need the time of the last judged result. It goes in the existing `baseline` JSON
column, and only while a service is not ok.

| Situation | Result |
|---|---|
| Agent stopped, node off, or network cut | No new results. Unknown, no service alert. `node_down` handles it after its own 120 s + 480 s. |
| Atlas server or its database is down | No evaluation. Afterwards old results are ignored and timers restart. |
| Node reboots, Postgres is slow to start | Timer restarts. Alert only if still down 60 s after the node returns, or after `node_down` finishes recovering. |
| Agent upgraded or restarted | Short gap, no alert. |
| Check removed while alerting | Unknown for up to 24 h, then the state is deleted silently. |
| Node clock more than 90 s slow | Permanently unknown. The UI says so; the runbook says to fix the clock. |

The repository does not record the cause of the 2026-12-04 false alerts. I worked from your
description: silence must never mean "down" (Q9).

**Outside this scope:** the existing triggers with a hold time (disk, memory, systemd service) have
the same weakness as rule 3. I would not change them here (Q10).

---

## 4. Notifications

### Triggers and defaults

| | `service_postgres_down` | `service_redis_down` |
|---|---|---|
| Title in the rules list | Postgres down | Redis down |
| Enabled | yes | yes |
| `for` / recovery / cooldown | 60 s / 120 s / 1800 s | same |
| Recovery message | yes | yes |

- **"Only for nodes that declare the service"** needs no extra logic. A node without checks reports
  no results, so nothing is evaluated.
- **Per-node override:** the existing on/off switch. Editing `for` would need the threshold API and
  editor extended, so I leave it out (Q6).

### Severity

A refused login or a TLS error means the service answered, so a critical "down" would be wrong. Most
often someone changed a password. I propose (Q2):

- Connection refused, timeout, other: **critical**, "Postgres down".
- Login refused, TLS error: **warning**, "Postgres check needs attention".
- If a warning turns into a real outage, the existing escalation message is sent.

### Timing

| | Best | Worst |
|---|---|---|
| Service stops to Teams message | about 1 min | about 2 min 40 s |
| Service returns to recovery message | about 2 min | about 3 min 30 s |

The worst case adds the check interval (30 s), timeout (5 s), evaluator tick (30 s) and the hold
rounded up to the next tick (90 s). An alert needs at least two failed checks; three is typical.

### Teams wording

**Down**, red title:

> **Postgres down on web-01**
> Severity: critical · Node: web-01 (3f2a91bc…) · Service: Postgres (main) · Time: 2026-12-16 10:04 UTC
> Postgres (main) has not answered for 1 min 30 s. Reason: connection refused. It is probably stopped.

**Login refused**, amber title:

> **Postgres check needs attention on web-01**
> Postgres (main) is running, but it refused Atlas's login. The monitoring password may have changed.

**Recovery**, green title:

> **Recovered: Postgres is answering again on web-01**
> Postgres (main) is answering again. It was down for about 14 min.

- The evaluator knows only the node ID, so the sender adds the hostname to the title, for these two
  triggers only. It also shows "Service: Postgres (main)" instead of the generic "Subject".
- Existing cards do not change. Webhook channels work unchanged.
- A second outage within 30 minutes sends one "Flapping" message, as today (`evaluator.go:838-849`).

---

## 5. UI

- **Node inspector:** a new "Services" tab. The existing Workload tab hides everything when a node is
  silent (`web/src/pages/nodes/NodeInspector.tsx:374`), but this panel must then show "Unknown".

  | Service | Status | Response time | Last checked | Last problem |
  |---|---|---|---|---|
  | Postgres (main) | Up | 4 ms | 12 s ago | None |
  | Redis (main) | Down | – | 20 s ago | Connection refused |
  | Redis (cache) | Unknown: this node is not reporting | – | 14 min ago | – |

  "Last problem" is the latest result's error; it clears when the service recovers.
- **Alert rules tab:** "Postgres down" and "Redis down" appear only on nodes that have such a check or
  a customised rule, so nobody sees a switch that does nothing.
- **Overview:**
  - critical, "1 service down", evidence "web-01 · Postgres (main) · connection refused";
  - warning, "1 service check needs attention", for login or TLS problems;
  - warning, "1 service check not reporting", when the node is up but the check is silent. A silent
    node is already listed, so it is not repeated.
- **Hostnames** use the existing `nodeDisplayName`.
- **API:** one new read-only endpoint, `GET /api/v1/service-checks`, with optional `?node=`. It returns
  status, latency, error class and time, only for nodes the caller may see, using the same filter as
  the node list (`internal/api/v1/nodes.go:93-131`). The server works out the status, so the UI and
  the alerts cannot disagree.

The sidebar already has a "Services" page for systemd units. I would call the tab "Services" as you
asked and title its content "Postgres and Redis checks".

---

## 6. Security

### Where a credential could leak

| Path | Protection |
|---|---|
| Telemetry | Only three numbers and two validated labels are sent. No address, user or database name. |
| Agent health report | It sends a plugin's error text to the server (`internal/agent/health.go:168-173`; `registry.go:174-180`). This plugin uses fixed messages only. |
| YAML errors | The parser can quote the offending value, so the agent reports the line number only. |
| `pgx` errors | `ConnectError` carries the full configuration, including the password. Errors are mapped to a code and dropped, never wrapped or logged. |
| Logs | The password type prints `[REDACTED]` in every format. DSNs are never built as strings. |
| Process list | Nothing is passed on the command line. |
| Remote access to the agent | The only remote operation is container logs (`internal/agent/agent.go:265-275`), which cannot read this file. |
| Uninstall | `--purge` already removes `/etc/atlas-agent` (`uninstall.sh:55`). |

### Limits on use

- **Plaintext only on the machine itself.** Without TLS, only loopback and unix sockets are accepted.
  Any other address requires `tls: verify` (Q4).
- **No password in clear text to Postgres.** Without verified TLS, the agent accepts only hashed login
  methods, using `pgx`'s `RequireAuth`. Otherwise another program listening on 5432 while Postgres is
  stopped could ask for the password.
- **Redis always receives the password as sent**, which is why its account must be able to do nothing
  but `PING`.

### Monitoring accounts

You would create these by hand; neither Atlas nor the installer does. The runbook would give:

```sql
CREATE ROLE atlas_check LOGIN PASSWORD '...' CONNECTION LIMIT 3;
```

```text
ACL SETUSER atlas_check on >... resetkeys resetchannels -@all +ping
```

Redis before version 6 has no ACLs, so its single password gives full access (Q3).

**Remaining risk:** root, or anyone who takes over the agent's user, can read the file. The limited
accounts keep that damage small.

**New network exposure:** none inbound. Outbound is only to the declared addresses.

---

## 7. Tests

**Agent unit tests**
- Configuration: missing file, wrong permissions, unknown key, duplicate, too many checks.
- Error mapping for every class. A slow answer is up; a hung server times out at 5 s.
- Never more than one connection per service.
- **Secret canary:** a known password is run through every failure path. It must not appear in logs,
  samples, plugin state or the health report.

**Evaluator unit tests**, with the existing fake clock
- Fire at 60 s, recover at 120 s, cooldown, warning to critical.
- One test per row of the situation table in §3, including a clock 4 minutes fast.
- A repeated old result never fires. Existing triggers behave as before.

**Integration tests**, with real Postgres and Redis containers
- Up, with password and with TLS.
- **Kill and restore:** stop the container, expect one down message; start it, expect one recovery.
- **Freeze:** pause the container, expect a timeout.
- **Login failure:** wrong password, expect a warning and no "down".
- **Silent node:** stop the agent while the service is down, expect no service message before, during
  or just after `node_down`.
- Migration 0028 applies to a database with existing rules and leaves them unchanged.

**API and web tests:** access filtering, the three states, Overview items, rule visibility, hints.

**CI does not run Go tests today.** The unit and integration jobs are commented out
(`.github/workflows/ci.yml:52-124`), so I would run these locally and report the output.

---

## 8. Rollout

1. **Back up, then deploy the server** with migration 0028. Nothing changes visibly, because no agent
   reports checks yet.
2. **Upgrade one pilot agent.** `--upgrade` replaces only the binary (`install.sh:987-1025`). Without a
   configuration file it behaves as before.
3. **Set up one service on the pilot.** Create the account, write the file, restart the agent, and
   confirm "Up".
4. **Test on purpose**, at a time you choose: stop a non-critical Redis and check both messages.
5. **Watch for 48 hours**, then do the other nodes one at a time.

| Combination | Result |
|---|---|
| New server, old agent | No checks and no alerts; the tab shows at most the setup hint. |
| Old server, new agent | Results are stored as ordinary metrics. No UI, no alerts. |
| Server rolled back | The two extra rules are read but never used, so the old version is unaffected. |

**To switch it off:** turn off the rule for the node, or remove the file and restart the agent.
There is no UI for turning a rule off on all nodes at once.

**Atlas's own host:** the evaluator skips the server's own node ID (`evaluator.go:349-352`). If an
agent there uses the same ID, its services would never alert (Q7).

**Docs:** a new runbook (setup, accounts, changing a password, "unknown", switching off),
`docs/operations/configuration.md`, the agent's `--help`, and an example file in `packaging/`.

---

## 9. Steps, effort and risk

Each step is one reviewable change that leaves the system working.

| Step | Content | Size, with tests | My working time | Risk |
|---|---|---|---|---|
| 1 | Triggers, evaluator rules, card wording, migration 0028 | about 1,000 lines | 15–25 min | **Medium:** alert logic |
| 2 | Read endpoint | about 350 lines | 5–10 min | Low |
| 3 | Agent plugin: configuration and probes | about 1,200 lines | 15–25 min | **Medium:** credentials |
| 4 | Agent wiring, container integration tests | about 500 lines | 15–25 min | Low |
| 5 | UI: tab, rules, Overview, hint | about 700 lines | 10–15 min | Low |
| 6 | Runbook, configuration docs, example file | about 250 lines | 5 min | Low |
| 7 | Pilot and rollout | none | Yours: accounts, deploys, 48 h watch | Low |

That is roughly 1 to 2 hours of my working time, mostly test runs. It is an estimate and excludes your
reviews, deployments and the pilot.

**Main risks**

| Risk | Mitigation |
|---|---|
| False "down" alerts | The five rules in §3, each with a test; pilot first |
| Password leak | Fixed error messages and the canary test |
| A changed password looks like an outage | Warning severity and clear wording |
| Change to shared evaluator code | Existing triggers keep their logic; the full suite must pass |

---

## 10. Open questions

1. **May I add migration 0028, which only inserts two default rule rows?**
   Recommended: yes. There is no clean way to add triggers without it.
2. **Should "login refused" and "TLS error" be a warning instead of critical "down"?**
   Recommended: yes. The service is running; only Atlas's check is broken.
3. **Which Postgres and Redis versions run on the nodes, and is any Redis older than 6?**
   Recommended: for an older Redis, skip the check unless you accept storing its full-access password
   on the node.
4. **Are the services reachable on `127.0.0.1`, or only inside a Docker network?**
   Recommended: support loopback and unix sockets, plus other addresses with verified TLS. A container
   with no published port would need one published on `127.0.0.1`.
5. **Will you create the monitoring accounts yourself from the runbook?**
   Recommended: yes. Nothing in Atlas would create users or roles.
6. **Is an on/off switch per node enough, without editing the 60 s?**
   Recommended: yes for now.
7. **Should services on the Atlas server's own host be covered?**
   Recommended: no. I would first check whether that host's agent uses a separate node ID.
8. **Is a small internal Redis client acceptable instead of adding `go-redis`?**
   Recommended: yes. Only two commands are needed, and it keeps error handling under our control.
9. **What exactly happened on 2026-12-04?**
   Recommended: send me the sequence if you have it, and I will add it as a test. §3 does not depend
   on it.
10. **Should I fix the same "gap" weakness in the existing disk, memory and systemd alerts?**
    Recommended: yes, as a separate change after this one.
