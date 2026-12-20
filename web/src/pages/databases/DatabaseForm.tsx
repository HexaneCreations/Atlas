import { useState, type ReactNode } from "react";
import { Send, Trash2 } from "lucide-react";
import { importDatabases, testDatabase } from "../../api/client";
import { useNotificationChannels, useSaveDatabase } from "../../api/queries";
import { emptyArray } from "../../api/empty";
import type { Database, DatabaseRequest, NotificationChannel } from "../../api/types";
import { Button } from "../../components/Button";
import { Modal, ModalActions } from "../../components/Modal";
import { useToast } from "../../components/Toast";
import { Field, INPUT } from "../notifications/ChannelForm";
import { ChannelPicker } from "../websites/MonitorForm";
import { selectedChannels } from "../websites/monitorModel";
import {
  DB_RULES,
  TYPE_LABEL,
  asksUnencrypted,
  detectType,
  errorField,
  plainError,
  testDraftConnection,
  testSummary,
  toDraft,
  validateDraft,
  type DatabaseDraft,
  type DraftErrors,
  type DraftTest,
} from "./databaseModel";

/** Attributes that keep browsers and password managers from filling or
 *  saving a connection string. */
export const NO_AUTOFILL = {
  autoComplete: "off",
  spellCheck: false,
  autoCapitalize: "off",
  autoCorrect: "off",
  "data-1p-ignore": "true",
  "data-lpignore": "true",
  "data-bwignore": "true",
  "data-form-type": "other",
} as const;

export const SSL_HELP =
  "For Postgres, sslmode=require encrypts the connection but does not check that the server is the right one. sslmode=verify-full is safest.";

export const UNENCRYPTED_WARNING =
  "Only tick this for a database on a private network you trust: the password and data then travel unencrypted.";

function toRequest(d: DatabaseDraft, channels: readonly NotificationChannel[], channelsKnown: boolean): DatabaseRequest {
  const conn = d.conn.trim();
  return {
    name: d.name.trim(),
    ...(conn !== "" ? { connection_string: conn } : {}),
    interval_seconds: Number(d.interval),
    timeout_seconds: Number(d.timeout),
    allow_unencrypted: d.allowUnencrypted,
    // Always sent when known: an update without it clears the selection.
    ...(channelsKnown ? { channel_ids: selectedChannels(d, channels) } : {}),
  };
}

/** Adds a database, or edits a saved one. The connection string is
 *  write-only: it is never prefilled, and leaving it empty on edit keeps
 *  the stored one. */
