import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { NodeMemoryResponse } from "../../api/types";
import { formatBytes } from "../../format";
import { MemoryConsumersView } from "./MemoryConsumers";

const AT = "2026-12-05T10:00:00Z";

const data: NodeMemoryResponse = {
  node_id: "node-1",
  state: "ok",
  host: { used_percent: 72.4, cached_bytes: 3e9, buffers_bytes: 2e8, total_bytes: 8e9, time: AT },
  containers: [
    { name: "db", compose_project: "shop", compose_service: "postgres", usage_bytes: 5e8, limit_bytes: 1e9, percent: 50, time: AT },
    { name: "web", usage_bytes: 2e8, limit_bytes: null, percent: null, time: AT },
  ],
  processes: [
    { name: "postgres", rss_bytes: 6e8, time: AT },
    { name: "atlas-server", rss_bytes: 1e8, time: AT },
  ],
};

const html = (d: NodeMemoryResponse | undefined, error: string | null = null) =>
  renderToStaticMarkup(<MemoryConsumersView data={d} loading={false} error={error} />);

/** The item names of the ordered list labelled `label`, in order. */
function listItems(markup: string, label: string): string[] {
  const list = new RegExp(`<ol aria-label="${label}"[^>]*>(.*?)</ol>`).exec(markup)?.[1] ?? "";
  return [...list.matchAll(/<span class="truncate font-mono[^"]*" title="([^"]+)"/g)].map((m) => m[1] ?? "");
}

describe("MemoryConsumersView", () => {
  it("renders containers and host processes as two separate lists, each with its definition", () => {
    const out = html(data);
    expect(listItems(out, "Top containers")).toEqual(["db", "web"]);
    expect(listItems(out, "Top host processes")).toEqual(["postgres", "atlas-server"]);
    expect(out).toContain("excluding inactive page cache");
    expect(out).toContain("Resident memory (RSS)");
    expect(out).toContain(`${formatBytes(5e8)} of ${formatBytes(1e9)}`);
    expect(out).toContain("shop / postgres");
  });

  it("states the host figure with cache and buffers as reclaimable, and draws no remainder", () => {
    const out = html(data);
    expect(out).toContain("72.4");
    expect(out).toContain(`cache ${formatBytes(3e9)}, buffers ${formatBytes(2e8)} (reclaimable, not counted)`);
    expect(out).toContain("so the lists overlap");
    expect(out.toLowerCase()).not.toMatch(/remainder|other\/cache|unattributed/);
  });

  it("gives each empty list its own message", () => {
    const out = html({ ...data, containers: [] });
    expect(out).toContain("No container data for this node.");
    expect(listItems(out, "Top host processes")).toEqual(["postgres", "atlas-server"]);
    expect(html({ ...data, processes: [] })).toContain("No process data for this node.");
  });

  it("explains archived and no-data nodes instead of showing empty lists", () => {
    const empty = { ...data, host: null, containers: [], processes: [] };
    expect(html({ ...empty, state: "archived" })).toContain("This node is archived");
    expect(html({ ...empty, state: "no_data" })).toContain("No current memory data");
    expect(html({ ...empty, state: "archived" })).not.toContain("Top containers");
  });

  it("announces an error", () => {
    expect(html(undefined, "no permission")).toMatch(/aria-live="polite"[^>]*>no permission/);
  });
});
