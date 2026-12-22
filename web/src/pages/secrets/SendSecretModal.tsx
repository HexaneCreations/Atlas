import { useState, type DragEvent } from "react";
import { FilePlus, FolderPlus, Lock, Send, TriangleAlert, Upload } from "lucide-react";
import { useSendSecret } from "../../api/queries";
import type { SecretConfig, SecretRecipient } from "../../api/types";
import { Button } from "../../components/Button";
import { Modal, ModalActions } from "../../components/Modal";
import { useToast } from "../../components/Toast";
import { formatBytes } from "../../format";
import { INPUT } from "../notifications/ChannelForm";
import { droppedEntries, fromDrop, fromFilePicker, fromFolderPicker, type Picked } from "./folderReader";
import {
  TTL_CHOICES,
  checkPick,
  hasBlocking,
  isHidden,
  plainSecretError,
  planUpload,
  totalBytes,
  type Problem,
  type SecretLimits,
} from "./secretShareModel";
import { buildStoredZip } from "./zipStore";

const NOTE =
  "The file is stored encrypted. It can be downloaded once and is then deleted. Atlas administrators with server access could technically read secrets that have not been opened yet.";

/** Reads the chosen files and makes the upload body: the file itself, or a
 *  stored zip of them all. */
async function uploadBody(picked: Picked): Promise<{ kind: "file" | "archive"; name: string; body: Uint8Array }> {
  const plan = planUpload(picked.files, picked.source);
  const read = await Promise.all(picked.files.map(async (f) => ({ path: f.path, data: new Uint8Array(await f.file.arrayBuffer()) })));
  const only = read[0];
  if (plan.kind === "file" && only) return { ...plan, body: only.data };
  return { ...plan, body: buildStoredZip(read) };
}

/** Total against the size limit. */
export function LimitBar({ used, limit }: { used: number; limit: number }) {
  const ratio = limit > 0 ? used / limit : 0;
  const over = used > limit;
  return (
    <div>
      <div className="mb-1 flex justify-between text-xs text-text-muted">
        <span>{formatBytes(used)} of {formatBytes(limit)}</span>
        {over ? <span className="text-danger">Over the limit</span> : null}
      </div>
      <div
        role="meter"
        aria-label="Size used"
        aria-valuemin={0}
        aria-valuemax={limit}
        aria-valuenow={Math.min(used, limit)}
        className="h-2 overflow-hidden rounded-full bg-surface-hover"
      >
        <div
          className={`h-full rounded-full ${over ? "bg-danger" : ratio > 0.8 ? "bg-warning" : "bg-primary"}`}
          style={{ width: `${Math.min(100, Math.round(ratio * 100))}%` }}
        />
      </div>
    </div>
  );
}

/** What will be sent: each path, its size, a label for hidden files, the
 *  size against the limit, and every problem found. */
export function ReviewList({ picked, problems, limits }: { picked: Picked; problems: readonly Problem[]; limits: SecretLimits }) {
  const plan = planUpload(picked.files, picked.source);
  return (
    <div className="flex flex-col gap-3">
      <p className="text-sm text-text">
        {plan.kind === "file" ? "Sent as one file: " : "Sent together as "}
        <span className="font-medium break-all">{plan.name}</span>
      </p>
      {picked.files.length > 0 ? (
        <ul aria-label="Files to send" className="scroll-thin max-h-56 divide-y divide-border overflow-y-auto rounded-lg border border-border">
          {picked.files.map((f) => (
            <li key={f.path} className="flex items-center gap-2 px-3 py-1.5 text-sm">
              <span className="min-w-0 flex-1 font-mono text-xs break-all text-text">{f.path}</span>
              {isHidden(f.path) ? (
                <span className="shrink-0 rounded-full border border-info/30 bg-info/10 px-2 py-0.5 text-xs text-info">
                  hidden, included
                </span>
              ) : null}
              <span className="shrink-0 text-xs tabular-nums text-text-muted">{formatBytes(f.size)}</span>
            </li>
          ))}
        </ul>
      ) : null}
      <LimitBar used={totalBytes(picked.files)} limit={limits.max_bytes} />
      {problems.length > 0 ? (
        <ul className="flex flex-col gap-1.5 text-sm">
          {problems.map((p) => (
            <li key={p.message} className={`flex items-start gap-2 ${p.blocking ? "text-danger" : "text-warning"}`}>
              <TriangleAlert size={14} aria-hidden="true" className="mt-0.5 shrink-0" />
              <span><span className="sr-only">{p.blocking ? "Must fix: " : "Note: "}</span>{p.message}</span>
            </li>
          ))}
        </ul>
      ) : null}
    </div>
  );
}

