import { useState } from "react";
import { ChevronDown, Server } from "lucide-react";
import { useNodes, usePrimaryNodeID } from "../api/queries";
import { setSelectedNodeID } from "../lib/selectedNode";
import { nodeDisplayName, nodeMatchesQuery, nodeSecondaryID } from "../lib/nodeIdentity";
import type { NodeStatus } from "../api/types";
import { isArchived } from "../lib/nodeArchive";

const STATUS_DOT: Record<NodeStatus, string> = {
  up: "bg-success",
  stale: "bg-warning",
  down: "bg-danger",
};

/**
 * Picks which node every page reads. The only UI surface for the Agent
 * milestone: proving a remote node's data is reachable and distinguishable
 * from the control plane's own host.
 */
export function NodeSwitcher() {
  const [open, setOpen] = useState(false);
  const [query, setQuery] = useState("");
  const nodes = useNodes();
  const activeID = usePrimaryNodeID();

  const active = nodes.data?.nodes.find((n) => n.node_id === activeID);
  // Archived nodes are not offered, except the one already selected, so the
  // switcher never claims a selection it does not list.
  const list = (nodes.data?.nodes ?? []).filter((n) => !isArchived(n) || n.node_id === activeID);

  if (list.length <= 1) return null;

  const all = nodes.data?.nodes ?? [];
  const shown = list.filter((n) => nodeMatchesQuery(n, query));
  const close = () => {
    setOpen(false);
    setQuery("");
  };

  return (
    <div className="relative">
      <button
        type="button"
        onClick={() => { if (open) close(); else setOpen(true); }}
        className="flex items-center gap-2 rounded-full border border-border bg-surface px-3 py-1.5 text-xs font-medium text-text hover:bg-surface-hover"
      >
        <Server size={13} className="text-text-muted" />
        <span className={`h-1.5 w-1.5 rounded-full ${active ? STATUS_DOT[active.status] : "bg-text-muted"}`} />
        <span className="max-w-[10rem] truncate" title={active?.node_id}>
          {active ? nodeDisplayName(active, all) : "Select node"}
        </span>
        <ChevronDown size={13} className="text-text-muted" />
      </button>

      {open ? (
        <>
          <button
            type="button"
            aria-label="Close node switcher"
            className="fixed inset-0 z-40 cursor-default"
            onClick={close}
          />
          <div className="absolute right-0 z-50 mt-2 w-72 rounded-xl border border-border bg-surface-raised p-1.5 shadow-xl">
            <input
              autoFocus
              type="search"
              aria-label="Search nodes by name or ID"
              placeholder="Search name or ID…"
              value={query}
              onChange={(e) => { setQuery(e.target.value); }}
              onKeyDown={(e) => { if (e.key === "Escape") close(); }}
              className="mb-1 w-full rounded-lg border border-border bg-bg px-2.5 py-1.5 text-xs text-text outline-none focus-visible:ring-2 focus-visible:ring-primary"
            />
            {shown.length === 0 ? <p className="px-3 py-2 text-xs text-text-muted">No matching node</p> : null}
            {shown.map((n) => (
              <button
                key={n.node_id}
                type="button"
                onClick={() => {
                  setSelectedNodeID(n.node_id);
                  close();
                }}
                className={`flex w-full items-center justify-between gap-2 rounded-lg px-3 py-2 text-left text-xs hover:bg-surface-hover ${
                  n.node_id === activeID ? "bg-surface-hover" : ""
                }`}
              >
                <span className="flex min-w-0 items-center gap-2">
                  <span className={`h-1.5 w-1.5 shrink-0 rounded-full ${STATUS_DOT[n.status]}`} />
                  <span className="min-w-0">
                    <span className="block truncate font-medium text-text">{nodeDisplayName(n, all)}</span>
                    <span className="block truncate text-text-muted">
                      {isArchived(n) ? "archived · " : ""}
                      {n.environment ?? "untagged"}
                      {nodeSecondaryID(n) ? (
                        <span className="font-mono text-text-subtle" title={n.node_id}>{` · ${nodeSecondaryID(n) ?? ""}`}</span>
                      ) : null}
                    </span>
                  </span>
                </span>
              </button>
            ))}
          </div>
        </>
      ) : null}
    </div>
  );
}
