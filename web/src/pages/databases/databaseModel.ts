import { ApiError } from "../../api/client";
import type {
  Database,
  DatabaseHeartbeat,
  DatabaseImportLine,
  DatabaseImportRequest,
  DatabaseImportResponse,
  DatabaseStatus,
  DatabaseTestResponse,
  DatabaseType,
} from "../../api/types";
import type { Tone } from "../../components/Badge";

/** Mirrors internal/core/monitor's database limits and defaults. */
export const DB_RULES = {
  maxName: 100,
  maxConnString: 4096,
  minInterval: 20,
  maxInterval: 86_400,
  maxTimeout: 60,
  defaultInterval: 30,
  defaultTimeout: 10,
  /** Mirrors v1.MaxDatabaseImportLines and v1.MaxDatabaseImportTests. */
  maxImportLines: 50,
  importBatch: 10,
} as const;

export const TYPE_LABEL: Record<DatabaseType, string> = { postgres: "Postgres", redis: "Redis" };

// --------------------------------------------------------------- status ----

export function displayStatus(d: Pick<Database, "status" | "pending">): { label: string; tone: Tone } {
  if (d.pending) return { label: "Rechecking", tone: "warning" };
  if (d.status === "up") return { label: "Up", tone: "success" };
  if (d.status === "down") return { label: "Down", tone: "danger" };
  return { label: "Unknown", tone: "neutral" };
}

// ------------------------------------------------------------ heartbeats ----

export type BeatTone = "up" | "pending" | "down" | "unknown";

/** A check's colour: a failed check being confirmed is not shown as up. */
export function beatTone(b: Pick<DatabaseHeartbeat, "status" | "pending">): BeatTone {
  return b.pending ? "pending" : b.status;
}

/** A check in words: time, outcome, latency or the plain-language error. */
export function describeBeat(b: DatabaseHeartbeat, formatTime: (iso: string) => string): string {
  const parts = [formatTime(b.time)];
  if (b.pending) parts.push("Failed, rechecking");
  else if (b.status === "up") parts.push("Up");
  else if (b.status === "down") parts.push("Down");
  else parts.push("Unknown: Atlas could not judge this check");
  if (b.latency_ms !== null) parts.push(`${b.latency_ms} ms`);
  if (b.error && b.status !== "unknown") parts.push(b.error.message);
  return parts.join(" · ");
}

/** The bar's summary for screen readers. */
export function beatsSummary(beats: readonly DatabaseHeartbeat[]): string {
  if (beats.length === 0) return "No checks yet";
  const n = { up: 0, pending: 0, down: 0, unknown: 0 };
  for (const b of beats) n[beatTone(b)]++;
  const parts = [`${n.up} up`, `${n.down} down`];
  if (n.pending > 0) parts.push(`${n.pending} failed and rechecked`);
  if (n.unknown > 0) parts.push(`${n.unknown} unknown`);
  return `Last ${beats.length} checks: ${parts.join(", ")}`;
}

export interface DatabaseFilters {
  status: "all" | DatabaseStatus;
  q: string;
}

export const NO_DATABASE_FILTERS: DatabaseFilters = { status: "all", q: "" };

/** Clicking the chip already selected clears it. */
export function toggleStatus(f: DatabaseFilters, status: DatabaseStatus): DatabaseFilters {
  return { ...f, status: f.status === status ? "all" : status };
}

/** The databases matching the status chip and the search, down first, then
 *  by name. Search covers name, host and host:port. */
export function filterDatabases(dbs: readonly Database[], f: DatabaseFilters): Database[] {
  const q = f.q.trim().toLowerCase();
  const rank: Record<DatabaseStatus, number> = { down: 0, unknown: 1, up: 2 };
  return dbs
    .filter((d) => (f.status === "all" || d.status === f.status) &&
      (q === "" || d.name.toLowerCase().includes(q) || d.host.toLowerCase().includes(q) || d.address.toLowerCase().includes(q)))
    .sort((a, b) => rank[a.status] - rank[b.status] || a.name.localeCompare(b.name, undefined, { sensitivity: "base" }));
}

// ----------------------------------------------------- connection string ----

/** The type a connection string names, from its scheme alone. */
export function detectType(conn: string): DatabaseType | null {
  const scheme = /^\s*([a-z]+):\/\//i.exec(conn)?.[1]?.toLowerCase();
  if (scheme === "postgres" || scheme === "postgresql") return "postgres";
  if (scheme === "redis" || scheme === "rediss") return "redis";
  return null;
}

/** Whether the connection string asks for no encryption, as far as can be
 *  told without parsing credentials: redis://, or a Postgres sslmode that
 *  may fall back to plain text. */
