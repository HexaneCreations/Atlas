package v1

import (
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hexane/atlas/internal/api/session"
	"github.com/hexane/atlas/internal/core/monitor"
	"github.com/hexane/atlas/internal/core/pageauthz"
	"github.com/hexane/atlas/internal/core/user"
	"github.com/hexane/atlas/internal/platform/errs"
	"github.com/hexane/atlas/internal/platform/httpx"
)

// DatabaseStore stores database monitors. Satisfied by the database view
// of [*github.com/hexane/atlas/internal/storage/monitor.Repository].
type DatabaseStore interface {
	ListMonitors(ctx context.Context) ([]monitor.View, error)
	GetMonitor(ctx context.Context, monitorID string) (monitor.View, error)
	// StoredDatabase returns what a test of a saved database starts from.
	// It must only read.
	StoredDatabase(ctx context.Context, monitorID string) (monitor.Monitor, monitor.Credentials, error)
	// CreateDatabases stores every draft or none.
	CreateDatabases(ctx context.Context, drafts []monitor.DatabaseDraft, by string) ([]monitor.View, error)
	UpdateDatabase(ctx context.Context, monitorID string, apply monitor.DatabaseUpdateFunc, by string) (monitor.View, error)
	DeleteMonitor(ctx context.Context, monitorID string) error

	// The history reads take a monitor ID only after GetMonitor found it,
	// which is what keeps them to database monitors.
	RecentHeartbeats(ctx context.Context, monitorIDs []string, n int) (map[string][]monitor.Heartbeat, error)
	Heartbeats(ctx context.Context, monitorID string, since time.Time, limit int) ([]monitor.Heartbeat, error)
	Uptime(ctx context.Context, monitorID string, now time.Time) (monitor.Uptime, error)
	Events(ctx context.Context, monitorID string, before time.Time, limit int) ([]monitor.Event, error)
}

// DatabaseTester checks a database once. Satisfied by
// [*monitor.DatabaseProber], so a test is held to the same address rules,
// timeout and concurrency limits as a scheduled check.
type DatabaseTester interface {
	Check(ctx context.Context, t monitor.Target, c monitor.Credentials, o monitor.DatabaseCheckOptions) monitor.Result
}

// Limits on a bulk import.
const (
	// MaxDatabaseImportLines is how many lines one import may hold.
	MaxDatabaseImportLines = 50
	// MaxDatabaseImportTests is how many lines one request may test or save.
	MaxDatabaseImportTests = 10
	maxImportLineLength    = monitor.MaxConnStringLength + 2*monitor.MaxNameLength
)

// databaseCallTimeout bounds a test or an import's tests: the longest check,
// plus time to wait for a free slot behind scheduled checks.
const databaseCallTimeout = monitor.MaxDatabaseTimeoutSeconds*time.Second + 30*time.Second

// --------------------------------------------------------------- shapes ----

// DatabaseErrorResponse is a failure class with its plain-language text and
// alert level. Never anything the server or a driver said.
type DatabaseErrorResponse struct {
	Class   string `json:"class"`
	Message string `json:"message"`
	Level   string `json:"level"`
}

// DatabaseResponse is a database monitor as the API shows it: type,
// host and port only. User, password, database name and options are never
// returned; credentials_set says they are stored.
type DatabaseResponse struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Type    string `json:"type"`
	Address string `json:"address"`
	Host    string `json:"host"`
	Port    int    `json:"port"`
	// Status is up, down or unknown. Unknown: never checked, the last
	// result is older than three intervals plus the timeout, Atlas could not
	// judge it (its own connectivity), or the credentials are unreadable.
	Status string `json:"status"`
	// Pending: up, but the last check failed and is being confirmed.
	Pending          bool                   `json:"pending"`
	LatencyMS        *int                   `json:"latency_ms"`
	LastCheckAt      *time.Time             `json:"last_check_at"`
	DownSince        *time.Time             `json:"down_since"`
	LastError        *DatabaseErrorResponse `json:"last_error"`
	IntervalSeconds  int                    `json:"interval_seconds"`
	TimeoutSeconds   int                    `json:"timeout_seconds"`
	AllowUnencrypted bool                   `json:"allow_unencrypted"`
	CredentialsSet   bool                   `json:"credentials_set"`
	// NotificationsConfigured is false when no channel is selected.
	// ChannelIDs is shown only to readers who manage databases.
	NotificationsConfigured bool       `json:"notifications_configured"`
	ChannelIDs              *[]string  `json:"channel_ids,omitempty"`
	CreatedAt               time.Time  `json:"created_at"`
	UpdatedAt               time.Time  `json:"updated_at"`
	AlertsMutedUntil        *time.Time `json:"alerts_muted_until"`
	// Heartbeats is set by the list only: the last checks, oldest first.
	Heartbeats []DatabaseHeartbeatResponse `json:"heartbeats,omitempty"`
}

