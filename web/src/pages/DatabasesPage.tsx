import { useState } from "react";
import { Database as DatabaseIcon, Upload, WifiOff } from "lucide-react";
import { useDatabases, useDeleteDatabase, useTestDatabase } from "../api/queries";
import { emptyArray } from "../api/empty";
import type { Database } from "../api/types";
import { useAuth } from "../auth/AuthContext";
import { Button } from "../components/Button";
import { Card } from "../components/Card";
import { EmptyAction, EmptyState } from "../components/EmptyState";
import { PageHeader } from "../components/PageHeader";
import { QueryState } from "../components/QueryState";
import { SearchInput } from "../components/Toolbar";
import { useToast } from "../components/Toast";
import { emptyArt } from "../lib/assets";
import { DatabaseFormModal, DeleteDatabaseConfirm } from "./databases/DatabaseForm";
import { DatabaseDetail, DatabaseTable, StatusChips, type RowActions } from "./databases/DatabaseTable";
import { ImportDialog } from "./databases/ImportDialog";
import {
  NO_DATABASE_FILTERS,
  filterDatabases,
  plainError,
  testSummary,
  toggleStatus,
  type DatabaseFilters,
} from "./databases/databaseModel";

/**
 * Postgres and Redis databases Atlas checks centrally. Reached with the
 * databases page grant. Changing them needs databases.manage, held by the
 * superadmin only; is_superadmin is the display hint for it, and the server
 * checks every change regardless.
 */
export function DatabasesPage() {
  const { user } = useAuth();
  const canManage = user?.is_superadmin ?? false;
  const query = useDatabases();
  const [filters, setFilters] = useState<DatabaseFilters>(NO_DATABASE_FILTERS);
  const [openID, setOpenID] = useState<string | null>(null);
  const [form, setForm] = useState<{ database: Database | null } | null>(null);
  const [importing, setImporting] = useState(false);
  const [deleting, setDeleting] = useState<Database | null>(null);
  const test = useTestDatabase();
  const remove = useDeleteDatabase();
  const { push } = useToast();

  const all = query.data?.databases ?? emptyArray<Database>();
  const shown = filterDatabases(all, filters);
  const open = all.find((d) => d.id === openID) ?? null;
  const add = () => { setForm({ database: null }); };

  const actions: RowActions | undefined = canManage
    ? {
        testingID: test.isPending ? test.variables : null,
        onTest: (d) => {
          test.mutate(d.id, {
            onSuccess: (r) => {
              push({ tone: r.status === "up" ? "success" : "danger", title: `${d.name}: ${testSummary(r)}` });
            },
            onError: (err) => { push({ tone: "danger", title: `${d.name}: ${plainError(err)}` }); },
          });
        },
        onEdit: (d) => { setForm({ database: d }); },
        onDelete: (d) => { remove.reset(); setDeleting(d); },
      }
    : undefined;

  return (
    <>
      <PageHeader
        {...(canManage
          ? {
              action: (
                <div className="flex flex-wrap gap-2">
                  <Button icon={Upload} onClick={() => { setImporting(true); }}>Import</Button>
                  <Button variant="primary" icon={DatabaseIcon} onClick={add}>Add database</Button>
                </div>
              ),
            }
          : {})}
      />

      {query.data && all.length === 0 ? (
        <Card level="floating" className="p-0">
          <EmptyState
            art={emptyArt.data}
            title="No databases yet"
            description="Add a Postgres or Redis database to see at a glance whether it is up."
            {...(canManage
              ? { action: <EmptyAction onClick={add}>Add database</EmptyAction> }
              : { hint: "Someone who can manage databases can add one." })}
          />
        </Card>
      ) : !query.data ? (
        <Card level="floating">
          <QueryState isPending={query.isPending} error={query.error} onRetry={() => void query.refetch()} rows={6} />
        </Card>
      ) : (
        <Card level="floating" className="flex flex-col gap-4">
          {query.data.probe.offline ? (
            <p role="status" className="flex items-center gap-2 rounded-lg border border-warning/40 bg-warning/10 px-3 py-2 text-sm text-warning">
              <WifiOff size={15} aria-hidden="true" />
              Atlas cannot reach the network right now, so it cannot tell whether these databases are up.
            </p>
          ) : null}
          <div className="flex flex-wrap items-center gap-3">
            <StatusChips summary={query.data.summary} filters={filters}
              onToggle={(s) => { setFilters((f) => toggleStatus(f, s)); }} />
            <div className="min-w-[14rem] flex-1">
              <SearchInput value={filters.q} onChange={(q) => { setFilters((f) => ({ ...f, q })); }}
                placeholder="Search by name or host" />
            </div>
          </div>
          {shown.length === 0 ? (
            <p className="py-6 text-center text-sm text-text-muted">No database matches this filter.</p>
          ) : (
            <DatabaseTable databases={shown} actions={actions} onOpen={setOpenID} />
          )}
        </Card>
      )}

      {open ? <DatabaseDetail database={open} actions={actions} onClose={() => { setOpenID(null); }} /> : null}
      {form ? <DatabaseFormModal database={form.database} onClose={() => { setForm(null); }} /> : null}
      {importing ? <ImportDialog onClose={() => { setImporting(false); }} /> : null}
      {deleting ? (
        <DeleteDatabaseConfirm
          name={deleting.name}
          pending={remove.isPending}
          error={remove.error ? plainError(remove.error) : null}
          onClose={() => { setDeleting(null); }}
          onConfirm={() => {
            remove.mutate(deleting.id, {
              onSuccess: () => {
                push({ tone: "success", title: `${deleting.name} deleted` });
                if (openID === deleting.id) setOpenID(null);
                setDeleting(null);
              },
            });
          }}
        />
      ) : null}
    </>
  );
}
