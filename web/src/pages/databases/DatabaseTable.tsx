import { Pencil, Send, Trash2 } from "lucide-react";
import type { Database, DatabaseStatus, DatabaseSummary } from "../../api/types";
import { Badge } from "../../components/Badge";
import { Button } from "../../components/Button";
import { Drawer, DrawerField } from "../../components/Drawer";
import { RowMenu } from "../../components/RowMenu";
import { TABLE, TABLE_WRAP, TD, TD_MUTED, TD_NUM, TH, THEAD_TR, TR } from "../../components/table";
import { formatAgo, formatDateTime, formatDuration } from "../../format";
import { DatabaseHeartbeatBar, DatabaseHistory } from "./DatabaseHistory";
import { TYPE_LABEL, displayStatus, type DatabaseFilters } from "./databaseModel";

export interface RowActions {
  onTest: (d: Database) => void;
  onEdit: (d: Database) => void;
  onDelete: (d: Database) => void;
  /** The database a test is running for, if any. */
  testingID: string | null;
}

const CHIPS: { status: DatabaseStatus; label: string; active: string; dot: string }[] = [
  { status: "up", label: "Up", active: "border-success bg-success/15", dot: "bg-success" },
  { status: "down", label: "Down", active: "border-danger bg-danger/15", dot: "bg-danger" },
  { status: "unknown", label: "Unknown", active: "border-text-muted bg-surface-hover", dot: "bg-text-muted" },
];

/** Up, Down and Unknown counts; each one filters the table to itself. */
export function StatusChips({
  summary,
  filters,
  onToggle,
}: {
  summary: DatabaseSummary;
  filters: DatabaseFilters;
  onToggle: (status: DatabaseStatus) => void;
}) {
  return (
    <div role="group" aria-label="Filter by status" className="flex flex-wrap gap-2">
      {CHIPS.map((c) => {
        const on = filters.status === c.status;
        const count = summary[c.status];
        return (
          <button
            key={c.status}
            type="button"
            aria-pressed={on}
            onClick={() => { onToggle(c.status); }}
            className={`inline-flex items-center gap-2 rounded-full border px-3.5 py-1.5 text-sm font-medium transition-colors focus-visible:ring-2 focus-visible:ring-primary focus-visible:outline-none ${
              on ? `${c.active} text-text` : "border-border bg-surface text-text-muted hover:bg-surface-hover"
            } ${c.status === "down" && count > 0 ? "text-danger" : ""}`}
          >
            <span aria-hidden="true" className={`h-2 w-2 rounded-full ${c.dot}`} />
            {c.label}
            <span className="tabular-nums">{count}</span>
          </button>
        );
      })}
    </div>
  );
}

function since(iso: string | null, now: number): string {
  if (!iso) return "—";
  return formatAgo(Math.max(0, (now - new Date(iso).getTime()) / 1000));
}

function rowItems(d: Database, a: RowActions) {
  return [
    { label: a.testingID === d.id ? "Testing…" : "Test now", icon: Send, onClick: () => { a.onTest(d); }, disabled: a.testingID !== null },
    { label: "Edit", icon: Pencil, onClick: () => { a.onEdit(d); } },
    { label: "Delete", icon: Trash2, tone: "danger" as const, onClick: () => { a.onDelete(d); } },
  ];
}

