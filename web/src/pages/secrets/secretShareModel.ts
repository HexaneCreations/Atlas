import { ApiError, NetworkError, RevealInterruptedError } from "../../api/client";
import type { SecretConfig, SecretHistoryEntry, SecretKind, SecretShare } from "../../api/types";
import { formatBytes } from "../../format";

/**
 * The Secrets page's rules, kept free of React so they can be tested. The
 * path checks repeat the server's (internal/core/secretshare/archive.go and
 * name.go) so a problem is shown before anything is uploaded; the server
 * checks everything again.
 */

/** The limits the page checks against: GET /secrets/config's. */
export type SecretLimits = Pick<SecretConfig, "max_bytes" | "max_entries" | "max_depth" | "max_path_bytes">;

/** A file chosen for sending: its path inside the secret and its bytes. */
export interface PickedFile {
  path: string;
  size: number;
  file: Blob;
}

/** How the files were chosen, which decides what the recipient gets. */
export type PickSource =
  | { kind: "files" }
  | { kind: "folder"; name: string };

/** What the walk over the chosen files found besides the files. */
export interface PickExtras {
  /** Folders with no files in them; they are left out. */
  emptyFolders: number;
  /** Paths that could not be read. */
  unreadable: string[];
  /** True when the walk stopped early because there were far too many files. */
  truncated: boolean;
}

export const NO_EXTRAS: PickExtras = { emptyFolders: 0, unreadable: [], truncated: false };

export interface Problem {
  /** A blocking problem stops the send; a warning never does. */
  blocking: boolean;
  message: string;
}

/** A file above this size gets a "check it is the right file" warning. */
export const LARGE_FILE_BYTES = 1 << 20;

const encoder = new TextEncoder();

export function utf8Bytes(s: string): number {
  return encoder.encode(s).length;
}