// DatabaseHeartbeatResponse is one check. Status is up, down or unknown; a
// failed check not yet confirmed is up with pending, as in
// [DatabaseResponse]. LatencyMS is set only on a successful check.
type DatabaseHeartbeatResponse struct {
	Time      time.Time              `json:"time"`
	Status    string                 `json:"status"`
	Pending   bool                   `json:"pending"`
	LatencyMS *int                   `json:"latency_ms"`
	Error     *DatabaseErrorResponse `json:"error"`
}

// DatabaseHeartbeatsResponse is GET /databases/{id}/heartbeats.
type DatabaseHeartbeatsResponse struct {
	DatabaseID string                      `json:"database_id"`
	Heartbeats []DatabaseHeartbeatResponse `json:"heartbeats"`
}

// DatabaseHistoryResponse is GET /databases/{id}/history: uptime
// percentages, null when no check counted. Unknown checks do not count.
type DatabaseHistoryResponse struct {
	DatabaseID string   `json:"database_id"`
	Day        *float64 `json:"uptime_24h"`
	Week       *float64 `json:"uptime_7d"`
	Month      *float64 `json:"uptime_30d"`
}

// DatabaseEventResponse is one down or recovered (kind up) transition.
type DatabaseEventResponse struct {
	ID              string                 `json:"id"`
	Time            time.Time              `json:"time"`
	Kind            string                 `json:"kind"`
	Error           *DatabaseErrorResponse `json:"error"`
	DurationSeconds *int                   `json:"duration_seconds"`
}

// DatabaseEventsResponse is GET /databases/{id}/events.
type DatabaseEventsResponse struct {
	DatabaseID string                  `json:"database_id"`
	Events     []DatabaseEventResponse `json:"events"`
}

// DatabaseSummary counts databases by status.
type DatabaseSummary struct {
	Total   int `json:"total"`
	Up      int `json:"up"`
	Down    int `json:"down"`
	Unknown int `json:"unknown"`
}

// ListDatabasesResponse is GET /databases.
type ListDatabasesResponse struct {
	Databases []DatabaseResponse `json:"databases"`
	Summary   DatabaseSummary    `json:"summary"`
	Probe     ProbeStateResponse `json:"probe"`
}

// DatabaseRequest is the body of POST /databases and PUT /databases/{id}.
// On create, name and connection_string are required and an omitted field
// takes its default; on update an omitted field keeps its value, and an
// omitted connection_string keeps the stored credentials.
type DatabaseRequest struct {
	Name             *string   `json:"name"`
	ConnectionString *string   `json:"connection_string"`
	IntervalSeconds  *int      `json:"interval_seconds"`
	TimeoutSeconds   *int      `json:"timeout_seconds"`
	AllowUnencrypted *bool     `json:"allow_unencrypted"`
	ChannelIDs       *[]string `json:"channel_ids"`
}

// DatabaseTestResponse is one check's outcome.
type DatabaseTestResponse struct {
	Status    string                 `json:"status"`
	LatencyMS *int                   `json:"latency_ms"`
	Error     *DatabaseErrorResponse `json:"error"`
}

// DatabaseImportRequest is POST /databases/import: up to 50 lines of
// "name,type,connection string". Without test or save the lines are only
// validated. test checks each valid line once; save tests and then stores
// every line or none, and refuses when a line is invalid or failed its test
// unless save_failed is set. test and save take at most 10 lines.
type DatabaseImportRequest struct {
	Lines            string    `json:"lines"`
	Test             bool      `json:"test"`
	Save             bool      `json:"save"`
	SaveFailed       bool      `json:"save_failed"`
	AllowUnencrypted bool      `json:"allow_unencrypted"`
	ChannelIDs       *[]string `json:"channel_ids"`
}

