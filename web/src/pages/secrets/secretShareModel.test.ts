import { describe, expect, it } from "vitest";
import { ApiError, NetworkError, RevealInterruptedError } from "../../api/client";
import type { SecretHistoryEntry, SecretShare } from "../../api/types";
import {
  NO_EXTRAS,
  checkPick,
  describeKind,
  expiresIn,
  hasBlocking,
  isHidden,
  isRiskyName,
  normalizePath,
  pathProblem,
  plainSecretError,
  planUpload,
  sanitizeName,
  sentRows,
  windowsUnsafe,
  type PickedFile,
  type SecretLimits,
} from "./secretShareModel";

const LIMITS: SecretLimits = { max_bytes: 5 << 20, max_entries: 256, max_depth: 8, max_path_bytes: 255 };

const file = (path: string, size = 10): PickedFile => ({ path, size, file: new Blob([]) });

describe("sanitizeName matches the server's SanitizeName", () => {
  // The same table as internal/core/secretshare/name_test.go.
  const cases: [string, string][] = [
    [".env", ".env"],
    ["report.pdf", "report.pdf"],
    ["../../etc/passwd", "passwd"],
    ["C:\\Users\\me\\id_rsa", "id_rsa"],
    ["a:b*c?.txt", "a_b_c_.txt"],
    ["invoice\u202Efdp.exe", "invoicefdp.exe"],
    ["line\nbreak.txt", "linebreak.txt"],
    ["trailing. . ", "trailing"],
    ["CON.txt", "_CON.txt"],
    ["nul", "_nul"],
    ["", "secret.bin"],
    ["..", "secret.bin"],
    ["   ", "secret.bin"],
    ["\u202E", "secret.bin"],
    ["résumé.txt", "résumé.txt"],
    [`${"a".repeat(200)}.tar.gz`, `${"a".repeat(125)}.gz`],
  ];
  it.each(cases)("%j becomes %j", (input, want) => {
    expect(sanitizeName(input, "secret.bin")).toBe(want);
  });

  it("never cuts a character in half", () => {
    const long = "é".repeat(100);
    const got = sanitizeName(long, "x");
    expect(new TextEncoder().encode(got).length).toBeLessThanOrEqual(128);
    expect(long.startsWith(got)).toBe(true);
  });
});

describe("isRiskyName matches the server's IsRiskyName", () => {
  const cases: [string, boolean][] = [
    ["setup.exe", true], ["RUN.SH", true], ["page.html", true], ["macro.docm", true], ["x.exe.", true],
    ["deep/dir/tool.ps1", true], [".sh", true],
    [".env", false], ["id_rsa", false], ["notes.txt", false], ["exe", false],
  ];
  it.each(cases)("%j is %j", (name, want) => {
    expect(isRiskyName(name)).toBe(want);
  });
});

describe("paths", () => {
  it("normalizes browser paths", () => {
    expect(normalizePath("/folder/a.txt")).toBe("folder/a.txt");
    expect(normalizePath("dir\\b.txt")).toBe("dir/b.txt");
    // Decomposed (as macOS can report) becomes composed.
    expect(normalizePath("re\u0301sume\u0301.txt")).toBe("résumé.txt");
  });

  it("refuses what the server's checkPath refuses", () => {
    for (const p of ["", "/abs", "a\\b", "a//b", "./a", "a/../b", "C:/x", "a\u0007b", "bidi\u202Eexe", "\uFEFFbom", "lone\uD800", "__proto__"]) {
      expect(pathProblem(p, LIMITS), p).toBe("invalid");
    }
    expect(pathProblem("ok/.env", LIMITS)).toBeNull();
    expect(pathProblem("a/b/c/d/e/f/g/h", LIMITS)).toBeNull();
    expect(pathProblem("a/b/c/d/e/f/g/h/i", LIMITS)).toBe("too_deep");
    expect(pathProblem("x".repeat(255), LIMITS)).toBeNull();
    expect(pathProblem("x".repeat(256), LIMITS)).toBe("too_long");
    // Bytes, not characters: 128 two-byte characters are 256 bytes.
    expect(pathProblem("é".repeat(128), LIMITS)).toBe("too_long");
  });

  it("labels hidden parts and Windows-unsafe names", () => {
    expect(isHidden(".env")).toBe(true);
    expect(isHidden(".ssh/id_ed25519")).toBe(true);
    expect(isHidden("app/config.yaml")).toBe(false);
    expect(windowsUnsafe("a:b.txt")).toBe(true);
    expect(windowsUnsafe("dir./x")).toBe(true);
    expect(windowsUnsafe("aux.log")).toBe(true);
    expect(windowsUnsafe(".env")).toBe(false);
  });
});

