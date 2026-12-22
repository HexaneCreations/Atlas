import type {
  ApiErrorBody,
  ApiErrorResponse,
  AssignRoleAccessRequest,
  CreateInstallCommandRequest,
  CreateInstallCommandResponse,
  CreateUserRequest,
  CreateUserResponse,
  CurrentUser,
  Database,
  DatabaseEventsResponse,
  DatabaseHeartbeatsResponse,
  DatabaseHistoryResponse,
  DatabaseImportRequest,
  DatabaseImportResponse,
  DatabaseRequest,
  DatabaseTestResponse,
  ListDatabasesResponse,
  ErrorCode,
  GrantPageAccessRequest,
  GrantRoleRequest,
  ListInstallCommandsResponse,
  ListMonitorAlertRulesResponse,
  ListMonitorsResponse,
  Monitor,
  MonitorChannelsResponse,
  MonitorMuteResponse,
  MonitorDetail,
  MonitorEventsResponse,
  MonitorGroup,
  MonitorGroupRequest,
  MonitorHeartbeatsResponse,
  MonitorRequest,
  ListNodeAlertRulesResponse,
  ListNotificationChannelsResponse,
  ListNotificationDeliveriesResponse,
  ListRoleAccessResponse,
  ListUserAuditResponse,
  ListUserPageAccessResponse,
  ListUsersResponse,
  ListSecretHistoryResponse,
  ListSecretRecipientsResponse,
  ListSecretsResponse,
  MuteNodeRequest,
  NodeAlertRule,
  NodeAlertsResponse,
  NodeThresholdsBody,
  GlobalAlertRule,
  GlobalThresholdsBody,
  ListGlobalAlertRulesResponse,
  NotificationChannel,
  NotificationChannelRequest,
  PutUserAccessRequest,
  PutUserAccessResponse,
  ResetPasswordResponse,
  SecretConfig,
  SecretKind,
  SecretShare,
  TestNotificationDraftRequest,
  TestMonitorRequest,
  TestMonitorResponse,
  TestNotificationResponse,
  NotificationSampleType,
  NotificationTestFireType,
  TestFireResponse,
  UserAccessResponse,
} from "./types";

/**
 * The single HTTP client for the Atlas API.
 *
 * Every request goes through here so that error handling exists in one place.
 * Because the server returns one error envelope for every failure — including
 * router-level 404s and 405s — the client can turn any failed response into
 * the same [ApiError], and a caller never has to distinguish "the endpoint
 * failed" from "the request never reached an endpoint".
 *
 * apiGet remains the only verb for monitored-infrastructure data — Atlas is
 * read-only toward what it observes, and this client makes that guarantee
 * visible by offering no write verb for it. The /auth, /users, /notifications
 * and node-mute functions below are the deliberate exception: they write to
 * Atlas's own control-plane state — sessions, the human-user accounts and
 * roles that govern access to Atlas itself, and who is notified of what —
 * never to a monitored host.
 */

/** Base path for version 1. Requests are same-origin; see vite.config.ts. */
const API_BASE = "/api/v1";

/** An error returned by the Atlas API, carrying its stable code. */
export class ApiError extends Error {
  readonly code: ErrorCode;
  readonly status: number;
  readonly details: Record<string, unknown> | undefined;
  /** Quote this in a bug report to find the exact server-side request. */
  readonly requestId: string | undefined;
  /** From Retry-After, on a rate-limited response. */
  readonly retryAfterSeconds: number | undefined;

  constructor(status: number, body: ApiErrorBody, retryAfterSeconds?: number) {
    super(body.message);
    this.name = "ApiError";
    this.status = status;
    this.code = body.code;
    this.details = body.details;
    this.requestId = body.request_id;
    this.retryAfterSeconds = retryAfterSeconds;
  }

  /**
   * Whether retrying might succeed. A dependency that is temporarily down or
   * a request that timed out are worth another attempt; a malformed request
   * or a missing resource never is.
   */
  get retryable(): boolean {
    return (
      this.code === "unavailable" ||
      this.code === "deadline_exceeded" ||
      this.code === "rate_limited"
    );
  }
}