// DatabaseImportLine is one line's masked preview: never the connection
// string, and for an invalid line not even the name, since a malformed line
// may have put part of a password there.
type DatabaseImportLine struct {
	Line    int                   `json:"line"`
	Valid   bool                  `json:"valid"`
	Error   string                `json:"error,omitempty"`
	Name    string                `json:"name,omitempty"`
	Type    string                `json:"type,omitempty"`
	Address string                `json:"address,omitempty"`
	Test    *DatabaseTestResponse `json:"test,omitempty"`
	ID      string                `json:"id,omitempty"`
}

// DatabaseImportResponse is the import's outcome.
type DatabaseImportResponse struct {
	Lines []DatabaseImportLine `json:"lines"`
	Saved bool                 `json:"saved"`
	// NotSavedReason says why a save stored nothing.
	NotSavedReason string `json:"not_saved_reason,omitempty"`
}

// -------------------------------------------------------------- present ----

func databaseError(f monitor.Failure) *DatabaseErrorResponse {
	if f == monitor.FailureNone {
		return nil
	}
	return &DatabaseErrorResponse{Class: string(f), Message: monitor.DatabaseFailureMessage(f), Level: string(monitor.DatabaseFailureLevel(f))}
}

func presentTest(r monitor.Result) DatabaseTestResponse {
	if r.Up {
		ms := r.ResponseMS
		return DatabaseTestResponse{Status: string(monitor.StatusUp), LatencyMS: &ms}
	}
	return DatabaseTestResponse{Status: string(monitor.StatusDown), Error: databaseError(r.Failure)}
}

func presentDatabaseHeartbeat(b monitor.Heartbeat) DatabaseHeartbeatResponse {
	out := DatabaseHeartbeatResponse{Time: b.Time, Status: string(b.Status), Error: databaseError(b.Failure)}
	switch b.Status {
	case monitor.StatusUp:
		out.LatencyMS = b.ResponseMS
	case monitor.StatusPending:
		out.Status, out.Pending = string(monitor.StatusUp), true
	case monitor.StatusDown, monitor.StatusUnknown:
	default:
		out.Status = string(monitor.StatusUnknown)
	}
	return out
}

func presentDatabase(v monitor.View, now time.Time, full bool) DatabaseResponse {
	t, _ := monitor.MonitorTarget(v.Monitor)
	status := v.CurrentStatus(now)
	out := DatabaseResponse{
		ID: v.ID, Name: v.Name, Type: string(v.Type), Address: t.Address(), Host: t.Host, Port: int(t.Port),
		Status: string(status), Pending: status == monitor.StatusPending,
		LastCheckAt: v.Live.LastCheckAt, LastError: databaseError(v.Live.LastFailure),
		IntervalSeconds: v.IntervalSeconds, TimeoutSeconds: v.TimeoutSeconds, AllowUnencrypted: v.AllowUnencrypted,
		CredentialsSet: v.SecretConfigured, NotificationsConfigured: len(v.ChannelIDs) > 0,
		CreatedAt: v.CreatedAt, UpdatedAt: v.UpdatedAt, AlertsMutedUntil: v.AlertsMutedUntil,
	}
	if out.Pending {
		out.Status = string(monitor.StatusUp)
	}
	if status == monitor.StatusDown {
		out.DownSince = v.Live.DownSince
	}
	if status == monitor.StatusUp || status == monitor.StatusPending {
		out.LatencyMS = v.Live.LastResponseMS
	}
	if full {
		ids := append([]string{}, v.ChannelIDs...)
		out.ChannelIDs = &ids
	}
	return out
}

// ---------------------------------------------------------------- authz ----

