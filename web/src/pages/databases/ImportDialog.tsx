import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { ListChecks, Upload } from "lucide-react";
import { deleteDatabase, importDatabases } from "../../api/client";
import { databaseKeys, useNotificationChannels } from "../../api/queries";
import { emptyArray } from "../../api/empty";
import type { NotificationChannel } from "../../api/types";
import { Badge } from "../../components/Badge";
import { Button } from "../../components/Button";
import { Modal, ModalActions } from "../../components/Modal";
import { TABLE, TABLE_WRAP, TD, TD_MUTED, TH, THEAD_TR, TR } from "../../components/table";
import { useToast } from "../../components/Toast";
import { INPUT } from "../notifications/ChannelForm";
import { ChannelPicker } from "../websites/MonitorForm";
import { selectedChannels } from "../websites/monitorModel";
import { NO_AUTOFILL, SSL_HELP, UNENCRYPTED_WARNING } from "./DatabaseForm";
import {
  DB_RULES,
  TYPE_LABEL,
  checkImport,
  importReadiness,
  pastedLines,
  plainError,
  saveImport,
  testImport,
  testSummary,
  type ImportDeps,
  type ImportRow,
} from "./databaseModel";

const sleep = (ms: number) => new Promise<void>((resolve) => { window.setTimeout(resolve, ms); });

/** Adds many databases from pasted lines. Lines are checked and tested
 *  before anything is saved, and saved all together or not at all. */
export function ImportDialog({ onClose }: { onClose: () => void }) {
  const [text, setText] = useState("");
  const [allowUnencrypted, setAllowUnencrypted] = useState(false);
  const [channelIDs, setChannelIDs] = useState<string[] | null>(null);
  const [saveFailed, setSaveFailed] = useState(false);
  const [rows, setRows] = useState<ImportRow[]>([]);
  const [busy, setBusy] = useState(false);
  const [progress, setProgress] = useState<string | null>(null);
  const [message, setMessage] = useState<{ tone: "danger" | "warning"; text: string } | null>(null);
  const channelsQuery = useNotificationChannels();
  const channels = channelsQuery.data?.channels ?? emptyArray<NotificationChannel>();
  const queryClient = useQueryClient();
  const { push } = useToast();

  const lines = pastedLines(text);
  const options = {
    allowUnencrypted,
    channelIDs: channelsQuery.isSuccess ? selectedChannels({ channelIDs }, channels) : undefined,
  };
  const deps: ImportDeps = { send: importDatabases, sleep, onProgress: setProgress };
  const ready = importReadiness(rows);
  const canSave = rows.length > 0 && ready.invalid === 0 && ready.untested === 0 && (ready.failed === 0 || saveFailed);

  // A preview about other lines or other options would mislead.
  function reset() {
    setRows([]);
    setMessage(null);
  }

  async function checkAndTest() {
    setMessage(null);
    if (lines.length === 0) {
      setMessage({ tone: "danger", text: "Paste at least one line." });
      return;
    }
    if (lines.length > DB_RULES.maxImportLines) {
      setMessage({ tone: "danger", text: `Paste at most ${DB_RULES.maxImportLines} lines. There are ${lines.length}.` });
      return;
    }
    setBusy(true);
    try {
      setProgress("Checking lines…");
      let next = await checkImport(lines, options, deps);
      setRows(next);
      if (importReadiness(next).invalid === 0) {
        next = await testImport(next, lines, options, deps);
        setRows(next);
      }
    } catch (err) {
      setMessage({ tone: "danger", text: plainError(err) });
    } finally {
      setBusy(false);
      setProgress(null);
    }
  }

  async function save() {
    setBusy(true);
    setMessage(null);
    const outcome = await saveImport(lines, rows, { ...options, saveFailed }, { ...deps, remove: deleteDatabase });
    setBusy(false);
    setProgress(null);
    setRows(outcome.rows);
    void queryClient.invalidateQueries({ queryKey: databaseKeys.all });
    if (outcome.kind === "saved") {
      push({ tone: "success", title: `${outcome.rows.length} ${outcome.rows.length === 1 ? "database" : "databases"} added` });
      setText("");
      onClose();
      return;
    }
    setMessage({ tone: outcome.kind === "partial" ? "warning" : "danger", text: outcome.message });
  }

  return (
    <Modal title="Import databases" onClose={onClose} width="lg">
      <div className="flex flex-col gap-4">
        <div className="flex flex-col gap-1.5">
          <label htmlFor="database-import" className="text-sm text-text">Lines to import</label>
          <textarea
            id="database-import"
            rows={6}
            value={text}
            disabled={busy}
            placeholder={"Orders,postgres,postgres://user:password@db.example.com:5432/orders?sslmode=verify-full\nCache,redis,rediss://:password@cache.example.com:6380"}
            onChange={(e) => { setText(e.target.value); reset(); }}
            aria-describedby="database-import-help"
            {...NO_AUTOFILL}
            className={`${INPUT} font-mono text-xs`}
          />
          <p id="database-import-help" className="text-xs text-text-muted">
            One database per line: name, type (postgres or redis), connection string, separated by commas. Up to{" "}
            {DB_RULES.maxImportLines} lines. Connection strings are never shown back. {SSL_HELP}
          </p>
        </div>

        <fieldset className="flex flex-col gap-3 rounded-lg border border-border px-3 py-3">
          <legend className="px-1 text-xs font-semibold uppercase tracking-wider text-text-muted">For every line</legend>
          <div className="flex flex-col gap-1">
            <label className="flex items-center gap-2 text-sm text-text">
              <input type="checkbox" checked={allowUnencrypted} disabled={busy}
                onChange={(e) => { setAllowUnencrypted(e.target.checked); reset(); }} />
              Allow unencrypted connections
            </label>
            <p className="text-xs text-text-muted">
              Applies to all the lines in this import. Off: a database that does not encrypt its connection fails its test.{" "}
              <span className="text-warning">{UNENCRYPTED_WARNING}</span>
            </p>
          </div>
          <div className="flex flex-col gap-2">
            <span className="text-sm text-text">Send alerts to</span>
            <p className="text-xs text-text-muted">
              When any of these databases goes down, Atlas tells the channels ticked here. You can change it for one database later.
            </p>
            <ChannelPicker channels={channels} unavailable={channelsQuery.isError} subject="database"
              selected={selectedChannels({ channelIDs }, channels)}
              onChange={(ids) => { setChannelIDs(ids); reset(); }} />
          </div>
        </fieldset>

        {rows.length > 0 ? <ImportPreview rows={rows} /> : null}

        {ready.failed > 0 ? (
          <div className="flex flex-col gap-1">
            <label className="flex items-center gap-2 text-sm text-text">
              <input type="checkbox" checked={saveFailed} disabled={busy}
                onChange={(e) => { setSaveFailed(e.target.checked); }} />
              Also save lines that failed the test
            </label>
            <p className="text-xs text-text-muted">
              {ready.failed} {ready.failed === 1 ? "line" : "lines"} could not connect. Ticked, they are saved too and shown as down
              until they connect. Not ticked, nothing is saved until every line passes.
            </p>
          </div>
        ) : null}

        <div aria-live="polite" className="text-sm">
          {progress ? <p className="text-text-muted">{progress}</p> : null}
          {message ? <p className={message.tone === "danger" ? "text-danger" : "text-warning"}>{message.text}</p> : null}
          {!progress && !message && rows.length > 0 && ready.invalid > 0 ? (
            <p className="text-danger">Fix or remove the lines marked as not valid, then check again.</p>
          ) : null}
        </div>
      </div>
      <ModalActions>
        <Button type="button" variant="secondary" icon={ListChecks} disabled={busy} onClick={() => void checkAndTest()}>
          {busy && rows.length === 0 ? "Checking…" : "Check and test"}
        </Button>
        <Button type="button" variant="primary" icon={Upload} disabled={busy || !canSave} onClick={() => void save()}>
          {rows.length > 0 ? `Save all ${rows.length}` : "Save all"}
        </Button>
      </ModalActions>
    </Modal>
  );
}