export function DatabaseFormModal({ database, onClose }: { database: Database | null; onClose: () => void }) {
  const editing = database !== null;
  const [draft, setDraft] = useState(() => toDraft(database));
  const [errors, setErrors] = useState<DraftErrors>({});
  const [test, setTest] = useState<DraftTest | null>(null);
  const [testing, setTesting] = useState(false);
  const [confirming, setConfirming] = useState(false);
  const save = useSaveDatabase();
  const channelsQuery = useNotificationChannels();
  const channels = channelsQuery.data?.channels ?? emptyArray<NotificationChannel>();
  const channelsKnown = channelsQuery.isSuccess || (editing && database.channel_ids !== undefined);
  const { push } = useToast();

  function change(patch: Partial<DatabaseDraft>) {
    setDraft((d) => ({ ...d, ...patch }));
    if ("conn" in patch || "allowUnencrypted" in patch) setTest(null);
    setConfirming(false);
    setErrors({});
  }

  async function runTest() {
    setTesting(true);
    setErrors({});
    setConfirming(false);
    if (draft.conn.trim() === "" && database) {
      try {
        setTest({ kind: "result", result: await testDatabase(database.id) });
      } catch (err) {
        setTest({ kind: "failed", message: plainError(err) });
      }
    } else {
      setTest(await testDraftConnection(draft.conn, draft.allowUnencrypted, importDatabases));
    }
    setTesting(false);
  }

  function submit(confirmed: boolean) {
    const problems = validateDraft(draft, editing);
    setErrors(problems);
    if (Object.keys(problems).length > 0) return;
    const failed = test !== null && !(test.kind === "result" && test.result.status === "up");
    if (failed && !confirmed) {
      setConfirming(true);
      return;
    }
    setConfirming(false);
    save.mutate(
      { databaseID: database?.id, body: toRequest(draft, channels, channelsKnown) },
      {
        onSuccess: (saved) => {
          push({ tone: "success", title: editing ? `${saved.name} updated` : `${saved.name} added` });
          onClose();
        },
        onError: (err) => {
          const field = errorField(err);
          setErrors(field ? { [field]: plainError(err) } : { form: plainError(err) });
        },
      },
    );
  }

  return (
    <Modal title={database ? `Edit ${database.name}` : "Add database"} onClose={onClose} width="md">
      <form
        noValidate
        autoComplete="off"
        onSubmit={(e) => {
          e.preventDefault();
          submit(false);
        }}
      >
        <DatabaseFields draft={draft} editing={editing} errors={errors} channels={channels}
          channelsUnavailable={channelsQuery.isError} onChange={change} />
        <div aria-live="polite" className="mt-4 flex flex-col gap-2 text-sm">
          {errors.form ? <p className="text-danger">{errors.form}</p> : null}
          <TestOutcome test={test} />
          {confirming ? (
            <p className="text-warning">
              The connection test failed. Save anyway? Atlas will keep checking and show it as down until it connects.
            </p>
          ) : null}
        </div>
        <ModalActions>
          <Button type="button" variant="secondary" icon={Send} disabled={testing}
            onClick={() => void runTest()}>
            {testing ? "Testing…" : "Test connection"}
          </Button>
          {confirming ? (
            <Button type="button" variant="danger" disabled={save.isPending} onClick={() => { submit(true); }}>
              {save.isPending ? "Saving…" : "Save anyway"}
            </Button>
          ) : (
            <Button type="submit" variant="primary" disabled={save.isPending}>{save.isPending ? "Saving…" : "Save"}</Button>
          )}
        </ModalActions>
      </form>
    </Modal>
  );
}

export function TestOutcome({ test }: { test: DraftTest | null }) {
  if (test === null) return null;
  if (test.kind === "invalid") return <p className="text-danger">{test.message}</p>;
  if (test.kind === "failed") return <p className="text-danger">The test could not run: {test.message}</p>;
  const up = test.result.status === "up";
  return <p className={up ? "text-success" : "text-danger"}>Test result: {testSummary(test.result)}</p>;
}

function describe(field: string, errors: DraftErrors) {
  const id = `database-${field}`;
  return {
    id,
    "aria-invalid": errors[field as keyof DraftErrors] !== undefined,
    "aria-describedby": `${id}-help ${id}-error`,
  };
}

function Advanced({ open, children }: { open: boolean; children: ReactNode }) {
  return (
    <details open={open} className="rounded-lg border border-border px-3 py-2">
      <summary className="cursor-pointer text-sm text-text">Advanced</summary>
      <div className="mt-3 flex flex-col gap-4">{children}</div>
    </details>
  );
}