// databaseReader authorizes a read: node.read fleet-wide plus the
// databases page. full says whether the caller also manages databases.
func (h *Handler) databaseReader(r *http.Request, op string) (DatabaseStore, bool, error) {
	if err := h.requirePermission(r, user.PermissionNodeRead, pageauthz.PageDatabases); err != nil {
		return nil, false, err
	}
	if h.deps.Databases == nil {
		return nil, false, errs.New(errs.CodeUnavailable, "database monitoring is not available on this instance").WithOp(op)
	}
	full := true
	if h.deps.Authz != nil {
		principal, _ := session.PrincipalFrom(r.Context())
		full = h.deps.Authz.Require(r.Context(), principal, user.PermissionDatabasesManage, "") == nil
	}
	return h.deps.Databases, full, nil
}

// databaseWriter authorizes a change: databases.manage, fleet-wide.
func (h *Handler) databaseWriter(r *http.Request, op string) (DatabaseStore, error) {
	if err := h.requirePermission(r, user.PermissionDatabasesManage, pageauthz.PageNone); err != nil {
		return nil, err
	}
	if h.deps.Databases == nil {
		return nil, errs.New(errs.CodeUnavailable, "database monitoring is not available on this instance").WithOp(op)
	}
	return h.deps.Databases, nil
}

// decodeDatabaseBody decodes strictly, without the decoder's own text,
// which can quote the body and so a connection string.
func decodeDatabaseBody(r *http.Request, dst any, op string) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if dec.Decode(dst) != nil {
		return errs.New(errs.CodeInvalidArgument, "invalid request body").WithOp(op)
	}
	return nil
}

func databaseAttrs(v monitor.View) []slog.Attr {
	t, _ := monitor.MonitorTarget(v.Monitor)
	return []slog.Attr{slog.String("monitor_id", v.ID), slog.String("name", v.Name), slog.String("target", t.String())}
}

// buildDatabase applies req over base and stored. Only the readable target
// of a new connection string reaches the monitor; the rest goes to the
// credentials.
func buildDatabase(req DatabaseRequest, base monitor.Monitor, stored monitor.Credentials) (monitor.Monitor, monitor.Credentials, error) {
	m, c := base, stored
	if req.ConnectionString != nil {
		t, parsed, err := monitor.ParseConnString(*req.ConnectionString)
		if err != nil {
			return monitor.Monitor{}, monitor.Credentials{}, err
		}
		m.Type, m.URL, c = t.Type, monitor.DatabaseURL(t), parsed
	}
	set(&m.Name, req.Name)
	set(&m.IntervalSeconds, req.IntervalSeconds)
	set(&m.TimeoutSeconds, req.TimeoutSeconds)
	set(&m.AllowUnencrypted, req.AllowUnencrypted)
	m.ChannelIDs = nil
	if req.ChannelIDs != nil {
		m.ChannelIDs = append([]string{}, (*req.ChannelIDs)...)
	}
	if !c.Type().Database() {
		return monitor.Monitor{}, monitor.Credentials{}, errs.New(errs.CodeFailedPrecondition,
			"the stored credentials cannot be read; enter the connection string again").WithDetail("field", "connection_string")
	}
	if err := monitor.ValidateDatabase(m); err != nil {
		return monitor.Monitor{}, monitor.Credentials{}, err
	}
	return m, c, nil
}

// ------------------------------------------------------------- handlers ----

