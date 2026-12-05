import type { GlobalThresholdsBody, NodeThresholdsBody, RuleThresholds } from "../api/types";

/** The longest "for" the server accepts: 24 hours. */
export const MAX_FOR_MINUTES = 24 * 60;

/** What each percent rule measures, in the editor's sentence. */
const SUBJECT: Record<string, string> = { ram_pct: "memory", disk_pct: "a disk" };

export function thresholdSubject(ruleKey: string): string {
  return SUBJECT[ruleKey] ?? "usage";
}

/** The editor's fields, as typed. */
export interface ThresholdDraft {
  warn: string;
  crit: string;
  forMinutes: string;
}

/** The values the editor starts from and checks against. */
export interface ThresholdValues {
  warn: number;
  crit: number;
  forSeconds: number;
  /** The warning level must stay above this recovery margin. */
  hysteresis: number;
}

export type ThresholdField = keyof ThresholdDraft;

export interface ThresholdError {
  field: ThresholdField;
  message: string;
}

export function valuesFromRule(t: RuleThresholds): ThresholdValues {
  return { warn: t.warn_threshold, crit: t.crit_threshold, forSeconds: t.for_seconds, hysteresis: t.hysteresis };
}

export function draftFrom(v: ThresholdValues): ThresholdDraft {
  return { warn: String(v.warn), crit: String(v.crit), forMinutes: String(Math.round((v.forSeconds / 60) * 100) / 100) };
}

/** "5 minutes", "1 minute", "30 seconds", "no wait". */
export function forText(seconds: number): string {
  if (seconds === 0) return "no wait";
  if (seconds % 60 !== 0) return `${String(seconds)} seconds`;
  const m = seconds / 60;
  return `${String(m)} minute${m === 1 ? "" : "s"}`;
}

function parse(raw: string): number | null {
  const trimmed = raw.trim();
  if (trimmed === "") return null;
  const n = Number(trimmed);
  return Number.isFinite(n) ? n : null;
}

/** Parses and checks a draft; the parsed values on success. */
export function checkDraft(
  draft: ThresholdDraft,
  hysteresis: number,
): { ok: true; values: GlobalThresholdsBody } | { ok: false; error: ThresholdError } {
  const warn = parse(draft.warn);
  const crit = parse(draft.crit);
  const minutes = parse(draft.forMinutes);
  const fail = (field: ThresholdField, message: string) => ({ ok: false as const, error: { field, message } });

  if (warn === null || warn <= 0 || warn > 100) return fail("warn", "Enter a warning level above 0 and up to 100 %.");
  if (crit === null || crit <= 0 || crit > 100) return fail("crit", "Enter a critical level above 0 and up to 100 %.");
  if (warn > crit) return fail("warn", "The warning level can't be higher than the critical level.");
  if (warn <= hysteresis) {
    return fail("warn", `The warning level must be above ${String(hysteresis)} %, the margin used to decide an alert has cleared.`);
  }
  if (minutes === null || minutes < 0 || minutes > MAX_FOR_MINUTES) {
    return fail("forMinutes", "Enter a number of minutes from 0 to 1440 (24 hours).");
  }
  return { ok: true, values: { warn_threshold: warn, crit_threshold: crit, for_seconds: Math.round(minutes * 60) } };
}

/**
 * The node request for checked values. A field left at the inherited value
 * stays inherited (null); a field that was already custom, or that changed,
 * is sent as a custom value.
 */
export function nodeThresholdsBody(values: GlobalThresholdsBody, current: RuleThresholds): NodeThresholdsBody {
  const keep = (value: number, effective: number, source: RuleThresholds["warn_source"]): number | null =>
    source === "global" && value === effective ? null : value;
  return {
    warn_threshold: keep(values.warn_threshold, current.warn_threshold, current.warn_source),
    crit_threshold: keep(values.crit_threshold, current.crit_threshold, current.crit_source),
    for_seconds: keep(values.for_seconds, current.for_seconds, current.for_source),
  };
}

/** Whether any threshold is custom on the node. */
export function hasCustomThresholds(t: RuleThresholds): boolean {
  return t.warn_source === "node" || t.crit_source === "node" || t.for_source === "node";
}