export function asksUnencrypted(conn: string): boolean {
  const type = detectType(conn);
  if (type === "redis") return /^\s*redis:\/\//i.test(conn);
  if (type !== "postgres") return false;
  const mode = /[?&]sslmode=([a-z-]+)/i.exec(conn)?.[1]?.toLowerCase();
  return mode === "disable" || mode === "allow" || mode === "prefer";
}

export interface DatabaseDraft {
  name: string;
  /** Write-only: empty on edit keeps the stored credentials. */
  conn: string;
  interval: string;
  timeout: string;
  allowUnencrypted: boolean;
  /** Null until chosen: the channels marked as a monitor default. */
  channelIDs: string[] | null;
}

export type DraftField = "name" | "conn" | "interval" | "timeout";
export type DraftErrors = Partial<Record<DraftField | "form", string>>;

export function toDraft(d: Database | null): DatabaseDraft {
  return {
    name: d?.name ?? "",
    conn: "",
    interval: String(d?.interval_seconds ?? DB_RULES.defaultInterval),
    timeout: String(d?.timeout_seconds ?? DB_RULES.defaultTimeout),
    allowUnencrypted: d?.allow_unencrypted ?? false,
    channelIDs: d ? (d.channel_ids ?? []) : null,
  };
}

/** Problems the form can find on its own, in plain words. */
export function validateDraft(d: DatabaseDraft, editing: boolean): DraftErrors {
  const e: DraftErrors = {};
  const name = d.name.trim();
  if (name === "" || name.length > DB_RULES.maxName) e.name = `Enter a name of 1 to ${DB_RULES.maxName} characters.`;
  const conn = d.conn.trim();
  if (!editing || conn !== "") {
    if (conn === "") e.conn = "Paste the connection string.";
    else if (/[\r\n]/.test(conn)) e.conn = "The connection string must be on one line.";
    else if (conn.length > DB_RULES.maxConnString) e.conn = "The connection string is too long.";
    else if (!detectType(conn)) e.conn = "It must start with postgres://, postgresql://, redis:// or rediss://.";
  }
  const interval = Number(d.interval);
  const timeout = Number(d.timeout);
  if (!Number.isInteger(interval) || interval < DB_RULES.minInterval || interval > DB_RULES.maxInterval) {
    e.interval = `Choose between ${DB_RULES.minInterval} and ${DB_RULES.maxInterval} seconds.`;
  }
  if (!Number.isInteger(timeout) || timeout < 1 || timeout > DB_RULES.maxTimeout) {
    e.timeout = `Choose between 1 and ${DB_RULES.maxTimeout} seconds.`;
  } else if (e.interval === undefined && timeout >= interval) {
    e.timeout = "The timeout must be shorter than the interval.";
  }
  return e;
}

// --------------------------------------------------------------- errors ----

const FIELD_TEXT: Record<string, string> = {
  name: `Enter a name of 1 to ${DB_RULES.maxName} characters.`,
  connection_string: "The connection string is not valid. Check it starts with postgres://, postgresql://, redis:// or rediss:// and names a host.",
  interval_seconds: `The check interval must be between ${DB_RULES.minInterval} and ${DB_RULES.maxInterval} seconds.`,
  timeout_seconds: `The timeout must be between 1 and ${DB_RULES.maxTimeout} seconds, and shorter than the interval.`,
  channel_ids: "One of the chosen notification channels no longer exists. Choose again.",
  lines: `Paste between 1 and ${DB_RULES.maxImportLines} lines.`,
};

/** A failed request in plain words. Never the server's own message. */
export function plainError(err: unknown): string {
  if (!(err instanceof ApiError)) return "Could not reach Atlas. Check your connection and try again.";
  switch (err.code) {
    case "rate_limited":
      return err.retryAfterSeconds
        ? `Too many checks in a short time. Try again in ${err.retryAfterSeconds} seconds.`
        : "Too many checks in a short time. Try again shortly.";
    case "permission_denied":
      return "You do not have permission to do this.";
    case "unauthenticated":
      return "Your session has ended. Sign in again.";
    case "not_found":
      return "This database no longer exists. Someone may have deleted it.";
    case "already_exists":
      return "A database with this name already exists. Choose another name.";
    case "failed_precondition":
      return "The stored connection details cannot be read. Enter the connection string again.";
    case "invalid_argument": {
      const field = err.details?.field;
      return (typeof field === "string" ? FIELD_TEXT[field] : undefined) ?? "Atlas could not accept this. Check the fields and try again.";
    }
    case "unavailable":
    case "deadline_exceeded":
      return "Database monitoring is not available right now. Try again in a moment.";
    default:
      return "Something went wrong. Try again.";
  }
}

