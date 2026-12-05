import { useNodeMemory } from "../../api/queries";
import type { NodeMemoryResponse } from "../../api/types";
import { formatBytes, formatValue } from "../../format";
import { messageFor } from "../../lib/apiMessage";

/** The Resources tab's memory consumers for one node. */
export function MemoryConsumers({ nodeID }: { nodeID: string }) {
  const query = useNodeMemory(nodeID);
  return (
    <MemoryConsumersView
      data={query.data}
      loading={query.isPending}
      error={query.error ? messageFor(query.error) : null}
    />
  );
}

/**
 * Top containers and top host processes, as two lists.
 *
 * They are different measurements of overlapping memory, so they are never
 * subtracted from each other or from the host figure, and no "everything
 * else" remainder is drawn.
 */
export function MemoryConsumersView({
  data,
  loading,
  error,
}: {
  data: NodeMemoryResponse | undefined;
  loading: boolean;
  error: string | null;
}) {
  if (error) {
    return (
      <Shell>
        <p aria-live="polite" className="text-xs text-danger">{error}</p>
      </Shell>
    );
  }
  if (loading || !data) {
    return (
      <Shell>
        <p className="text-xs text-text-muted">Loading…</p>
      </Shell>
    );
  }
  if (data.state === "archived") {
    return (
      <Shell>
        <p className="text-xs text-text-muted">This node is archived. Memory consumers are not shown.</p>
      </Shell>
    );
  }
  if (data.state === "no_data") {
    return (
      <Shell>
        <p className="text-xs text-text-muted">No current memory data for this node.</p>
      </Shell>
    );
  }

  const host = data.host;
  const reclaimable = [
    host?.cached_bytes != null ? `cache ${formatBytes(host.cached_bytes)}` : null,
    host?.buffers_bytes != null ? `buffers ${formatBytes(host.buffers_bytes)}` : null,
  ].filter((s): s is string => s !== null);

  return (
    <Shell>
      {host ? (
        <p className="mb-3 text-xs text-text-muted">
          Host memory used{" "}
          <span className="font-semibold tabular-nums text-text">{formatValue(host.used_percent, "percent")}</span>
          {reclaimable.length > 0 ? ` · ${reclaimable.join(", ")} (reclaimable, not counted)` : null}
        </p>
      ) : null}

      <ConsumerList
        title="Top containers"
        definition="Container memory usage, excluding inactive page cache."
        empty="No container data for this node."
        rows={data.containers.map((c) => ({
          key: c.name,
          name: c.name,
          detail: c.compose_project ? `${c.compose_project}${c.compose_service ? ` / ${c.compose_service}` : ""}` : undefined,
          value:
            c.limit_bytes != null
              ? `${formatBytes(c.usage_bytes)} of ${formatBytes(c.limit_bytes)}${c.percent != null ? ` · ${formatValue(c.percent, "percent")}` : ""}`
              : formatBytes(c.usage_bytes),
        }))}
      />
      <ConsumerList
        title="Top host processes"
        definition="Resident memory (RSS), summed across processes with the same name."
        empty="No process data for this node."
        rows={data.processes.map((p) => ({ key: p.name, name: p.name, value: formatBytes(p.rss_bytes) }))}
      />

      <p className="mt-3 text-[11px] leading-relaxed text-text-subtle">
        Container usage includes active page cache, and process RSS counts shared pages in every
        process. A container&apos;s processes also appear among host processes, so the lists overlap
        and do not add up to host memory used.
      </p>
    </Shell>
  );
}

function Shell({ children }: { children: React.ReactNode }) {
  return (
    <section aria-label="Memory consumers">
      <h3 className="eyebrow mb-2">Memory consumers</h3>
      {children}
    </section>
  );
}

function ConsumerList({
  title,
  definition,
  empty,
  rows,
}: {
  title: string;
  definition: string;
  empty: string;
  rows: { key: string; name: string; detail?: string | undefined; value: string }[];
}) {
  return (
    <div className="mb-3">
      <h4 className="text-xs font-medium text-text">{title}</h4>
      <p className="mb-1.5 text-[11px] text-text-subtle">{definition}</p>
      {rows.length === 0 ? (
        <p className="text-xs text-text-muted">{empty}</p>
      ) : (
        <ol aria-label={title} className="flex flex-col gap-1">
          {rows.map((r) => (
            <li key={r.key} className="flex items-baseline gap-2 text-xs">
              <span className="truncate font-mono text-text" title={r.name}>{r.name}</span>
              {r.detail ? <span className="truncate text-text-subtle">{r.detail}</span> : null}
              <span className="ml-auto shrink-0 tabular-nums text-text-muted">{r.value}</span>
            </li>
          ))}
        </ol>
      )}
    </div>
  );
}
