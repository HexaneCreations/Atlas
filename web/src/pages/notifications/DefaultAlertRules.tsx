import { useGlobalAlertRules, useSetGlobalAlertRule } from "../../api/queries";
import type { GlobalAlertRule } from "../../api/types";
import { Card, CardHeader } from "../../components/Card";
import { ThresholdEditor } from "../../components/ThresholdEditor";
import { messageFor } from "../../lib/apiMessage";

/** The memory and disk defaults every node inherits unless it has custom values. */
export function DefaultAlertRules() {
  const rules = useGlobalAlertRules();
  const save = useSetGlobalAlertRule();
  return (
    <DefaultAlertRulesView
      rules={rules.data?.rules}
      loading={rules.isPending}
      loadError={rules.error ? messageFor(rules.error) : null}
      savingKey={save.isPending ? save.variables.ruleKey : null}
      saveError={save.error ? { key: save.variables.ruleKey, message: messageFor(save.error) } : null}
      onSave={(ruleKey, body, done) => { save.mutate({ ruleKey, body }, { onSuccess: done }); }}
    />
  );
}

export function DefaultAlertRulesView({
  rules,
  loading,
  loadError,
  savingKey,
  saveError,
  onSave,
}: {
  rules: GlobalAlertRule[] | undefined;
  loading: boolean;
  loadError: string | null;
  savingKey: string | null;
  saveError: { key: string; message: string } | null;
  onSave: (ruleKey: string, body: { warn_threshold: number; crit_threshold: number; for_seconds: number }, done: () => void) => void;
}) {
  const editable = (rules ?? []).filter(
    (r): r is GlobalAlertRule & { warn_threshold: number; crit_threshold: number } =>
      r.editable && r.warn_threshold !== null && r.crit_threshold !== null,
  );
  return (
    <Card level="raised" className="mt-6">
      <section aria-label="Default alert rules">
        <CardHeader title="Default alert rules" />
        <p className="mb-3 text-xs text-text-muted">
          Every node uses these unless it has its own values, set from the node&apos;s Alert rules tab.
        </p>
        {loadError ? (
          <p role="alert" className="text-xs text-danger">{loadError}</p>
        ) : loading ? (
          <p className="text-xs text-text-muted">Loading default alert rules…</p>
        ) : editable.length === 0 ? (
          <p className="text-xs text-text-muted">No editable default rules.</p>
        ) : (
          <ul className="space-y-3">
            {editable.map((r) => (
              <li key={r.key}>
                <h3 className="text-sm font-medium text-text">{r.title}</h3>
                <ThresholdEditor
                  ruleKey={r.key}
                  values={{ warn: r.warn_threshold, crit: r.crit_threshold, forSeconds: r.for_seconds, hysteresis: r.hysteresis }}
                  pending={savingKey === r.key}
                  error={saveError?.key === r.key ? saveError.message : null}
                  onSave={(body, done) => { onSave(r.key, body, done); }}
                />
              </li>
            ))}
          </ul>
        )}
      </section>
    </Card>
  );
}
