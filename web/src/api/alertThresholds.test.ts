import { MutationObserver, QueryClient } from "@tanstack/react-query";
import { afterEach, describe, expect, it, vi } from "vitest";
import { globalThresholdsMutation, nodeAlertRuleKeys, nodeThresholdsMutation } from "./queries";

function setup(status = 200) {
  const fetchMock = vi.fn(() => Promise.resolve(new Response(status === 204 ? null : "{}", { status })));
  vi.stubGlobal("fetch", fetchMock);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  const invalidate = vi.spyOn(client, "invalidateQueries");
  return { fetchMock, client, invalidate };
}

const call = (fetchMock: ReturnType<typeof vi.fn>, i = 0) => fetchMock.mock.calls[i] as unknown as [string, RequestInit];

afterEach(() => { vi.unstubAllGlobals(); });

describe("nodeThresholdsMutation", () => {
  it("saves with PUT, inheriting null fields, and refreshes the node's rules", async () => {
    const { fetchMock, client, invalidate } = setup();
    const observer = new MutationObserver(client, nodeThresholdsMutation(client, "n1"));
    await observer.mutate({ ruleKey: "ram_pct", body: { warn_threshold: 70, crit_threshold: null, for_seconds: null } });
    const [url, init] = call(fetchMock);
    expect(url).toContain("/nodes/n1/alert-rules/ram_pct");
    expect(url).not.toContain("part=");
    expect(init.method).toBe("PUT");
    expect(JSON.parse(init.body as string)).toEqual({ warn_threshold: 70, crit_threshold: null, for_seconds: null });
    expect(invalidate).toHaveBeenCalledWith({ queryKey: nodeAlertRuleKeys.node("n1") });
  });

  it("resets only the thresholds", async () => {
    const { fetchMock, client } = setup(204);
    const observer = new MutationObserver(client, nodeThresholdsMutation(client, "n1"));
    await observer.mutate({ ruleKey: "disk_pct", body: null });
    const [url, init] = call(fetchMock);
    expect(url).toContain("/nodes/n1/alert-rules/disk_pct?part=thresholds");
    expect(init.method).toBe("DELETE");
  });
});

describe("globalThresholdsMutation", () => {
  it("saves the default and refreshes node rule lists that inherit it", async () => {
    const { fetchMock, client, invalidate } = setup();
    const observer = new MutationObserver(client, globalThresholdsMutation(client));
    await observer.mutate({ ruleKey: "disk_pct", body: { warn_threshold: 75, crit_threshold: 90, for_seconds: 600 } });
    const [url, init] = call(fetchMock);
    expect(url).toContain("/notifications/rules/disk_pct");
    expect(init.method).toBe("PUT");
    expect(JSON.parse(init.body as string)).toEqual({ warn_threshold: 75, crit_threshold: 90, for_seconds: 600 });
    expect(invalidate).toHaveBeenCalledWith({ queryKey: ["node-alert-rules"] });
  });
});
