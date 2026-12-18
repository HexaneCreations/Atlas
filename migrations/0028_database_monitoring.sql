-- 0028_database_monitoring.sql
--
-- Central database monitoring: Postgres and Redis endpoints are monitors of
-- type postgres and redis next to the websites.
--
--   monitors            accepts the two types. Their readable target
--                       (type://host:port) is the url; user, password,
--                       database and options are the sealed secret, bound to
--                       the monitor id. allow_unencrypted is the per-monitor
--                       permission to connect without TLS. The retry
--                       interval may go down to 10 s for a database only.
--   monitor_heartbeats  loses its failure CHECK: database checks add failure
--                       classes, and a compressed hypertable cannot gain a
--                       widened constraint. The value is validated in Go.
--   notification_rules  gains the database_down global row.
--   permissions         gains databases.manage, superadmin only.
--   pages               gains databases; full-access keeps every page.
--
-- Every change is a catalog change or a constraint check over the existing
-- rows, which are all http monitors. The previous release keeps working: its
-- repository only reads, claims and evaluates type http.
--
-- Re-runnable: every object is created or dropped only if needed.

SET LOCAL lock_timeout = '5s';

-- ------------------------------------------------------------- monitors ----

ALTER TABLE monitors DROP CONSTRAINT IF EXISTS monitors_type_check;
ALTER TABLE monitors ADD CONSTRAINT monitors_type_check CHECK (type IN ('http', 'postgres', 'redis'));

ALTER TABLE monitors DROP CONSTRAINT IF EXISTS monitors_retry_interval_seconds_check;
ALTER TABLE monitors ADD CONSTRAINT monitors_retry_interval_seconds_check CHECK (
    retry_interval_seconds BETWEEN (CASE WHEN type = 'http' THEN 20 ELSE 10 END) AND 86400
);

ALTER TABLE monitors ADD COLUMN IF NOT EXISTS allow_unencrypted boolean NOT NULL DEFAULT false;

-- A database monitor cannot exist without its credentials.
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'monitors_database_secret') THEN
        ALTER TABLE monitors ADD CONSTRAINT monitors_database_secret
            CHECK (type = 'http' OR secret_ciphertext IS NOT NULL);
    END IF;
END
$$;

-- ----------------------------------------------------------- heartbeats ----

ALTER TABLE monitor_heartbeats DROP CONSTRAINT IF EXISTS monitor_heartbeats_failure_check;

-- ---------------------------------------------------------------- rules ----

INSERT INTO notification_rules
    (id, trigger, node_id, enabled, warn_threshold, crit_threshold, for_seconds, recovery_seconds,
     hysteresis, cooldown_seconds, send_recovery, subject_excludes, updated_by)
VALUES
    ('global-database_down', 'database_down', NULL, true, NULL, NULL, 0, 0, 0, 1800, true, '{}', 'migration')
ON CONFLICT DO NOTHING;

-- ---------------------------------------------------------- permission ----

INSERT INTO permissions (key) VALUES ('databases.manage') ON CONFLICT (key) DO NOTHING;

INSERT INTO role_permissions (role_name, permission_key) VALUES ('superadmin', 'databases.manage')
ON CONFLICT (role_name, permission_key) DO NOTHING;

-- ---------------------------------------------------------------- pages ----

INSERT INTO pages (key, fleet_only) VALUES ('databases', true) ON CONFLICT (key) DO NOTHING;

INSERT INTO role_access_pages (role_access_name, page_key)
SELECT 'full-access', 'databases'
WHERE EXISTS (SELECT 1 FROM role_access WHERE name = 'full-access')
ON CONFLICT DO NOTHING;
