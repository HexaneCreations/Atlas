// Package v1 implements version 1 of the Atlas HTTP API.
//
// Versioning is by URL prefix (/api/v1). Within a version, changes must be
// additive: new fields and new endpoints are fine, and removing or repurposing
// either is not. A breaking change means /api/v2 served alongside v1, because
// Atlas is consumed by dashboards, scripts, and alerting rules that nobody
// upgrades in lockstep. See docs/api/versioning.md.
//
// Handlers here are deliberately thin: they read a request, call a
// collaborator, and render. Anything resembling logic belongs below them, so
// that it can be tested without an HTTP request.
package v1

import (
	"context"
	"github.com/hexane/atlas/internal/core/secretshare"
	"net/http"
	"strings"
	"time"

	"github.com/hexane/atlas/internal/core/activity"
	"github.com/hexane/atlas/internal/core/alert"
	"github.com/hexane/atlas/internal/core/capacityplanning"
	"github.com/hexane/atlas/internal/core/costanalysis"
	"github.com/hexane/atlas/internal/core/eventstore"
	"github.com/hexane/atlas/internal/core/fleet"
	"github.com/hexane/atlas/internal/core/goldensignals"
	"github.com/hexane/atlas/internal/core/healthscore"
	"github.com/hexane/atlas/internal/core/incident"
	"github.com/hexane/atlas/internal/core/inventory"
	"github.com/hexane/atlas/internal/core/notification"
	"github.com/hexane/atlas/internal/core/plugin"
	"github.com/hexane/atlas/internal/core/scheduler"
	"github.com/hexane/atlas/internal/core/slo"
	"github.com/hexane/atlas/internal/platform/build"
	"github.com/hexane/atlas/internal/platform/config"
	"github.com/hexane/atlas/internal/platform/eventbus"
	"github.com/hexane/atlas/internal/platform/health"
	"github.com/hexane/atlas/internal/platform/hostid"
	"github.com/hexane/atlas/internal/platform/httpx"
	"github.com/hexane/atlas/internal/platform/postgres"
	"github.com/hexane/atlas/internal/plugin/cron"
	"github.com/hexane/atlas/internal/plugin/docker"
	"github.com/hexane/atlas/internal/plugin/ports"
	"github.com/hexane/atlas/internal/plugin/process"
	"github.com/hexane/atlas/internal/plugin/service"
	"github.com/hexane/atlas/internal/plugin/system"
	"github.com/hexane/atlas/internal/storage/metric"
)

// Prefix is the path every version 1 route is mounted under.
const Prefix = "/api/v1"

