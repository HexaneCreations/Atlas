import { useDatabaseEvents, useDatabaseHeartbeats, useDatabaseHistory, DATABASE_DETAIL_BEATS } from "../../api/queries";
import { emptyArray } from "../../api/empty";
import type { DatabaseEvent, DatabaseHeartbeat } from "../../api/types";
import { Badge } from "../../components/Badge";
import { QueryState } from "../../components/QueryState";
import { formatDateTime, formatDuration } from "../../format";
import { formatUptime, uptimeTone } from "../websites/monitorModel";
import { beatTone, beatsSummary, describeBeat, type BeatTone } from "./databaseModel";

const BEAT_COLOR: Record<BeatTone, string> = {
  up: "bg-success",
  down: "bg-danger",
  pending: "bg-warning",
  unknown: "bg-text-muted/40",
};

/**
 * The latest checks as small blocks, oldest first, padded on the left so a
 * new database's few checks sit at the right. Each block's title says the
 * time, latency and plain-language error.
 */
export function DatabaseHeartbeatBar({
  beats,
  slots = 30,
  className = "h-5",
}: {
  beats: readonly DatabaseHeartbeat[];
  slots?: number;
  className?: string;
}) {
  const shown = beats.slice(-slots);
  return (
    <div role="img" aria-label={beatsSummary(shown)} className={`flex items-stretch gap-[2px] ${className}`}>
      {Array.from({ length: slots - shown.length }, (_, i) => (
        <span key={`pad-${i}`} aria-hidden="true" className="w-1 flex-1 rounded-sm bg-surface-hover" />
      ))}
      {shown.map((b) => (
        <span
          key={b.time}
          data-beat={beatTone(b)}
          title={describeBeat(b, formatDateTime)}
          className={`w-1 flex-1 rounded-sm ${BEAT_COLOR[beatTone(b)]}`}
        />
      ))}
    </div>
  );
}

function Section({ title, children }: { title: string; children: React.ReactNode }) {
  return (
    <section className="mt-5">
      <h3 className="mb-2 text-xs font-semibold tracking-wide text-text-muted uppercase">{title}</h3>
      {children}
    </section>
  );
}

/** Uptime, the last checks and the down/recovered events of one database. */
export function DatabaseHistory({ databaseID }: { databaseID: string }) {
  const beats = useDatabaseHeartbeats(databaseID);
  const history = useDatabaseHistory(databaseID);
  const events = useDatabaseEvents(databaseID);
  const h = history.data;
  const list = events.data?.events ?? emptyArray<DatabaseEvent>();
  return (
    <>
      <Section title="Uptime">
        {h ? (
          <dl className="grid grid-cols-3 gap-3">
            {[
              { label: "24 hours", value: h.uptime_24h },
              { label: "7 days", value: h.uptime_7d },
              { label: "30 days", value: h.uptime_30d },
            ].map((r) => (
              <div key={r.label}>
                <dt className="text-xs text-text-muted">{r.label}</dt>
                <dd className="mt-1"><Badge tone={uptimeTone(r.value)}>{formatUptime(r.value)}</Badge></dd>
              </div>
            ))}
          </dl>
        ) : (
          <QueryState isPending={history.isPending} error={history.error} onRetry={() => void history.refetch()} rows={1} />
        )}
      </Section>
      <Section title={`Last ${DATABASE_DETAIL_BEATS} checks`}>
        {beats.data ? (
          <DatabaseHeartbeatBar beats={beats.data.heartbeats} slots={DATABASE_DETAIL_BEATS} className="h-8" />
        ) : (
          <QueryState isPending={beats.isPending} error={beats.error} onRetry={() => void beats.refetch()} rows={1} />
        )}
      </Section>
      <Section title="Recent events">
        <QueryState
          isPending={events.isPending}
          error={events.error}
          isEmpty={list.length === 0}
          onRetry={() => void events.refetch()}
          empty={{ title: "It has not gone down yet" }}
          rows={2}
        />
        {list.length > 0 ? (
          <ul className="divide-y divide-border">
            {list.map((e) => (
              <li key={e.id} className="flex flex-wrap items-center gap-x-3 gap-y-1 py-2.5 text-sm">
                <Badge tone={e.kind === "down" ? "danger" : "success"}>{e.kind === "down" ? "Went down" : "Recovered"}</Badge>
                <span className="text-text-muted">{formatDateTime(e.time)}</span>
                {e.error ? <span className="text-text">{e.error.message}</span> : null}
                {e.kind === "up" && e.duration_seconds !== null ? (
                  <span className="text-text-muted">after {formatDuration(e.duration_seconds)} down</span>
                ) : null}
              </li>
            ))}
          </ul>
        ) : null}
      </Section>
    </>
  );
}
