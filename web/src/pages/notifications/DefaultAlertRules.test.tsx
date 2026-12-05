import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";
import type { GlobalAlertRule } from "../../api/types";
import { DefaultAlertRulesView } from "./DefaultAlertRules";

const rule = (key: string, title: string, extra: Partial<GlobalAlertRule> = {}): GlobalAlertRule => ({
  key, title, enabled: true, warn_threshold: 85, crit_threshold: 95, for_seconds: 300, hysteresis: 5,
  editable: true, updated_at: "2026-12-05T00:00:00Z", updated_by: "migration", ...extra,
});

const render = (props: Partial<Parameters<typeof DefaultAlertRulesView>[0]>) =>
  renderToStaticMarkup(
    <DefaultAlertRulesView rules={undefined} loading={false} loadError={null} savingKey={null} saveError={null} onSave={vi.fn()} {...props} />,
  );

describe("DefaultAlertRulesView", () => {
  it("lists only the memory and disk defaults in plain words", () => {
    const html = render({
      rules: [
        rule("ram_pct", "Memory usage"),
        rule("disk_pct", "Disk usage", { warn_threshold: 80, crit_threshold: 90 }),
        rule("node_down", "Node unreachable", { editable: false, warn_threshold: null, crit_threshold: null }),
      ],
    });
    expect(html).toContain("Default alert rules");
    expect(html).toContain("Warn when memory is above");
    expect(html).toContain("Warn when a disk is above");
    expect(html).toContain("80 %");
    expect(html).not.toContain("Node unreachable");
  });

  it("shows loading, load errors and a save error on its own rule", () => {
    expect(render({ loading: true })).toContain("Loading default alert rules");
    expect(render({ loadError: "permission denied" })).toMatch(/role="alert"[^>]*>permission denied/);
    const html = render({ rules: [rule("ram_pct", "Memory usage"), rule("disk_pct", "Disk usage")], saveError: { key: "disk_pct", message: "conflicts with node-1" } });
    expect(html.match(/conflicts with node-1/g)).toHaveLength(1);
    expect(html.indexOf("conflicts with node-1")).toBeGreaterThan(html.indexOf("Disk usage"));
  });
});