/**
 * For a `not_implemented` inventory error, says whether the gap is local
 * ("this host has no Docker / no systemd / no readable crontab") or remote
 * ("this node is reached through an agent that does not report this
 * subject"). Returns undefined for anything that is not a `not_implemented`
 * ApiError. Backed by `details.reason`, set on the server in
 * internal/api/v1/{inventory,containers,remote_inventory}.go.
 */
export function inventoryGapKind(error: unknown): "local" | "agent" | undefined {
  if (!(error instanceof ApiError) || error.code !== "not_implemented") return undefined;
  return error.details?.reason === "agent_no_subject" ? "agent" : "local";
}

/** Raised when the server could not be reached at all. */
export class NetworkError extends Error {
  constructor(cause: unknown) {
    super("Could not reach Atlas. It may be restarting, or the network path may be down.");
    this.name = "NetworkError";
    this.cause = cause;
  }
}

interface RequestOptions {
  signal?: AbortSignal | undefined;
}

/**
 * Performs a GET against the Atlas API and decodes the result.
 *
 * Atlas is read-only, so this client offers no write verb. That is not an
 * oversight to be filled in later: the API answers any write with 405, and a
 * client that cannot express one makes the guarantee visible in the frontend
 * as well as the backend.
 */
export async function apiGet<T>(path: string, options: RequestOptions = {}): Promise<T> {
  const url = path.startsWith("/api/") ? path : `${API_BASE}${path}`;

  let response: Response;
  try {
    response = await fetch(url, {
      method: "GET",
      headers: { Accept: "application/json" },
      // Atlas serves the frontend from its own origin, so credentials are
      // same-origin by default and no cross-origin exception is needed.
      credentials: "same-origin",
      ...(options.signal ? { signal: options.signal } : {}),
    });
  } catch (cause) {
    // An aborted request is a caller decision, not a failure to report.
    if (cause instanceof DOMException && cause.name === "AbortError") {
      throw cause;
    }
    throw new NetworkError(cause);
  }

  if (!response.ok) {
    throw await toApiError(response);
  }

  return (await response.json()) as T;
}

/**
 * Converts a failed response into an ApiError.
 *
 * A response that is not the expected envelope — a proxy's HTML error page, a
 * gateway timeout from infrastructure in front of Atlas — still has to become
 * an ApiError, or the UI would show "unexpected token < in JSON" to an
 * operator who needs to know the gateway is down.
 */
async function toApiError(response: Response): Promise<ApiError> {
  try {
    // Parsed as unknown and narrowed, not asserted. The body is untrusted
    // input: an asserted type would let a proxy's error page flow through as
    // if it were an Atlas envelope, and fail later at a confusing place.
    const body: unknown = await response.json();
    if (isApiErrorResponse(body)) {
      return new ApiError(response.status, body.error, retryAfter(response));
    }
  } catch {
    // Fall through to the synthesised error below.
  }

  return new ApiError(response.status, {
    code: response.status >= 500 ? "unavailable" : "invalid_argument",
    message: `Atlas returned ${response.status} ${response.statusText || ""}`.trim(),
  });
}

function retryAfter(response: Response): number | undefined {
  const seconds = Number(response.headers.get("Retry-After"));
  return seconds > 0 ? seconds : undefined;
}

/** Narrows an untrusted JSON body to Atlas's error envelope. */
function isApiErrorResponse(value: unknown): value is ApiErrorResponse {
  if (typeof value !== "object" || value === null || !("error" in value)) {
    return false;
  }
  const { error } = value;
  return (
    typeof error === "object" &&
    error !== null &&
    "code" in error &&
    typeof error.code === "string" &&
    "message" in error &&
    typeof error.message === "string"
  );
}

/**
 * Logs in with a username and password, and returns the authenticated
 * principal on success. The server sets the session cookie on the response;
 * this function never sees or handles the cookie itself, since it is
 * HttpOnly by design.
 */
export async function login(username: string, password: string): Promise<CurrentUser> {
  const response = await fetch(`${API_BASE}/auth/login`, {
    method: "POST",
    headers: { "Content-Type": "application/json", Accept: "application/json" },
    credentials: "same-origin",
    body: JSON.stringify({ username, password }),
  });
  if (!response.ok) {
    throw await toApiError(response);
  }
  return (await response.json()) as CurrentUser;
}

