import type { Node } from "../api/types";
import { useAuth } from "../auth/AuthContext";

/** A node silent this long is probably gone for good, so Overview suggests
 *  archiving it. */
export const ARCHIVE_SUGGEST_AFTER_SECONDS = 7 * 24 * 60 * 60;

/** Only archived_at is read; it is optional so callers holding a narrower
 *  node shape can still ask. */
type Archivable = Partial<Pick<Node, "archived_at">>;

export function isArchived(n: Archivable): boolean {
  return (n.archived_at ?? null) !== null;
}

/**
 * The nodes fleet status counts and lists by default: every node except
 * archived ones. An archived node keeps its history and comes back on its
 * own if its agent reports again (the server unarchives it), so leaving it
 * out never hides a live machine.
 */
export function activeNodes<T extends Archivable>(nodes: T[]): T[] {
  return nodes.some(isArchived) ? nodes.filter((n) => !isArchived(n)) : nodes;
}

/** Archiving uses the node alert endpoints, which need notifications.manage
 *  fleet-wide; the server checks it on every call. */
export function useCanArchiveNodes(): boolean {
  const { user } = useAuth();
  return user?.can_manage_notifications ?? false;
}