const LONE_SURROGATE = /[\uD800-\uDBFF](?![\uDC00-\uDFFF])|(?<![\uD800-\uDBFF])[\uDC00-\uDFFF]/;
// eslint-disable-next-line no-control-regex
const CONTROL = /[\u0000-\u001F\u007F-\u009F]/;
const BIDI = /[\u200E\u200F\u202A-\u202E\u2066-\u2069\u061C\uFEFF]/;
const BIDI_ALL = new RegExp(BIDI.source, "g");
// eslint-disable-next-line no-control-regex
const CONTROL_ALL = /[\u0000-\u001F\u007F-\u009F]/g;
const WINDOWS_FORBIDDEN = /[:*?"<>|]/;
const RESERVED_WINDOWS = new Set([
  "CON", "PRN", "AUX", "NUL",
  ...Array.from({ length: 9 }, (_, i) => `COM${i + 1}`),
  ...Array.from({ length: 9 }, (_, i) => `LPT${i + 1}`),
]);

const RISKY_EXTENSIONS = new Set([
  ".exe", ".msi", ".bat", ".cmd", ".com", ".scr", ".ps1", ".vbs", ".js", ".jse", ".wsf", ".hta", ".jar", ".app",
  ".pkg", ".dmg", ".sh", ".command", ".lnk", ".reg", ".apk", ".deb", ".rpm", ".html", ".htm", ".svg", ".docm", ".xlsm",
]);

/** Fallback download names, as the server's. */
export const DEFAULT_FILE_NAME = "secret.bin";
export const DEFAULT_ARCHIVE_NAME = "files.zip";
const MAX_NAME_BYTES = 128;

/**
 * A browser path as it goes into the zip: "/" separators, no leading "/"
 * (drag and drop paths start with one), and composed Unicode so a name typed
 * on a Mac matches the same name typed elsewhere.
 */
export function normalizePath(raw: string): string {
  return raw.replace(/\\/g, "/").replace(/^\/+/, "").normalize("NFC");
}

/** Whether a name's extension can run code when opened. A warning only. */
export function isRiskyName(name: string): boolean {
  const trimmed = name.replace(/[. ]+$/, "");
  const base = trimmed.slice(trimmed.lastIndexOf("/") + 1);
  const dot = base.lastIndexOf(".");
  // Go's path.Ext: ".sh" alone is an extension too.
  return dot >= 0 && RISKY_EXTENSIONS.has(base.slice(dot).toLowerCase());
}

/** Whether a path has a hidden part, such as ".env" or ".ssh/id_ed25519". */
export function isHidden(path: string): boolean {
  return path.split("/").some((s) => s.startsWith(".") && s !== "." && s !== "..");
}

function truncateUTF8(s: string, maxBytes: number): string {
  let out = "";
  let used = 0;
  for (const ch of s) {
    const n = utf8Bytes(ch);
    if (used + n > maxBytes) break;
    out += ch;
    used += n;
  }
  return out;
}

/**
 * The download name the recipient sees, as the server makes it: the base
 * name only, without control or direction characters, with characters
 * Windows forbids replaced, no trailing dots or spaces, no reserved device
 * name, at most 128 bytes with the extension kept. A leading dot stays.
 */
export function sanitizeName(name: string, fallback: string): string {
  let base = name.replace(/\\/g, "/");
  base = base.slice(base.lastIndexOf("/") + 1);
  base = base
    .replace(new RegExp(LONE_SURROGATE.source, "g"), "")
    .replace(CONTROL_ALL, "")
    .replace(BIDI_ALL, "")
    .replace(/\uFFFD/g, "")
    .replace(/[:*?"<>|]/g, "_");
  base = base.trim().replace(/[. ]+$/, "");
  if (base === "" || base === "." || base === "..") return fallback;
  const dot = base.indexOf(".");
  const stem = dot > 0 ? base.slice(0, dot) : base;
  if (RESERVED_WINDOWS.has(stem.trim().toUpperCase())) base = `_${base}`;
  if (utf8Bytes(base) > MAX_NAME_BYTES) {
    const last = base.lastIndexOf(".");
    let ext = last >= 0 ? base.slice(last) : "";
    if (utf8Bytes(ext) > 16 || ext === base) ext = "";
    base = truncateUTF8(base.slice(0, base.length - ext.length), MAX_NAME_BYTES - utf8Bytes(ext)) + ext;
  }
  return base;
}

/** Why a path cannot go into a secret, or null when it can. */
export function pathProblem(path: string, limits: SecretLimits): "invalid" | "too_long" | "too_deep" | null {
  if (path === "" || path.startsWith("/") || path.includes("\\") || LONE_SURROGATE.test(path) ||
      CONTROL.test(path) || BIDI.test(path)) {
    return "invalid";
  }
  const segments = path.split("/");
  const first = segments[0] ?? "";
  if (first.length >= 2 && first[1] === ":") return "invalid";
  if (segments.some((s) => s === "" || s === "." || s === "..")) return "invalid";
  // fflate drops a root entry with this name: it is an object key there.
  if (path === "__proto__") return "invalid";
  if (utf8Bytes(path) > limits.max_path_bytes) return "too_long";
  if (segments.length > limits.max_depth) return "too_deep";
  return null;
}

/** Whether a name would fail to save on Windows. A warning only. */
export function windowsUnsafe(path: string): boolean {
  return path.split("/").some((s) => {
    const dot = s.indexOf(".");
    const stem = (dot > 0 ? s.slice(0, dot) : s).trim().toUpperCase();
    return WINDOWS_FORBIDDEN.test(s) || /[. ]$/.test(s) || RESERVED_WINDOWS.has(stem);
  });
}

/** What will be uploaded: one file as is, or a zip. */
export interface UploadPlan {
  kind: SecretKind;
  /** The name sent to the server, before its own sanitising. */
  name: string;
}

/**
 * One file is sent as it is. Several files become files.zip with the files
 * at its root; a folder becomes <folder>.zip with paths inside the folder.
 */
export function planUpload(files: readonly PickedFile[], source: PickSource): UploadPlan {
  if (source.kind === "folder") {
    return { kind: "archive", name: `${sanitizeName(source.name, "files")}.zip` };
  }
  const only = files.length === 1 ? files[0] : undefined;
  if (only && !only.path.includes("/")) return { kind: "file", name: only.path };
  return { kind: "archive", name: DEFAULT_ARCHIVE_NAME };
}

export function totalBytes(files: readonly PickedFile[]): number {
  return files.reduce((sum, f) => sum + f.size, 0);
}

function plural(n: number, one: string, many: string): string {
  return `${n} ${n === 1 ? one : many}`;
}

function listed(paths: readonly string[]): string {
  const shown = paths.slice(0, 3).join(", ");
  return paths.length > 3 ? `${shown} and ${paths.length - 3} more` : shown;
}

/**
 * Everything wrong with a choice of files. Blocking problems: nothing
 * chosen, over the size limit, too many files, a path too deep or too long
 * or unusable, an unreadable file, two paths that differ only by case, and
 * a name used for both a file and a folder. Warnings never block.
 */
export function checkPick(files: readonly PickedFile[], extras: PickExtras, limits: SecretLimits): Problem[] {
  const out: Problem[] = [];
  const block = (message: string) => { out.push({ blocking: true, message }); };
  const warn = (message: string) => { out.push({ blocking: false, message }); };

  if (files.length === 0 && extras.unreadable.length === 0) {
    block(extras.emptyFolders > 0 ? "There are no files in what you chose." : "Choose at least one file.");
  }
  const total = totalBytes(files);
  if (total > limits.max_bytes) {
    block(`This is ${formatBytes(total)}, over the limit of ${formatBytes(limits.max_bytes)}. Remove some files.`);
  }
  if (extras.truncated || files.length > limits.max_entries) {
    block(`A secret can hold at most ${limits.max_entries} files. ${extras.truncated ? `There are more than ${limits.max_entries}` : `There are ${files.length}`}.`);
  }
  if (extras.unreadable.length > 0) {
    block(`${plural(extras.unreadable.length, "file", "files")} could not be read: ${listed(extras.unreadable)}. Remove ${extras.unreadable.length === 1 ? "it" : "them"} or try again.`);
  }

  const invalid: string[] = [];
  const tooLong: string[] = [];
  const tooDeep: string[] = [];
  for (const f of files) {
    const p = pathProblem(f.path, limits);
    if (p === "invalid") invalid.push(f.path);
    else if (p === "too_long") tooLong.push(f.path);
    else if (p === "too_deep") tooDeep.push(f.path);
  }
  if (invalid.length > 0) block(`These names cannot be sent: ${listed(invalid)}. Rename them first.`);
  if (tooLong.length > 0) block(`These names are too long: ${listed(tooLong)}. Use shorter names.`);
  if (tooDeep.length > 0) {
    block(`These files are more than ${limits.max_depth} folders deep: ${listed(tooDeep)}. Choose a folder closer to them.`);
  }

  const byKey = new Map<string, string>();
  const dupes: string[] = [];
  for (const f of files) {
    const key = f.path.toLowerCase();
    const seen = byKey.get(key);
    if (seen !== undefined) dupes.push(seen === f.path ? f.path : `${seen} and ${f.path}`);
    else byKey.set(key, f.path);
  }
  if (dupes.length > 0) {
    block(`Some names are the same apart from capital letters: ${listed(dupes)}. Rename one of each.`);
  }
  const folders = new Set<string>();
  for (const key of byKey.keys()) {
    const parts = key.split("/");
    for (let i = 1; i < parts.length; i++) folders.add(parts.slice(0, i).join("/"));
  }
  const clashes = [...byKey.entries()].filter(([key]) => folders.has(key)).map(([, path]) => path);
  if (clashes.length > 0) block(`These names are used for both a file and a folder: ${listed(clashes)}.`);

  const large = files.filter((f) => f.size >= LARGE_FILE_BYTES).map((f) => f.path);
  if (large.length > 0) warn(`Large for a secret, check it is the right file: ${listed(large)}.`);
  const empty = files.filter((f) => f.size === 0).map((f) => f.path);
  if (empty.length > 0) warn(`Empty, nothing inside: ${listed(empty)}.`);
  const windows = files.filter((f) => windowsUnsafe(f.path)).map((f) => f.path);
  if (windows.length > 0) warn(`These names may not save on Windows: ${listed(windows)}.`);
  if (extras.emptyFolders > 0) warn(`${plural(extras.emptyFolders, "empty folder is", "empty folders are")} left out.`);
  const risky = files.filter((f) => isRiskyName(f.path)).map((f) => f.path);
  if (risky.length > 0) warn(`These can run programs when opened: ${listed(risky)}. The recipient will be warned.`);
  return out;
}

export function hasBlocking(problems: readonly Problem[]): boolean {
  return problems.some((p) => p.blocking);
}

/** "File", or "Folder with 3 files". */
export function describeKind(kind: SecretKind, entryCount: number): string {
  return kind === "file" ? "File" : `Folder with ${plural(entryCount, "file", "files")}`;
}

/** The lifetimes the send form offers, in hours. */
export const TTL_CHOICES: readonly { hours: number; label: string }[] = [
  { hours: 1, label: "1 hour" },
  { hours: 24, label: "1 day" },
  { hours: 72, label: "3 days" },
  { hours: 168, label: "7 days" },
];

/** "in 23 hours", "in 5 minutes", or "now" once it has passed. */
export function expiresIn(iso: string, now: number): string {
  const seconds = (new Date(iso).getTime() - now) / 1000;
  if (seconds < 60) return seconds <= 0 ? "now" : "in under a minute";
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) return `in ${plural(minutes, "minute", "minutes")}`;
  const hours = Math.floor(minutes / 60);
  if (hours < 48) return `in ${plural(hours, "hour", "hours")}`;
  return `in ${plural(Math.floor(hours / 24), "day", "days")}`;
}

export type SentStatus = "waiting" | "opened" | "revoked" | "expired";

export const SENT_STATUS_LABEL: Record<SentStatus, string> = {
  waiting: "Waiting",
  opened: "Opened",
  revoked: "Revoked",
  expired: "Expired",
};

/** One row of the Sent tab. Ended rows come from the history and carry no
 *  name: Atlas does not keep it once a secret is gone. */
export interface SentRow {
  id: string;
  status: SentStatus;
  recipientUserID: string;
  recipientUsername: string | null;
  name: string | null;
  kind: SecretKind;
  entryCount: number;
  contentBytes: number;
  sentAt: string;
  /** When it ends (waiting) or ended (the rest). */
  endsAt: string;
}

const END_STATUS: Partial<Record<SecretHistoryEntry["action"], SentStatus>> = {
  revealed: "opened",
  revoked: "revoked",
  expired: "expired",
};

/**
 * The Sent tab: secrets still waiting, then those that ended, newest first.
 * Usernames for ended ones come from the pending list or the recipients
 * list, when the person is still on it.
 */
export function sentRows(
  pending: readonly SecretShare[],
  history: readonly SecretHistoryEntry[],
  me: string,
  usernames: ReadonlyMap<string, string>,
): SentRow[] {
  const waiting: SentRow[] = pending.map((s) => ({
    id: s.id, status: "waiting", recipientUserID: s.recipient_user_id, recipientUsername: s.recipient_username,
    name: s.name, kind: s.kind, entryCount: s.entry_count, contentBytes: s.content_bytes,
    sentAt: s.created_at, endsAt: s.expires_at,
  }));
  const pendingIDs = new Set(pending.map((s) => s.id));
  const created = new Map<string, string>();
  for (const e of history) if (e.action === "created") created.set(e.share_id, e.at);
  const ended: SentRow[] = [];
  for (const e of history) {
    const status = END_STATUS[e.action];
    if (!status || e.sender_user_id !== me || pendingIDs.has(e.share_id)) continue;
    ended.push({
      id: e.share_id, status, recipientUserID: e.recipient_user_id,
      recipientUsername: usernames.get(e.recipient_user_id) ?? null, name: null,
      kind: e.kind, entryCount: e.entry_count, contentBytes: e.content_bytes,
      sentAt: created.get(e.share_id) ?? e.at, endsAt: e.at,
    });
  }
  const newest = (a: SentRow, b: SentRow) => b.sentAt.localeCompare(a.sentAt);
  return [...waiting.sort(newest), ...ended.sort((a, b) => b.endsAt.localeCompare(a.endsAt))];
}

type Action = "send" | "reveal" | "revoke" | "load";

/** A plain-language sentence for any failure. Server messages are never
 *  shown: they are written for logs, not for the person on this page. */
export function plainSecretError(err: unknown, action: Action, maxBytes?: number): string {
  if (err instanceof RevealInterruptedError) {
    return "The download did not finish, and the secret may already be deleted. If you did not get the file, ask the sender to send it again.";
  }
  if (err instanceof NetworkError) return "Atlas could not be reached. Check your connection and try again.";
  if (err instanceof DOMException && err.name === "NotReadableError") {
    return "A file could not be read. It may have been moved or changed. Choose it again.";
  }
  if (!(err instanceof ApiError)) return "Something went wrong. Try again.";
  const reason = err.details?.reason;
  switch (err.code) {
    case "payload_too_large": {
      const limit = typeof err.details?.limit_bytes === "number" ? err.details.limit_bytes : maxBytes;
      return limit ? `This is over the size limit of ${formatBytes(limit)}.` : "This is over the size limit.";
    }
    case "not_found":
      return action === "revoke"
        ? "This secret has already been opened, cancelled or has expired."
        : "This secret is no longer available. It may have been opened, cancelled or has expired.";
    case "failed_precondition":
      if (reason === "sender_quota") return "You already have 10 secrets waiting to be opened. Cancel one, or wait until they are opened.";
      if (reason === "recipient_quota") return "This person already has many secrets waiting. Ask them to open some first.";
      if (reason === "global_quota") return "Atlas is holding too many secrets right now. Try again later.";
      return "This cannot be done right now. Try again later.";
    case "invalid_argument":
      if (reason === "recipient") return "This person cannot receive secrets. Choose someone else.";
      if (reason === "archive") return "Atlas could not accept these files. Try fewer files or a simpler folder.";
      return action === "send" ? "Atlas could not accept this secret. Check the files and try again." : "Something went wrong. Try again.";
    case "rate_limited": {
      const wait = err.retryAfterSeconds;
      const when = wait && wait > 90 ? `in about ${Math.ceil(wait / 60)} minutes` : "in a moment";
      return action === "send" ? `You have sent many secrets in a short time. Try again ${when}.` : `Atlas is busy. Try again ${when}.`;
    }
    case "unavailable":
      return "Secret sharing is not available right now. Try again later.";
    case "permission_denied":
    case "unauthenticated":
      return "You do not have access to secret sharing. Try signing in again.";
    default:
      return "Something went wrong. Try again.";
  }
}
