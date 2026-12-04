import { describe, expect, it } from "vitest";
import { activeNodes, isArchived } from "./nodeArchive";

describe("activeNodes", () => {
  it("drops archived nodes and keeps the rest in order", () => {
    const nodes = [
      { node_id: "a", archived_at: null },
      { node_id: "b", archived_at: "2026-11-01T00:00:00Z" },
      { node_id: "c", archived_at: null },
    ];
    expect(activeNodes(nodes).map((n) => n.node_id)).toEqual(["a", "c"]);
  });

  it("returns the same array when nothing is archived, so memoised consumers do not re-run", () => {
    const nodes = [{ node_id: "a", archived_at: null }];
    expect(activeNodes(nodes)).toBe(nodes);
  });

  it("treats a missing archived_at as not archived", () => {
    expect(isArchived({})).toBe(false);
  });
});
