import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderToStaticMarkup } from "react-dom/server";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";
import { revealSecret, revokeSecret, uploadSecret, RevealInterruptedError } from "../../api/client";
import { secretKeys } from "../../api/queries";
import type { CurrentUser, UserAccessResponse, ListSecretHistoryResponse, ListSecretsResponse, SecretConfig, SecretShare } from "../../api/types";
import { AuthProvider } from "../../auth/AuthContext";
import { ToastProvider } from "../../components/Toast";
import { canSeeNavPage } from "../../shell/pageAccess";
import { NAV_PAGES } from "../../shell/pages";
import { App } from "../../App";
import { ALL_PAGES, FLEET, diff, toDraft } from "../accessEditor";
import { SecretsPage } from "../SecretsPage";
import { InboxTable, SentTable } from "./SecretTables";
import { ReviewList } from "./SendSecretModal";
import { NO_EXTRAS, checkPick, sentRows } from "./secretShareModel";

vi.mock("../../shell/useTheme", () => ({ useTheme: () => ({ theme: "dark", toggle: () => undefined }) }));
vi.mock("../../shell/Topbar", () => ({ Topbar: () => null }));

const CONFIG: SecretConfig = {
  enabled: true, max_bytes: 5 << 20, max_entries: 256, max_depth: 8, max_path_bytes: 255,
  ttl_hours: [1, 24, 72, 168], default_ttl_hours: 24,
};

const share = (over: Partial<SecretShare> = {}): SecretShare => ({
  id: "s1", sender_user_id: "u2", sender_username: "dana", recipient_user_id: "u1", recipient_username: "someone",
  kind: "file", name: "deploy.env", entry_count: 1, content_bytes: 2048, risky_type: false,
  created_at: "2026-12-20T10:00:00Z", expires_at: "2026-12-21T10:00:00Z", ...over,
});

function user(over: Partial<CurrentUser> = {}): CurrentUser {
  return {
    user_id: "u1", username: "someone", can_manage_users: false, is_superadmin: false, can_manage_notifications: false,
    can_enroll_fleet: false, can_share_secrets: true, page_access: [], ...over,
  };
}