// ListDatabases lists every database monitor with its status. Optional
// filters: type (postgres, redis) and status (up, down, unknown).
func (h *Handler) ListDatabases(w http.ResponseWriter, r *http.Request) error {
	const op = "v1.Handler.ListDatabases"
	store, full, err := h.databaseReader(r, op)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	typ, status := q.Get("type"), q.Get("status")
	if typ != "" && !monitor.Type(typ).Database() {
		return errs.New(errs.CodeInvalidArgument, "type must be postgres or redis").WithOp(op).WithDetail("field", "type")
	}
	if status != "" && status != string(monitor.StatusUp) && status != string(monitor.StatusDown) && status != string(monitor.StatusUnknown) {
		return errs.New(errs.CodeInvalidArgument, "status must be up, down or unknown").WithOp(op).WithDetail("field", "status")
	}
	views, err := store.ListMonitors(r.Context())
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(views))
	for _, v := range views {
		ids = append(ids, v.ID)
	}
	beats, err := store.RecentHeartbeats(r.Context(), ids, DatabaseListHeartbeats)
	if err != nil {
		return err
	}
	now := time.Now()
	out := ListDatabasesResponse{Databases: make([]DatabaseResponse, 0, len(views))}
	for _, v := range views {
		d := presentDatabase(v, now, full)
		for _, b := range beats[v.ID] {
			d.Heartbeats = append(d.Heartbeats, presentDatabaseHeartbeat(b))
		}
		switch d.Status {
		case string(monitor.StatusUp):
			out.Summary.Up++
		case string(monitor.StatusDown):
			out.Summary.Down++
		default:
			out.Summary.Unknown++
		}
		out.Summary.Total++
		if (typ != "" && d.Type != typ) || (status != "" && d.Status != status) {
			continue
		}
		out.Databases = append(out.Databases, d)
	}
	if h.deps.MonitorProbe != nil {
		ps := h.deps.MonitorProbe.ProbeState()
		out.Probe = ProbeStateResponse{Offline: ps.Offline, Since: ps.Since}
	}
	httpx.JSON(w, r, http.StatusOK, out)
	return nil
}

// GetDatabase returns one database monitor.
func (h *Handler) GetDatabase(w http.ResponseWriter, r *http.Request) error {
	const op = "v1.Handler.GetDatabase"
	store, full, err := h.databaseReader(r, op)
	if err != nil {
		return err
	}
	v, err := store.GetMonitor(r.Context(), r.PathValue("databaseID"))
	if err != nil {
		return err
	}
	httpx.JSON(w, r, http.StatusOK, presentDatabase(v, time.Now(), full))
	return nil
}

// DatabaseListHeartbeats is how many checks each listed database carries.
const DatabaseListHeartbeats = 30

// DatabaseHeartbeats returns a database's last ?limit checks (default 90,
// at most 500, within 30 days), oldest first.
func (h *Handler) DatabaseHeartbeats(w http.ResponseWriter, r *http.Request) error {
	const op = "v1.Handler.DatabaseHeartbeats"
	store, _, err := h.databaseReader(r, op)
	if err != nil {
		return err
	}
	limit, err := monitorIntParam(r, "limit", 90, 1, 500)
	if err != nil {
		return err
	}
	v, err := store.GetMonitor(r.Context(), r.PathValue("databaseID"))
	if err != nil {
		return err
	}
	beats, err := store.Heartbeats(r.Context(), v.ID, time.Now().Add(-30*24*time.Hour), limit)
	if err != nil {
		return err
	}
	out := DatabaseHeartbeatsResponse{DatabaseID: v.ID, Heartbeats: make([]DatabaseHeartbeatResponse, 0, len(beats))}
	for _, b := range beats {
		out.Heartbeats = append(out.Heartbeats, presentDatabaseHeartbeat(b))
	}
	httpx.JSON(w, r, http.StatusOK, out)
	return nil
}

// DatabaseHistory returns a database's uptime over 24 hours, 7 and 30 days.
func (h *Handler) DatabaseHistory(w http.ResponseWriter, r *http.Request) error {
	const op = "v1.Handler.DatabaseHistory"
	store, _, err := h.databaseReader(r, op)
	if err != nil {
		return err
	}
	v, err := store.GetMonitor(r.Context(), r.PathValue("databaseID"))
	if err != nil {
		return err
	}
	u, err := store.Uptime(r.Context(), v.ID, time.Now())
	if err != nil {
		return err
	}
	httpx.JSON(w, r, http.StatusOK, DatabaseHistoryResponse{DatabaseID: v.ID,
		Day: u.Day.Percent(), Week: u.Week.Percent(), Month: u.Month.Percent()})
	return nil
}

