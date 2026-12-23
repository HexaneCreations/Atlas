import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderToStaticMarkup } from "react-dom/server";
import { MemoryRouter } from "react-router";
import { describe, expect, it, vi } from "vitest";
import { ApiError } from "../../api/client";
import { databaseKeys } from "../../api/queries";
import type {
  CurrentUser, Database, DatabaseEventsResponse, DatabaseHeartbeat, DatabaseHistoryResponse, DatabaseImportRequest,
  DatabaseImportResponse, ListDatabasesResponse,
} from "../../api/types";
import { AuthProvider } from "../../auth/AuthContext";
import { ToastProvider } from "../../components/Toast";
import { canSeeNavPage } from "../../shell/pageAccess";
import { NAV_PAGES } from "../../shell/pages";
import { DatabasesPage } from "../DatabasesPage";
import { AttentionRequired } from "../overview/AttentionRequired";
import { computeFindings, type Inputs } from "../overview/findings";
import { DatabaseHeartbeatBar } from "./DatabaseHistory";
import { DatabaseDetail, StatusChips } from "./DatabaseTable";
import { ImportPreview } from "./ImportDialog";
import {
  NO_DATABASE_FILTERS,
  asksUnencrypted,
  beatTone,
  beatsSummary,
  checkImport,
  describeBeat,
  detectType,
  filterDatabases,
  mergeImportLines,
  pastedLines,
  plainError,
  saveImport,
  testDraftConnection,
  testImport,
  toggleStatus,
  validateDraft,
  toDraft,
  type ImportDeps,
} from "./databaseModel";

vi.mock("../../shell/useTheme", () => ({ useTheme: () => ({ theme: "dark", toggle: () => undefined }) }));
vi.mock("../../shell/Topbar", () => ({ Topbar: () => null }));

const at = "2026-12-20T10:00:00Z";

// Fake credentials only. None of these may ever appear in rendered output.
const SECRETS = ["fakeuser", "Fak3-Pa55word", "orders_db", "sslmode"];
const conn = (host: string, port = 5432) => `postgres://fakeuser:Fak3-Pa55word@${host}:${port}/orders_db?sslmode=verify-full`;

function db(over: Partial<Database> = {}): Database {
  return {
    id: "d1", name: "Orders", type: "postgres", address: "db.example.com:5432", host: "db.example.com", port: 5432,
    status: "up", pending: false, latency_ms: 12, last_check_at: at, down_since: null, last_error: null,
    interval_seconds: 30, timeout_seconds: 10, allow_unencrypted: false, credentials_set: true,
    notifications_configured: true, created_at: at, updated_at: at, alerts_muted_until: null, ...over,
  };
}

const downDB = (over: Partial<Database> = {}) => db({
  id: "d2", name: "Cache", type: "redis", address: "cache.example.com:6379", host: "cache.example.com", port: 6379,
  status: "down", latency_ms: null, down_since: at,
  last_error: { class: "connect", message: "Cannot reach the host: nothing accepts connections on that port.", level: "critical" },
  ...over,
});

function list(dbs: Database[]): ListDatabasesResponse {
  return {
    databases: dbs,
    summary: {
      total: dbs.length,
      up: dbs.filter((d) => d.status === "up").length,
      down: dbs.filter((d) => d.status === "down").length,
      unknown: dbs.filter((d) => d.status === "unknown").length,
    },
    probe: { offline: false, since: null },
  };
}

function user(over: Partial<CurrentUser> = {}): CurrentUser {
  return {
    user_id: "u1", username: "someone", can_manage_users: false, is_superadmin: false, can_manage_notifications: false,
    can_enroll_fleet: false, can_share_secrets: true, page_access: [{ page: "databases", fleet_wide: true }], ...over,
  };
}