// Deps are the collaborators the v1 handlers need.
//
// They are passed explicitly rather than resolved from a container: the
// compiler then proves at every call site that a handler's dependencies
// exist, and a reader can see what an endpoint touches without tracing
// registrations.
type Deps struct {
	Config *config.Config
	Health *health.Registry
	Pool   *postgres.Pool
	Bus    *eventbus.Bus
	// Collection exposes the running collection pipeline. Declared as an
	// interface so this package depends on the behaviour it needs rather than
	// on the composition root, which would be a cycle.
	Collection CollectionSource
	// Activity is the in-memory recent-activity feed. Nil disables the
	// endpoint rather than crashing it.
	Activity *activity.Recorder
	// Inventory is the latest-only snapshot store agents push into. Nil is a
	// valid, ordinary state — it means this Atlas instance has no agent
	// support wired in, and every inventory endpoint simply behaves as it did
	// before this milestone: local scopes work, remote scopes report
	// unavailable rather than trying to reach a store that does not exist.
	Inventory inventory.Store
	// RemoteLogs proxies a live container-log stream to a specific
	// libp2p-connected Agent — see RemoteLogSource in containers.go. Nil is
	// a valid, ordinary state, the same convention as Inventory: it means
	// this Atlas instance has no fleet listener capable of it, and
	// ContainerLogs/ContainerLogsFollow report unavailable for any remote
	// node rather than reaching for a dependency that does not exist.
	RemoteLogs RemoteLogSource
	// Nodes answers whether Atlas has ever recorded a given node id. Used
	// only by the remote inventory path, to tell "no such node" (404) apart
	// from "this node exists but has not reported inventory" (503) — two
	// different facts a caller must not see collapsed into one. A narrow
	// interface rather than the full [CollectionSource.Repository] surface,
	// so the distinction can be tested without a database.
	Nodes NodeExistence
	// EventStore is the durable event log. Nil disables the endpoint rather
	// than crashing it, the same convention as Activity.
	EventStore EventStore
	// Alerts is the alert rule store. Nil disables the endpoints rather than
	// crashing them, the same convention as Activity and EventStore.
	Alerts AlertStore
	// Incidents is the incident store. Nil disables the endpoints rather
	// than crashing them, the same convention as the others above.
	Incidents IncidentStore
	// HealthScore is the health score engine. Nil disables the endpoints
	// rather than crashing them, the same convention as the others above.
	HealthScore *healthscore.Engine
	// CostAnalysis is the cost analysis engine. Nil disables the endpoints
	// rather than crashing them, the same convention as the others above.
	CostAnalysis *costanalysis.Engine
	// CapacityPlanning is the capacity planning engine. Nil disables the
	// endpoints rather than crashing them, the same convention as the
	// others above.
	CapacityPlanning *capacityplanning.Engine
	// GoldenSignals is the Golden Signals engine. Nil disables the
	// endpoints rather than crashing them, the same convention as the
	// others above.
	GoldenSignals *goldensignals.Engine
	// SLO is the SLO evaluation engine. Nil disables the endpoints rather
	// than crashing them, the same convention as the others above.
	SLO *slo.Engine
	// SLOStore is the SLO definition store. Nil disables the endpoints
	// rather than crashing them, the same convention as the others above.
	SLOStore SLOStore
	// NotificationStore is the notification channel and delivery store.
	// Nil disables the endpoints rather than crashing them, the same
	// convention as the others above.
	NotificationStore NotificationStore
	// NotificationTester sends test notifications. Nil, like
	// NotificationStore, makes its endpoints answer 503.
	NotificationTester NotificationTester
	// NotificationTestLimiter bounds test sends. Nil uses
	// [notification.NewTestLimiter]: test sends are never unthrottled.
	NotificationTestLimiter *notification.TestLimiter
	// NotificationTestFireLimiter bounds test fires, apart from test sends.
	// Nil uses [notification.NewTestLimiter].
	NotificationTestFireLimiter *notification.TestLimiter
	// NodeAlerts mutes and archives nodes. It needs no encryption key. Nil
	// makes its endpoints answer 503.
	NodeAlerts NodeAlertStore
	// NodeAlertRules enables and disables alert rules per node. Nil makes
	// its endpoints answer 503.
	NodeAlertRules NodeAlertRuleStore
	// GlobalAlertRules reads the global rules and edits the percent rules'
	// default thresholds. Nil makes its endpoints answer 503.
	GlobalAlertRules GlobalAlertRuleStore
	// Monitors stores website monitors; nil makes their endpoints answer
	// 503. MonitorProbe reports the prober's connectivity and may be nil.
	// MonitorAllowPrivateTargets is monitoring.allow_private_targets.
	// MonitorTester runs on-demand tests; nil makes the test endpoint
	// answer 503. MonitorTestLimiter nil uses [notification.NewTestLimiter].
	Monitors                   MonitorStore
	MonitorProbe               MonitorProbe
	MonitorAllowPrivateTargets bool
	MonitorTester              MonitorTester
	MonitorTestLimiter         *notification.TestLimiter
	// Databases stores database monitors; nil makes their endpoints answer
	// 503. DatabaseTester runs tests and import checks; nil answers 503
	// there. The limiters default to [notification.NewTestLimiter]; tests
	// and imports are limited separately.
	Databases             DatabaseStore
	DatabaseTester        DatabaseTester
	DatabaseTestLimiter   *notification.TestLimiter
	DatabaseImportLimiter *notification.TestLimiter
	// MonitorAlerts holds per-monitor alert rules and mutes; nil makes
	// those endpoints answer 503.
	MonitorAlerts MonitorAlertStore
	// Users, Sessions and Authz back human-user authentication and
	// authorization (see internal/core/user). Nil disables login and leaves
	// every node-scoped read unauthenticated, the same convention as the
	// other stores above — see [Handler.Login] and [Handler.requireScope].
	Users    UserStore
	Sessions SessionStore
	Authz    Authorizer
	// UserAdmin backs the admin Users page: creating accounts, granting or
	// revoking roles, disabling/enabling accounts, resetting passwords, and
	// the per-user audit trail. Nil disables those endpoints rather than
	// crashing them, the same convention as the other stores above.
	UserAdmin UserAdmin
	// PageAuthz backs the page-visibility layer — see internal/core/pageauthz
	// and [Handler.requireScope]'s page parameter. Nil disables it entirely,
	// leaving every route exactly as permissive as before this layer
	// existed, the same convention as Authz above.
	PageAuthz PageAuthorizer
	// PageAdmin backs the admin Users page's RoleAccess/UserAccess
	// management surface. Nil disables those endpoints rather than crashing
	// them, the same convention as UserAdmin.
	PageAdmin PageAdmin
	// SessionSecure sets the session cookie's Secure attribute. Must be true
	// whenever Atlas is reachable over anything but plain-HTTP loopback.
	SessionSecure bool
	// LoginLimiter bounds POST /auth/login attempts. Nil disables throttling
	// rather than crashing it, the same convention as the other stores
	// above — see [Handler.Login].
	LoginLimiter LoginLimiter
	// InstallCodes, InstallTargets and RedeemLimiter back the "Add server"
	// install-command endpoints and the unauthenticated redeem endpoint.
	// Nil makes those endpoints answer 503.
	InstallCodes   fleet.InstallCodeStore
	InstallTargets InstallTargetSource
	RedeemLimiter  RedeemLimiter

	// Secrets backs the Secrets page. Nil, or a service built without a
	// store (no encryption key), makes every secret endpoint but
	// GET /secrets/config answer 503.
	Secrets *secretshare.Service
	// SecretSendLimiter, SecretOpenLimiter and SecretGate bound the secret
	// endpoints; nil builds the defaults from internal/core/secretshare.
	SecretSendLimiter *secretshare.UserLimiter
	SecretOpenLimiter *secretshare.UserLimiter
	SecretGate        *secretshare.Gate
}

