import { describe, expect, it } from "vitest";
import type { RuleThresholds } from "../api/types";
import { checkDraft, draftFrom, forText, hasCustomThresholds, nodeThresholdsBody, thresholdSubject } from "./alertThresholds";

const INHERITED: RuleThresholds = {
  warn_threshold: 85, crit_threshold: 95, for_seconds: 300, hysteresis: 5,
  warn_source: "global", crit_source: "global", for_source: "global",
};

describe("checkDraft", () => {
  const draft = (warn: string, crit: string, forMinutes: string) => checkDraft({ warn, crit, forMinutes }, 5);

  it("accepts valid values and converts minutes to seconds", () => {
    expect(draft("80", "90", "5")).toEqual({ ok: true, values: { warn_threshold: 80, crit_threshold: 90, for_seconds: 300 } });
    expect(draft("90", "90", "0")).toMatchObject({ ok: true });
    expect(draft("80", "100", "1440")).toMatchObject({ ok: true, values: { for_seconds: 86400 } });
    expect(draft("80", "90", "1.5")).toMatchObject({ ok: true, values: { for_seconds: 90 } });
  });

  it.each([
    ["empty warning", "", "90", "5", "warn"],
    ["zero warning", "0", "90", "5", "warn"],
    ["text warning", "abc", "90", "5", "warn"],
    ["critical over 100", "80", "101", "5", "crit"],
    ["warning above critical", "95", "90", "5", "warn"],
    ["warning within the recovery margin", "5", "90", "5", "warn"],
    ["negative minutes", "80", "90", "-1", "forMinutes"],
    ["over a day", "80", "90", "1441", "forMinutes"],
    ["empty minutes", "80", "90", "", "forMinutes"],
  ])("rejects %s", (_name, warn, crit, minutes, field) => {
    const result = draft(warn, crit, minutes);
    expect(result.ok).toBe(false);
    if (!result.ok) {
      expect(result.error.field).toBe(field);
      expect(result.error.message.length).toBeGreaterThan(10);
    }
  });
});

describe("nodeThresholdsBody", () => {
  it("keeps untouched inherited values inherited and sends what changed", () => {
    expect(nodeThresholdsBody({ warn_threshold: 70, crit_threshold: 95, for_seconds: 300 }, INHERITED))
      .toEqual({ warn_threshold: 70, crit_threshold: null, for_seconds: null });
  });

  it("keeps a custom value custom even when unchanged", () => {
    const custom = { ...INHERITED, crit_threshold: 99, crit_source: "node" as const };
    expect(nodeThresholdsBody({ warn_threshold: 85, crit_threshold: 99, for_seconds: 600 }, custom))
      .toEqual({ warn_threshold: null, crit_threshold: 99, for_seconds: 600 });
  });
});

describe("helpers", () => {
  it("formats and detects", () => {
    expect(forText(300)).toBe("5 minutes");
    expect(forText(60)).toBe("1 minute");
    expect(forText(90)).toBe("90 seconds");
    expect(forText(0)).toBe("no wait");
    expect(draftFrom({ warn: 85, crit: 95, forSeconds: 90, hysteresis: 5 })).toEqual({ warn: "85", crit: "95", forMinutes: "1.5" });
    expect(thresholdSubject("ram_pct")).toBe("memory");
    expect(thresholdSubject("disk_pct")).toBe("a disk");
    expect(hasCustomThresholds(INHERITED)).toBe(false);
    expect(hasCustomThresholds({ ...INHERITED, for_source: "node" })).toBe(true);
  });
});