// DatabaseEvents returns a database's down and recovered transitions,
// newest first: at most ?limit (default 50, at most 200), older than
// ?before.
func (h *Handler) DatabaseEvents(w http.ResponseWriter, r *http.Request) error {
	const op = "v1.Handler.DatabaseEvents"
	store, _, err := h.databaseReader(r, op)
	if err != nil {
		return err
	}
	before, err := timeParam(r, "before", time.Now().Add(time.Second))
	if err != nil {
		return err
	}
	limit, err := monitorIntParam(r, "limit", 50, 1, 200)
	if err != nil {
		return err
	}
	v, err := store.GetMonitor(r.Context(), r.PathValue("databaseID"))
	if err != nil {
		return err
	}
	events, err := store.Events(r.Context(), v.ID, before, limit)
	if err != nil {
		return err
	}
	out := DatabaseEventsResponse{DatabaseID: v.ID, Events: make([]DatabaseEventResponse, 0, len(events))}
	for _, e := range events {
		if e.Kind != monitor.EventDown && e.Kind != monitor.EventUp {
			continue
		}
		d := DatabaseEventResponse{ID: e.ID, Time: e.Time, Kind: string(e.Kind), Error: databaseError(e.Failure)}
		if e.Kind == monitor.EventUp {
			d.DurationSeconds = e.DurationSeconds
		}
		out.Events = append(out.Events, d)
	}
	httpx.JSON(w, r, http.StatusOK, out)
	return nil
}

// CreateDatabase adds a database monitor.
func (h *Handler) CreateDatabase(w http.ResponseWriter, r *http.Request) error {
	const op = "v1.Handler.CreateDatabase"
	store, err := h.databaseWriter(r, op)
	if err != nil {
		return err
	}
	var req DatabaseRequest
	if err := decodeDatabaseBody(r, &req, op); err != nil {
		return err
	}
	if req.Name == nil || req.ConnectionString == nil {
		return errs.New(errs.CodeInvalidArgument, "name and connection_string are required").WithOp(op).WithDetail("field", "name")
	}
	m, c, err := buildDatabase(req, monitor.DatabaseDefaults(), monitor.Credentials{})
	if err != nil {
		return err
	}
	views, err := store.CreateDatabases(r.Context(), []monitor.DatabaseDraft{{Monitor: m, Credentials: c}}, actorName(r))
	if err != nil {
		return err
	}
	logAdminAction(r, "database created", databaseAttrs(views[0])...)
	httpx.JSON(w, r, http.StatusCreated, presentDatabase(views[0], time.Now(), true))
	return nil
}

// UpdateDatabase changes a database monitor.
func (h *Handler) UpdateDatabase(w http.ResponseWriter, r *http.Request) error {
	const op = "v1.Handler.UpdateDatabase"
	store, err := h.databaseWriter(r, op)
	if err != nil {
		return err
	}
	var req DatabaseRequest
	if err := decodeDatabaseBody(r, &req, op); err != nil {
		return err
	}
	v, err := store.UpdateDatabase(r.Context(), r.PathValue("databaseID"),
		func(stored monitor.Monitor, c monitor.Credentials) (monitor.Monitor, monitor.Credentials, error) {
			return buildDatabase(req, stored, c)
		}, actorName(r))
	if err != nil {
		return err
	}
	logAdminAction(r, "database updated", append(databaseAttrs(v),
		slog.Bool("credentials_replaced", req.ConnectionString != nil))...)
	httpx.JSON(w, r, http.StatusOK, presentDatabase(v, time.Now(), true))
	return nil
}

// DeleteDatabase removes a database monitor and its history.
func (h *Handler) DeleteDatabase(w http.ResponseWriter, r *http.Request) error {
	const op = "v1.Handler.DeleteDatabase"
	store, err := h.databaseWriter(r, op)
	if err != nil {
		return err
	}
	id := r.PathValue("databaseID")
	if err := store.DeleteMonitor(r.Context(), id); err != nil {
		return err
	}
	logAdminAction(r, "database deleted", slog.String("monitor_id", id))
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (h *Handler) databaseLimited(w http.ResponseWriter, r *http.Request, limiter interface {
	Allow(userID, target string) (time.Duration, bool)
}, key string) bool {
	principal, _ := session.PrincipalFrom(r.Context())
	retryAfter, ok := limiter.Allow(principal.UserID, key)
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(retryAfter.Seconds()))))
	}
	return !ok
}

