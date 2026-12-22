import { Download, TriangleAlert, X } from "lucide-react";
import type { SecretShare } from "../../api/types";
import { Badge, type Tone } from "../../components/Badge";
import { Button } from "../../components/Button";
import { TABLE, TABLE_WRAP, TD, TD_MUTED, TD_NUM, TH, THEAD_TR, TR } from "../../components/table";
import { formatBytes, formatDateTime } from "../../format";
import { SENT_STATUS_LABEL, describeKind, expiresIn, type SentRow, type SentStatus } from "./secretShareModel";

/** The warning chip for a file that can run a program when opened. */
export function RiskyChip() {
  return <Badge tone="warning">Can run programs</Badge>;
}

/** Secrets sent to the caller, waiting to be opened. */
export function InboxTable({
  secrets,
  onReveal,
  now = Date.now(),
}: {
  secrets: readonly SecretShare[];
  onReveal: (s: SecretShare) => void;
  now?: number;
}) {
  return (
    <div className={TABLE_WRAP}>
      <table className={TABLE}>
        <thead>
          <tr className={THEAD_TR}>
            <th className={TH}>From</th>
            <th className={TH}>Name</th>
            <th className={TH}>What</th>
            <th className={`${TH} text-right`}>Size</th>
            <th className={TH}>Expires</th>
            <th className={TH}><span className="sr-only">Actions</span></th>
          </tr>
        </thead>
        <tbody>
          {secrets.map((s) => (
            <tr key={s.id} className={TR}>
              <td className={TD}>{s.sender_username}</td>
              <td className={`${TD} max-w-xs`}>
                <span className="flex flex-wrap items-center gap-2">
                  <span className="break-all font-medium">{s.name}</span>
                  {s.risky_type ? <RiskyChip /> : null}
                </span>
              </td>
              <td className={TD_MUTED}>{describeKind(s.kind, s.entry_count)}</td>
              <td className={TD_NUM}>{formatBytes(s.content_bytes)}</td>
              <td className={TD_MUTED}><span title={formatDateTime(s.expires_at)}>{expiresIn(s.expires_at, now)}</span></td>
              <td className={`${TD} text-right`}>
                <Button size="sm" variant="primary" icon={Download} onClick={() => { onReveal(s); }}>
                  Reveal and download
                </Button>
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

const STATUS_TONE: Record<SentStatus, Tone> = {
  waiting: "info",
  opened: "success",
  revoked: "neutral",
  expired: "neutral",
};

function statusTime(r: SentRow, now: number): string {
  switch (r.status) {
    case "waiting":
      return `Expires ${expiresIn(r.endsAt, now)}`;
    case "opened":
      return `Opened ${formatDateTime(r.endsAt)}`;
    case "revoked":
      return `Revoked ${formatDateTime(r.endsAt)}`;
    case "expired":
      return `Expired ${formatDateTime(r.endsAt)}`;
  }
}

/** Secrets the caller sent: waiting ones with their names, ended ones
 *  with their status and times only. */
export function SentTable({
  rows,
  onCancel,
  now = Date.now(),
}: {
  rows: readonly SentRow[];
  onCancel: (r: SentRow) => void;
  now?: number;
}) {
  return (
    <div className={TABLE_WRAP}>
      <table className={TABLE}>
        <thead>
          <tr className={THEAD_TR}>
            <th className={TH}>To</th>
            <th className={TH}>Name</th>
            <th className={`${TH} text-right`}>Size</th>
            <th className={TH}>Status</th>
            <th className={TH}>Sent</th>
            <th className={TH}><span className="sr-only">Actions</span></th>
          </tr>
        </thead>
        <tbody>
          {rows.map((r) => (
            <tr key={`${r.id}-${r.status}`} data-status={r.status} className={TR}>
              <td className={r.recipientUsername ? TD : TD_MUTED}>{r.recipientUsername ?? "Someone"}</td>
              <td className={`${TD} max-w-xs`}>
                {r.name !== null ? (
                  <span className="flex flex-col">
                    <span className="break-all font-medium">{r.name}</span>
                    <span className="text-xs text-text-muted">{describeKind(r.kind, r.entryCount)}</span>
                  </span>
                ) : (
                  <span className="text-text-muted" title="Atlas does not keep the name after a secret ends">—</span>
                )}
              </td>
              <td className={TD_NUM}>{r.name !== null ? formatBytes(r.contentBytes) : <span className="text-text-muted">—</span>}</td>
              <td className={TD}>
                <span className="flex flex-col items-start gap-1">
                  <Badge tone={STATUS_TONE[r.status]}>{SENT_STATUS_LABEL[r.status]}</Badge>
                  <span className="text-xs text-text-muted">{statusTime(r, now)}</span>
                </span>
              </td>
              <td className={TD_MUTED}>{formatDateTime(r.sentAt)}</td>
              <td className={`${TD} text-right`}>
                {r.status === "waiting" ? (
                  <Button size="sm" variant="secondary" icon={X} onClick={() => { onCancel(r); }}>Cancel</Button>
                ) : null}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

/** A calm line for a risky file. */
export function RiskyWarning() {
  return (
    <p className="flex items-start gap-2 rounded-lg border border-warning/40 bg-warning/10 px-3 py-2 text-sm text-warning">
      <TriangleAlert size={15} aria-hidden="true" className="mt-0.5 shrink-0" />
      This can run a program when opened. Only open it if you expected it from this person.
    </p>
  );
}