// SLOStore is the SLO definition store the API reads and writes. Satisfied
// by [*github.com/hexane/atlas/internal/storage/slo.Repository].
type SLOStore interface {
	ListSLOs(ctx context.Context) ([]slo.Definition, error)
	GetSLO(ctx context.Context, id string) (slo.Definition, error)
	CreateSLO(ctx context.Context, def slo.Definition) (slo.Definition, error)
	UpdateSLO(ctx context.Context, def slo.Definition) (slo.Definition, error)
	DeleteSLO(ctx context.Context, id string) error
}

// NotificationStore is the notification channel and delivery store the API
// reads and writes. Satisfied by
// [*github.com/hexane/atlas/internal/storage/notification.Repository].
type NotificationStore interface {
	ListChannels(ctx context.Context) ([]notification.Channel, error)
	GetChannel(ctx context.Context, id string) (notification.Channel, error)
	// ChannelSecret is for [notification.PrepareUpdate] and
	// [notification.DescribeDestination] only; handlers never read it.
	ChannelSecret(ctx context.Context, channelID string) (string, error)
	CreateChannel(ctx context.Context, in notification.ChannelInput) (notification.Channel, error)
	UpdateChannel(ctx context.Context, id string, in notification.ChannelInput) (notification.Channel, error)
	DeleteChannel(ctx context.Context, id string) error
	ListDeliveries(ctx context.Context, filter notification.DeliveryFilter) (notification.DeliveryPage, error)
}

// EventStore is the durable event log the API reads from. Satisfied by
// [*github.com/hexane/atlas/internal/storage/eventstore.Repository].
type EventStore interface {
	Query(ctx context.Context, filter eventstore.Filter) ([]eventstore.Record, error)
}

// AlertStore is the alert rule store the API reads and writes. Satisfied by
// [*github.com/hexane/atlas/internal/storage/alert.Repository].
type AlertStore interface {
	ListRules(ctx context.Context) ([]alert.Rule, error)
	GetRule(ctx context.Context, id string) (alert.Rule, error)
	CreateRule(ctx context.Context, rule alert.Rule) (alert.Rule, error)
	UpdateRule(ctx context.Context, rule alert.Rule) (alert.Rule, error)
	DeleteRule(ctx context.Context, id string) error
	ListActiveStates(ctx context.Context) ([]alert.AlertState, error)
	QueryHistory(ctx context.Context, filter alert.HistoryFilter) ([]alert.HistoryEntry, error)
}

// IncidentStore is the incident store the API reads from. Satisfied by
// [*github.com/hexane/atlas/internal/storage/incident.Repository].
type IncidentStore interface {
	ListIncidents(ctx context.Context, filter incident.Filter) ([]incident.Incident, error)
	GetDetail(ctx context.Context, id string) (incident.Detail, error)
}

// NodeExistence is the minimal node lookup the remote inventory path needs.
// Satisfied by [*metric.Repository].
type NodeExistence interface {
	GetNode(ctx context.Context, nodeID string) (metric.Node, error)
}

// CollectionSource is the view of the collection pipeline the API needs.
type CollectionSource interface {
	Repository() *metric.Repository
	CollectorHealth() []scheduler.CollectorHealth
	PluginStates() []plugin.State
	SchedulerStats() scheduler.Stats
	IngestStats() metric.Stats
	Identity() hostid.Identity
	// LocalCollectionEnabled is false when collection.enabled is off: this
	// server then reads nothing on its own host, and every request scoped
	// to its node id is refused (see [Handler.localScope]).
	LocalCollectionEnabled() bool
	// DockerClient is nil where Docker is absent, which is the normal state on
	// most hosts rather than a failure.
	DockerClient() docker.Client
	// PluginActive distinguishes "nothing found" from "not available here".
	PluginActive(id string) bool
	// Every inventory call carries the scope it is asking about.
	//
	// Atlas can only read its own host today, and each of these returns a
	// typed unavailable error for any other node rather than an empty result —
	// an empty container list for a remote host would read as "nothing is
	// running there". Once agents push remote inventory, satisfying these for
	// other nodes is an implementation change behind an unchanged seam.
	Processes(ctx context.Context, scope inventory.Scope) ([]process.Process, error)
	Services(ctx context.Context, scope inventory.Scope) ([]service.Unit, error)
	// ServiceGraph is the dependency graph. Nil where there is no service
	// manager, the same convention as the other inventories.
	ServiceGraph(ctx context.Context, scope inventory.Scope) (*service.Graph, error)
	CronJobs(ctx context.Context, scope inventory.Scope) ([]cron.Job, error)
	Ports(ctx context.Context, scope inventory.Scope) ([]ports.Listener, error)
	Mounts(ctx context.Context, scope inventory.Scope) ([]system.MountInfo, error)
}

