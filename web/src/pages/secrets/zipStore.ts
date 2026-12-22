import { zipSync, type Zippable } from "fflate";

export interface ZipEntry {
  /** "/"-separated, relative, already checked by secretShareModel. */
  path: string;
  data: Uint8Array;
}

/**
 * Builds the uncompressed zip the server accepts (see CheckArchive in
 * internal/core/secretshare/archive.go): every entry stored as is (level 0),
 * UTF-8 names, no extra fields, no data descriptors, no comments, no
 * folder entries and no links. fflate's zipSync writes exactly that when no
 * per-file extra, comment or attributes are given.
 *
 * `mtime` fixes the timestamps, for tests; it defaults to now.
 */
export function buildStoredZip(entries: readonly ZipEntry[], mtime?: Date): Uint8Array {
  if (entries.length === 0) throw new Error("a zip needs at least one file");
  // A prototype-free object, so a path such as "constructor" is an ordinary key.
  const files = Object.create(null) as Zippable;
  for (const e of entries) {
    if (e.path in files) throw new Error("duplicate path in zip");
    files[e.path] = e.data;
  }
  return zipSync(files, { level: 0, ...(mtime ? { mtime } : {}) });
}
