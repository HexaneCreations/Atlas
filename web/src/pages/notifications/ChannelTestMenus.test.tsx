import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";
import { ApiError } from "../../api/client";
import type { NotificationChannel } from "../../api/types";
import { ChannelList } from "./ChannelList";
import { ChannelTestMenus } from "./ChannelTestMenus";
import {
  SAMPLE_TYPES, TEST_FIRE_HINT, TEST_FIRE_TYPES, runSample, runTestFire, sampleResultText, testFireResultText,
} from "./channelModel";

function channel(over: Partial<NotificationChannel> = {}): NotificationChannel {
  return {
    id: "t1", name: "ops teams", type: "teams", enabled: true, min_severity: "warning", config: {},
    secret_configured: true, monitor_default: false, destination_host: "example.logic.azure.com", header_names: [],
    created_at: "2026-01-01T00:00:00Z", updated_at: "2026-01-01T00:00:00Z", ...over,
  };
}

describe("Send sample", () => {
  it("lists every sample type", () => {
    const html = renderToStaticMarkup(<ChannelTestMenus channel={channel()} />);
    expect(html).toContain('aria-label="Send a sample card to ops teams"');
    expect(html).toContain("Send sample…");
    for (const t of SAMPLE_TYPES) expect(html).toContain(`<option value="${t.value}">${t.label}</option>`);
    expect(SAMPLE_TYPES).toHaveLength(12);
  });

  it("is offered on Teams channels only", () => {
    const html = renderToStaticMarkup(
      <ChannelList channels={[channel(), channel({ id: "w1", name: "hook", type: "webhook" })]} onEdit={() => undefined} />,
    );
    expect(html).toContain("Send a sample card to ops teams");
    expect(html).toContain("Test fire an alert to ops teams");
    expect(html).not.toContain("Send a sample card to hook");
    expect(html).not.toContain("Test fire an alert to hook");
  });

  it("sends the chosen type to this channel and says Sent", async () => {
    const send = vi.fn().mockResolvedValue({ ok: true, error: "" });
    expect(await runSample(send, "t1", "disk_high")).toBe("Sent");
    expect(send).toHaveBeenCalledWith("t1", "disk_high");
  });

  it("never shows the server's own message", async () => {
    const raw = "teams destination answered 400: secret detail";
    expect(await runSample(vi.fn().mockResolvedValue({ ok: false, error: raw }), "t1", "node_down"))
      .toBe("Teams did not accept the card. Check the channel's Workflow URL.");
    const limited = new ApiError(429, { code: "rate_limited", message: raw }, 4);
    expect(await runSample(vi.fn().mockRejectedValue(limited), "t1", "node_down"))
      .toBe("Too many tests in a short time. Try again in 4 seconds.");
    for (const [code, want] of [
      ["permission_denied", "You do not have permission to do this."],
      ["not_found", "This channel no longer exists. Someone may have deleted it."],
      ["unavailable", "Notifications are not available right now. Try again later."],
      ["invalid_argument", "Only a Teams channel can receive sample cards."],
      ["internal", "Could not send the sample. Try again."],
    ] as const) {
      const text = sampleResultText(undefined, new ApiError(400, { code, message: raw }));
      expect(text).toBe(want);
      expect(text).not.toContain("secret");
    }
    expect(await runSample(vi.fn().mockRejectedValue(new TypeError("fetch failed")), "t1", "node_down"))
      .toBe("Could not reach Atlas. Check your connection and try again.");
  });
});

describe("Test fire", () => {
  it("lists the seven firing alerts only, and explains the recovery", () => {
    const html = renderToStaticMarkup(<ChannelTestMenus channel={channel()} />);
    expect(html).toContain("Test fire…");
    for (const t of TEST_FIRE_TYPES) expect(html).toContain(`<option value="${t.value}">${t.label}</option>`);
    expect(TEST_FIRE_TYPES).toHaveLength(7);
    expect(TEST_FIRE_TYPES.some((t) => t.value.endsWith("recovered"))).toBe(false);
    expect(html).toContain(`title="${TEST_FIRE_HINT}"`);
    expect(TEST_FIRE_HINT).toContain("60 s");
    expect(TEST_FIRE_HINT).toContain("no Resolved card is sent");
  });

  it("starts the chosen alert on this channel and says when it recovers", async () => {
    const start = vi.fn().mockResolvedValue({ ok: true, error: "", recovers_in_seconds: 60 });
    expect(await runTestFire(start, "t1", "container_exited")).toBe("Sent. Recovers in 60 s");
    expect(start).toHaveBeenCalledWith("t1", "container_exited");
  });

  it("explains every failure in plain words", async () => {
    const raw = "a test fire is already running; wait for it to recover";
    expect(await runTestFire(vi.fn().mockResolvedValue({ ok: false, error: raw, recovers_in_seconds: 60 }), "t1", "node_down"))
      .toBe("Teams did not accept the card. Check the channel's Workflow URL.");
    expect(await runTestFire(vi.fn().mockRejectedValue(new ApiError(409, { code: "already_exists", message: raw })), "t1", "node_down"))
      .toBe("A test fire is already running. Wait for it to recover, then try again.");
    expect(testFireResultText(undefined, new ApiError(429, { code: "rate_limited", message: raw }, 5)))
      .toBe("Too many tests in a short time. Try again in 5 seconds.");
    expect(testFireResultText(undefined, new ApiError(400, { code: "invalid_argument", message: raw })))
      .toBe("Only a Teams channel can receive a test fire.");
    expect(testFireResultText(undefined, new ApiError(500, { code: "internal", message: raw })))
      .toBe("Could not start the test fire. Try again.");
    expect(testFireResultText(undefined, new TypeError("fetch failed")))
      .toBe("Could not reach Atlas. Check your connection and try again.");
  });
});