// TestDatabase checks a saved database once, now. It stores nothing and
// leaves the live status, counters and alerts alone.
func (h *Handler) TestDatabase(w http.ResponseWriter, r *http.Request) error {
	const op = "v1.Handler.TestDatabase"
	store, err := h.databaseWriter(r, op)
	if err != nil {
		return err
	}
	if h.deps.DatabaseTester == nil {
		return errs.New(errs.CodeUnavailable, "database tests are not available on this instance").WithOp(op)
	}
	id := r.PathValue("databaseID")
	m, c, err := store.StoredDatabase(r.Context(), id)
	if err != nil {
		return err
	}
	t, ok := monitor.MonitorTarget(m)
	if !ok {
		return errs.New(errs.CodeFailedPrecondition, "the database address is not valid; enter the connection string again").WithOp(op)
	}
	audit := func(outcome string) {
		logAdminAction(r, "database tested", slog.String("monitor_id", id), slog.String("target", t.String()), slog.String("outcome", outcome))
	}
	if h.databaseLimited(w, r, h.deps.DatabaseTestLimiter, "database:"+strings.ToLower(t.String())) {
		audit("rate_limited")
		return errs.New(errs.CodeRateLimited, "too many database tests; try again shortly").WithOp(op)
	}
	ctx, cancel := context.WithTimeout(r.Context(), databaseCallTimeout)
	defer cancel()
	res := h.deps.DatabaseTester.Check(ctx, t, c, monitor.DatabaseCheckOptions{
		AllowUnencrypted: m.AllowUnencrypted, Timeout: time.Duration(m.TimeoutSeconds) * time.Second,
	})
	out := presentTest(res)
	audit(out.Status)
	httpx.JSON(w, r, http.StatusOK, out)
	return nil
}

type importDraft struct {
	index int
	draft monitor.DatabaseDraft
	t     monitor.Target
}

// parseImportLine reads "name,type,connection string". The connection
// string is everything after the second comma, so a password may hold
// commas; the name may not hold "://" or "@", so a line written without a
// name never shows part of a connection string as one. Errors never contain
// any part of the line.
func parseImportLine(line string, allowUnencrypted bool, channelIDs *[]string) (monitor.DatabaseDraft, monitor.Target, string) {
	name, rest, ok1 := strings.Cut(line, ",")
	typ, conn, ok2 := strings.Cut(rest, ",")
	if !ok1 || !ok2 {
		return monitor.DatabaseDraft{}, monitor.Target{}, "each line must be: name,type,connection string"
	}
	name, typ = strings.TrimSpace(name), strings.ToLower(strings.TrimSpace(typ))
	if strings.Contains(name, "://") || strings.Contains(name, "@") {
		return monitor.DatabaseDraft{}, monitor.Target{}, "each line must be: name,type,connection string"
	}
	if !monitor.Type(typ).Database() {
		return monitor.DatabaseDraft{}, monitor.Target{}, "the type must be postgres or redis"
	}
	t, c, err := monitor.ParseConnString(conn)
	if err != nil {
		return monitor.DatabaseDraft{}, monitor.Target{}, errs.Message(err)
	}
	if string(t.Type) != typ {
		return monitor.DatabaseDraft{}, monitor.Target{}, "the type does not match the connection string"
	}
	m := monitor.DatabaseDefaults()
	m.Name, m.Type, m.URL, m.AllowUnencrypted = name, t.Type, monitor.DatabaseURL(t), allowUnencrypted
	if channelIDs != nil {
		m.ChannelIDs = append([]string{}, (*channelIDs)...)
	}
	if err := monitor.ValidateDatabase(m); err != nil {
		return monitor.DatabaseDraft{}, monitor.Target{}, errs.Message(err)
	}
	return monitor.DatabaseDraft{Monitor: m, Credentials: c}, t, ""
}

