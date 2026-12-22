import { describe, expect, it } from "vitest";
import { fromDrop, fromFilePicker, fromFolderPicker, type DropEntry } from "./folderReader";

const blob = (name: string, size: number, rel?: string) =>
  Object.assign(new Blob([new Uint8Array(size)]), { name, ...(rel ? { webkitRelativePath: rel } : {}) });

function fileEntry(fullPath: string, size = 3, fail = false): DropEntry {
  const name = fullPath.slice(fullPath.lastIndexOf("/") + 1);
  return {
    isFile: true, isDirectory: false, name, fullPath,
    file: (ok, bad) => {
      if (fail) bad(new Error("denied"));
      else ok(new File([new Uint8Array(size)], name));
    },
  };
}

/** A folder whose reader hands out children two at a time, as browsers
 *  return entries in batches. */
function dirEntry(fullPath: string, children: DropEntry[], fail = false): DropEntry {
  const name = fullPath.slice(fullPath.lastIndexOf("/") + 1);
  return {
    isFile: false, isDirectory: true, name, fullPath,
    createReader: () => {
      let at = 0;
      return {
        readEntries: (ok, bad) => {
          if (fail) {
            bad(new Error("denied"));
            return;
          }
          const batch = children.slice(at, at + 2);
          at += batch.length;
          ok(batch);
        },
      };
    },
  };
}

describe("fromFilePicker", () => {
  it("puts each file at the root, hidden ones included", () => {
    const p = fromFilePicker([blob(".env", 4), blob("notes.txt", 2)]);
    expect(p.files.map((f) => [f.path, f.size])).toEqual([[".env", 4], ["notes.txt", 2]]);
    expect(p.source).toEqual({ kind: "files" });
  });
});

describe("fromFolderPicker", () => {
  it("keeps paths inside the chosen folder and names the zip after it", () => {
    const p = fromFolderPicker([
      blob(".env", 1, "deploy/.env"),
      blob("app.yaml", 1, "deploy/config/app.yaml"),
    ]);
    expect(p.files.map((f) => f.path)).toEqual([".env", "config/app.yaml"]);
    expect(p.source).toEqual({ kind: "folder", name: "deploy" });
  });
});

describe("fromDrop", () => {
  it("walks one dropped folder in batches, counting empty folders", async () => {
    const tree = dirEntry("/deploy", [
      fileEntry("/deploy/.env"),
      fileEntry("/deploy/a.txt"),
      dirEntry("/deploy/empty", []),
      dirEntry("/deploy/nested", [dirEntry("/deploy/nested/deeper", [fileEntry("/deploy/nested/deeper/k.pem", 5)])]),
    ]);
    const p = await fromDrop([tree], 256);
    expect(p.source).toEqual({ kind: "folder", name: "deploy" });
    expect(p.files.map((f) => [f.path, f.size])).toEqual([[".env", 3], ["a.txt", 3], ["nested/deeper/k.pem", 5]]);
    expect(p.extras).toEqual({ emptyFolders: 1, unreadable: [], truncated: false });
  });

  it("keeps each item's own path when several are dropped", async () => {
    const p = await fromDrop([fileEntry("/x.txt"), dirEntry("/keys", [fileEntry("/keys/id")])], 256);
    expect(p.source).toEqual({ kind: "files" });
    expect(p.files.map((f) => f.path)).toEqual(["x.txt", "keys/id"]);
  });

  it("reports what it could not read", async () => {
    const p = await fromDrop([dirEntry("/d", [fileEntry("/d/locked", 1, true), dirEntry("/d/private", [], true), fileEntry("/d/ok")])], 256);
    expect(p.files.map((f) => f.path)).toEqual(["ok"]);
    expect(p.extras.unreadable).toEqual(["locked", "private/"]);
  });

  it("stops after the limit", async () => {
    const many = Array.from({ length: 10 }, (_, i) => fileEntry(`/d/f${i}`));
    const p = await fromDrop([dirEntry("/d", many)], 4);
    expect(p.files).toHaveLength(4);
    expect(p.extras.truncated).toBe(true);
  });

  it("skips entries that are neither files nor folders", async () => {
    const odd: DropEntry = { isFile: false, isDirectory: false, name: "link", fullPath: "/d/link" };
    const p = await fromDrop([dirEntry("/d", [odd, fileEntry("/d/a")])], 256);
    expect(p.files.map((f) => f.path)).toEqual(["a"]);
  });
});
