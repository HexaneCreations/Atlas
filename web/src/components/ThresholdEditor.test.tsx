import { isValidElement, type ReactElement, type ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";
import { ThresholdEditor, ThresholdEditorView, type ThresholdSources } from "./ThresholdEditor";

type El = ReactElement<Record<string, unknown>>;

function elements(node: ReactNode): El[] {
  if (Array.isArray(node)) return node.flatMap(elements);
  if (!isValidElement<Record<string, unknown>>(node)) return [];
  return [node, ...elements(node.props.children as ReactNode)];
}

const VALUES = { warn: 85, crit: 95, forSeconds: 300, hysteresis: 5 };
const INHERITED: ThresholdSources = { warn: "global", crit: "global", forSeconds: "global" };

function view(overrides: Partial<Parameters<typeof ThresholdEditorView>[0]> = {}) {
  const props = {
    ruleKey: "ram_pct", values: VALUES, sources: INHERITED, draft: null, invalid: null, pending: false, error: null,
    onEdit: vi.fn(), onCancel: vi.fn(), onDraft: vi.fn(), onSave: vi.fn(), onReset: vi.fn(), ...overrides,
  };
  const tree = ThresholdEditorView(props);
  const all = elements(tree);
  const byLabel = (label: string) => all.find((e) => e.props["aria-label"] === label);
  return { props, tree, all, byLabel, html: renderToStaticMarkup(tree) };
}

describe("ThresholdEditorView", () => {
  it("states the rule in plain words with inherited or custom on each value", () => {
    const { html } = view();
    expect(html).toContain("Warn when memory is above");
    expect(html).toContain("85 %");
    expect(html).toContain("5 minutes");
    expect(html).toContain("Critical above");
    expect(html).toContain("95 %");
    expect(html.match(/inherited/g)).toHaveLength(3);
    expect(html).not.toContain("custom");

    const custom = view({ sources: { warn: "node", crit: "global", forSeconds: "global" } }).html;
    expect(custom.match(/custom/g)).toHaveLength(1);
    expect(custom.match(/inherited/g)).toHaveLength(2);
  });

  it("opens the form on Edit and offers Reset only for custom values", () => {
    const inherited = view();
    (inherited.byLabel("Edit memory thresholds")?.props.onClick as () => void)();
    expect(inherited.props.onEdit).toHaveBeenCalled();
    expect(inherited.byLabel("Reset memory thresholds to the default")?.props.disabled).toBe(true);

    const custom = view({ sources: { warn: "global", crit: "node", forSeconds: "global" } });
    const reset = custom.byLabel("Reset memory thresholds to the default");
    expect(reset?.props.disabled).toBe(false);
    (reset?.props.onClick as () => void)();
    expect(custom.props.onReset).toHaveBeenCalled();
  });

  it("has no Reset and no source badges for the global default", () => {
    const { html, byLabel } = view({ sources: undefined, onReset: undefined, ruleKey: "disk_pct" });
    expect(html).toContain("Warn when a disk is above");
    expect(byLabel("Reset a disk thresholds to the default")).toBeUndefined();
    expect(html).not.toMatch(/inherited|custom/);
  });

  it("edits, saves and cancels through the form", () => {
    const { all, props, html } = view({ draft: { warn: "85", crit: "95", forMinutes: "5" } });
    expect(html).toContain("Warn when memory is above");
    const inputs = all.filter((e) => e.type === "input");
    expect(inputs.map((i) => i.props.id)).toEqual(["threshold-ram_pct-warn", "threshold-ram_pct-forMinutes", "threshold-ram_pct-crit"]);
    (inputs[0]?.props.onChange as (e: { target: { value: string } }) => void)({ target: { value: "70" } });
    expect(props.onDraft).toHaveBeenCalledWith("warn", "70");

    const form = all.find((e) => e.type === "form");
    (form?.props.onSubmit as (e: { preventDefault: () => void }) => void)({ preventDefault: vi.fn() });
    expect(props.onSave).toHaveBeenCalled();
    const cancel = all.find((e) => e.props.children === "Cancel");
    (cancel?.props.onClick as () => void)();
    expect(props.onCancel).toHaveBeenCalled();
  });

  it("marks the invalid field and announces why", () => {
    const { all, html } = view({
      draft: { warn: "99", crit: "95", forMinutes: "5" },
      invalid: { field: "warn", message: "The warning level can't be higher than the critical level." },
    });
    const warn = all.find((e) => e.props.id === "threshold-ram_pct-warn");
    expect(warn?.props["aria-invalid"]).toBe(true);
    expect(all.find((e) => e.props.id === "threshold-ram_pct-crit")?.props["aria-invalid"]).toBe(false);
    expect(html).toMatch(/aria-live="polite"[^>]*>The warning level can(&#x27;|')t be higher/);
  });

  it("shows a server error and disables the form while saving", () => {
    const saving = view({ draft: { warn: "80", crit: "90", forMinutes: "5" }, pending: true, error: "the new default conflicts" });
    expect(saving.html).toContain("Saving…");
    expect(saving.html).toContain("the new default conflicts");
    expect(saving.all.filter((e) => e.type === "input").every((i) => i.props.disabled === true)).toBe(true);
  });
});

describe("ThresholdEditor", () => {
  it("renders closed with the current values", () => {
    const html = renderToStaticMarkup(
      <ThresholdEditor ruleKey="ram_pct" values={VALUES} sources={INHERITED} pending={false} error={null} onSave={vi.fn()} />,
    );
    expect(html).toContain("Warn when memory is above");
    expect(html).not.toContain("<form");
  });
});