// ImportDatabases validates, tests and saves many databases at once. See
// [DatabaseImportRequest].
func (h *Handler) ImportDatabases(w http.ResponseWriter, r *http.Request) error {
	const op = "v1.Handler.ImportDatabases"
	store, err := h.databaseWriter(r, op)
	if err != nil {
		return err
	}
	var req DatabaseImportRequest
	if err := decodeDatabaseBody(r, &req, op); err != nil {
		return err
	}
	type rawLine struct {
		number int
		text   string
	}
	var lines []rawLine
	for i, l := range strings.Split(strings.ReplaceAll(req.Lines, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, rawLine{number: i + 1, text: strings.TrimSpace(l)})
		}
	}
	switch {
	case len(lines) == 0:
		return errs.New(errs.CodeInvalidArgument, "lines is empty").WithOp(op).WithDetail("field", "lines")
	case len(lines) > MaxDatabaseImportLines:
		return errs.New(errs.CodeInvalidArgument, "at most %d lines per import", MaxDatabaseImportLines).WithOp(op).WithDetail("field", "lines")
	case (req.Test || req.Save) && len(lines) > MaxDatabaseImportTests:
		return errs.New(errs.CodeInvalidArgument, "test or save at most %d lines per request", MaxDatabaseImportTests).
			WithOp(op).WithDetail("field", "lines")
	}
	tested := req.Test || req.Save
	if tested {
		if h.deps.DatabaseTester == nil {
			return errs.New(errs.CodeUnavailable, "database tests are not available on this instance").WithOp(op)
		}
		if h.databaseLimited(w, r, h.deps.DatabaseImportLimiter, "database-import") {
			logAdminAction(r, "database import", slog.Int("lines", len(lines)), slog.String("outcome", "rate_limited"))
			return errs.New(errs.CodeRateLimited, "too many database imports; try again shortly").WithOp(op)
		}
	}

	out := DatabaseImportResponse{Lines: make([]DatabaseImportLine, len(lines))}
	var drafts []importDraft
	names := map[string]bool{}
	invalid := 0
	for i, l := range lines {
		out.Lines[i].Line = l.number
		if len(l.text) > maxImportLineLength {
			out.Lines[i].Error, invalid = "the line is too long", invalid+1
			continue
		}
		d, t, msg := parseImportLine(l.text, req.AllowUnencrypted, req.ChannelIDs)
		if msg == "" && names[strings.ToLower(d.Monitor.Name)] {
			msg = "another line has the same name"
		}
		if msg != "" {
			out.Lines[i].Error, invalid = msg, invalid+1
			continue
		}
		names[strings.ToLower(d.Monitor.Name)] = true
		out.Lines[i].Valid, out.Lines[i].Name, out.Lines[i].Type, out.Lines[i].Address = true, d.Monitor.Name, string(t.Type), t.Address()
		drafts = append(drafts, importDraft{index: i, draft: d, t: t})
	}

	failed := 0
	if tested {
		ctx, cancel := context.WithTimeout(r.Context(), databaseCallTimeout)
		defer cancel()
		var wg sync.WaitGroup
		results := make([]monitor.Result, len(drafts))
		for j, d := range drafts {
			wg.Add(1)
			go func() {
				defer wg.Done()
				m := d.draft.Monitor
				results[j] = h.deps.DatabaseTester.Check(ctx, d.t, d.draft.Credentials, monitor.DatabaseCheckOptions{
					AllowUnencrypted: m.AllowUnencrypted, Timeout: time.Duration(m.TimeoutSeconds) * time.Second,
				})
			}()
		}
		wg.Wait()
		for j, d := range drafts {
			res := presentTest(results[j])
			out.Lines[d.index].Test = &res
			if !results[j].Up {
				failed++
			}
		}
	}

	if req.Save {
		switch {
		case invalid > 0:
			out.NotSavedReason = "nothing was saved: fix or remove the invalid lines"
		case failed > 0 && !req.SaveFailed:
			out.NotSavedReason = "nothing was saved: some lines failed their test; fix them, or set save_failed to save them anyway"
		default:
			all := make([]monitor.DatabaseDraft, len(drafts))
			for j, d := range drafts {
				all[j] = d.draft
			}
			views, err := store.CreateDatabases(r.Context(), all, actorName(r))
			if err != nil {
				return err
			}
			for j, d := range drafts {
				out.Lines[d.index].ID = views[j].ID
			}
			out.Saved = true
		}
	}
	logAdminAction(r, "database import", slog.Int("lines", len(lines)), slog.Int("invalid", invalid),
		slog.Bool("tested", tested), slog.Int("failed", failed), slog.Bool("saved", out.Saved))
	httpx.JSON(w, r, http.StatusOK, out)
	return nil
}