// scopeFrom reads the inventory scope from a request.
//
// `node` is optional and defaults to the host Atlas runs on, which keeps every
// existing caller working and makes the common case the short one. Responses
// echo the resolved node id so a caller always knows which host answered
// rather than having to assume.
func (h *Handler) scopeFrom(r *http.Request) inventory.Scope {
	return inventory.Scope{NodeID: strings.TrimSpace(r.URL.Query().Get("node"))}
}

// localScope reports whether scope names the host this server runs on. With
// local collection disabled that host has no reader here, so such a scope is
// an error, never a local read or a fallback to a stored snapshot.
func (h *Handler) localScope(scope inventory.Scope, op, subject string) (bool, error) {
	if h.deps.Collection == nil || !scope.IsLocal(h.deps.Collection.Identity().NodeID) {
		return false, nil
	}
	if !h.deps.Collection.LocalCollectionEnabled() {
		return true, inventory.ErrLocalCollectionDisabled(op, h.resolvedNode(scope), subject)
	}
	return true, nil
}

// resolvedNode reports which node a scope actually addressed, for echoing back
// in the response.
func (h *Handler) resolvedNode(scope inventory.Scope) string {
	if scope.NodeID != "" {
		return scope.NodeID
	}
	if h.deps.Collection == nil {
		return ""
	}
	return h.deps.Collection.Identity().NodeID
}

// Handler serves the version 1 API.
type Handler struct {
	deps Deps
	// logScans bounds concurrent ranged container-log reads.
	logScans *scanLimiter
}

// NewHandler builds the v1 handler.
func NewHandler(deps Deps) *Handler {
	if deps.NotificationTestLimiter == nil {
		deps.NotificationTestLimiter = notification.NewTestLimiter(time.Now)
	}
	if deps.NotificationTestFireLimiter == nil {
		deps.NotificationTestFireLimiter = notification.NewTestLimiter(time.Now)
	}
	if deps.MonitorTestLimiter == nil {
		deps.MonitorTestLimiter = notification.NewTestLimiter(time.Now)
	}
	if deps.DatabaseTestLimiter == nil {
		deps.DatabaseTestLimiter = notification.NewTestLimiter(time.Now)
	}
	if deps.DatabaseImportLimiter == nil {
		deps.DatabaseImportLimiter = notification.NewTestLimiter(time.Now)
	}
	if deps.SecretSendLimiter == nil {
		deps.SecretSendLimiter = secretshare.NewUserLimiter(secretshare.SendRate, secretshare.SendBurst, time.Now)
	}
	if deps.SecretOpenLimiter == nil {
		deps.SecretOpenLimiter = secretshare.NewUserLimiter(secretshare.OpenRate, secretshare.OpenBurst, time.Now)
	}
	if deps.SecretGate == nil {
		deps.SecretGate = secretshare.NewGate(secretshare.MaxConcurrent)
	}
	h := &Handler{deps: deps}
	cfg := h.logRangeConfig()
	h.logScans = newScanLimiter(cfg.MaxScansPerNode, cfg.MaxScansPerUser)
	return h
}

