import { useState } from "react";
import { CircleCheck, Download, X } from "lucide-react";
import { ApiError } from "../../api/client";
import { useRevealSecret, useRevokeSecret } from "../../api/queries";
import type { SecretShare } from "../../api/types";
import { Button } from "../../components/Button";
import { Modal, ModalActions } from "../../components/Modal";
import { formatBytes } from "../../format";
import { RiskyWarning } from "./SecretTables";
import {
  DEFAULT_ARCHIVE_NAME,
  DEFAULT_FILE_NAME,
  describeKind,
  plainSecretError,
  sanitizeName,
  type SentRow,
} from "./secretShareModel";

/** Saves bytes as a download, the way LogViewer does. */
function saveBlob(blob: Blob, name: string) {
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = name;
  a.click();
  URL.revokeObjectURL(url);
}

/** The one-time download of a received secret. */
export function RevealDialog({ secret, onClose }: { secret: SecretShare; onClose: () => void }) {
  const reveal = useRevealSecret();
  const [done, setDone] = useState(false);
  // Only a refusal before anything was sent, such as "busy", can be retried.
  const canTry = !reveal.error || (reveal.error instanceof ApiError && reveal.error.retryable);
  const fallback = secret.kind === "archive" ? DEFAULT_ARCHIVE_NAME : DEFAULT_FILE_NAME;

  const start = () => {
    reveal.mutate(secret.id, {
      onSuccess: (blob) => {
        saveBlob(blob, sanitizeName(secret.name, fallback));
        setDone(true);
      },
    });
  };

  return (
    // Closing mid-download would drop bytes the server has already deleted.
    <Modal title={done ? "Downloaded" : "Reveal and download"} onClose={reveal.isPending ? () => undefined : onClose} width="md">
      {done ? (
        <>
          <p role="status" className="flex items-start gap-2 text-sm text-text">
            <CircleCheck size={16} aria-hidden="true" className="mt-0.5 shrink-0 text-success" />
            Downloaded. This secret has been deleted.
          </p>
          <ModalActions>
            <Button type="button" variant="primary" autoFocus onClick={onClose}>Close</Button>
          </ModalActions>
        </>
      ) : (
        <>
          <div className="flex flex-col gap-3 text-sm">
            <p className="text-text">
              <span className="font-medium break-all">{secret.name}</span>
              <span className="text-text-muted"> from {secret.sender_username} · {describeKind(secret.kind, secret.entry_count)} · {formatBytes(secret.content_bytes)}</span>
            </p>
            <p className="text-text-muted">This can be downloaded once. After download it is deleted from Atlas.</p>
            {secret.risky_type ? <RiskyWarning /> : null}
          </div>
          <p aria-live="polite" className="mt-3 text-sm text-danger">
            {reveal.error ? plainSecretError(reveal.error, "reveal") : null}
          </p>
          <ModalActions>
            <Button type="button" variant="secondary" autoFocus disabled={reveal.isPending} onClick={onClose}>Not now</Button>
            <Button type="button" variant="primary" icon={Download} disabled={reveal.isPending || !canTry} onClick={start}>
              {reveal.isPending ? "Downloading…" : "Reveal"}
            </Button>
          </ModalActions>
        </>
      )}
    </Modal>
  );
}

/** Confirms cancelling a secret that has not been opened yet. */
export function RevokeDialog({ row, onClose, onDone }: { row: SentRow; onClose: () => void; onDone: () => void }) {
  const revoke = useRevokeSecret();
  return (
    <Modal title="Cancel this secret?" onClose={onClose}>
      <p className="text-sm text-text-muted">
        {row.recipientUsername ?? "The recipient"} will no longer be able to open
        {row.name ? <> <span className="font-medium break-all text-text">{row.name}</span></> : " it"}. It is deleted from Atlas now.
      </p>
      <p aria-live="polite" className="mt-3 text-sm text-danger">
        {revoke.error ? plainSecretError(revoke.error, "revoke") : null}
      </p>
      <ModalActions>
        <Button type="button" variant="secondary" autoFocus onClick={onClose}>Keep it</Button>
        <Button
          type="button"
          variant="danger"
          icon={X}
          disabled={revoke.isPending}
          onClick={() => { revoke.mutate(row.id, { onSuccess: onDone }); }}
        >
          {revoke.isPending ? "Cancelling…" : "Cancel secret"}
        </Button>
      </ModalActions>
    </Modal>
  );
}
