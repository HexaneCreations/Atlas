import { normalizePath, type PickExtras, type PickSource, type PickedFile } from "./secretShareModel";

/**
 * Turns what the person chose — files from a picker, a folder from a
 * folder picker, or anything dropped — into paths and files. Folders are
 * never sent as entries: only the files inside them, with their paths.
 */

export interface Picked {
  files: PickedFile[];
  source: PickSource;
  extras: PickExtras;
}

/** The part of File this module reads. */
interface FileLike extends Blob {
  name: string;
  webkitRelativePath?: string;
}

/** From a plain file picker: each file at the root. */
export function fromFilePicker(list: Iterable<FileLike>): Picked {
  const files = [...list].map((f) => ({ path: normalizePath(f.name), size: f.size, file: f }));
  return { files, source: { kind: "files" }, extras: { emptyFolders: 0, unreadable: [], truncated: false } };
}

/**
 * From a folder picker (webkitdirectory): paths are relative to the chosen
 * folder, whose name becomes the zip's. A folder picker never reports
 * empty folders, so none are counted.
 */
export function fromFolderPicker(list: Iterable<FileLike>): Picked {
  const all = [...list];
  const first = all[0] ? normalizePath(all[0].webkitRelativePath ?? "") : "";
  const top = first.includes("/") ? first.slice(0, first.indexOf("/")) : "";
  const files = all.map((f) => {
    const rel = normalizePath(f.webkitRelativePath ?? f.name);
    const path = top && rel.startsWith(`${top}/`) ? rel.slice(top.length + 1) : rel;
    return { path, size: f.size, file: f };
  });
  return {
    files,
    source: top ? { kind: "folder", name: top } : { kind: "files" },
    extras: { emptyFolders: 0, unreadable: [], truncated: false },
  };
}

/** The parts of the File and Directory Entries API the walk uses. */
export interface DropEntry {
  isFile: boolean;
  isDirectory: boolean;
  name: string;
  fullPath: string;
  file?: (ok: (f: File) => void, fail: (e: unknown) => void) => void;
  createReader?: () => { readEntries: (ok: (entries: DropEntry[]) => void, fail: (e: unknown) => void) => void };
}

function readFile(e: DropEntry): Promise<File> {
  return new Promise((resolve, reject) => {
    if (!e.file) {
      reject(new Error("not a file"));
      return;
    }
    e.file(resolve, reject);
  });
}

function readBatch(reader: ReturnType<NonNullable<DropEntry["createReader"]>>): Promise<DropEntry[]> {
  return new Promise((resolve, reject) => { reader.readEntries(resolve, reject); });
}

/**
 * Walks dropped entries. One dropped folder alone becomes `<folder>.zip`
 * with paths inside it; anything else keeps each item's own path. Stops
 * once it has seen more than `limit` files, as that many can never be sent.
 * Links and other special entries are neither files nor folders here, and
 * are skipped.
 */
export async function fromDrop(roots: readonly DropEntry[], limit: number): Promise<Picked> {
  const files: PickedFile[] = [];
  const unreadable: string[] = [];
  const seen = { emptyFolders: 0, truncated: false };
  // A call, not a read: the recursive walk sets it between awaits, which
  // type narrowing cannot see.
  const stopped = () => seen.truncated;
  const onlyFolder = roots.length === 1 && roots[0]?.isDirectory ? roots[0] : undefined;
  const strip = onlyFolder ? normalizePath(onlyFolder.fullPath) : "";

  const pathOf = (e: DropEntry) => {
    const full = normalizePath(e.fullPath || e.name);
    return strip && full.startsWith(`${strip}/`) ? full.slice(strip.length + 1) : full;
  };

  // Returns how many files are inside e.
  async function walk(e: DropEntry): Promise<number> {
    if (seen.truncated) return 0;
    if (e.isFile) {
      if (files.length >= limit) {
        seen.truncated = true;
        return 0;
      }
      try {
        const f = await readFile(e);
        files.push({ path: pathOf(e), size: f.size, file: f });
      } catch {
        unreadable.push(pathOf(e));
      }
      return 1;
    }
    if (!e.isDirectory || !e.createReader) return 0;
    const reader = e.createReader();
    let inside = 0;
    try {
      // readEntries returns a batch at a time until an empty one.
      for (;;) {
        const batch = await readBatch(reader);
        if (batch.length === 0) break;
        for (const child of batch) inside += await walk(child);
        if (stopped()) break;
      }
    } catch {
      unreadable.push(`${pathOf(e)}/`);
      return 1;
    }
    if (inside === 0 && !stopped()) seen.emptyFolders++;
    return inside;
  }

  for (const r of roots) await walk(r);
  return {
    files,
    source: onlyFolder ? { kind: "folder", name: onlyFolder.name } : { kind: "files" },
    extras: { emptyFolders: seen.emptyFolders, unreadable, truncated: seen.truncated },
  };
}

/** The dropped entries of a drop event, read before the event ends. */
export function droppedEntries(items: DataTransferItemList): DropEntry[] {
  const out: DropEntry[] = [];
  for (const item of Array.from(items)) {
    if (item.kind !== "file") continue;
    const entry = item.webkitGetAsEntry() as DropEntry | null;
    if (entry) out.push(entry);
  }
  return out;
}