export function DatabaseTable({
  databases,
  actions,
  onOpen,
  now = Date.now(),
}: {
  databases: readonly Database[];
  /** Absent for a reader who cannot change databases. */
  actions?: RowActions | undefined;
  onOpen: (id: string) => void;
  now?: number;
}) {
  return (
    <div className={TABLE_WRAP}>
      <table className={TABLE}>
        <thead>
          <tr className={THEAD_TR}>
            <th className={TH}>Name</th>
            <th className={TH}>Type</th>
            <th className={TH}>Host</th>
            <th className={TH}>Status</th>
            <th className={TH}>Recent checks</th>
            <th className={`${TH} text-right`}>Latency</th>
            <th className={TH}>Last check</th>
            <th className={TH}>Down since</th>
            <th className={TH}>Last error</th>
            {actions ? <th className={TH}><span className="sr-only">Actions</span></th> : null}
          </tr>
        </thead>
        <tbody>
          {databases.map((d) => {
            const status = displayStatus(d);
            const down = d.status === "down";
            return (
              <tr
                key={d.id}
                data-status={d.pending ? "pending" : d.status}
                onClick={() => { onOpen(d.id); }}
                className={`${TR} cursor-pointer ${down ? "border-l-4 border-l-danger bg-danger/8" : ""}`}
              >
                <td className={TD}>
                  <button
                    type="button"
                    onClick={(e) => { e.stopPropagation(); onOpen(d.id); }}
                    className={`text-left hover:underline focus-visible:ring-2 focus-visible:ring-primary focus-visible:outline-none ${down ? "font-semibold text-danger" : "font-medium"}`}
                  >
                    {d.name}
                  </button>
                </td>
                <td className={TD_MUTED}>{TYPE_LABEL[d.type]}</td>
                <td className={`${TD_MUTED} font-mono text-xs`}>{d.address}</td>
                <td className={TD}><Badge tone={status.tone} pulse={down}>{status.label}</Badge></td>
                <td className={`${TD} w-36 min-w-28`}><DatabaseHeartbeatBar beats={d.heartbeats ?? []} /></td>
                <td className={TD_NUM}>{d.latency_ms === null ? "—" : `${d.latency_ms} ms`}</td>
                <td className={TD_MUTED}>{since(d.last_check_at, now)}</td>
                <td className={down ? `${TD} text-danger` : TD_MUTED}>
                  {d.down_since ? (
                    <span title={formatDateTime(d.down_since)}>
                      {formatDuration(Math.max(0, (now - new Date(d.down_since).getTime()) / 1000))}
                    </span>
                  ) : "—"}
                </td>
                <td className={`${TD_MUTED} max-w-xs text-xs`}>{d.last_error?.message ?? ""}</td>
                {actions ? (
                  <td className={TD} onClick={(e) => { e.stopPropagation(); }}>
                    <RowMenu items={rowItems(d, actions)} />
                  </td>
                ) : null}
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}

/** One database in full, beside the table. */
export function DatabaseDetail({
  database: d,
  actions,
  onClose,
  now = Date.now(),
}: {
  database: Database;
  actions?: RowActions | undefined;
  onClose: () => void;
  now?: number;
}) {
  const status = displayStatus(d);
  return (
    <Drawer title={d.name} subtitle={`${TYPE_LABEL[d.type]} · ${d.address}`} onClose={onClose}>
      <dl>
        <DrawerField label="Status" value={<Badge tone={status.tone}>{status.label}</Badge>} />
        {d.last_error ? <DrawerField label="Last error" value={d.last_error.message} /> : null}
        <DrawerField label="Latency" value={d.latency_ms === null ? "—" : `${d.latency_ms} ms`} />
        <DrawerField label="Last check" value={d.last_check_at ? `${since(d.last_check_at, now)} (${formatDateTime(d.last_check_at)})` : "Not checked yet"} />
        {d.down_since ? <DrawerField label="Down since" value={formatDateTime(d.down_since)} /> : null}
        <DrawerField label="Type" value={TYPE_LABEL[d.type]} />
        <DrawerField label="Host" value={d.address} />
        <DrawerField label="Checked every" value={formatDuration(d.interval_seconds)} />
        <DrawerField label="Gives up after" value={formatDuration(d.timeout_seconds)} />
        <DrawerField label="Unencrypted connections" value={d.allow_unencrypted ? "Allowed" : "Not allowed"} />
        <DrawerField label="Alerts" value={d.notifications_configured ? "Sent to chosen channels" : <span className="text-warning">No one is told when it goes down</span>} />
        {d.alerts_muted_until ? <DrawerField label="Alerts muted until" value={formatDateTime(d.alerts_muted_until)} /> : null}
        <DrawerField label="Added" value={formatDateTime(d.created_at)} />
      </dl>
      {actions ? (
        <div className="mt-5 flex flex-wrap gap-2">
          <Button size="sm" icon={Send} disabled={actions.testingID !== null} onClick={() => { actions.onTest(d); }}>
            {actions.testingID === d.id ? "Testing…" : "Test now"}
          </Button>
          <Button size="sm" icon={Pencil} onClick={() => { actions.onEdit(d); }}>Edit</Button>
          <Button size="sm" variant="danger" icon={Trash2} onClick={() => { actions.onDelete(d); }}>Delete</Button>
        </div>
      ) : null}
      <DatabaseHistory databaseID={d.id} />
    </Drawer>
  );
}