// Mount registers every v1 route on mux.
//
// Routes are declared with Go 1.22 method-and-pattern syntax, so an
// unsupported method returns 405 from the router rather than reaching a
// handler that has to check for itself.
//
// Every route requires a session unless it is listed in [publicRoutes].
func (h *Handler) Mount(mux Registrar) {
	mux = sessionRequired{mux}

	mux.Handle("GET "+Prefix+"/system/info", httpx.Handler(h.SystemInfo))
	mux.Handle("GET "+Prefix+"/system/health", httpx.Handler(h.SystemHealth))
	mux.Handle("GET "+Prefix+"/system/runtime", httpx.Handler(h.SystemRuntime))

	// Deliberately reachable without a session — see [Handler.Login]'s doc.
	mux.Handle("POST "+Prefix+"/auth/login", httpx.Handler(h.Login))
	mux.Handle("POST "+Prefix+"/auth/logout", httpx.Handler(h.Logout))
	mux.Handle("GET "+Prefix+"/auth/me", httpx.Handler(h.CurrentUser))

	// Every route naming a {userID} target goes through protectTarget, except
	// the read-only GET page-access — see TestEveryUserTargetRouteIsProtected.
	mux.Handle("GET "+Prefix+"/users", httpx.Handler(h.ListUsers))
	mux.Handle("POST "+Prefix+"/users", httpx.Handler(h.CreateUser))
	mux.Handle("POST "+Prefix+"/users/{userID}/grants", h.protectTarget(h.GrantRole))
	mux.Handle("DELETE "+Prefix+"/users/{userID}/grants/{grantID}", h.protectTarget(h.RevokeRole))
	mux.Handle("POST "+Prefix+"/users/{userID}/disable", h.protectTarget(h.adminTarget(h.DisableUser)))
	mux.Handle("POST "+Prefix+"/users/{userID}/enable", h.protectTarget(h.adminTarget(h.EnableUser)))
	mux.Handle("POST "+Prefix+"/users/{userID}/reset-password", h.protectTarget(h.adminTarget(h.ResetPassword)))
	mux.Handle("POST "+Prefix+"/users/{userID}/force-logout", h.protectTarget(h.ForceLogout))
	mux.Handle("GET "+Prefix+"/users/{userID}/audit", h.protectTarget(h.ListUserAudit))
	mux.Handle("GET "+Prefix+"/users/{userID}/access", httpx.Handler(h.GetUserAccess))
	mux.Handle("PUT "+Prefix+"/users/{userID}/access", h.protectTarget(h.PutUserAccess))

	mux.Handle("GET "+Prefix+"/role-access", httpx.Handler(h.ListRoleAccessDefinitions))
	mux.Handle("GET "+Prefix+"/users/{userID}/page-access", httpx.Handler(h.ListUserPageAccess))
	mux.Handle("POST "+Prefix+"/users/{userID}/role-access", h.protectTarget(h.AssignRoleAccess))
	mux.Handle("DELETE "+Prefix+"/users/{userID}/role-access/{assignmentID}", h.protectTarget(h.RevokeRoleAccessAssignment))
	mux.Handle("POST "+Prefix+"/users/{userID}/page-access", h.protectTarget(h.GrantPageAccess))
	mux.Handle("DELETE "+Prefix+"/users/{userID}/page-access/{grantID}", h.protectTarget(h.RevokePageAccess))

	mux.Handle("GET "+Prefix+"/nodes", httpx.Handler(h.ListNodes))
	mux.Handle("GET "+Prefix+"/nodes/{nodeID}", httpx.Handler(h.GetNode))
	mux.Handle("PUT "+Prefix+"/nodes/{nodeID}/alerts-mute", httpx.Handler(h.MuteNodeAlerts))
	mux.Handle("DELETE "+Prefix+"/nodes/{nodeID}/alerts-mute", httpx.Handler(h.UnmuteNodeAlerts))
	mux.Handle("POST "+Prefix+"/nodes/{nodeID}/archive", httpx.Handler(h.ArchiveNode))
	mux.Handle("DELETE "+Prefix+"/nodes/{nodeID}/archive", httpx.Handler(h.UnarchiveNode))
	mux.Handle("GET "+Prefix+"/nodes/{nodeID}/alert-rules", httpx.Handler(h.ListNodeAlertRules))
	mux.Handle("PUT "+Prefix+"/nodes/{nodeID}/alert-rules/{ruleKey}", httpx.Handler(h.SetNodeAlertRule))
	mux.Handle("DELETE "+Prefix+"/nodes/{nodeID}/alert-rules/{ruleKey}", httpx.Handler(h.ResetNodeAlertRule))

	mux.Handle("GET "+Prefix+"/databases", httpx.Handler(h.ListDatabases))
	mux.Handle("POST "+Prefix+"/databases", httpx.Handler(h.CreateDatabase))
	mux.Handle("POST "+Prefix+"/databases/import", httpx.Handler(h.ImportDatabases))
	mux.Handle("GET "+Prefix+"/databases/{databaseID}", httpx.Handler(h.GetDatabase))
	mux.Handle("PUT "+Prefix+"/databases/{databaseID}", httpx.Handler(h.UpdateDatabase))
	mux.Handle("DELETE "+Prefix+"/databases/{databaseID}", httpx.Handler(h.DeleteDatabase))
	mux.Handle("POST "+Prefix+"/databases/{databaseID}/test", httpx.Handler(h.TestDatabase))
	mux.Handle("GET "+Prefix+"/databases/{databaseID}/heartbeats", httpx.Handler(h.DatabaseHeartbeats))
	mux.Handle("GET "+Prefix+"/databases/{databaseID}/history", httpx.Handler(h.DatabaseHistory))
	mux.Handle("GET "+Prefix+"/databases/{databaseID}/events", httpx.Handler(h.DatabaseEvents))
	mux.Handle("GET "+Prefix+"/monitors", httpx.Handler(h.ListMonitors))
	mux.Handle("POST "+Prefix+"/monitors", httpx.Handler(h.CreateMonitor))
	mux.Handle("POST "+Prefix+"/monitors/test", httpx.Handler(h.TestMonitorDraft))
	mux.Handle("GET "+Prefix+"/monitors/{monitorID}", httpx.Handler(h.GetMonitor))
	mux.Handle("PUT "+Prefix+"/monitors/{monitorID}", httpx.Handler(h.UpdateMonitor))
	mux.Handle("DELETE "+Prefix+"/monitors/{monitorID}", httpx.Handler(h.DeleteMonitor))
	mux.Handle("PUT "+Prefix+"/monitors/{monitorID}/active", httpx.Handler(h.SetMonitorActive))
	mux.Handle("GET "+Prefix+"/monitors/{monitorID}/heartbeats", httpx.Handler(h.MonitorHeartbeats))
	mux.Handle("GET "+Prefix+"/monitors/{monitorID}/history", httpx.Handler(h.MonitorHistory))
	mux.Handle("GET "+Prefix+"/monitors/{monitorID}/events", httpx.Handler(h.MonitorEvents))
	mux.Handle("GET "+Prefix+"/monitors/{monitorID}/channels", httpx.Handler(h.GetMonitorChannels))
	mux.Handle("PUT "+Prefix+"/monitors/{monitorID}/channels", httpx.Handler(h.SetMonitorChannels))
	mux.Handle("GET "+Prefix+"/monitors/{monitorID}/alert-rules", httpx.Handler(h.ListMonitorAlertRules))
	mux.Handle("PUT "+Prefix+"/monitors/{monitorID}/alert-rules/{ruleKey}", httpx.Handler(h.SetMonitorAlertRule))
	mux.Handle("DELETE "+Prefix+"/monitors/{monitorID}/alert-rules/{ruleKey}", httpx.Handler(h.ResetMonitorAlertRule))
	mux.Handle("PUT "+Prefix+"/monitors/{monitorID}/mute", httpx.Handler(h.MuteMonitorAlerts))
	mux.Handle("DELETE "+Prefix+"/monitors/{monitorID}/mute", httpx.Handler(h.UnmuteMonitorAlerts))
	mux.Handle("GET "+Prefix+"/monitor-groups", httpx.Handler(h.ListMonitorGroups))
	mux.Handle("POST "+Prefix+"/monitor-groups", httpx.Handler(h.CreateMonitorGroup))
	mux.Handle("PUT "+Prefix+"/monitor-groups/{groupID}", httpx.Handler(h.UpdateMonitorGroup))
	mux.Handle("DELETE "+Prefix+"/monitor-groups/{groupID}", httpx.Handler(h.DeleteMonitorGroup))

	mux.Handle("GET "+Prefix+"/metrics", httpx.Handler(h.QueryMetrics))
	mux.Handle("GET "+Prefix+"/metrics/latest", httpx.Handler(h.LatestMetrics))
	mux.Handle("GET "+Prefix+"/memory/consumers", httpx.Handler(h.NodeMemory))
	mux.Handle("GET "+Prefix+"/metrics/names", httpx.Handler(h.ListMetricNames))

	mux.Handle("GET "+Prefix+"/collectors", httpx.Handler(h.ListCollectors))
	mux.Handle("GET "+Prefix+"/activity", httpx.Handler(h.ListActivity))
	mux.Handle("GET "+Prefix+"/events", httpx.Handler(h.ListEvents))

	mux.Handle("GET "+Prefix+"/alerts/rules", httpx.Handler(h.ListAlertRules))
	mux.Handle("POST "+Prefix+"/alerts/rules", httpx.Handler(h.CreateAlertRule))
	mux.Handle("GET "+Prefix+"/alerts/rules/{ruleID}", httpx.Handler(h.GetAlertRule))
	mux.Handle("PUT "+Prefix+"/alerts/rules/{ruleID}", httpx.Handler(h.UpdateAlertRule))
	mux.Handle("DELETE "+Prefix+"/alerts/rules/{ruleID}", httpx.Handler(h.DeleteAlertRule))
	mux.Handle("GET "+Prefix+"/alerts", httpx.Handler(h.ListActiveAlerts))
	mux.Handle("GET "+Prefix+"/alerts/history", httpx.Handler(h.ListAlertHistory))

	mux.Handle("GET "+Prefix+"/incidents", httpx.Handler(h.ListIncidents))
	mux.Handle("GET "+Prefix+"/incidents/{incidentID}", httpx.Handler(h.GetIncident))

	mux.Handle("GET "+Prefix+"/health/score", httpx.Handler(h.HealthScore))
	mux.Handle("GET "+Prefix+"/health/fleet", httpx.Handler(h.HealthScoreFleet))

	mux.Handle("GET "+Prefix+"/cost/estimate", httpx.Handler(h.CostEstimate))
	mux.Handle("GET "+Prefix+"/cost/fleet", httpx.Handler(h.CostFleet))

	mux.Handle("GET "+Prefix+"/capacity/summary", httpx.Handler(h.CapacitySummary))
	mux.Handle("GET "+Prefix+"/capacity/fleet", httpx.Handler(h.CapacityFleet))

	mux.Handle("GET "+Prefix+"/signals", httpx.Handler(h.GoldenSignals))
	mux.Handle("GET "+Prefix+"/signals/fleet", httpx.Handler(h.GoldenSignalsFleet))

	mux.Handle("GET "+Prefix+"/slo", httpx.Handler(h.ListSLOs))
	mux.Handle("POST "+Prefix+"/slo", httpx.Handler(h.CreateSLO))
	mux.Handle("GET "+Prefix+"/slo/{sloID}", httpx.Handler(h.GetSLO))
	mux.Handle("PUT "+Prefix+"/slo/{sloID}", httpx.Handler(h.UpdateSLO))
	mux.Handle("DELETE "+Prefix+"/slo/{sloID}", httpx.Handler(h.DeleteSLO))
	mux.Handle("GET "+Prefix+"/slo/{sloID}/status", httpx.Handler(h.SLOStatus))

	mux.Handle("GET "+Prefix+"/notifications/channels", httpx.Handler(h.ListNotificationChannels))
	mux.Handle("POST "+Prefix+"/notifications/channels", httpx.Handler(h.CreateNotificationChannel))
	mux.Handle("GET "+Prefix+"/notifications/channels/{channelID}", httpx.Handler(h.GetNotificationChannel))
	mux.Handle("PUT "+Prefix+"/notifications/channels/{channelID}", httpx.Handler(h.UpdateNotificationChannel))
	mux.Handle("DELETE "+Prefix+"/notifications/channels/{channelID}", httpx.Handler(h.DeleteNotificationChannel))
	mux.Handle("POST "+Prefix+"/notifications/channels/test", httpx.Handler(h.TestNotificationDraft))
	mux.Handle("POST "+Prefix+"/notifications/channels/{channelID}/test", httpx.Handler(h.TestNotificationChannel))
	mux.Handle("POST "+Prefix+"/notifications/channels/{channelID}/sample", httpx.Handler(h.SampleNotificationChannel))
	mux.Handle("POST "+Prefix+"/notifications/channels/{channelID}/test-fire", httpx.Handler(h.TestFireNotificationChannel))
	mux.Handle("GET "+Prefix+"/notifications/deliveries", httpx.Handler(h.ListNotificationDeliveries))
	mux.Handle("GET "+Prefix+"/notifications/rules", httpx.Handler(h.ListGlobalAlertRules))
	mux.Handle("PUT "+Prefix+"/notifications/rules/{ruleKey}", httpx.Handler(h.SetGlobalAlertRule))

	mux.Handle("GET "+Prefix+"/containers", httpx.Handler(h.ListContainers))
	mux.Handle("GET "+Prefix+"/containers/{containerID}", httpx.Handler(h.GetContainer))
	mux.Handle("GET "+Prefix+"/containers/{containerID}/logs", httpx.Handler(h.ContainerLogs))
	mux.Handle("GET "+Prefix+"/containers/{containerID}/logs/follow", httpx.Handler(h.ContainerLogsFollow))

	mux.Handle("GET "+Prefix+"/processes", httpx.Handler(h.ListProcesses))
	mux.Handle("GET "+Prefix+"/services", httpx.Handler(h.ListServices))
	// The literal /services/graph route is registered before the {unit}
	// wildcard. Go's mux prefers the more specific pattern regardless of
	// registration order, but keeping them adjacent makes the precedence
	// visible to a reader.
	mux.Handle("GET "+Prefix+"/services/graph", httpx.Handler(h.ServiceGraph))
	mux.Handle("GET "+Prefix+"/services/{unit}", httpx.Handler(h.ServiceDetail))
	mux.Handle("GET "+Prefix+"/services/{unit}/impact", httpx.Handler(h.ServiceImpact))
	mux.Handle("GET "+Prefix+"/cron", httpx.Handler(h.ListCronJobs))
	mux.Handle("GET "+Prefix+"/ports", httpx.Handler(h.ListPorts))
	mux.Handle("GET "+Prefix+"/mounts", httpx.Handler(h.ListMounts))

	mux.Handle("GET "+Prefix+"/secrets/config", h.secretRoute(h.SecretConfig))
	mux.Handle("GET "+Prefix+"/secrets/recipients", h.secretRoute(h.ListSecretRecipients))
	mux.Handle("GET "+Prefix+"/secrets/inbox", h.secretRoute(h.ListSecretInbox))
	mux.Handle("GET "+Prefix+"/secrets/sent", h.secretRoute(h.ListSecretsSent))
	mux.Handle("GET "+Prefix+"/secrets/history", h.secretRoute(h.ListSecretHistory))
	mux.Handle("POST "+Prefix+"/secrets", h.secretRoute(h.SendSecret))
	mux.Handle("POST "+Prefix+"/secrets/{shareID}/reveal", h.secretRoute(h.RevealSecret))
	mux.Handle("DELETE "+Prefix+"/secrets/{shareID}", h.secretRoute(h.RevokeSecret))

	mux.Handle("POST "+Prefix+"/fleet/install-commands", httpx.Handler(h.CreateInstallCommand))
	mux.Handle("GET "+Prefix+"/fleet/install-commands", httpx.Handler(h.ListInstallCommands))
	mux.Handle("DELETE "+Prefix+"/fleet/install-commands/{installID}", httpx.Handler(h.RevokeInstallCommand))
	// Unauthenticated by design: the installer has no session. See
	// [Handler.RedeemInstallCode].
	mux.Handle("POST "+Prefix+"/agent/install/redeem", httpx.Handler(h.RedeemInstallCode))
}