/** The masked preview: name, type and host:port from the API only. A line's
 *  own text, and so its credentials, is never rendered. */
export function ImportPreview({ rows }: { rows: readonly ImportRow[] }) {
  return (
    <div className={`${TABLE_WRAP} scroll-thin max-h-80 overflow-y-auto`}>
      <table className={TABLE}>
        <thead>
          <tr className={THEAD_TR}>
            <th className={TH}>Line</th>
            <th className={TH}>Name</th>
            <th className={TH}>Type</th>
            <th className={TH}>Host</th>
            <th className={TH}>Result</th>
          </tr>
        </thead>
        <tbody>
          {rows.map((r) => (
            <tr key={r.number} className={TR}>
              <td className={TD_MUTED}>{r.number}</td>
              {r.valid ? (
                <>
                  <td className={TD}>{r.name}</td>
                  <td className={TD_MUTED}>{r.type ? TYPE_LABEL[r.type] : ""}</td>
                  <td className={TD_MUTED}>{r.address}</td>
                  <td className={TD}><RowResult row={r} /></td>
                </>
              ) : (
                <td className={TD} colSpan={4}>
                  <Badge tone="danger">Not valid</Badge> <span className="text-danger">{r.error}</span>
                </td>
              )}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function RowResult({ row: r }: { row: ImportRow }) {
  if (r.id) return <Badge tone="success">Saved</Badge>;
  if (!r.test) return <span className="text-text-muted">Not tested yet</span>;
  if (r.test.status === "up") return <Badge tone="success">{testSummary(r.test)}</Badge>;
  return (
    <span className="flex flex-col gap-1">
      <span><Badge tone="danger">Failed</Badge></span>
      <span className="text-xs text-danger">{testSummary(r.test)}</span>
    </span>
  );
}
