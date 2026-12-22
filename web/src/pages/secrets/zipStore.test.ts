import { readFileSync, writeFileSync } from "node:fs";
import { unzipSync } from "fflate";
import { describe, expect, it } from "vitest";
import { buildStoredZip, type ZipEntry } from "./zipStore";

const text = (s: string) => new TextEncoder().encode(s);

// Fake values only.
const FIXTURE_ENTRIES: ZipEntry[] = [
  { path: ".env", data: text("API_TOKEN=fake-token-value\n") },
  { path: "config/app.yaml", data: text("name: demo\n") },
  { path: "config/.hidden/key.pem", data: text("-----FAKE KEY-----\n") },
  { path: "a/b/c/d/e/f/g/eight.txt", data: text("eight folders deep\n") },
  { path: "résumé/naïve ✓.txt", data: text("utf-8 names\n") },
  { path: "empty.txt", data: new Uint8Array(0) },
  { path: "scripts/run.sh", data: text("#!/bin/sh\necho fake\n") },
  { path: `${"x".repeat(200)}/${"y".repeat(54)}`, data: text("255-byte path\n") },
  { path: "constructor", data: text("not an object key\n") },
];

// Local fields, so the DOS timestamps are the same in every time zone.
const MTIME = new Date(2026, 0, 2, 3, 4, 6);

/**
 * Checked into the Go tree: internal/core/secretshare's
 * TestCheckArchiveAcceptsFflateOutput runs the server's checker over these
 * exact bytes (.bin: the repository ignores *.zip). Regenerate with UPDATE_FIXTURES=1 after changing the builder
 * or the fflate version.
 */
const FIXTURES = new URL("../../../../internal/core/secretshare/testdata/", import.meta.url);
const fixtures: Record<string, Uint8Array> = {
  "fflate_folder.bin": buildStoredZip(FIXTURE_ENTRIES, MTIME),
  "fflate_single.bin": buildStoredZip([{ path: "id_ed25519", data: text("FAKE PRIVATE KEY\n") }], MTIME),
};

const u16 = (b: Uint8Array, o: number) => (b[o] ?? 0) | ((b[o + 1] ?? 0) << 8);
const u32 = (b: Uint8Array, o: number) => (u16(b, o) | (u16(b, o + 2) << 16)) >>> 0;

interface Header {
  name: string;
  flags: number;
  method: number;
  compressed: number;
  size: number;
  extra: number;
  comment: number;
  localOffset: number;
}

/** Reads the central directory the way the server's checker does. */
function centralDirectory(zip: Uint8Array): { headers: Header[]; eocdComment: number; cdOffset: number; cdSize: number } {
  const eocd = zip.length - 22;
  expect(u32(zip, eocd)).toBe(0x06054b50);
  const count = u16(zip, eocd + 10);
  const cdSize = u32(zip, eocd + 12);
  const cdOffset = u32(zip, eocd + 16);
  const headers: Header[] = [];
  let o = cdOffset;
  for (let i = 0; i < count; i++) {
    expect(u32(zip, o)).toBe(0x02014b50);
    const nameLen = u16(zip, o + 28);
    const extra = u16(zip, o + 30);
    const comment = u16(zip, o + 32);
    headers.push({
      name: new TextDecoder().decode(zip.subarray(o + 46, o + 46 + nameLen)),
      flags: u16(zip, o + 8), method: u16(zip, o + 10), compressed: u32(zip, o + 20), size: u32(zip, o + 24),
      extra, comment, localOffset: u32(zip, o + 42),
    });
    o += 46 + nameLen + extra + comment;
  }
  return { headers, eocdComment: u16(zip, eocd + 20), cdOffset, cdSize };
}

describe("buildStoredZip", () => {
  it("writes only what the server accepts: stored, no extras, no descriptors, no comments, no folders", () => {
    const zip = fixtures["fflate_folder.bin"];
    if (!zip) throw new Error("missing fixture");
    const { headers, eocdComment, cdOffset, cdSize } = centralDirectory(zip);
    expect(eocdComment).toBe(0);
    expect(cdOffset + cdSize).toBe(zip.length - 22);
    expect(headers.map((h) => h.name).sort()).toEqual(FIXTURE_ENTRIES.map((e) => e.path).sort());

    let expected = 0;
    for (const h of [...headers].sort((a, b) => a.localOffset - b.localOffset)) {
      expect(h.method).toBe(0);
      expect(h.flags & 0x8).toBe(0);
      expect(h.flags & 0x1).toBe(0);
      expect(h.extra).toBe(0);
      expect(h.comment).toBe(0);
      expect(h.compressed).toBe(h.size);
      expect(h.name.endsWith("/")).toBe(false);
      // Entries are back to back from offset 0, each local header with no
      // extra field and the same flags as the central one.
      expect(h.localOffset).toBe(expected);
      expect(u32(zip, h.localOffset)).toBe(0x04034b50);
      expect(u16(zip, h.localOffset + 6)).toBe(h.flags);
      expect(u16(zip, h.localOffset + 28)).toBe(0);
      const nameBytes = u16(zip, h.localOffset + 26);
      expected = h.localOffset + 30 + nameBytes + h.compressed;
      // Non-ASCII names carry the UTF-8 flag.
      expect((h.flags & 0x800) !== 0).toBe(/[^\x20-\x7e]/.test(h.name));
    }
    expect(expected).toBe(cdOffset);
  });

  it("round-trips every byte, hidden and empty files included", () => {
    const zip = fixtures["fflate_folder.bin"];
    if (!zip) throw new Error("missing fixture");
    const out = unzipSync(zip);
    for (const e of FIXTURE_ENTRIES) expect(out[e.path]).toEqual(e.data);
  });

  it("refuses an empty or duplicated list", () => {
    expect(() => buildStoredZip([])).toThrow();
    expect(() => buildStoredZip([{ path: "a", data: text("1") }, { path: "a", data: text("2") }])).toThrow();
  });

  it("matches the fixtures the Go checker tests", () => {
    for (const [name, bytes] of Object.entries(fixtures)) {
      const file = new URL(name, FIXTURES);
      if (process.env.UPDATE_FIXTURES === "1") writeFileSync(file, bytes);
      expect(new Uint8Array(readFileSync(file))).toEqual(bytes);
    }
  });
});