export function DatabaseFields({
  draft: d,
  editing,
  errors,
  channels,
  channelsUnavailable,
  onChange,
}: {
  draft: DatabaseDraft;
  editing: boolean;
  errors: DraftErrors;
  channels: readonly NotificationChannel[];
  channelsUnavailable: boolean;
  onChange: (patch: Partial<DatabaseDraft>) => void;
}) {
  const type = detectType(d.conn);
  const plain = asksUnencrypted(d.conn);
  const advancedHasError = errors.interval !== undefined || errors.timeout !== undefined;
  return (
    <div className="flex flex-col gap-4">
      <Field id="database-name" label="Name" error={errors.name}>
        <input
          autoFocus
          required
          maxLength={DB_RULES.maxName}
          placeholder="Orders database"
          value={d.name}
          onChange={(e) => { onChange({ name: e.target.value }); }}
          {...describe("name", errors)}
          className={INPUT}
        />
      </Field>
      <Field
        id="database-conn"
        label={editing ? "Replace connection string (optional)" : "Connection string"}
        error={errors.conn}
        help={
          <>
            {type ? <span className="block text-text">Detected: {TYPE_LABEL[type]}</span> : null}
            {editing ? <span className="block">The saved one is never shown. Leave empty to keep it.</span> : null}
            <span className="block">It is stored encrypted and never shown again after saving.</span>
            <span className="block">{SSL_HELP}</span>
            {plain && !d.allowUnencrypted ? (
              <span className="block text-warning">
                This connection is not encrypted. The check will fail unless you allow unencrypted connections under Advanced.
              </span>
            ) : null}
          </>
        }
      >
        <input
          type="password"
          required={!editing}
          maxLength={DB_RULES.maxConnString}
          placeholder={editing ? "Saved — leave empty to keep" : "postgres://user:password@host:5432/dbname?sslmode=verify-full"}
          value={d.conn}
          onChange={(e) => { onChange({ conn: e.target.value }); }}
          {...NO_AUTOFILL}
          {...describe("conn", errors)}
          className={INPUT}
        />
      </Field>
      <Advanced open={advancedHasError}>
        <div className="grid gap-4 sm:grid-cols-2">
          <Field id="database-interval" label="Check every (seconds)" error={errors.interval}
            help={`Between ${DB_RULES.minInterval} and ${DB_RULES.maxInterval}.`}>
            <input type="number" inputMode="numeric" min={DB_RULES.minInterval} max={DB_RULES.maxInterval}
              value={d.interval} onChange={(e) => { onChange({ interval: e.target.value }); }}
              {...describe("interval", errors)} className={INPUT} />
          </Field>
          <Field id="database-timeout" label="Give up after (seconds)" error={errors.timeout}
            help={`Between 1 and ${DB_RULES.maxTimeout}, shorter than the interval.`}>
            <input type="number" inputMode="numeric" min={1} max={DB_RULES.maxTimeout}
              value={d.timeout} onChange={(e) => { onChange({ timeout: e.target.value }); }}
              {...describe("timeout", errors)} className={INPUT} />
          </Field>
        </div>
        <div className="flex flex-col gap-1">
          <label className="flex items-center gap-2 text-sm text-text">
            <input type="checkbox" checked={d.allowUnencrypted}
              onChange={(e) => { onChange({ allowUnencrypted: e.target.checked }); }} />
            Allow unencrypted connections
          </label>
          <p className="text-xs text-warning">{UNENCRYPTED_WARNING}</p>
        </div>
        <div className="flex flex-col gap-2">
          <span className="text-sm text-text">Send alerts to</span>
          <ChannelPicker channels={channels} unavailable={channelsUnavailable} subject="database"
            selected={selectedChannels(d, channels)} onChange={(channelIDs) => { onChange({ channelIDs }); }} />
        </div>
      </Advanced>
    </div>
  );
}

export function DeleteDatabaseConfirm({
  name, pending, error, onClose, onConfirm,
}: {
  name: string;
  pending: boolean;
  error: string | null;
  onClose: () => void;
  onConfirm: () => void;
}) {
  return (
    <Modal title="Delete database" onClose={onClose}>
      <p className="text-sm text-text-muted">
        Stop checking <span className="font-medium text-text">{name}</span> and delete it? Its stored connection details and
        check history are deleted with it. The database itself is not touched.
      </p>
      <p aria-live="polite" className="mt-3 text-sm text-danger">{error}</p>
      <ModalActions>
        <Button type="button" variant="secondary" autoFocus onClick={onClose}>Cancel</Button>
        <Button type="button" variant="danger" icon={Trash2} disabled={pending} onClick={onConfirm}>
          {pending ? "Deleting…" : "Delete"}
        </Button>
      </ModalActions>
    </Modal>
  );
}
