import { useState } from "react";
import { Archive, ArchiveRestore } from "lucide-react";
import { useArchiveNodes, useNodes } from "../../api/queries";
import type { Node } from "../../api/types";
import { Badge } from "../../components/Badge";
import { Button } from "../../components/Button";
import { Modal, ModalActions } from "../../components/Modal";
import { useToast } from "../../components/Toast";
import { formatDateTime } from "../../format";
import { messageFor } from "../../lib/apiMessage";
import { isArchived, useCanArchiveNodes } from "../../lib/nodeArchive";
import { nodeDisplayName } from "../../lib/nodeIdentity";

/**
 * Confirms archiving or unarchiving one or more nodes. `archive` false
 * unarchives. Archiving is stated in full because it hides the node from
 * every fleet view: what it stops, what it keeps, and how it comes back.
 */
export function ArchiveNodesModal({
  nodes,
  archive,
  onClose,
}: {
  nodes: Node[];
  archive: boolean;
  onClose: () => void;
}) {
  const mutation = useArchiveNodes();
  const peers = useNodes().data?.nodes ?? nodes;
  const { push } = useToast();
  const [error, setError] = useState<string | null>(null);
  const one = nodes.length === 1 ? nodes[0] : undefined;
  const subject = one ? nodeDisplayName(one, peers) : `${String(nodes.length)} nodes`;
  const verb = archive ? "Archive" : "Unarchive";

  const confirm = () => {
    setError(null);
    mutation.mutate(
      { nodeIDs: nodes.map((n) => n.node_id), archived: archive },
      {
        onSuccess: () => {
          push({ tone: "success", title: `${archive ? "Archived" : "Unarchived"} ${subject}` });
          onClose();
        },
        onError: (err) => { setError(messageFor(err)); },
      },
    );
  };

  return (
    <Modal title={`${verb} ${one ? "node" : "nodes"}`} onClose={onClose} width="md">
      <p className="text-sm text-text-muted">
        {verb} <span className="font-medium text-text">{subject}</span>?
      </p>
      {one ? null : (
        <ul className="mt-2 flex flex-wrap gap-1.5">
          {nodes.map((n) => (
            <li key={n.node_id} className="elev-1 rounded px-2 py-1 text-xs text-text" title={n.node_id}>
              {nodeDisplayName(n, peers)}
            </li>
          ))}
        </ul>
      )}
      {archive ? (
        <ul className="mt-3 list-disc space-y-1 pl-5 text-sm text-text-muted">
          <li>Stops all alerts and notifications for {one ? "it" : "them"}.</li>
          <li>Removes {one ? "it" : "them"} from fleet status counts, findings and node pickers.</li>
          <li>Keeps metrics, events and incident history.</li>
          <li>
            Reversible: unarchive any time from the Nodes page. If the agent reports again, the node
            is unarchived automatically.
          </li>
        </ul>
      ) : (
        <p className="mt-3 text-sm text-text-muted">
          {one ? "It returns" : "They return"} to fleet status counts, findings and alerts.
        </p>
      )}
      <p aria-live="polite" className="mt-3 text-sm text-danger">{error}</p>
      <ModalActions>
        <Button variant="secondary" onClick={onClose}>Cancel</Button>
        <Button
          variant={archive ? "danger" : "primary"}
          icon={archive ? Archive : ArchiveRestore}
          disabled={mutation.isPending}
          onClick={confirm}
        >
          {mutation.isPending ? `${archive ? "Archiving" : "Unarchiving"}…` : verb}
        </Button>
      </ModalActions>
    </Modal>
  );
}

/** The inspector's archive control. */
export function ArchiveNodeSection({ node }: { node: Node }) {
  const canArchive = useCanArchiveNodes();
  const [open, setOpen] = useState(false);
  if (!canArchive) return null;
  const archived = isArchived(node);

  return (
    <section aria-label="Archive" className="flex items-center justify-between gap-2 border-b border-border px-4 py-3">
      <span className="text-xs text-text-muted">
        {archived && node.archived_at
          ? `Archived ${formatDateTime(node.archived_at)}`
          : "Retire a server that no longer exists"}
      </span>
      <Button
        size="sm"
        variant={archived ? "secondary" : "danger"}
        icon={archived ? ArchiveRestore : Archive}
        onClick={() => { setOpen(true); }}
      >
        {archived ? "Unarchive" : "Archive node"}
      </Button>
      {open ? <ArchiveNodesModal nodes={[node]} archive={!archived} onClose={() => { setOpen(false); }} /> : null}
    </section>
  );
}

/** The mark for an archived node. */
export function ArchivedBadge({ node }: { node: Pick<Node, "archived_at"> }) {
  if (!node.archived_at) return null;
  return (
    <span title={`Archived ${formatDateTime(node.archived_at)}`} className="mt-1 block">
      <Badge tone="neutral">Archived</Badge>
    </span>
  );
}