function renderPage(me: CurrentUser, data: ListDatabasesResponse): string {
  const client = new QueryClient({ defaultOptions: { queries: { retryOnMount: false, staleTime: Infinity } } });
  client.setQueryData(["auth", "me"], me);
  client.setQueryData(databaseKeys.list, data);
  return renderToStaticMarkup(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={["/databases"]}>
        <AuthProvider><ToastProvider><DatabasesPage /></ToastProvider></AuthProvider>
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

describe("status chips and search", () => {
  const dbs = [
    db({ id: "a", name: "Orders" }),
    downDB({ id: "b", name: "Cache" }),
    db({ id: "c", name: "Reports", status: "unknown", host: "reports.internal", address: "reports.internal:5432" }),
    db({ id: "p", name: "Billing", pending: true }),
  ];
  const ids = (f: Partial<typeof NO_DATABASE_FILTERS>) => filterDatabases(dbs, { ...NO_DATABASE_FILTERS, ...f }).map((d) => d.id);

  it("filters by the chip, down first then by name", () => {
    expect(ids({})).toEqual(["b", "c", "p", "a"]);
    expect(ids({ status: "down" })).toEqual(["b"]);
    expect(ids({ status: "unknown" })).toEqual(["c"]);
    // A database being rechecked is still up.
    expect(ids({ status: "up" })).toEqual(["p", "a"]);
  });

  it("searches name and host", () => {
    expect(ids({ q: "REPORTS.int" })).toEqual(["c"]);
    expect(ids({ q: "cache" })).toEqual(["b"]);
    expect(ids({ q: ":5432", status: "up" })).toEqual(["p", "a"]);
  });

  it("toggles a chip on and off", () => {
    const on = toggleStatus(NO_DATABASE_FILTERS, "down");
    expect(on.status).toBe("down");
    expect(toggleStatus(on, "up").status).toBe("up");
    expect(toggleStatus(on, "down").status).toBe("all");
  });

  it("renders the counts and marks the selected chip", () => {
    const html = renderToStaticMarkup(
      <StatusChips summary={{ total: 6, up: 3, down: 2, unknown: 1 }} filters={{ status: "down", q: "" }} onToggle={() => undefined} />,
    );
    expect(html).toMatch(/aria-pressed="false"[^>]*>.*Up.*3/);
    expect(html).toMatch(/aria-pressed="true"[^>]*>.*Down.*2/);
    expect(html).toMatch(/Unknown.*1/);
  });

  it("shows down rows plainly and a pending database as Rechecking", () => {
    const html = renderPage(user(), list([db({ id: "p", name: "Billing", pending: true }), downDB()]));
    expect(html).toContain("Rechecking");
    expect(html).toMatch(/data-status="down"[^>]*border-l-danger/);
    expect(html).toContain("Cannot reach the host");
    expect(html).toContain("cache.example.com:6379");
  });
});

describe("read-only mode", () => {
  it("hides every change for a reader who cannot manage databases", () => {
    const html = renderPage(user(), list([db(), downDB()]));
    expect(html).toContain("Orders");
    expect(html).not.toContain("Add database");
    expect(html).not.toContain(">Import<");
    expect(html).not.toContain('aria-label="Actions"');
  });

  it("offers adding, importing and row actions to a manager", () => {
    const html = renderPage(user({ is_superadmin: true }), list([db()]));
    expect(html).toContain("Add database");
    expect(html).toContain("Import");
    expect(html).toContain('aria-label="Actions"');
  });

  it("shows the empty state with the Add button only to a manager", () => {
    expect(renderPage(user({ is_superadmin: true }), list([]))).toContain("Add database");
    const viewer = renderPage(user(), list([]));
    expect(viewer).toContain("No databases yet");
    expect(viewer).not.toContain("Add database");
  });

  it("is in the nav only with the databases page", () => {
    const seen = (u: CurrentUser) => NAV_PAGES.filter((p) => canSeeNavPage(u, p)).map((p) => p.label);
    expect(seen(user())).toContain("Databases");
    expect(seen(user({ page_access: [{ page: "websites", fleet_wide: true }] }))).not.toContain("Databases");
  });
});

describe("connection string", () => {
  it("detects the type from the scheme", () => {
    expect(detectType(conn("h"))).toBe("postgres");
    expect(detectType("postgresql://h")).toBe("postgres");
    expect(detectType("REDISS://:x@h")).toBe("redis");
    expect(detectType("mysql://h")).toBeNull();
    expect(detectType("h:5432")).toBeNull();
  });

  it("notices when a connection would not be encrypted", () => {
    expect(asksUnencrypted("redis://:x@h")).toBe(true);
    expect(asksUnencrypted("rediss://:x@h")).toBe(false);
    expect(asksUnencrypted("postgres://h/db?sslmode=disable")).toBe(true);
    expect(asksUnencrypted("postgres://h/db?sslmode=require")).toBe(false);
  });

  it("validates a draft, and lets an edit keep the stored string", () => {
    const d = { ...toDraft(null), name: "Orders", conn: conn("h") };
    expect(validateDraft(d, false)).toEqual({});
    expect(validateDraft({ ...d, conn: "" }, false).conn).toBeDefined();
    expect(validateDraft({ ...d, conn: "" }, true)).toEqual({});
    expect(validateDraft({ ...d, conn: "mysql://h" }, false).conn).toContain("postgres://");
    expect(validateDraft({ ...d, interval: "30", timeout: "30" }, false).timeout).toContain("shorter");
  });

  it("tests a draft through the import endpoint", async () => {
    const sent: DatabaseImportRequest[] = [];
    const out = await testDraftConnection(conn("h"), true, (body) => {
      sent.push(body);
      return Promise.resolve({ saved: false, lines: [{ line: 1, valid: true, name: "connection test", type: "postgres", address: "h:5432",
        test: { status: "down", latency_ms: null, error: { class: "auth", message: "Login failed.", level: "warning" } } }] });
    });
    expect(sent).toEqual([{ lines: `connection test,postgres,${conn("h")}`, test: true, allow_unencrypted: true }]);
    expect(out).toEqual({ kind: "result", result: { status: "down", latency_ms: null, error: { class: "auth", message: "Login failed.", level: "warning" } } });
  });
});

describe("plain-language errors", () => {
  it("never shows the server's own message", () => {
    const raw = "pq: password authentication failed for user fakeuser";
    for (const code of ["invalid_argument", "internal", "permission_denied", "rate_limited", "unavailable", "not_found"] as const) {
      expect(plainError(new ApiError(400, { code, message: raw }))).not.toContain("fakeuser");
    }
    expect(plainError(new ApiError(400, { code: "invalid_argument", message: raw, details: { field: "timeout_seconds" } })))
      .toContain("timeout");
    expect(plainError(new Error(raw))).toBe("Could not reach Atlas. Check your connection and try again.");
  });
});

// ---------------------------------------------------------------- import ----

/** A fake import API: valid when the line names a postgres URL, up unless
 *  the host contains "bad". Answers as the server does: masked fields only. */
function fakeAPI(opts: { failSaveOnCall?: number; rateLimitFirst?: boolean } = {}) {
  const calls: DatabaseImportRequest[] = [];
  let saveCalls = 0;
  let limited = opts.rateLimitFirst ?? false;
  let nextID = 1;
  const send = (body: DatabaseImportRequest): Promise<DatabaseImportResponse> => {
    calls.push(body);
    if (limited && (body.test || body.save)) {
      limited = false;
      return Promise.reject(new ApiError(429, { code: "rate_limited", message: "too many" }, 3));
    }
    if (body.save) saveCalls++;
    const lines = body.lines.split("\n").map((text, i) => {
      const [name, type, ...rest] = text.split(",");
      const url = rest.join(",");
      if (!url.startsWith("postgres://")) return { line: i + 1, valid: false, error: "the connection string is not valid" };
      const host = /@([^:/]+)/.exec(url)?.[1] ?? "";
      const up = !host.includes("bad");
      return {
        line: i + 1, valid: true, name: name ?? "", type: type as "postgres", address: `${host}:5432`,
        ...(body.test || body.save ? { test: up ? { status: "up" as const, latency_ms: 5, error: null }
          : { status: "down" as const, latency_ms: null, error: { class: "connect", message: "Cannot reach the host.", level: "critical" } } } : {}),
      };
    });
    const failSave = body.save && saveCalls === opts.failSaveOnCall;
    const anyDown = lines.some((l) => "test" in l && l.test.status === "down");
    const saved = Boolean(body.save) && !failSave && (!anyDown || Boolean(body.save_failed));
    return Promise.resolve({
      lines: lines.map((l) => (saved && l.valid ? { ...l, id: `id-${nextID++}` } : l)),
      saved,
    });
  };
  return { calls, send };
}

const noSleep: ImportDeps["sleep"] = () => Promise.resolve();
const pasted = (n: number, bad: number[] = []) =>
  Array.from({ length: n }, (_, i) => `db${i + 1},postgres,${conn(bad.includes(i + 1) ? `bad${i + 1}.example.com` : `h${i + 1}.example.com`)}`).join("\n");

describe("the masked import preview", () => {
  it("renders name, type and host:port only, never a credential", async () => {
    const text = `${pasted(2)}\n\nbroken,postgres,fakeuser:Fak3-Pa55word@nohost\n${pasted(1, [1]).replace("db1", "Third")}`;
    const lines = pastedLines(text);
    const api = fakeAPI();
    const deps = { send: api.send, sleep: noSleep };
    let rows = await checkImport(lines, { allowUnencrypted: false, channelIDs: undefined }, deps);
    rows = await testImport(rows, lines, { allowUnencrypted: false, channelIDs: undefined }, deps);

    expect(rows.map((r) => [r.number, r.valid])).toEqual([[1, true], [2, true], [4, false], [5, true]]);
    const html = renderToStaticMarkup(<ImportPreview rows={rows} />);
    expect(html).toContain("h1.example.com:5432");
    expect(html).toContain("Postgres");
    expect(html).toContain("The connection string is not valid.");
    expect(html).toContain("Cannot reach the host.");
    for (const s of [...SECRETS, "nohost", "broken"]) {
      expect(html).not.toContain(s);
      expect(JSON.stringify(rows)).not.toContain(s);
    }
  });

  it("validates all lines in one request and tests ten at a time", async () => {
    const lines = pastedLines(pasted(23));
    const api = fakeAPI();
    const o = { allowUnencrypted: true, channelIDs: ["c1"] };
    const rows = await testImport(await checkImport(lines, o, { send: api.send, sleep: noSleep }), lines, o,
      { send: api.send, sleep: noSleep });
    expect(api.calls.map((c) => [c.lines.split("\n").length, Boolean(c.test)])).toEqual([[23, false], [10, true], [10, true], [3, true]]);
    expect(api.calls.every((c) => c.allow_unencrypted === true && c.channel_ids?.[0] === "c1")).toBe(true);
    expect(rows.every((r) => r.test?.status === "up")).toBe(true);
  });

  it("waits out the rate limit and retries", async () => {
    const lines = pastedLines(pasted(2));
    const api = fakeAPI({ rateLimitFirst: true });
    const waits: number[] = [];
    const o = { allowUnencrypted: false, channelIDs: undefined };
    const rows = await testImport(await checkImport(lines, o, { send: api.send, sleep: noSleep }), lines, o,
      { send: api.send, sleep: (ms) => { waits.push(ms); return Promise.resolve(); } });
    expect(waits).toEqual([3000]);
    expect(rows.every((r) => r.test?.status === "up")).toBe(true);
  });
});

describe("saving an import", () => {
  const o = { allowUnencrypted: false, channelIDs: undefined, saveFailed: false };

  it("saves every line, ten per request", async () => {
    const lines = pastedLines(pasted(12));
    const api = fakeAPI();
    const out = await saveImport(lines, [], o, { send: api.send, sleep: noSleep, remove: () => Promise.resolve() });
    expect(out.kind).toBe("saved");
    expect(out.rows.filter((r) => r.id)).toHaveLength(12);
    expect(api.calls.map((c) => c.lines.split("\n").length)).toEqual([10, 2]);
  });

  it("removes what earlier requests saved when a later one saves nothing", async () => {
    const lines = pastedLines(pasted(15, [14]));
    const api = fakeAPI();
    const removed: string[] = [];
    const out = await saveImport(lines, [], o, {
      send: api.send, sleep: noSleep, remove: (id) => { removed.push(id); return Promise.resolve(); },
    });
    expect(out.kind).toBe("not-saved");
    expect(removed).toHaveLength(10);
    expect(out.rows.some((r) => r.id)).toBe(false);
  });

  it("saves failed lines only when asked", async () => {
    const lines = pastedLines(pasted(3, [2]));
    const out = await saveImport(lines, [], { ...o, saveFailed: true },
      { send: fakeAPI().send, sleep: noSleep, remove: () => Promise.resolve() });
    expect(out.kind).toBe("saved");
  });

  it("says which databases are left when a rollback fails", async () => {
    const lines = pastedLines(pasted(12));
    const api = fakeAPI({ failSaveOnCall: 2 });
    const out = await saveImport(lines, [], o, {
      send: api.send, sleep: noSleep, remove: (id) => (id === "id-3" ? Promise.reject(new Error("x")) : Promise.resolve()),
    });
    expect(out.kind).toBe("partial");
    expect(out.kind === "partial" ? out.left : []).toEqual(["db3"]);
  });
});

// -------------------------------------------------------------- overview ----

function inputs(over: Partial<Inputs> = {}): Inputs {
  return {
    nodes: [], services: { data: [], error: null }, containers: { data: [], error: null }, mounts: { data: [], error: null },
    ports: { data: [], error: null }, processes: { data: [], error: null }, cron: { data: undefined, error: null },
    collectors: undefined, health: undefined, runtime: undefined, ...over,
  };
}

describe("the Overview entry", () => {
  it("lists down databases under Attention required, linking to the Databases page", () => {
    const { findings, coverage } = computeFindings(inputs({ databases: { data: [db(), downDB()], error: null } }));
    const f = findings.find((x) => x.id === "databases-down");
    expect(f).toMatchObject({ severity: "critical", title: "1 database down", to: "/databases" });
    expect(f?.evidence).toEqual(["Cache · Cannot reach the host: nothing accepts connections on that port."]);
    expect(coverage).toContainEqual({ source: "Databases", ok: true });
  });

  it("renders in Attention required as a link to the Databases page", () => {
    const { findings, coverage } = computeFindings(inputs({ databases: { data: [downDB()], error: null } }));
    const client = new QueryClient();
    client.setQueryData(["auth", "me"], user());
    const html = renderToStaticMarkup(
      <QueryClientProvider client={client}>
        <MemoryRouter>
          <AuthProvider><AttentionRequired findings={findings} coverage={coverage} /></AuthProvider>
        </MemoryRouter>
      </QueryClientProvider>,
    );
    expect(html).toMatch(/href="\/databases"/);
    expect(html).toContain("1 database down");
    expect(html).toContain("Cache · Cannot reach the host");
  });

  it("says nothing when every database is up, and nothing at all without the page", () => {
    expect(computeFindings(inputs({ databases: { data: [db()], error: null } })).findings).toEqual([]);
    const without = computeFindings(inputs());
    expect(without.coverage.map((c) => c.source)).not.toContain("Databases");
  });

  it("reports databases it could not read", () => {
    const { coverage } = computeFindings(inputs({ databases: { data: [], error: new Error("x") } }));
    expect(coverage).toContainEqual({ source: "Databases", ok: false, reason: "database status not readable" });
  });
});

describe("mergeImportLines", () => {
  it("keeps no name for an invalid line, even if the API sent one", () => {
    const rows = mergeImportLines([], [{ number: 7, text: "secret" }], [{ line: 1, valid: false, error: "bad", name: "leak" }]);
    expect(rows).toEqual([{ number: 7, valid: false, error: "Bad." }]);
  });
});

const AUTH_ERR = { class: "auth", message: "Login failed: check the username and password.", level: "warning" };

function beat(i: number, over: Partial<DatabaseHeartbeat> = {}): DatabaseHeartbeat {
  return {
    time: new Date(Date.UTC(2026, 11, 20, 9, i)).toISOString(),
    status: "up", pending: false, latency_ms: 10 + i, error: null, ...over,
  };
}

const mixedBeats = [
  beat(1),
  beat(2, { pending: true, latency_ms: null, error: AUTH_ERR }),
  beat(3, { status: "down", latency_ms: null, error: AUTH_ERR }),
  beat(4, { status: "unknown", latency_ms: null, error: { class: "connect", message: "Cannot reach the host.", level: "critical" } }),
  beat(5),
];

describe("the heartbeat bar", () => {
  it("colours each check: green up, amber rechecking, red down, grey unknown", () => {
    expect(mixedBeats.map(beatTone)).toEqual(["up", "pending", "down", "unknown", "up"]);
    const html = renderToStaticMarkup(<DatabaseHeartbeatBar beats={mixedBeats} />);
    const blocks = [...html.matchAll(/data-beat="(\w+)"[^>]*class="[^"]*(bg-[\w/-]+)"/g)].map((m) => `${m[1]}:${m[2]}`);
    expect(blocks).toEqual(["up:bg-success", "pending:bg-warning", "down:bg-danger", "unknown:bg-text-muted/40", "up:bg-success"]);
  });

  it("pads to the slot count and keeps only the newest checks", () => {
    const pad = (html: string) => (html.match(/rounded-sm bg-surface-hover/g) ?? []).length;
    expect(pad(renderToStaticMarkup(<DatabaseHeartbeatBar beats={mixedBeats} />))).toBe(25);
    const many = Array.from({ length: 40 }, (_, i) => beat(i));
    const html = renderToStaticMarkup(<DatabaseHeartbeatBar beats={many} />);
    expect((html.match(/data-beat=/g) ?? []).length).toBe(30);
    expect(html).not.toContain(`${10 + 9} ms`);
    expect(html).toContain(`${10 + 39} ms`);
  });

  it("explains each check in plain words", () => {
    const t = (iso: string) => iso.slice(11, 16);
    expect(mixedBeats.map((b) => describeBeat(b, t))).toEqual([
      "09:01 · Up · 11 ms",
      "09:02 · Failed, rechecking · Login failed: check the username and password.",
      "09:03 · Down · Login failed: check the username and password.",
      "09:04 · Unknown: Atlas could not judge this check",
      "09:05 · Up · 15 ms",
    ]);
    expect(beatsSummary(mixedBeats)).toBe("Last 5 checks: 2 up, 1 down, 1 failed and rechecked, 1 unknown");
    expect(beatsSummary([])).toBe("No checks yet");
    expect(renderToStaticMarkup(<DatabaseHeartbeatBar beats={[]} />)).toContain('aria-label="No checks yet"');
  });

  it("appears on every row of the table", () => {
    const html = renderPage(user(), list([db({ heartbeats: mixedBeats }), downDB()]));
    expect(html).toContain("Recent checks");
    expect(html).toContain('aria-label="Last 5 checks: 2 up, 1 down, 1 failed and rechecked, 1 unknown"');
    expect(html).toContain('aria-label="No checks yet"');
  });
});

describe("the detail panel", () => {
  const history: DatabaseHistoryResponse = { database_id: "d1", uptime_24h: 99.5, uptime_7d: 97.25, uptime_30d: null };
  const events: DatabaseEventsResponse = {
    database_id: "d1",
    events: [
      { id: "e2", time: "2026-12-20T09:05:00Z", kind: "up", error: null, duration_seconds: 120 },
      { id: "e1", time: "2026-12-20T09:03:00Z", kind: "down", error: AUTH_ERR, duration_seconds: null },
    ],
  };

  function renderDetail(seed: { beats?: DatabaseHeartbeat[]; history?: DatabaseHistoryResponse; events?: DatabaseEventsResponse }) {
    const client = new QueryClient({ defaultOptions: { queries: { retryOnMount: false, staleTime: Infinity } } });
    if (seed.beats) client.setQueryData(databaseKeys.heartbeats("d1"), { database_id: "d1", heartbeats: seed.beats });
    if (seed.history) client.setQueryData(databaseKeys.history("d1"), seed.history);
    if (seed.events) client.setQueryData(databaseKeys.events("d1"), seed.events);
    return renderToStaticMarkup(
      <QueryClientProvider client={client}>
        <DatabaseDetail database={db()} onClose={() => undefined} />
      </QueryClientProvider>,
    );
  }

  it("shows uptime, a 90-check bar and the recent events", () => {
    const html = renderDetail({ beats: mixedBeats, history, events });
    expect(html).toMatch(/24 hours.*99\.50%.*7 days.*97\.25%.*30 days.*—/s);
    expect(html).toContain("Last 90 checks");
    expect((html.match(/rounded-sm bg-surface-hover/g) ?? []).length).toBe(85);
    expect(html).toMatch(/Recovered.*after 2m.*Went down.*Login failed/s);
  });

  it("says when it has never gone down, and waits while loading", () => {
    const quiet = renderDetail({ beats: [], history, events: { database_id: "d1", events: [] } });
    expect(quiet).toContain("It has not gone down yet");
    const loading = renderDetail({});
    expect(loading).toContain("Uptime");
    expect(loading).not.toContain("99.50%");
  });

  it("never shows a credential", () => {
    const html = renderDetail({ beats: mixedBeats, history, events });
    for (const s of SECRETS) expect(html).not.toContain(s);
  });
});