/**
 * Logs out. Succeeds even with no active session — the caller's intent
 * ("I am logged out") holds either way, mirroring the server's own
 * idempotent revoke.
 */
export async function logout(): Promise<void> {
  await fetch(`${API_BASE}/auth/logout`, { method: "POST", credentials: "same-origin" });
}

/**
 * Fetches the authenticated caller, or throws an [ApiError] with code
 * "unauthenticated" if there is none. This is how the app learns its own
 * login state on load: the session cookie is HttpOnly, so the frontend
 * cannot read it directly and must ask the server.
 */
export async function fetchCurrentUser(signal?: AbortSignal): Promise<CurrentUser> {
  return apiGet<CurrentUser>("/auth/me", signal ? { signal } : {});
}

/**
 * Performs a write against the Atlas API and returns the raw response —
 * shared plumbing for the named functions below, each of which stays the
 * exported, self-describing unit a caller reaches for (createUser,
 * disableUser, …) rather than a generic verb a caller could point at
 * anything.
 */
async function request(path: string, init: RequestInit): Promise<Response> {
  let response: Response;
  try {
    response = await fetch(`${API_BASE}${path}`, { credentials: "same-origin", ...init });
  } catch (cause) {
    if (cause instanceof DOMException && cause.name === "AbortError") {
      throw cause;
    }
    throw new NetworkError(cause);
  }
  if (!response.ok) {
    throw await toApiError(response);
  }
  return response;
}

const JSON_HEADERS = { "Content-Type": "application/json", Accept: "application/json" };

/** Every user Atlas knows about, with their current active role grants. */
export async function fetchUsers(signal?: AbortSignal): Promise<ListUsersResponse> {
  return apiGet<ListUsersResponse>("/users", signal ? { signal } : {});
}

/** Creates a user. The server always generates the password — there is no
 *  field for the caller to supply one — and returns it exactly once. */
export async function createUser(body: CreateUserRequest): Promise<CreateUserResponse> {
  const response = await request("/users", { method: "POST", headers: JSON_HEADERS, body: JSON.stringify(body) });
  return (await response.json()) as CreateUserResponse;
}

/** One user's access as the access editor sees it, with the version a save
 *  must send back. */
export async function fetchUserAccess(userID: string, signal?: AbortSignal): Promise<UserAccessResponse> {
  return apiGet<UserAccessResponse>(`/users/${encodeURIComponent(userID)}/access`, signal ? { signal } : {});
}

/** Replaces one user's editable access in a single transaction. */
export async function putUserAccess(userID: string, body: PutUserAccessRequest): Promise<PutUserAccessResponse> {
  const response = await request(`/users/${encodeURIComponent(userID)}/access`, {
    method: "PUT",
    headers: JSON_HEADERS,
    body: JSON.stringify(body),
  });
  return (await response.json()) as PutUserAccessResponse;
}

/** Grants a role to a user, scoped to one node or fleet-wide. */
export async function grantRole(userID: string, body: GrantRoleRequest): Promise<void> {
  await request(`/users/${encodeURIComponent(userID)}/grants`, {
    method: "POST",
    headers: JSON_HEADERS,
    body: JSON.stringify(body),
  });
}

/** Revokes one specific grant, by its own id — a user may hold several. */
export async function revokeRole(userID: string, grantID: string): Promise<void> {
  await request(`/users/${encodeURIComponent(userID)}/grants/${encodeURIComponent(grantID)}`, {
    method: "DELETE",
  });
}

/** Prevents a user from authenticating and ends their active sessions. */
export async function disableUser(userID: string): Promise<void> {
  await request(`/users/${encodeURIComponent(userID)}/disable`, { method: "POST" });
}

/** Reverses [disableUser]. */
export async function enableUser(userID: string): Promise<void> {
  await request(`/users/${encodeURIComponent(userID)}/enable`, { method: "POST" });
}

/** Invalidates a user's current password and issues a new, generated one. */
export async function resetPassword(userID: string): Promise<ResetPasswordResponse> {
  const response = await request(`/users/${encodeURIComponent(userID)}/reset-password`, { method: "POST" });
  return (await response.json()) as ResetPasswordResponse;
}

