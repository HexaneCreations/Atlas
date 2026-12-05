import { useState } from "react";
import { Pencil, RotateCcw } from "lucide-react";
import type { GlobalThresholdsBody, ThresholdSource } from "../api/types";
import {
  checkDraft,
  draftFrom,
  forText,
  thresholdSubject,
  type ThresholdDraft,
  type ThresholdError,
  type ThresholdField,
  type ThresholdValues,
} from "../lib/alertThresholds";
import { Badge } from "./Badge";
import { Button } from "./Button";

/** Where each value comes from; omitted for the global default itself. */
export interface ThresholdSources {
  warn: ThresholdSource;
  crit: ThresholdSource;
  forSeconds: ThresholdSource;
}

/**
 * A memory or disk rule's warning and critical levels and how long they must
 * hold, shown as a sentence with an inline edit form. onSave receives
 * checked values; onReset, when given, offers going back to the default.
 */
export function ThresholdEditor({
  ruleKey,
  values,
  sources,
  pending,
  error,
  onSave,
  onReset,
}: {
  ruleKey: string;
  values: ThresholdValues;
  sources?: ThresholdSources | undefined;
  pending: boolean;
  error: string | null;
  onSave: (values: GlobalThresholdsBody, done: () => void) => void;
  onReset?: (() => void) | undefined;
}) {
  const [draft, setDraft] = useState<ThresholdDraft | null>(null);
  const [invalid, setInvalid] = useState<ThresholdError | null>(null);
  return (
    <ThresholdEditorView
      ruleKey={ruleKey}
      values={values}
      sources={sources}
      draft={draft}
      invalid={invalid}
      pending={pending}
      error={error}
      onEdit={() => { setInvalid(null); setDraft(draftFrom(values)); }}
      onCancel={() => { setInvalid(null); setDraft(null); }}
      onDraft={(field, value) => { setDraft((d) => (d ? { ...d, [field]: value } : d)); }}
      onSave={() => {
        if (!draft) return;
        const checked = checkDraft(draft, values.hysteresis);
        if (!checked.ok) {
          setInvalid(checked.error);
          return;
        }
        setInvalid(null);
        onSave(checked.values, () => { setDraft(null); });
      }}
      onReset={onReset}
    />
  );
}

export function ThresholdEditorView({
  ruleKey,
  values,
  sources,
  draft,
  invalid,
  pending,
  error,
  onEdit,
  onCancel,
  onDraft,
  onSave,
  onReset,
}: {
  ruleKey: string;
  values: ThresholdValues;
  sources?: ThresholdSources | undefined;
  /** Non-null while the form is open. */
  draft: ThresholdDraft | null;
  invalid: ThresholdError | null;
  pending: boolean;
  error: string | null;
  onEdit: () => void;
  onCancel: () => void;
  onDraft: (field: ThresholdField, value: string) => void;
  onSave: () => void;
  onReset?: (() => void) | undefined;
}) {
  const subject = thresholdSubject(ruleKey);
  const custom = sources ? Object.values(sources).some((s) => s === "node") : false;
  const id = (field: string) => `threshold-${ruleKey}-${field}`;

  if (!draft) {
    return (
      <div className="mt-2 rounded-md bg-surface-hover/50 p-2 text-xs text-text-muted">
        <div className="flex items-start justify-between gap-2">
          <div className="space-y-0.5">
            <p>
              Warn when {subject} is above <strong className="text-text">{values.warn} %</strong>
              {sources ? <Source source={sources.warn} /> : null} for{" "}
              <strong className="text-text">{forText(values.forSeconds)}</strong>
              {sources ? <Source source={sources.forSeconds} /> : null}
            </p>
            <p>
              Critical above <strong className="text-text">{values.crit} %</strong>
              {sources ? <Source source={sources.crit} /> : null}
            </p>
          </div>
          <div className="flex shrink-0 gap-1.5">
            <Button size="sm" icon={Pencil} disabled={pending} aria-label={`Edit ${subject} thresholds`} onClick={onEdit}>
              Edit
            </Button>
            {onReset ? (
              <Button
                size="sm"
                icon={RotateCcw}
                disabled={!custom || pending}
                aria-label={`Reset ${subject} thresholds to the default`}
                onClick={onReset}
              >
                Reset
              </Button>
            ) : null}
          </div>
        </div>
        <p aria-live="polite" className="text-danger">{error}</p>
      </div>
    );
  }

  const field = (name: ThresholdField, label: string, suffix: string, max: number) => (
    <label htmlFor={id(name)} className="inline-flex items-center gap-1">
      <span className="sr-only">{label}</span>
      <input
        id={id(name)}
        type="number"
        inputMode="decimal"
        min={0}
        max={max}
        step="any"
        value={draft[name]}
        aria-invalid={invalid?.field === name}
        aria-describedby={invalid?.field === name ? id("invalid") : undefined}
        disabled={pending}
        onChange={(e) => { onDraft(name, e.target.value); }}
        className="w-16 rounded border border-border bg-surface px-1.5 py-0.5 text-right tabular-nums text-text"
      />
      <span>{suffix}</span>
    </label>
  );

  return (
    <form
      aria-label={`Edit ${subject} thresholds`}
      className="mt-2 space-y-2 rounded-md border border-border p-2 text-xs text-text-muted"
      onSubmit={(e) => { e.preventDefault(); onSave(); }}
    >
      <p className="flex flex-wrap items-center gap-1">
        Warn when {subject} is above {field("warn", "Warning level", "%", 100)} for{" "}
        {field("forMinutes", "Minutes", "minutes", 1440)}
      </p>
      <p className="flex flex-wrap items-center gap-1">Critical above {field("crit", "Critical level", "%", 100)}</p>
      <p id={id("invalid")} aria-live="polite" className="text-danger">{invalid?.message ?? error}</p>
      <div className="flex gap-1.5">
        <Button size="sm" variant="primary" type="submit" disabled={pending}>
          {pending ? "Saving…" : "Save"}
        </Button>
        <Button size="sm" type="button" disabled={pending} onClick={onCancel}>Cancel</Button>
      </div>
    </form>
  );
}

function Source({ source }: { source: ThresholdSource }) {
  return (
    <span className="ml-1.5 align-middle">
      <Badge tone={source === "node" ? "info" : "neutral"}>{source === "node" ? "custom" : "inherited"}</Badge>
    </span>
  );
}