describe("planUpload", () => {
  it("sends one file as is", () => {
    expect(planUpload([file(".env")], { kind: "files" })).toEqual({ kind: "file", name: ".env" });
  });
  it("zips several files as files.zip", () => {
    expect(planUpload([file("a"), file("b")], { kind: "files" })).toEqual({ kind: "archive", name: "files.zip" });
  });
  it("zips a folder as <folder>.zip, even with one file", () => {
    expect(planUpload([file("a")], { kind: "folder", name: "deploy" })).toEqual({ kind: "archive", name: "deploy.zip" });
  });
  it("zips one file that sits in a folder", () => {
    expect(planUpload([file("dir/a")], { kind: "files" })).toEqual({ kind: "archive", name: "files.zip" });
  });
});

describe("checkPick", () => {
  const blocking = (files: PickedFile[], extras = NO_EXTRAS) =>
    checkPick(files, extras, LIMITS).filter((p) => p.blocking).map((p) => p.message);
  const warnings = (files: PickedFile[], extras = NO_EXTRAS) =>
    checkPick(files, extras, LIMITS).filter((p) => !p.blocking).map((p) => p.message);

  it("accepts a normal folder, hidden files included", () => {
    const problems = checkPick([file(".env"), file("config/app.yaml")], NO_EXTRAS, LIMITS);
    expect(problems).toEqual([]);
  });

  it("blocks nothing chosen", () => {
    expect(hasBlocking(checkPick([], NO_EXTRAS, LIMITS))).toBe(true);
    expect(blocking([], { ...NO_EXTRAS, emptyFolders: 2 })[0]).toMatch(/no files/);
  });

  it("blocks over the size limit, but not at it", () => {
    expect(blocking([file("a", LIMITS.max_bytes)])).toEqual([]);
    expect(blocking([file("a", LIMITS.max_bytes), file("b", 1)])[0]).toMatch(/over the limit of 5.0 MiB/);
  });

  it("blocks too many files, and a walk that stopped early", () => {
    const many = Array.from({ length: 256 }, (_, i) => file(`f${i}`, 0));
    expect(blocking(many)).toEqual([]);
    expect(blocking([...many, file("one-more", 0)])[0]).toMatch(/at most 256 files/);
    expect(blocking(many, { ...NO_EXTRAS, truncated: true })[0]).toMatch(/more than 256/);
  });

  it("blocks unreadable, unusable, too long and too deep paths", () => {
    expect(blocking([file("a")], { ...NO_EXTRAS, unreadable: ["locked.key"] })[0]).toMatch(/could not be read: locked.key/);
    expect(blocking([file("bad\u202Ename.txt")])[0]).toMatch(/cannot be sent/);
    expect(blocking([file("x".repeat(256))])[0]).toMatch(/too long/);
    expect(blocking([file("1/2/3/4/5/6/7/8/9.txt")])[0]).toMatch(/more than 8 folders deep/);
  });

  it("blocks paths that differ only by case, and a name used as file and folder", () => {
    expect(blocking([file("Readme.md"), file("README.md")])[0]).toMatch(/capital letters: Readme.md and README.md/);
    expect(blocking([file("a"), file("A/b")])[0]).toMatch(/both a file and a folder/);
  });

  it("warns without blocking", () => {
    const w = warnings(
      [file("big.bin", 2 << 20), file("empty.txt", 0), file("what?.txt"), file("setup.exe")],
      { ...NO_EXTRAS, emptyFolders: 1 },
    );
    expect(w).toHaveLength(5);
    expect(w.join(" ")).toMatch(/Large for a secret.*Empty.*Windows.*1 empty folder is left out.*run programs/);
    expect(blocking([file("big.bin", 2 << 20), file("empty.txt", 0), file("what?.txt"), file("setup.exe")])).toEqual([]);
  });

  it("shortens a long list of names", () => {
    const names = ["a?", "b?", "c?", "d?", "e?"].map((n) => file(n));
    expect(warnings(names)[0]).toMatch(/a\?, b\?, c\? and 2 more/);
  });
});

describe("display", () => {
  it("describes kind", () => {
    expect(describeKind("file", 1)).toBe("File");
    expect(describeKind("archive", 1)).toBe("Folder with 1 file");
    expect(describeKind("archive", 12)).toBe("Folder with 12 files");
  });

  it("says when it expires", () => {
    const now = Date.parse("2026-12-20T10:00:00Z");
    expect(expiresIn("2026-12-20T09:00:00Z", now)).toBe("now");
    expect(expiresIn("2026-12-20T10:00:30Z", now)).toBe("in under a minute");
    expect(expiresIn("2026-12-20T10:05:00Z", now)).toBe("in 5 minutes");
    expect(expiresIn("2026-12-20T11:00:00Z", now)).toBe("in 1 hour");
    expect(expiresIn("2026-12-21T09:00:00Z", now)).toBe("in 23 hours");
    expect(expiresIn("2026-12-27T10:00:00Z", now)).toBe("in 7 days");
  });
});