/** Terminates every session a user currently holds, without disabling the
 *  account — they can log back in immediately. */
export async function forceLogout(userID: string): Promise<void> {
  await request(`/users/${encodeURIComponent(userID)}/force-logout`, { method: "POST" });
}

/** One user's recorded activity: every grant, revoke, disable, enable,
 *  reset-password and force-logout taken against their account. */
export async function fetchUserAudit(userID: string, signal?: AbortSignal): Promise<ListUserAuditResponse> {
  return apiGet<ListUserAuditResponse>(`/users/${encodeURIComponent(userID)}/audit`, signal ? { signal } : {});
}

// ------------------------------------------------- Admin: Page Access ----
//
// The page-visibility axis (internal/core/pageauthz), managed alongside role
// grants on the same admin Users page. Bundle *definitions* are CLI-only;
// only assigning an existing bundle and granting a page directly are here.

/** Every defined RoleAccess bundle and the pages it carries — for the
 *  assign-bundle picker. */
export async function fetchRoleAccessDefinitions(signal?: AbortSignal): Promise<ListRoleAccessResponse> {
  return apiGet<ListRoleAccessResponse>("/role-access", signal ? { signal } : {});
}

/** One user's full page-access picture: active bundle assignments and
 *  active direct page grants. */
export async function fetchUserPageAccess(
  userID: string,
  signal?: AbortSignal,
): Promise<ListUserPageAccessResponse> {
  return apiGet<ListUserPageAccessResponse>(
    `/users/${encodeURIComponent(userID)}/page-access`,
    signal ? { signal } : {},
  );
}

/** Grants a user direct access to one page, scoped to a node or fleet-wide.
 *  Refused by the server when an assigned bundle already covers it. */
export async function grantPageAccess(userID: string, body: GrantPageAccessRequest): Promise<void> {
  await request(`/users/${encodeURIComponent(userID)}/page-access`, {
    method: "POST",
    headers: JSON_HEADERS,
    body: JSON.stringify(body),
  });
}

/** Revokes one direct page grant by its own id. */
export async function revokePageAccess(userID: string, grantID: string): Promise<void> {
  await request(`/users/${encodeURIComponent(userID)}/page-access/${encodeURIComponent(grantID)}`, {
    method: "DELETE",
  });
}

/** Assigns an existing RoleAccess bundle to a user, scoped to a node or
 *  fleet-wide. */
export async function assignRoleAccess(userID: string, body: AssignRoleAccessRequest): Promise<void> {
  await request(`/users/${encodeURIComponent(userID)}/role-access`, {
    method: "POST",
    headers: JSON_HEADERS,
    body: JSON.stringify(body),
  });
}

/** Revokes one RoleAccess bundle assignment by its own id. */
export async function revokeRoleAccess(userID: string, assignmentID: string): Promise<void> {
  await request(`/users/${encodeURIComponent(userID)}/role-access/${encodeURIComponent(assignmentID)}`, {
    method: "DELETE",
  });
}

// --------------------------------------------------------- Notifications ----

export async function fetchNotificationChannels(signal?: AbortSignal): Promise<ListNotificationChannelsResponse> {
  return apiGet<ListNotificationChannelsResponse>("/notifications/channels", signal ? { signal } : {});
}

export async function createNotificationChannel(body: NotificationChannelRequest): Promise<NotificationChannel> {
  const response = await request("/notifications/channels", {
    method: "POST",
    headers: JSON_HEADERS,
    body: JSON.stringify(body),
  });
  return (await response.json()) as NotificationChannel;
}

export async function updateNotificationChannel(
  channelID: string,
  body: NotificationChannelRequest,
): Promise<NotificationChannel> {
  const response = await request(`/notifications/channels/${encodeURIComponent(channelID)}`, {
    method: "PUT",
    headers: JSON_HEADERS,
    body: JSON.stringify(body),
  });
  return (await response.json()) as NotificationChannel;
}

export async function deleteNotificationChannel(channelID: string): Promise<void> {
  await request(`/notifications/channels/${encodeURIComponent(channelID)}`, { method: "DELETE" });
}