function renderPage(config: SecretConfig, data: { inbox?: ListSecretsResponse; sent?: ListSecretsResponse; history?: ListSecretHistoryResponse } = {}) {
  const client = new QueryClient({ defaultOptions: { queries: { retryOnMount: false, staleTime: Infinity, enabled: false } } });
  client.setQueryData(["auth", "me"], user());
  client.setQueryData(secretKeys.config, config);
  client.setQueryData(secretKeys.recipients, { recipients: [{ user_id: "u2", username: "dana" }] });
  client.setQueryData(secretKeys.inbox, data.inbox ?? { secrets: [] });
  client.setQueryData(secretKeys.sent, data.sent ?? { secrets: [] });
  client.setQueryData(secretKeys.history, data.history ?? { history: [] });
  return renderToStaticMarkup(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={["/secrets"]}>
        <AuthProvider><ToastProvider><SecretsPage /></ToastProvider></AuthProvider>
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

function renderApp(me: CurrentUser, path: string): string {
  const client = new QueryClient();
  client.setQueryData(["auth", "me"], me);
  return renderToStaticMarkup(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[path]}>
        <AuthProvider><ToastProvider><App /></ToastProvider></AuthProvider>
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

const main = (html: string) => /<main[^>]*>(.*)<\/main>/s.exec(html)?.[1] ?? "";

describe("Secrets page", () => {
  it("says calmly when sharing is not set up, with no tabs", () => {
    const html = renderPage({ ...CONFIG, enabled: false });
    expect(html).toContain("Secret sharing is not set up yet");
    expect(html).not.toContain("role=\"tablist\"");
    expect(html).not.toContain("Send a secret");
  });

  it("shows the inbox with its tabs and the send button", () => {
    const html = renderPage(CONFIG, { inbox: { secrets: [share({ risky_type: true, name: "setup.exe" })] } });
    expect(html).toContain("Inbox");
    expect(html).toContain("Sent");
    expect(html).toContain("Send a secret");
    expect(html).toContain("setup.exe");
    expect(html).toContain("Can run programs");
    expect(html).toContain("Reveal and download");
  });

  it("is in the Monitor nav for anyone who can share secrets, with no page access at all", () => {
    const nav = NAV_PAGES.find((p) => p.to === "/secrets");
    expect(nav).toMatchObject({ label: "Secrets", section: "Monitor", flag: "can_share_secrets" });
    expect(nav?.page).toBeUndefined();
    if (!nav) return;
    const viewer = user({ page_access: [] });
    expect(canSeeNavPage(viewer, nav)).toBe(true);
    expect(canSeeNavPage(user({ can_share_secrets: false, page_access: [{ page: "secrets", fleet_wide: true }] }), nav)).toBe(false);
    expect(renderApp(viewer, "/")).toContain('href="/secrets"');
    expect(renderApp(user({ can_share_secrets: false }), "/")).not.toContain('href="/secrets"');
  });

  it("is routable for can_share_secrets alone", () => {
    expect(main(renderApp(user({ page_access: [] }), "/secrets"))).toContain("animate-pulse");
    expect(main(renderApp(user({ can_share_secrets: false }), "/secrets"))).not.toContain("animate-pulse");
  });

  it("is no longer an assignable page, and an old grant is removed with a reason", () => {
    expect(ALL_PAGES).not.toContain("secrets");
    const at = "2026-12-20T10:00:00Z";
    const server: UserAccessResponse = {
      version: "v1", roles: [{ id: "g1", role: "viewer", fleet_wide: true, granted_at: at }],
      pages: [{ id: "p1", page: "secrets", fleet_wide: true, granted_at: at }], bundles: [],
    };
    const changes = diff(server, toDraft(server));
    expect(changes).toEqual([{ op: "revoke", kind: "page", row: FLEET, value: "secrets", removedBecause: "this page no longer needs access" }]);
  });
});

describe("tables", () => {
  const now = Date.parse("2026-12-20T12:00:00Z");

  it("inbox rows: from, name, what, size, expiry", () => {
    const html = renderToStaticMarkup(
      <InboxTable now={now} onReveal={() => undefined} secrets={[share(), share({ id: "s2", kind: "archive", name: "keys.zip", entry_count: 3 })]} />,
    );
    expect(html).toContain("dana");
    expect(html).toContain("deploy.env");
    expect(html).toContain("File");
    expect(html).toContain("Folder with 3 files");
    expect(html).toContain("2.0 KiB");
    expect(html).toContain("in 22 hours");
    expect(html).not.toContain("Can run programs");
  });

  it("sent rows: Cancel only while waiting, and no name once ended", () => {
    const rows = sentRows(
      [share({ id: "w", sender_user_id: "u1", recipient_username: "dana", name: "waiting.env" })],
      [
        { share_id: "o", action: "created", actor_user_id: "u1", sender_user_id: "u1", recipient_user_id: "u2", kind: "file", entry_count: 1, content_bytes: 9, expires_at: "2026-12-21T10:00:00Z", at: "2026-12-19T10:00:00Z" },
        { share_id: "o", action: "revealed", actor_user_id: "u2", sender_user_id: "u1", recipient_user_id: "u2", kind: "file", entry_count: 1, content_bytes: 9, expires_at: "2026-12-21T10:00:00Z", at: "2026-12-19T11:00:00Z" },
      ],
      "u1",
      new Map([["u2", "dana"]]),
    );
    const html = renderToStaticMarkup(<SentTable now={now} rows={rows} onCancel={() => undefined} />);
    expect(html).toContain("waiting.env");
    expect(html).toContain("Waiting");
    expect(html).toContain("Opened");
    expect(html.match(/>Cancel</g)).toHaveLength(1);
    const opened = html.slice(html.indexOf('data-status="opened"'));
    expect(opened).not.toContain("waiting.env");
  });
});

describe("review list", () => {
  it("shows hidden files as included, the size against the limit, and problems", () => {
    const picked = {
      files: [
        { path: ".env", size: 30, file: new Blob([]) },
        { path: "config/app.yaml", size: 0, file: new Blob([]) },
      ],
      source: { kind: "folder" as const, name: "deploy" },
      extras: NO_EXTRAS,
    };
    const html = renderToStaticMarkup(<ReviewList picked={picked} problems={checkPick(picked.files, picked.extras, CONFIG)} limits={CONFIG} />);
    expect(html).toContain("deploy.zip");
    expect(html).toContain(".env");
    expect(html).toContain("hidden, included");
    expect(html).toContain("30 B of 5.0 MiB");
    expect(html).toContain("Empty, nothing inside");
  });
});

describe("client", () => {
  afterEach(() => { vi.unstubAllGlobals(); });

  it("uploads raw bytes with the details in headers, never the URL", async () => {
    const fetchMock = vi.fn().mockResolvedValue(new Response(JSON.stringify(share()), { status: 201 }));
    vi.stubGlobal("fetch", fetchMock);
    const body = new Uint8Array([1, 2, 3]);
    await uploadSecret({ recipientID: "u2", kind: "archive", ttlHours: 72, name: "déploy keys.zip", body });
    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(url).toBe("/api/v1/secrets");
    expect(init.method).toBe("POST");
    expect(init.body).toBe(body);
    expect(init.headers).toMatchObject({
      "X-Atlas-Request": "1",
      "Content-Type": "application/octet-stream",
      "X-Atlas-Secret-Recipient": "u2",
      "X-Atlas-Secret-Kind": "archive",
      "X-Atlas-Secret-TTL-Hours": "72",
      "X-Atlas-Secret-Name": "d%C3%A9ploy%20keys.zip",
    });
  });

  it("reveals with POST and returns an octet-stream blob", async () => {
    const fetchMock = vi.fn().mockResolvedValue(new Response("FAKE", { status: 200, headers: { "Content-Type": "text/html" } }));
    vi.stubGlobal("fetch", fetchMock);
    const blob = await revealSecret("s/1");
    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(url).toBe("/api/v1/secrets/s%2F1/reveal");
    expect(init.method).toBe("POST");
    expect(init.headers).toMatchObject({ "X-Atlas-Request": "1" });
    expect(blob.type).toBe("application/octet-stream");
    expect(await blob.text()).toBe("FAKE");
  });

  it("treats a lost connection during reveal as possibly deleted", async () => {
    vi.stubGlobal("fetch", vi.fn().mockRejectedValue(new TypeError("network down")));
    await expect(revealSecret("s1")).rejects.toBeInstanceOf(RevealInterruptedError);
  });

  it("revokes with DELETE and the request header", async () => {
    const fetchMock = vi.fn().mockResolvedValue(new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetchMock);
    await revokeSecret("s1");
    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(url).toBe("/api/v1/secrets/s1");
    expect(init.method).toBe("DELETE");
    expect(init.headers).toMatchObject({ "X-Atlas-Request": "1" });
  });
});
