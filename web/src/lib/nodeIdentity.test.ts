import { describe, expect, it } from "vitest";
import { nodeDisplayName, nodeDisplayNames, nodeMatchesQuery, nodeSecondaryID, shortNodeID } from "./nodeIdentity";

const ID_A = "3f9c2a7b1e0d4c6a8b5f2e1d0c9b8a7f";
const ID_B = "7a1b2c3d4e5f60718293a4b5c6d7e8f9";

describe("nodeDisplayName", () => {
  it("uses the hostname when present", () => {
    expect(nodeDisplayName({ node_id: ID_A, hostname: "vultr" })).toBe("vultr");
  });

  it("trims the hostname", () => {
    expect(nodeDisplayName({ node_id: ID_A, hostname: "  vultr " })).toBe("vultr");
  });

  it("falls back to the short id when the hostname is empty, blank or missing", () => {
    for (const hostname of ["", "   ", null, undefined]) {
      expect(nodeDisplayName({ node_id: ID_A, hostname })).toBe("3f9c2a7b");
    }
  });

  it("appends the short id when another node has the same name", () => {
    const a = { node_id: ID_A, hostname: "web" };
    const b = { node_id: ID_B, hostname: "Web" };
    expect(nodeDisplayName(a, [a, b])).toBe("web (3f9c2a7b)");
    expect(nodeDisplayName(b, [a, b])).toBe("Web (7a1b2c3d)");
  });

  it("leaves a unique name alone, and does not count the node itself as a duplicate", () => {
    const a = { node_id: ID_A, hostname: "web" };
    const b = { node_id: ID_B, hostname: "db" };
    expect(nodeDisplayName(a, [a, b])).toBe("web");
    expect(nodeDisplayName(a, [a])).toBe("web");
  });

  it("shows the full id when two nameless nodes share a short id", () => {
    const a = { node_id: "abcdefgh1111", hostname: "" };
    const b = { node_id: "abcdefgh2222", hostname: "" };
    expect(nodeDisplayName(a, [a, b])).toBe("abcdefgh1111");
  });
});

describe("nodeDisplayNames", () => {
  it("maps every node id to its disambiguated name", () => {
    const nodes = [
      { node_id: ID_A, hostname: "web" },
      { node_id: ID_B, hostname: "web" },
      { node_id: "cyrene-dev-v2", hostname: "cyrene" },
    ];
    expect(Object.fromEntries(nodeDisplayNames(nodes))).toEqual({
      [ID_A]: "web (3f9c2a7b)",
      [ID_B]: "web (7a1b2c3d)",
      "cyrene-dev-v2": "cyrene",
    });
  });
});

describe("nodeSecondaryID", () => {
  it("is the short id when a name is shown, and absent when the id already is the label", () => {
    expect(nodeSecondaryID({ node_id: ID_A, hostname: "vultr" })).toBe("3f9c2a7b");
    expect(nodeSecondaryID({ node_id: ID_A, hostname: "" })).toBeUndefined();
  });

  it("shortNodeID keeps ids of 8 characters or fewer whole", () => {
    expect(shortNodeID("node-1")).toBe("node-1");
  });
});

describe("nodeMatchesQuery", () => {
  const n = { node_id: ID_A, hostname: "server-monitering" };
  it("matches by name or id, case-insensitively", () => {
    expect(nodeMatchesQuery(n, "MONITER")).toBe(true);
    expect(nodeMatchesQuery(n, "3f9c2a")).toBe(true);
    expect(nodeMatchesQuery(n, "vultr")).toBe(false);
  });
  it("matches everything for an empty query", () => {
    expect(nodeMatchesQuery(n, "  ")).toBe(true);
  });
});