/** Sends a test through a channel as it is being edited. Nothing is stored. */
export async function testNotificationDraft(body: TestNotificationDraftRequest): Promise<TestNotificationResponse> {
  const response = await request("/notifications/channels/test", {
    method: "POST",
    headers: JSON_HEADERS,
    body: JSON.stringify(body),
  });
  return (await response.json()) as TestNotificationResponse;
}

/** Sends one sample card, fixed fake data, to a saved Teams channel. */
export async function sendNotificationSample(
  channelID: string,
  type: NotificationSampleType,
): Promise<TestNotificationResponse> {
  return sendJSON<TestNotificationResponse>(
    `/notifications/channels/${encodeURIComponent(channelID)}/sample`,
    "POST",
    { type },
  );
}

/** Runs a synthetic alert through the real pipeline to one saved Teams
 *  channel: it fires now and recovers on its own. */
export async function startNotificationTestFire(
  channelID: string,
  type: NotificationTestFireType,
): Promise<TestFireResponse> {
  return sendJSON<TestFireResponse>(
    `/notifications/channels/${encodeURIComponent(channelID)}/test-fire`,
    "POST",
    { type },
  );
}

export async function fetchNotificationDeliveries(
  limit: number,
  signal?: AbortSignal,
): Promise<ListNotificationDeliveriesResponse> {
  return apiGet<ListNotificationDeliveriesResponse>(
    `/notifications/deliveries?limit=${limit}`,
    signal ? { signal } : {},
  );
}

/** Mutes a node's alerts, replacing any mute it already has. */
export async function muteNodeAlerts(nodeID: string, body: MuteNodeRequest): Promise<NodeAlertsResponse> {
  const response = await request(`/nodes/${encodeURIComponent(nodeID)}/alerts-mute`, {
    method: "PUT",
    headers: JSON_HEADERS,
    body: JSON.stringify(body),
  });
  return (await response.json()) as NodeAlertsResponse;
}

export async function unmuteNodeAlerts(nodeID: string): Promise<void> {
  await request(`/nodes/${encodeURIComponent(nodeID)}/alerts-mute`, { method: "DELETE" });
}

/** Archives a node: no alerts, out of fleet status, history kept. */
export async function archiveNode(nodeID: string): Promise<NodeAlertsResponse> {
  const response = await request(`/nodes/${encodeURIComponent(nodeID)}/archive`, { method: "POST" });
  return (await response.json()) as NodeAlertsResponse;
}

export async function unarchiveNode(nodeID: string): Promise<void> {
  await request(`/nodes/${encodeURIComponent(nodeID)}/archive`, { method: "DELETE" });
}

const alertRulesPath = (nodeID: string) => `/nodes/${encodeURIComponent(nodeID)}/alert-rules`;

export async function fetchNodeAlertRules(nodeID: string, signal?: AbortSignal): Promise<ListNodeAlertRulesResponse> {
  return apiGet<ListNodeAlertRulesResponse>(alertRulesPath(nodeID), signal ? { signal } : {});
}

export async function setNodeAlertRule(nodeID: string, key: string, enabled: boolean): Promise<NodeAlertRule> {
  const response = await request(`${alertRulesPath(nodeID)}/${encodeURIComponent(key)}`, {
    method: "PUT",
    headers: JSON_HEADERS,
    body: JSON.stringify({ enabled }),
  });
  return (await response.json()) as NodeAlertRule;
}

export async function resetNodeAlertRule(nodeID: string, key: string): Promise<void> {
  await request(`${alertRulesPath(nodeID)}/${encodeURIComponent(key)}`, { method: "DELETE" });
}

/** Replaces a memory or disk rule's custom thresholds on a node; null fields inherit. */
export async function setNodeAlertRuleThresholds(nodeID: string, key: string, body: NodeThresholdsBody): Promise<NodeAlertRule> {
  const response = await request(`${alertRulesPath(nodeID)}/${encodeURIComponent(key)}`, {
    method: "PUT",
    headers: JSON_HEADERS,
    body: JSON.stringify(body),
  });
  return (await response.json()) as NodeAlertRule;
}