/** Sends a secret: who, for how long, and which files. */
export function SendSecretModal({
  config,
  recipients,
  onClose,
}: {
  config: SecretConfig;
  recipients: readonly SecretRecipient[];
  onClose: () => void;
}) {
  const [recipientID, setRecipientID] = useState("");
  const ttls = TTL_CHOICES.filter((t) => config.ttl_hours.includes(t.hours));
  const [ttlHours, setTTLHours] = useState(config.default_ttl_hours);
  const [picked, setPicked] = useState<Picked | null>(null);
  const [reading, setReading] = useState(false);
  const [dragging, setDragging] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const send = useSendSecret();
  const { push } = useToast();

  const problems = picked ? checkPick(picked.files, picked.extras, config) : [];
  const busy = reading || send.isPending;
  const canSend = picked !== null && recipientID !== "" && !hasBlocking(problems) && !busy;

  const choose = (next: Picked) => {
    setError(null);
    send.reset();
    setPicked(next);
  };

  const onDrop = (e: DragEvent<HTMLDivElement>) => {
    e.preventDefault();
    setDragging(false);
    if (busy) return;
    // The entries must be taken before the event ends.
    const roots = droppedEntries(e.dataTransfer.items);
    if (roots.length === 0) return;
    setReading(true);
    fromDrop(roots, config.max_entries)
      .then(choose)
      .catch(() => { setError("What you dropped could not be read. Try the buttons instead."); })
      .finally(() => { setReading(false); });
  };

  const submit = async () => {
    if (!picked || !canSend) return;
    setError(null);
    setReading(true);
    let body: Awaited<ReturnType<typeof uploadBody>>;
    try {
      body = await uploadBody(picked);
    } catch (err) {
      setError(plainSecretError(err, "send", config.max_bytes));
      return;
    } finally {
      setReading(false);
    }
    send.mutate(
      { recipientID, kind: body.kind, ttlHours, name: body.name, body: body.body },
      {
        onSuccess: () => {
          const who = recipients.find((r) => r.user_id === recipientID)?.username ?? "them";
          push({ tone: "success", title: `Sent to ${who}` });
          onClose();
        },
        onError: (err) => { setError(plainSecretError(err, "send", config.max_bytes)); },
      },
    );
  };

  return (
    <Modal title="Send a secret" onClose={onClose} width="lg">
      <form
        className="flex flex-col gap-4"
        onSubmit={(e) => { e.preventDefault(); void submit(); }}
      >
        <div className="grid gap-4 sm:grid-cols-2">
          <div className="flex flex-col gap-1.5">
            <label htmlFor="secret-recipient" className="text-sm text-text">Send to</label>
            <select
              id="secret-recipient"
              value={recipientID}
              disabled={busy}
              onChange={(e) => { setRecipientID(e.target.value); }}
              className={INPUT}
            >
              <option value="">Choose a person</option>
              {recipients.map((r) => <option key={r.user_id} value={r.user_id}>{r.username}</option>)}
            </select>
          </div>
          <div className="flex flex-col gap-1.5">
            <label htmlFor="secret-ttl" className="text-sm text-text">Deleted if not opened within</label>
            <select
              id="secret-ttl"
              value={ttlHours}
              disabled={busy}
              onChange={(e) => { setTTLHours(Number(e.target.value)); }}
              className={INPUT}
            >
              {ttls.map((t) => <option key={t.hours} value={t.hours}>{t.label}</option>)}
            </select>
          </div>
        </div>

        <div
          onDragOver={(e) => { e.preventDefault(); setDragging(true); }}
          onDragLeave={() => { setDragging(false); }}
          onDrop={onDrop}
          className={`flex flex-col items-center gap-3 rounded-xl border-2 border-dashed px-4 py-6 text-center transition-colors ${
            dragging ? "border-primary bg-primary/10" : "border-border"
          }`}
        >
          <Upload size={22} aria-hidden="true" className="text-text-muted" />
          <p className="text-sm text-text-muted">
            {reading ? "Reading files…" : "Drop files or a folder here, or choose them."}
          </p>
          <div className="flex flex-wrap justify-center gap-2">
            <label className={`inline-flex h-9 cursor-pointer items-center gap-2 rounded-lg border border-border bg-surface px-4 text-sm font-medium text-text hover:bg-surface-hover focus-within:ring-2 focus-within:ring-primary ${busy ? "pointer-events-none opacity-50" : ""}`}>
              <FilePlus size={15} aria-hidden="true" />
              Choose files
              <input
                type="file"
                multiple
                className="sr-only"
                disabled={busy}
                onChange={(e) => {
                  if (e.target.files && e.target.files.length > 0) choose(fromFilePicker(e.target.files));
                  e.target.value = "";
                }}
              />
            </label>
            <label className={`inline-flex h-9 cursor-pointer items-center gap-2 rounded-lg border border-border bg-surface px-4 text-sm font-medium text-text hover:bg-surface-hover focus-within:ring-2 focus-within:ring-primary ${busy ? "pointer-events-none opacity-50" : ""}`}>
              <FolderPlus size={15} aria-hidden="true" />
              Choose folder
              <input
                type="file"
                className="sr-only"
                disabled={busy}
                ref={(el) => { el?.setAttribute("webkitdirectory", ""); }}
                onChange={(e) => {
                  if (e.target.files && e.target.files.length > 0) choose(fromFolderPicker(e.target.files));
                  e.target.value = "";
                }}
              />
            </label>
          </div>
        </div>

        {picked ? <ReviewList picked={picked} problems={problems} limits={config} /> : null}

        <p className="flex items-start gap-2 text-xs text-text-muted">
          <Lock size={13} aria-hidden="true" className="mt-0.5 shrink-0" />
          {NOTE}
        </p>
        {recipients.length === 0 ? (
          <p className="text-sm text-warning">There is no one you can send a secret to yet.</p>
        ) : null}
        <p aria-live="polite" className="text-sm text-danger">{error}</p>

        <ModalActions>
          <Button type="button" variant="secondary" onClick={onClose}>Cancel</Button>
          <Button type="submit" variant="primary" icon={Send} disabled={!canSend}>
            {send.isPending ? "Sending…" : reading && picked ? "Preparing…" : "Send"}
          </Button>
        </ModalActions>
      </form>
    </Modal>
  );
}
