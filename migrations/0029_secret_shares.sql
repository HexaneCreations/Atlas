-- 0029_secret_shares.sql
--
-- Secret share: one Atlas user hands one or more files, or a folder, to one
-- other Atlas user, who can open it exactly once. Opening, revoking and
-- expiring all delete the secret, so these tables only ever hold secrets
-- nobody has read yet.
--
--   secret_shares        one pending secret: who, to whom, what shape, until
--                        when.
--   secret_share_blobs   its sealed bytes, removed with it by the cascade.
--                        A table of its own so listing an inbox never reads
--                        a multi-megabyte value.
--   secret_share_audit   who did what and when. Metadata only: never a file
--                        name, a path, a hash or a byte of content.
--   permissions          gains secrets.share, held by every role.
--   pages                gains secrets; full-access keeps every page.
--
-- A folder arrives as one stored (uncompressed) zip built in the browser.
-- The server never extracts it: it is kept and served as opaque bytes.
--
-- The name and the bytes are AES-256-GCM ciphertext under the key in
-- ATLAS_SECRETSHARE_ENCRYPTION_KEY, bound to the share id, the sender and
-- the recipient. The encryption is server-side: whoever holds both this
-- database and that key can read a secret that has not been revealed yet.
--
-- Additive only: the previous release reads none of these objects.
--
-- Re-runnable: every object is created only if needed.

SET LOCAL lock_timeout = '5s';

-- -------------------------------------------------------------- secrets ----

CREATE TABLE IF NOT EXISTS secret_shares (
    id                text        PRIMARY KEY,
    sender_user_id    text        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    recipient_user_id text        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    -- file: the bytes are the one file. archive: the bytes are a stored zip.
    kind              text        NOT NULL,
    -- How many files the secret holds.
    entry_count       integer     NOT NULL,
    -- The sum of the file sizes, without any zip framing.
    content_bytes     bigint      NOT NULL,
    -- The length of the sealed blob as stored.
    stored_bytes      bigint      NOT NULL,
    -- True when the name, or a file in the archive, has a type that runs
    -- code when opened. A warning for the recipient, never a refusal.
    risky_type        boolean     NOT NULL DEFAULT false,
    -- The sanitised download name, sealed under key_id.
    name_ciphertext   bytea       NOT NULL,
    key_id            text        NOT NULL,
    created_at        timestamptz NOT NULL DEFAULT now(),
    expires_at        timestamptz NOT NULL,

    CONSTRAINT secret_shares_not_to_self CHECK (sender_user_id <> recipient_user_id),
    CONSTRAINT secret_shares_kind_allowed CHECK (kind IN ('file', 'archive')),
    CONSTRAINT secret_shares_entry_count_bounded CHECK (
        entry_count BETWEEN 1 AND 256 AND (kind = 'archive' OR entry_count = 1)),
    -- 50 MiB is the hard ceiling; the server's own limit
    -- (ATLAS_SECRETSHARE_MAX_BYTES, 5 MiB by default) is lower.
    CONSTRAINT secret_shares_content_bytes_bounded CHECK (content_bytes BETWEEN 0 AND 52428800),
    -- 52 MiB: the content ceiling plus zip framing and the cipher's nonce
    -- and tag (28 bytes, which even an empty value carries).
    CONSTRAINT secret_shares_stored_bytes_bounded CHECK (stored_bytes BETWEEN 28 AND 54525952),
    CONSTRAINT secret_shares_name_sealed CHECK (octet_length(name_ciphertext) BETWEEN 29 AND 1024),
    CONSTRAINT secret_shares_key_id_hex CHECK (key_id ~ '^[0-9a-f]{16}$'),
    CONSTRAINT secret_shares_ttl_bounded CHECK (
        expires_at > created_at AND expires_at <= created_at + interval '7 days')
);

COMMENT ON TABLE secret_shares IS
    'Pending one-time secrets from one user to another. A row is deleted when the secret is revealed, revoked or expired; the name and the bytes are encrypted server-side.';

CREATE INDEX IF NOT EXISTS idx_secret_shares_recipient ON secret_shares (recipient_user_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_secret_shares_sender ON secret_shares (sender_user_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_secret_shares_expires_at ON secret_shares (expires_at);

CREATE TABLE IF NOT EXISTS secret_share_blobs (
    share_id   text  PRIMARY KEY REFERENCES secret_shares (id) ON DELETE CASCADE,
    ciphertext bytea NOT NULL,

    CONSTRAINT secret_share_blobs_size_bounded CHECK (octet_length(ciphertext) BETWEEN 28 AND 54525952)
);

-- Ciphertext does not compress; EXTERNAL stores it out of line without trying.
ALTER TABLE secret_share_blobs ALTER COLUMN ciphertext SET STORAGE EXTERNAL;

COMMENT ON TABLE secret_share_blobs IS
    'The sealed bytes of a pending secret: the file, or a stored zip the server never extracts. Deleted with its secret_shares row.';

-- ---------------------------------------------------------------- audit ----

CREATE TABLE IF NOT EXISTS secret_share_audit (
    id                text        PRIMARY KEY,
    share_id          text        NOT NULL,
    action            text        NOT NULL,
    -- The acting user's id, or 'system' for an expiry. Plain text, like the
    -- two below: the record outlives the secret and the users.
    actor_user_id     text        NOT NULL,
    sender_user_id    text        NOT NULL,
    recipient_user_id text        NOT NULL,
    kind              text        NOT NULL,
    entry_count       integer     NOT NULL,
    content_bytes     bigint      NOT NULL,
    expires_at        timestamptz NOT NULL,
    created_at        timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT secret_share_audit_action_allowed CHECK (action IN ('created', 'revealed', 'revoked', 'expired'))
);

COMMENT ON TABLE secret_share_audit IS
    'Who created, revealed, revoked or let expire which secret, and when. Metadata only: no file name, path, hash or content.';

-- A secret is created once and ends once: it cannot be both revealed and
-- revoked, or revealed twice.
CREATE UNIQUE INDEX IF NOT EXISTS idx_secret_share_audit_created
    ON secret_share_audit (share_id) WHERE action = 'created';
CREATE UNIQUE INDEX IF NOT EXISTS idx_secret_share_audit_ended
    ON secret_share_audit (share_id) WHERE action <> 'created';
CREATE INDEX IF NOT EXISTS idx_secret_share_audit_sender ON secret_share_audit (sender_user_id, created_at DESC);

-- ----------------------------------------------------------- permission ----

INSERT INTO permissions (key) VALUES ('secrets.share') ON CONFLICT (key) DO NOTHING;

INSERT INTO role_permissions (role_name, permission_key) VALUES
    ('viewer',     'secrets.share'),
    ('operator',   'secrets.share'),
    ('admin',      'secrets.share'),
    ('superadmin', 'secrets.share')
ON CONFLICT (role_name, permission_key) DO NOTHING;

-- ---------------------------------------------------------------- pages ----

INSERT INTO pages (key, fleet_only) VALUES ('secrets', true) ON CONFLICT (key) DO NOTHING;

INSERT INTO role_access_pages (role_access_name, page_key)
SELECT 'full-access', 'secrets'
WHERE EXISTS (SELECT 1 FROM role_access WHERE name = 'full-access')
ON CONFLICT DO NOTHING;