/** Makes a rule's thresholds on a node inherit the default again. */
export async function resetNodeAlertRuleThresholds(nodeID: string, key: string): Promise<void> {
  await request(`${alertRulesPath(nodeID)}/${encodeURIComponent(key)}?part=thresholds`, { method: "DELETE" });
}

export async function fetchGlobalAlertRules(signal?: AbortSignal): Promise<ListGlobalAlertRulesResponse> {
  return apiGet<ListGlobalAlertRulesResponse>("/notifications/rules", signal ? { signal } : {});
}

export async function setGlobalAlertRule(key: string, body: GlobalThresholdsBody): Promise<GlobalAlertRule> {
  const response = await request(`/notifications/rules/${encodeURIComponent(key)}`, {
    method: "PUT",
    headers: JSON_HEADERS,
    body: JSON.stringify(body),
  });
  return (await response.json()) as GlobalAlertRule;
}

// ------------------------------------------------------ Website monitors ----

const monitorPath = (id: string) => `/monitors/${encodeURIComponent(id)}`;
const groupPath = (id: string) => `/monitor-groups/${encodeURIComponent(id)}`;

async function sendJSON<T>(path: string, method: string, body: unknown): Promise<T> {
  const response = await request(path, { method, headers: JSON_HEADERS, body: JSON.stringify(body) });
  return (await response.json()) as T;
}

export async function fetchMonitors(signal?: AbortSignal): Promise<ListMonitorsResponse> {
  return apiGet<ListMonitorsResponse>("/monitors", signal ? { signal } : {});
}

export async function fetchMonitor(id: string, signal?: AbortSignal): Promise<MonitorDetail> {
  return apiGet<MonitorDetail>(monitorPath(id), signal ? { signal } : {});
}

/** Raw checks since `since`, oldest first. */
export async function fetchMonitorHeartbeats(id: string, since: string, signal?: AbortSignal): Promise<MonitorHeartbeatsResponse> {
  return apiGet<MonitorHeartbeatsResponse>(
    `${monitorPath(id)}/heartbeats?since=${encodeURIComponent(since)}&limit=2000`,
    signal ? { signal } : {},
  );
}

export async function fetchMonitorEvents(id: string, signal?: AbortSignal): Promise<MonitorEventsResponse> {
  return apiGet<MonitorEventsResponse>(`${monitorPath(id)}/events?limit=50`, signal ? { signal } : {});
}

export async function createMonitor(body: MonitorRequest): Promise<Monitor> {
  return sendJSON<Monitor>("/monitors", "POST", body);
}

export async function updateMonitor(id: string, body: MonitorRequest): Promise<Monitor> {
  return sendJSON<Monitor>(monitorPath(id), "PUT", body);
}

export async function setMonitorActive(id: string, active: boolean): Promise<Monitor> {
  return sendJSON<Monitor>(`${monitorPath(id)}/active`, "PUT", { active });
}

export async function setMonitorChannels(id: string, channelIDs: string[]): Promise<MonitorChannelsResponse> {
  return sendJSON<MonitorChannelsResponse>(`${monitorPath(id)}/channels`, "PUT", { channel_ids: channelIDs });
}

export async function fetchMonitorAlertRules(id: string, signal?: AbortSignal): Promise<ListMonitorAlertRulesResponse> {
  return apiGet<ListMonitorAlertRulesResponse>(`${monitorPath(id)}/alert-rules`, signal ? { signal } : {});
}

export async function setMonitorAlertRule(id: string, key: string, enabled: boolean): Promise<NodeAlertRule> {
  return sendJSON<NodeAlertRule>(`${monitorPath(id)}/alert-rules/${encodeURIComponent(key)}`, "PUT", { enabled });
}

export async function resetMonitorAlertRule(id: string, key: string): Promise<void> {
  await request(`${monitorPath(id)}/alert-rules/${encodeURIComponent(key)}`, { method: "DELETE" });
}

/** Mutes a monitor's alerts, replacing any mute it already has. */
export async function muteMonitor(id: string, body: MuteNodeRequest): Promise<MonitorMuteResponse> {
  return sendJSON<MonitorMuteResponse>(`${monitorPath(id)}/mute`, "PUT", body);
}

export async function unmuteMonitor(id: string): Promise<void> {
  await request(`${monitorPath(id)}/mute`, { method: "DELETE" });
}