describe("sentRows", () => {
  const share = (over: Partial<SecretShare>): SecretShare => ({
    id: "s1", sender_user_id: "me", sender_username: "me", recipient_user_id: "u2", recipient_username: "dana",
    kind: "file", name: ".env", entry_count: 1, content_bytes: 20, risky_type: false,
    created_at: "2026-12-20T10:00:00Z", expires_at: "2026-12-21T10:00:00Z", ...over,
  });
  const audit = (over: Partial<SecretHistoryEntry>): SecretHistoryEntry => ({
    share_id: "s1", action: "created", actor_user_id: "me", sender_user_id: "me", recipient_user_id: "u2",
    kind: "file", entry_count: 1, content_bytes: 20, expires_at: "2026-12-21T10:00:00Z", at: "2026-12-20T10:00:00Z", ...over,
  });

  it("lists waiting secrets first, then ended ones without names", () => {
    const rows = sentRows(
      [share({ id: "w" })],
      [
        audit({ share_id: "w" }),
        audit({ share_id: "o", at: "2026-12-19T08:00:00Z" }),
        audit({ share_id: "o", action: "revealed", actor_user_id: "u2", at: "2026-12-19T09:00:00Z" }),
        audit({ share_id: "x", recipient_user_id: "gone", at: "2026-12-18T08:00:00Z" }),
        audit({ share_id: "x", action: "expired", actor_user_id: "system", recipient_user_id: "gone", at: "2026-12-19T08:00:00Z" }),
        audit({ share_id: "r", action: "revoked", at: "2026-12-19T10:00:00Z" }),
        // Received, not sent: not on this tab.
        audit({ share_id: "in", action: "revealed", sender_user_id: "u2", recipient_user_id: "me" }),
      ],
      "me",
      new Map([["u2", "dana"]]),
    );
    expect(rows.map((r) => [r.id, r.status])).toEqual([
      ["w", "waiting"], ["r", "revoked"], ["o", "opened"], ["x", "expired"],
    ]);
    expect(rows[0]?.name).toBe(".env");
    expect(rows.slice(1).every((r) => r.name === null)).toBe(true);
    expect(rows.find((r) => r.id === "o")).toMatchObject({ recipientUsername: "dana", sentAt: "2026-12-19T08:00:00Z", endsAt: "2026-12-19T09:00:00Z" });
    expect(rows.find((r) => r.id === "x")?.recipientUsername).toBeNull();
  });
});

describe("plainSecretError", () => {
  const api = (status: number, code: ApiError["code"], details?: Record<string, unknown>, retry?: number) =>
    new ApiError(status, { code, message: "raw server text that must not show", ...(details ? { details } : {}) }, retry);

  it("never shows the server's own message", () => {
    const all = [
      api(413, "payload_too_large", { reason: "too_large", limit_bytes: 5 << 20 }),
      api(404, "not_found"),
      api(412, "failed_precondition", { reason: "sender_quota" }),
      api(412, "failed_precondition", { reason: "recipient_quota" }),
      api(412, "failed_precondition", { reason: "global_quota" }),
      api(400, "invalid_argument", { reason: "archive" }),
      api(400, "invalid_argument", { reason: "recipient" }),
      api(400, "invalid_argument"),
      api(429, "rate_limited", undefined, 600),
      api(503, "unavailable"),
      api(403, "permission_denied"),
      api(500, "internal"),
    ];
    for (const e of all) expect(plainSecretError(e, "send")).not.toMatch(/raw server text/);
  });

  it("says what to do", () => {
    expect(plainSecretError(api(413, "payload_too_large", { limit_bytes: 5 << 20 }), "send")).toBe("This is over the size limit of 5.0 MiB.");
    expect(plainSecretError(api(429, "rate_limited", undefined, 600), "send")).toMatch(/in about 10 minutes/);
    expect(plainSecretError(api(404, "not_found"), "reveal")).toMatch(/no longer available/);
    expect(plainSecretError(new NetworkError(new Error("x")), "load")).toMatch(/could not be reached/);
  });

  it("tells the recipient a broken download may have deleted the secret", () => {
    expect(plainSecretError(new RevealInterruptedError(new Error("x")), "reveal")).toMatch(/may already be deleted.*ask the sender to send it again/);
  });
});