// Registrar is the route-registration surface [Handler.Mount] needs.
// Satisfied by [*http.ServeMux]; tests pass a recorder to enumerate routes.
type Registrar interface {
	Handle(pattern string, handler http.Handler)
}

// SystemInfoResponse describes the running Atlas instance.
type SystemInfoResponse struct {
	Version       string    `json:"version"`
	Commit        string    `json:"commit"`
	BuildTime     string    `json:"build_time"`
	GoVersion     string    `json:"go_version"`
	Platform      string    `json:"platform"`
	Dirty         bool      `json:"dirty"`
	Environment   string    `json:"environment"`
	StartedAt     time.Time `json:"started_at"`
	UptimeSeconds float64   `json:"uptime_seconds"`
	APIVersion    string    `json:"api_version"`
}

// SystemInfo reports the identity of this Atlas instance.
//
// This is the first endpoint an operator hits during an incident, and the one
// a fleet inventory scrapes, so it must answer without touching the database:
// it has to work when everything else does not.
func (h *Handler) SystemInfo(w http.ResponseWriter, r *http.Request) error {
	info := build.Current()

	httpx.JSON(w, r, http.StatusOK, SystemInfoResponse{
		Version:       info.Version,
		Commit:        info.Commit,
		BuildTime:     info.BuildTime,
		GoVersion:     info.GoVersion,
		Platform:      info.Platform,
		Dirty:         info.Dirty,
		Environment:   string(h.deps.Config.Environment),
		StartedAt:     build.Started,
		UptimeSeconds: build.Uptime().Seconds(),
		APIVersion:    "v1",
	})
	return nil
}