export async function deleteMonitor(id: string): Promise<void> {
  await request(monitorPath(id), { method: "DELETE" });
}

/** Checks a draft once. Nothing is stored. */
export async function testMonitorDraft(body: TestMonitorRequest): Promise<TestMonitorResponse> {
  return sendJSON<TestMonitorResponse>("/monitors/test", "POST", body);
}

export async function createMonitorGroup(body: MonitorGroupRequest): Promise<MonitorGroup> {
  return sendJSON<MonitorGroup>("/monitor-groups", "POST", body);
}

export async function updateMonitorGroup(id: string, body: MonitorGroupRequest): Promise<MonitorGroup> {
  return sendJSON<MonitorGroup>(groupPath(id), "PUT", body);
}

export async function deleteMonitorGroup(id: string): Promise<void> {
  await request(groupPath(id), { method: "DELETE" });
}

// ------------------------------------------------- Fleet: install codes ----

/** Generates a one-time install code and its ready-to-paste command. The
 *  command is the only place the code's plaintext ever appears. */
export async function createInstallCommand(body: CreateInstallCommandRequest): Promise<CreateInstallCommandResponse> {
  const response = await request("/fleet/install-commands", {
    method: "POST",
    headers: JSON_HEADERS,
    body: JSON.stringify(body),
  });
  return (await response.json()) as CreateInstallCommandResponse;
}

/** Every install code Atlas knows about, without any code. */
export async function fetchInstallCommands(signal?: AbortSignal): Promise<ListInstallCommandsResponse> {
  return apiGet<ListInstallCommandsResponse>("/fleet/install-commands", signal ? { signal } : {});
}

/** Revokes a pending install code so it can no longer be redeemed. */
export async function revokeInstallCommand(id: string): Promise<void> {
  await request(`/fleet/install-commands/${encodeURIComponent(id)}`, { method: "DELETE" });
}

/**
 * Probes readiness. Used by the connection banner rather than by data views,
 * because a failing dependency should be reported once and prominently, not
 * as an error on every panel.
 */
export async function fetchReadiness(signal?: AbortSignal): Promise<boolean> {
  try {
    const response = await fetch("/readyz", {
      method: "GET",
      ...(signal ? { signal } : {}),
    });
    return response.ok;
  } catch {
    return false;
  }
}

// ----------------------------------------------------- Database monitors ----

const databasePath = (id: string) => `/databases/${encodeURIComponent(id)}`;

export async function fetchDatabases(signal?: AbortSignal): Promise<ListDatabasesResponse> {
  return apiGet<ListDatabasesResponse>("/databases", signal ? { signal } : {});
}

export async function createDatabase(body: DatabaseRequest): Promise<Database> {
  return sendJSON<Database>("/databases", "POST", body);
}

export async function updateDatabase(id: string, body: DatabaseRequest): Promise<Database> {
  return sendJSON<Database>(databasePath(id), "PUT", body);
}

export async function deleteDatabase(id: string): Promise<void> {
  await request(databasePath(id), { method: "DELETE" });
}

/** Checks a saved database once, with its stored credentials. */
export async function testDatabase(id: string): Promise<DatabaseTestResponse> {
  return sendJSON<DatabaseTestResponse>(`${databasePath(id)}/test`, "POST", {});
}

export async function fetchDatabaseHeartbeats(id: string, limit: number, signal?: AbortSignal): Promise<DatabaseHeartbeatsResponse> {
  return apiGet<DatabaseHeartbeatsResponse>(`${databasePath(id)}/heartbeats?limit=${limit}`, signal ? { signal } : {});
}

export async function fetchDatabaseHistory(id: string, signal?: AbortSignal): Promise<DatabaseHistoryResponse> {
  return apiGet<DatabaseHistoryResponse>(`${databasePath(id)}/history`, signal ? { signal } : {});
}

export async function fetchDatabaseEvents(id: string, signal?: AbortSignal): Promise<DatabaseEventsResponse> {
  return apiGet<DatabaseEventsResponse>(`${databasePath(id)}/events?limit=20`, signal ? { signal } : {});
}