/** Which form field a refused request was about, if any. */
export function errorField(err: unknown): DraftField | null {
  if (!(err instanceof ApiError) || err.code !== "invalid_argument") return null;
  const map: Record<string, DraftField> = {
    name: "name", connection_string: "conn", interval_seconds: "interval", timeout_seconds: "timeout",
  };
  const field = err.details?.field;
  return typeof field === "string" ? (map[field] ?? null) : null;
}

/** A test's outcome in one sentence. */
export function testSummary(t: DatabaseTestResponse): string {
  if (t.status === "up") return t.latency_ms === null ? "Connected." : `Connected in ${t.latency_ms} ms.`;
  const message = t.error?.message ?? "";
  return message === "" ? "The connection failed." : message;
}

/** A sentence from the API, starting with a capital and ending with a stop. */
export function sentence(s: string): string {
  const t = s.trim();
  if (t === "") return t;
  const cap = t.charAt(0).toUpperCase() + t.slice(1);
  return /[.!?]$/.test(cap) ? cap : `${cap}.`;
}

// ------------------------------------------------------------ test draft ----

/** Name used only to carry a draft through the import endpoint's test. */
const DRAFT_TEST_NAME = "connection test";

export type DraftTest =
  | { kind: "result"; result: DatabaseTestResponse }
  | { kind: "invalid"; message: string }
  | { kind: "failed"; message: string };

/** Tests an unsaved connection string once, through the import endpoint:
 *  there is no draft test endpoint for databases. */
export async function testDraftConnection(
  conn: string,
  allowUnencrypted: boolean,
  send: (body: DatabaseImportRequest) => Promise<DatabaseImportResponse>,
): Promise<DraftTest> {
  const c = conn.trim();
  const type = detectType(c);
  if (!type) return { kind: "invalid", message: "It must start with postgres://, postgresql://, redis:// or rediss://." };
  if (/[\r\n]/.test(c)) return { kind: "invalid", message: "The connection string must be on one line." };
  try {
    const res = await send({ lines: `${DRAFT_TEST_NAME},${type},${c}`, test: true, allow_unencrypted: allowUnencrypted });
    const line = res.lines[0];
    if (!line) return { kind: "failed", message: "Something went wrong. Try again." };
    if (!line.valid) return { kind: "invalid", message: sentence(line.error ?? "The connection string is not valid.") };
    if (!line.test) return { kind: "failed", message: "Something went wrong. Try again." };
    return { kind: "result", result: line.test };
  } catch (err) {
    return { kind: "failed", message: plainError(err) };
  }
}

// --------------------------------------------------------------- import ----

/** A non-empty pasted line, numbered as the person sees it. Its text holds
 *  credentials: it is sent and never rendered. */
export interface PastedLine {
  number: number;
  text: string;
}

export function pastedLines(text: string): PastedLine[] {
  return text
    .split(/\r?\n/)
    .map((t, i) => ({ number: i + 1, text: t.trim() }))
    .filter((l) => l.text !== "");
}

/** A line's masked preview row: built only from what the API returned. */
export interface ImportRow {
  number: number;
  valid: boolean;
  error?: string;
  name?: string;
  type?: DatabaseType;
  address?: string;
  test?: DatabaseTestResponse;
  id?: string;
}

export function chunk<T>(items: readonly T[], size: number): T[][] {
  const out: T[][] = [];
  for (let i = 0; i < items.length; i += size) out.push(items.slice(i, i + size));
  return out;
}

/** Folds one response into rows. The request held `sent`, joined by
 *  newlines and nothing else, so the API's line k is sent[k-1]. Only the
 *  API's masked fields are kept: never a line's text. */
export function mergeImportLines(rows: readonly ImportRow[], sent: readonly PastedLine[], lines: readonly DatabaseImportLine[]): ImportRow[] {
  const byNumber = new Map(rows.map((r) => [r.number, r]));
  for (const l of lines) {
    const p = sent[l.line - 1];
    if (!p) continue;
    const row: ImportRow = { number: p.number, valid: l.valid };
    if (!l.valid) row.error = sentence(l.error ?? "This line is not valid.");
    if (l.valid && l.name !== undefined) row.name = l.name;
    if (l.valid && l.type !== undefined) row.type = l.type;
    if (l.valid && l.address !== undefined) row.address = l.address;
    if (l.test) row.test = l.test;
    if (l.id) row.id = l.id;
    byNumber.set(p.number, row);
  }
  return [...byNumber.values()].sort((a, b) => a.number - b.number);
}

export interface ImportOptions {
  allowUnencrypted: boolean;
  channelIDs: string[] | undefined;
}

function importBody(batch: readonly PastedLine[], o: ImportOptions): DatabaseImportRequest {
  return {
    lines: batch.map((l) => l.text).join("\n"),
    allow_unencrypted: o.allowUnencrypted,
    ...(o.channelIDs ? { channel_ids: o.channelIDs } : {}),
  };
}

