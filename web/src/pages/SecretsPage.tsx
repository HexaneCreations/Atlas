import { useMemo, useState } from "react";
import { Send } from "lucide-react";
import {
  useSecretConfig,
  useSecretHistory,
  useSecretInbox,
  useSecretRecipients,
  useSecretsSent,
} from "../api/queries";
import { emptyArray } from "../api/empty";
import type { SecretHistoryEntry, SecretRecipient, SecretShare } from "../api/types";
import { useAuth } from "../auth/AuthContext";
import { Button } from "../components/Button";
import { Card } from "../components/Card";
import { EmptyState } from "../components/EmptyState";
import { PageHeader } from "../components/PageHeader";
import { QueryState } from "../components/QueryState";
import { useToast } from "../components/Toast";
import { emptyArt } from "../lib/assets";
import { RevealDialog, RevokeDialog } from "./secrets/SecretDialogs";
import { InboxTable, SentTable } from "./secrets/SecretTables";
import { SendSecretModal } from "./secrets/SendSecretModal";
import { plainSecretError, sentRows, type SentRow } from "./secrets/secretShareModel";

type Tab = "inbox" | "sent";

/** A failed list, in plain words. */
function LoadFailed({ error, onRetry }: { error: unknown; onRetry: () => void }) {
  return <QueryState isPending={false} error={new Error(plainSecretError(error, "load"))} onRetry={onRetry} />;
}

/**
 * One-time file sharing between Atlas users. Received secrets can be
 * downloaded once; sent ones can be cancelled until they are opened.
 */
export function SecretsPage() {
  const config = useSecretConfig();
  const enabled = config.data?.enabled ?? false;

  if (!config.data) {
    return (
      <>
        <PageHeader />
        <Card level="floating">
          {config.error ? (
            <LoadFailed error={config.error} onRetry={() => void config.refetch()} />
          ) : (
            <QueryState isPending rows={4} />
          )}
        </Card>
      </>
    );
  }
  if (!enabled) {
    return (
      <>
        <PageHeader />
        <Card level="floating" className="p-0">
          <EmptyState
            art={emptyArt.data}
            title="Secret sharing is not set up yet"
            description="An Atlas administrator needs to turn it on before files can be shared here."
          />
        </Card>
      </>
    );
  }
  return <SecretsBody />;
}

function SecretsBody() {
  const config = useSecretConfig();
  const { user } = useAuth();
  const me = user?.user_id ?? "";
  const [tab, setTab] = useState<Tab>("inbox");
  const [sending, setSending] = useState(false);
  const [revealing, setRevealing] = useState<SecretShare | null>(null);
  const [cancelling, setCancelling] = useState<SentRow | null>(null);
  const { push } = useToast();

  const recipients = useSecretRecipients(true);
  const inbox = useSecretInbox(true);
  const sent = useSecretsSent(true);
  const history = useSecretHistory(true);

  const recipientList = recipients.data?.recipients ?? emptyArray<SecretRecipient>();
  const inboxList = inbox.data?.secrets ?? emptyArray<SecretShare>();
  const rows = useMemo(() => {
    const pending = sent.data?.secrets ?? emptyArray<SecretShare>();
    const names = new Map([
      ...pending.map((s): [string, string] => [s.recipient_user_id, s.recipient_username]),
      ...recipientList.map((r): [string, string] => [r.user_id, r.username]),
    ]);
    return sentRows(
      pending,
      history.data?.history ?? emptyArray<SecretHistoryEntry>(),
      me,
      names,
    );
  }, [sent.data, history.data, recipientList, me]);

  const tabs: { id: Tab; label: string; count?: number }[] = [
    { id: "inbox", label: "Inbox", count: inboxList.length },
    { id: "sent", label: "Sent" },
  ];

  return (
    <>
      <PageHeader
        action={
          <Button variant="primary" icon={Send} disabled={!recipients.data} onClick={() => { setSending(true); }}>
            Send a secret
          </Button>
        }
      />
      <Card level="floating" className="flex flex-col gap-4">
        <div role="tablist" aria-label="Secrets" className="flex gap-1 border-b border-border">
          {tabs.map((t) => (
            <button
              key={t.id}
              type="button"
              role="tab"
              id={`secrets-tab-${t.id}`}
              aria-selected={tab === t.id}
              aria-controls={`secrets-panel-${t.id}`}
              onClick={() => { setTab(t.id); }}
              className={`-mb-px border-b-2 px-3 py-2 text-sm font-medium focus-visible:ring-2 focus-visible:ring-primary focus-visible:outline-none ${
                tab === t.id ? "border-primary text-text" : "border-transparent text-text-muted hover:text-text"
              }`}
            >
              {t.label}
              {t.count ? <span className="ml-1.5 rounded-full bg-primary/15 px-1.5 text-xs tabular-nums text-primary">{t.count}</span> : null}
            </button>
          ))}
        </div>
        <div role="tabpanel" id={`secrets-panel-${tab}`} aria-labelledby={`secrets-tab-${tab}`}>
          {tab === "inbox" ? (
            inbox.error && !inbox.data ? (
              <LoadFailed error={inbox.error} onRetry={() => void inbox.refetch()} />
            ) : !inbox.data ? (
              <QueryState isPending rows={3} />
            ) : inboxList.length === 0 ? (
              <EmptyState
                compact
                art={emptyArt.data}
                title="Nothing waiting for you"
                description="When someone sends you a secret, it shows up here."
              />
            ) : (
              <InboxTable secrets={inboxList} onReveal={setRevealing} />
            )
          ) : sent.error && !sent.data ? (
            <LoadFailed error={sent.error} onRetry={() => void sent.refetch()} />
          ) : !sent.data ? (
            <QueryState isPending rows={3} />
          ) : rows.length === 0 ? (
            <EmptyState
              compact
              art={emptyArt.data}
              title="You have not sent any secrets"
              description="Use Send a secret to share a file with one person."
            />
          ) : (
            <>
              <SentTable rows={rows} onCancel={setCancelling} />
              {history.error ? (
                <p className="mt-3 text-sm text-text-muted">Older secrets could not be loaded right now.</p>
              ) : null}
            </>
          )}
        </div>
      </Card>

      {sending && config.data ? (
        <SendSecretModal config={config.data} recipients={recipientList} onClose={() => { setSending(false); }} />
      ) : null}
      {revealing ? <RevealDialog secret={revealing} onClose={() => { setRevealing(null); }} /> : null}
      {cancelling ? (
        <RevokeDialog
          row={cancelling}
          onClose={() => { setCancelling(null); }}
          onDone={() => {
            push({ tone: "success", title: "Secret cancelled" });
            setCancelling(null);
          }}
        />
      ) : null}
    </>
  );
}