/** Validates, tests or saves lines of "name,type,connection string". */
export async function importDatabases(body: DatabaseImportRequest): Promise<DatabaseImportResponse> {
  return sendJSON<DatabaseImportResponse>("/databases/import", "POST", body);
}

// ---------------------------------------------------------- Secret share ----

const secretPath = (id: string) => `/secrets/${encodeURIComponent(id)}`;

/** Replaces lone surrogates, which encodeURIComponent cannot encode. */
function wellFormed(s: string): string {
  return s.replace(/[\uD800-\uDBFF](?![\uDC00-\uDFFF])|(?<![\uD800-\uDBFF])[\uDC00-\uDFFF]/g, "\uFFFD");
}

/** Sent on every secret write; the server refuses one without it. */
const SECRET_WRITE_HEADERS = { "X-Atlas-Request": "1" };

export async function fetchSecretConfig(signal?: AbortSignal): Promise<SecretConfig> {
  return apiGet<SecretConfig>("/secrets/config", signal ? { signal } : {});
}

export async function fetchSecretRecipients(signal?: AbortSignal): Promise<ListSecretRecipientsResponse> {
  return apiGet<ListSecretRecipientsResponse>("/secrets/recipients", signal ? { signal } : {});
}

export async function fetchSecretInbox(signal?: AbortSignal): Promise<ListSecretsResponse> {
  return apiGet<ListSecretsResponse>("/secrets/inbox", signal ? { signal } : {});
}

export async function fetchSecretsSent(signal?: AbortSignal): Promise<ListSecretsResponse> {
  return apiGet<ListSecretsResponse>("/secrets/sent", signal ? { signal } : {});
}

export async function fetchSecretHistory(signal?: AbortSignal): Promise<ListSecretHistoryResponse> {
  return apiGet<ListSecretHistoryResponse>("/secrets/history?limit=200", signal ? { signal } : {});
}

export interface SecretUpload {
  recipientID: string;
  kind: SecretKind;
  ttlHours: number;
  /** The file or folder name the recipient will see. */
  name: string;
  /** The raw file, or a stored zip of several files. */
  body: Uint8Array;
}

/**
 * Sends a secret. The body is the raw bytes; everything else travels in
 * headers, so none of it reaches a URL or an access log.
 */
export async function uploadSecret(upload: SecretUpload): Promise<SecretShare> {
  const response = await request("/secrets", {
    method: "POST",
    headers: {
      ...SECRET_WRITE_HEADERS,
      Accept: "application/json",
      "Content-Type": "application/octet-stream",
      "X-Atlas-Secret-Recipient": upload.recipientID,
      "X-Atlas-Secret-Kind": upload.kind,
      "X-Atlas-Secret-TTL-Hours": String(upload.ttlHours),
      "X-Atlas-Secret-Name": encodeURIComponent(wellFormed(upload.name)),
    },
    body: upload.body,
  });
  return (await response.json()) as SecretShare;
}

/** Thrown when a reveal failed after the server may already have deleted
 *  the secret: the connection broke before every byte arrived. */
export class RevealInterruptedError extends Error {
  constructor(cause: unknown) {
    super("The download did not finish.");
    this.name = "RevealInterruptedError";
    this.cause = cause;
  }
}

/**
 * Downloads a secret's bytes. The server deletes the secret as it answers,
 * so this succeeds at most once. A failure after the server answered is a
 * [RevealInterruptedError]; so is a lost connection, since the server may
 * have answered.
 */
export async function revealSecret(id: string): Promise<Blob> {
  let response: Response;
  try {
    response = await request(`${secretPath(id)}/reveal`, {
      method: "POST",
      headers: { ...SECRET_WRITE_HEADERS, Accept: "application/octet-stream" },
    });
  } catch (err) {
    if (err instanceof NetworkError) throw new RevealInterruptedError(err);
    throw err;
  }
  try {
    const bytes = await response.blob();
    return new Blob([bytes], { type: "application/octet-stream" });
  } catch (err) {
    throw new RevealInterruptedError(err);
  }
}

/** Deletes a secret the caller sent, before it is opened. */
export async function revokeSecret(id: string): Promise<void> {
  await request(secretPath(id), { method: "DELETE", headers: SECRET_WRITE_HEADERS });
}
