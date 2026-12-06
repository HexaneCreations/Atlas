/**
 * How a node is named in the UI.
 *
 * The server's name is the primary label everywhere. `node_id` stays the
 * stable identity (selection, URLs, API calls, React keys) and is shown only
 * as secondary detail: shortened, muted, with the full id in a tooltip or a
 * copy button. This module is the one place that policy lives; call sites ask
 * it rather than reaching for `.hostname` or `.node_id` themselves.
 *
 * The API has no operator-set display name yet, so the name is the hostname,
 * falling back to the short id when the hostname is blank.
 */

export interface NodeLike {
  node_id: string;
  hostname?: string | null | undefined;
}

/** Characters of the node id shown as a short id. */
export const SHORT_ID_LENGTH = 8;

/** The first [SHORT_ID_LENGTH] characters of a node id. */
export function shortNodeID(nodeID: string): string {
  return nodeID.slice(0, SHORT_ID_LENGTH);
}

function baseName(node: NodeLike): string {
  const hostname = node.hostname?.trim() ?? "";
  return hostname === "" ? shortNodeID(node.node_id) : hostname;
}

/**
 * The primary label for a node: its hostname, or its short id when the
 * hostname is blank. When another node in `peers` has the same name
 * (case-insensitive), the short id is appended so the two can be told apart.
 */
export function nodeDisplayName(node: NodeLike, peers: readonly NodeLike[] = []): string {
  const name = baseName(node);
  const key = name.toLowerCase();
  const clash = peers.some((p) => p.node_id !== node.node_id && baseName(p).toLowerCase() === key);
  if (!clash) return name;
  const short = shortNodeID(node.node_id);
  return name === short ? node.node_id : `${name} (${short})`;
}

/**
 * The short id for display as muted secondary text, or `undefined` when the
 * primary label already is the id.
 */
export function nodeSecondaryID(node: NodeLike): string | undefined {
  return node.hostname?.trim() ? shortNodeID(node.node_id) : undefined;
}

/** Display names for a list of nodes, keyed by node id, disambiguated
 *  against each other. */
export function nodeDisplayNames(nodes: readonly NodeLike[]): Map<string, string> {
  return new Map(nodes.map((n) => [n.node_id, nodeDisplayName(n, nodes)]));
}

/** Whether a node matches a search query by name or by id (case-insensitive). */
export function nodeMatchesQuery(node: NodeLike, query: string): boolean {
  const q = query.trim().toLowerCase();
  if (!q) return true;
  return (node.hostname?.toLowerCase().includes(q) ?? false) || node.node_id.toLowerCase().includes(q);
}