export interface ImportDeps {
  send: (body: DatabaseImportRequest) => Promise<DatabaseImportResponse>;
  sleep: (ms: number) => Promise<void>;
  /** Progress, in plain words. */
  onProgress?: (text: string) => void;
}

/** Sends one batch, waiting out the import rate limit a few times. */
async function sendBatch(body: DatabaseImportRequest, deps: ImportDeps): Promise<DatabaseImportResponse> {
  for (let attempt = 0; ; attempt++) {
    try {
      return await deps.send(body);
    } catch (err) {
      if (!(err instanceof ApiError) || err.code !== "rate_limited" || attempt >= 4) throw err;
      const seconds = err.retryAfterSeconds ?? 5;
      deps.onProgress?.(`Waiting ${seconds} seconds: Atlas limits how often imports can run.`);
      await deps.sleep(seconds * 1000);
    }
  }
}

/** Validates every line in one request (validation is not rate limited). */
export async function checkImport(lines: readonly PastedLine[], o: ImportOptions, deps: ImportDeps): Promise<ImportRow[]> {
  const res = await sendBatch(importBody(lines, o), deps);
  return mergeImportLines([], lines, res.lines);
}

/** Tests the valid lines, ten per request. */
export async function testImport(
  rows: readonly ImportRow[], lines: readonly PastedLine[], o: ImportOptions, deps: ImportDeps,
): Promise<ImportRow[]> {
  const valid = new Set(rows.filter((r) => r.valid).map((r) => r.number));
  const batches = chunk(lines.filter((l) => valid.has(l.number)), DB_RULES.importBatch);
  let out = [...rows];
  for (const [i, batch] of batches.entries()) {
    deps.onProgress?.(`Testing ${Math.min((i + 1) * DB_RULES.importBatch, valid.size)} of ${valid.size}…`);
    const res = await sendBatch({ ...importBody(batch, o), test: true }, deps);
    out = mergeImportLines(out, batch, res.lines);
  }
  return out;
}

/** Whether every line is valid and tested, and how many failed. */
export function importReadiness(rows: readonly ImportRow[]): { invalid: number; untested: number; failed: number } {
  return {
    invalid: rows.filter((r) => !r.valid).length,
    untested: rows.filter((r) => r.valid && !r.test).length,
    failed: rows.filter((r) => r.test?.status === "down").length,
  };
}

export type SaveOutcome =
  | { kind: "saved"; rows: ImportRow[] }
  /** Nothing is left saved. */
  | { kind: "not-saved"; rows: ImportRow[]; message: string }
  /** A rollback failed: these were saved and could not be removed. */
  | { kind: "partial"; rows: ImportRow[]; message: string; left: string[] };

/**
 * Saves every line or none. The API stores at most ten lines per request,
 * each request all-or-nothing, so when a later request stores nothing the
 * databases earlier requests stored are deleted again.
 */
export async function saveImport(
  lines: readonly PastedLine[], rows: readonly ImportRow[], o: ImportOptions & { saveFailed: boolean },
  deps: ImportDeps & { remove: (id: string) => Promise<void> },
): Promise<SaveOutcome> {
  const batches = chunk(lines, DB_RULES.importBatch);
  let out = [...rows];
  const saved: { id: string; name: string }[] = [];
  let failure: string | null = null;
  for (const [i, batch] of batches.entries()) {
    deps.onProgress?.(`Saving ${Math.min((i + 1) * DB_RULES.importBatch, lines.length)} of ${lines.length}…`);
    try {
      const res = await sendBatch({ ...importBody(batch, o), save: true, save_failed: o.saveFailed }, deps);
      out = mergeImportLines(out, batch, res.lines);
      if (!res.saved) {
        const r = importReadiness(out);
        failure = r.invalid > 0
          ? "Nothing was saved: some lines are not valid. Fix or remove them."
          : "Nothing was saved: some lines failed their test when saving. Fix them, or tick “also save lines that failed the test”.";
        break;
      }
      for (const l of res.lines) if (l.id) saved.push({ id: l.id, name: l.name ?? "" });
    } catch (err) {
      failure = `Nothing was saved: ${plainError(err)}`;
      break;
    }
  }
  if (failure === null) return { kind: "saved", rows: out };

  const left: string[] = [];
  for (const s of saved) {
    try {
      await deps.remove(s.id);
    } catch {
      left.push(s.name);
    }
  }
  const cleared = out.map(({ id: _id, ...r }) => r);
  if (left.length === 0) return { kind: "not-saved", rows: cleared, message: failure };
  return {
    kind: "partial",
    rows: cleared,
    left,
    message: `The import stopped part way, and ${left.length} saved ${left.length === 1 ? "database" : "databases"} could not be removed again: ${left.join(", ")}. Delete them from the list, or keep them and import the rest.`,
  };
}