// SystemHealthResponse is the detailed health of this instance and its
// dependencies.
type SystemHealthResponse struct {
	Status        health.Status  `json:"status"`
	Checks        []health.Check `json:"checks"`
	CheckedAt     time.Time      `json:"checked_at"`
	Version       string         `json:"version"`
	UptimeSeconds float64        `json:"uptime_seconds"`
}

// SystemHealth reports the health of every dependency.
//
// Unlike the /readyz probe, this always returns 200 when Atlas can answer at
// all: it is a diagnostic for humans and dashboards, and a non-200 would make
// the detail unreadable in exactly the situation it is needed. The machine
// verdict lives in the body's status field, and in /readyz for load balancers.
func (h *Handler) SystemHealth(w http.ResponseWriter, r *http.Request) error {
	report := h.deps.Health.Run(r.Context())

	httpx.JSON(w, r, http.StatusOK, SystemHealthResponse{
		Status:        report.Status,
		Checks:        report.Checks,
		CheckedAt:     report.CheckedAt,
		Version:       build.Current().Version,
		UptimeSeconds: build.Uptime().Seconds(),
	})
	return nil
}

// SystemRuntimeResponse reports Atlas's own resource use.
type SystemRuntimeResponse struct {
	Database postgres.Stats `json:"database"`
	EventBus eventbus.Stats `json:"event_bus"`
	Process  ProcessRuntime `json:"process"`
}

// ProcessRuntime describes the Go runtime of this process.
type ProcessRuntime struct {
	Goroutines  int    `json:"goroutines"`
	HeapAllocMB uint64 `json:"heap_alloc_mb"`
	HeapSysMB   uint64 `json:"heap_sys_mb"`
	GCCycles    uint32 `json:"gc_cycles"`
	NumCPU      int    `json:"num_cpu"`
	MaxProcs    int    `json:"max_procs"`
}

// SystemRuntime reports Atlas's own resource consumption.
//
// A monitoring platform that cannot be monitored is a blind spot at the
// centre of the observability strategy. This endpoint is what lets Atlas
// answer questions about itself — a goroutine leak in a collector, a
// saturated connection pool, an event bus dropping events — with the same
// tooling used for everything else it watches.
func (h *Handler) SystemRuntime(w http.ResponseWriter, r *http.Request) error {
	httpx.JSON(w, r, http.StatusOK, SystemRuntimeResponse{
		Database: h.deps.Pool.Stats(),
		EventBus: h.deps.Bus.Stats(),
		Process:  currentProcessRuntime(),
	})
	return nil
}
