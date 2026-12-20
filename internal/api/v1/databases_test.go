package v1_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hexane/atlas/internal/api"
	v1 "github.com/hexane/atlas/internal/api/v1"
	"github.com/hexane/atlas/internal/core/monitor"
	"github.com/hexane/atlas/internal/core/user"
	"github.com/hexane/atlas/internal/platform/errs"
)

// Fake secrets only: every one must stay out of every response and log.
const (
	dbMarkUser     = "mark-user-71c4"
	dbMarkPassword = "mark-p@ss,w/rd#71c4"
	dbMarkDatabase = "mark-db-71c4"
)

func markedConn(host string) string {
	return "postgres://" + dbMarkUser + ":" + dbMarkPassword + "@" + host + ":6543/" + dbMarkDatabase + "?sslmode=require"
}

// fakeDatabases is an in-memory [v1.DatabaseStore].
type fakeDatabases struct {
	mu          sync.Mutex
	views       map[string]monitor.View
	creds       map[string]monitor.Credentials
	calls       int
	createCalls int
	failCreate  bool
	next        int
	beats       map[string][]monitor.Heartbeat
	events      map[string][]monitor.Event
}

func newFakeDatabases() *fakeDatabases {
	return &fakeDatabases{views: map[string]monitor.View{}, creds: map[string]monitor.Credentials{},
		beats: map[string][]monitor.Heartbeat{}, events: map[string][]monitor.Event{}}
}

func (f *fakeDatabases) get(id string) (monitor.View, error) {
	v, ok := f.views[id]
	if !ok {
		return monitor.View{}, errs.New(errs.CodeNotFound, "monitor not found")
	}
	return v, nil
}

func (f *fakeDatabases) ListMonitors(context.Context) ([]monitor.View, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	out := []monitor.View{}
	for _, v := range f.views {
		out = append(out, v)
	}
	return out, nil
}
func (f *fakeDatabases) GetMonitor(_ context.Context, id string) (monitor.View, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.get(id)
}
func (f *fakeDatabases) StoredDatabase(_ context.Context, id string) (monitor.Monitor, monitor.Credentials, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	v, err := f.get(id)
	return v.Monitor, f.creds[id], err
}
func (f *fakeDatabases) CreateDatabases(_ context.Context, drafts []monitor.DatabaseDraft, by string) ([]monitor.View, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.createCalls++
	if f.failCreate {
		return nil, errs.New(errs.CodeUnavailable, "could not create the databases")
	}
	out := []monitor.View{}
	for _, d := range drafts {
		f.next++
		m := d.Monitor
		m.ID, m.SecretConfigured, m.CreatedBy = fmt.Sprintf("db-%d", f.next), true, by
		v := monitor.View{Monitor: m, Live: monitor.Live{Status: monitor.StatusUnknown}}
		f.views[m.ID], f.creds[m.ID] = v, d.Credentials
		out = append(out, v)
	}
	return out, nil
}
func (f *fakeDatabases) UpdateDatabase(_ context.Context, id string, apply monitor.DatabaseUpdateFunc, by string) (monitor.View, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	v, err := f.get(id)
	if err != nil {
		return monitor.View{}, err
	}
	m, c, err := apply(v.Monitor, f.creds[id])
	if err != nil {
		return monitor.View{}, err
	}
	m.ID, m.UpdatedBy, m.SecretConfigured = id, by, true
	v.Monitor = m
	f.views[id], f.creds[id] = v, c
	return v, nil
}
func (f *fakeDatabases) DeleteMonitor(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if _, err := f.get(id); err != nil {
		return err
	}
	delete(f.views, id)
	return nil
}

func (f *fakeDatabases) RecentHeartbeats(_ context.Context, ids []string, n int) (map[string][]monitor.Heartbeat, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	out := map[string][]monitor.Heartbeat{}
	for _, id := range ids {
		b := f.beats[id]
		out[id] = b[max(0, len(b)-n):]
	}
	return out, nil
}
func (f *fakeDatabases) Heartbeats(_ context.Context, id string, since time.Time, limit int) ([]monitor.Heartbeat, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	out := []monitor.Heartbeat{}
	for _, b := range f.beats[id] {
		if !b.Time.Before(since) {
			out = append(out, b)
		}
	}
	return out[max(0, len(out)-limit):], nil
}
func (f *fakeDatabases) Uptime(_ context.Context, id string, now time.Time) (monitor.Uptime, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	var u monitor.Uptime
	for _, b := range f.beats[id] {
		if b.Status == monitor.StatusUnknown {
			continue
		}
		up := 0
		if b.Status == monitor.StatusUp || b.Status == monitor.StatusPending {
			up = 1
		}
		for _, w := range []struct {
			c *monitor.UptimeCount
			d time.Duration
		}{{&u.Day, 24 * time.Hour}, {&u.Week, 7 * 24 * time.Hour}, {&u.Month, 30 * 24 * time.Hour}} {
			if now.Sub(b.Time) <= w.d {
				w.c.Up += up
				w.c.Counted++
			}
		}
	}
	return u, nil
}
func (f *fakeDatabases) Events(_ context.Context, id string, before time.Time, limit int) ([]monitor.Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	out := []monitor.Event{}
	for _, e := range f.events[id] {
		if e.Time.Before(before) && len(out) < limit {
			out = append(out, e)
		}
	}
	return out, nil
}

var _ v1.DatabaseStore = (*fakeDatabases)(nil)

// fakeDatabaseTester answers by host: listed hosts fail with that class.
type fakeDatabaseTester struct {
	mu    sync.Mutex
	fail  map[string]monitor.Failure
	calls int
}

func (f *fakeDatabaseTester) Check(_ context.Context, t monitor.Target, c monitor.Credentials, _ monitor.DatabaseCheckOptions) monitor.Result {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if c.Type() != t.Type {
		return monitor.Result{Failure: monitor.FailureUnknown}
	}
	if fl, ok := f.fail[t.Host]; ok {
		return monitor.Result{Failure: fl}
	}
	return monitor.Result{Up: true, ResponseMS: 4}
}

func newDatabaseFixture(t *testing.T, authz v1.Authorizer, store *fakeDatabases, tester *fakeDatabaseTester) *monitorFixture {
	t.Helper()
	return newMonitorFixture(t, authz, nil, func(d *api.Deps) {
		if store != nil {
			d.Databases = store
		}
		if tester != nil {
			d.DatabaseTester = tester
		}
	})
}

func seededDatabase(store *fakeDatabases) {
	target, c, _ := monitor.ParseConnString(markedConn("one.example.com"))
	m := monitor.DatabaseDefaults()
	m.ID, m.Name, m.Type, m.URL, m.SecretConfigured = "db-1", "One", target.Type, monitor.DatabaseURL(target), true
	store.views["db-1"], store.creds["db-1"] = monitor.View{Monitor: m}, c
}

func TestDatabaseEndpointPermissions(t *testing.T) {
	t.Parallel()
	reads := []guardAction{
		{"list", http.MethodGet, "/databases", ""},
		{"get", http.MethodGet, "/databases/db-1", ""},
		{"heartbeats", http.MethodGet, "/databases/db-1/heartbeats", ""},
		{"history", http.MethodGet, "/databases/db-1/history", ""},
		{"events", http.MethodGet, "/databases/db-1/events", ""},
	}
	writes := []guardAction{
		{"create", http.MethodPost, "/databases", `{"name":"A","connection_string":"redis://a.example.com"}`},
		{"update", http.MethodPut, "/databases/db-1", `{"name":"B"}`},
		{"delete", http.MethodDelete, "/databases/db-1", ""},
		{"test", http.MethodPost, "/databases/db-1/test", ""},
		{"import", http.MethodPost, "/databases/import", `{"lines":"a,redis,redis://a.example.com"}`},
	}
	for _, c := range []struct {
		name        string
		authz       roleAuthorizer
		read, write bool
	}{
		{"superadmin", roleAuthorizer{role: user.RoleSuperadmin}, true, true},
		{"admin", roleAuthorizer{role: user.RoleAdmin}, true, false},
		{"operator", roleAuthorizer{role: user.RoleOperator}, true, false},
		{"viewer", roleAuthorizer{role: user.RoleViewer}, true, false},
		{"viewer of one node", roleAuthorizer{role: user.RoleViewer, nodeID: "node-1"}, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			for _, a := range append(reads, writes...) {
				store := newFakeDatabases()
				seededDatabase(store)
				f := newDatabaseFixture(t, c.authz, store, &fakeDatabaseTester{})
				allowed := c.read
				if a.method != http.MethodGet {
					allowed = c.write
				}
				code := do(t, f.client, f.url, a)
				if allowed && (code == http.StatusForbidden || code >= 500) || !allowed && code != http.StatusForbidden {
					t.Errorf("%s: status %d, allowed=%v", a.name, code, allowed)
				}
				if !allowed && store.calls != 0 {
					t.Errorf("%s: a refused call reached the store", a.name)
				}
			}
		})
	}
	f := newDatabaseFixture(t, roleAuthorizer{role: user.RoleSuperadmin}, newFakeDatabases(), nil)
	for _, a := range append(reads, writes...) {
		if code := do(t, http.DefaultClient, f.url, a); code != http.StatusUnauthorized {
			t.Errorf("anonymous %s: %d", a.name, code)
		}
	}
	none := newDatabaseFixture(t, roleAuthorizer{role: user.RoleSuperadmin}, nil, nil)
	if code, _ := none.call(http.MethodGet, "/databases", ""); code != http.StatusServiceUnavailable {
		t.Errorf("no store: %d", code)
	}
}

func TestNoDatabaseSecretInAnyResponseOrLog(t *testing.T) {
	t.Parallel()
	store, tester := newFakeDatabases(), &fakeDatabaseTester{fail: map[string]monitor.Failure{"down.example.com": monitor.FailureAuth}}
	f := newDatabaseFixture(t, roleAuthorizer{role: user.RoleSuperadmin}, store, tester)
	var bodies []string
	call := func(method, path, body string, want int) string {
		t.Helper()
		code, out := f.call(method, path, body)
		if code != want {
			t.Fatalf("%s %s: %d %s, want %d", method, path, code, out, want)
		}
		bodies = append(bodies, out)
		return out
	}
	q := func(s string) string { b, _ := json.Marshal(s); return string(b) }

	created := call(http.MethodPost, "/databases", `{"name":"Orders","connection_string":`+q(markedConn("orders.example.com"))+`}`, http.StatusCreated)
	var d v1.DatabaseResponse
	if err := json.Unmarshal([]byte(created), &d); err != nil {
		t.Fatal(err)
	}
	if d.Type != "postgres" || d.Address != "orders.example.com:6543" || d.Port != 6543 || !d.CredentialsSet || d.Status != "unknown" {
		t.Errorf("created = %+v", d)
	}
	call(http.MethodGet, "/databases", "", http.StatusOK)
	call(http.MethodGet, "/databases/"+d.ID, "", http.StatusOK)
	seededHistory(store, time.Now())
	store.beats[d.ID], store.events[d.ID] = store.beats["db-1"], store.events["db-1"]
	for _, p := range []string{"heartbeats", "history", "events"} {
		call(http.MethodGet, "/databases/"+d.ID+"/"+p, "", http.StatusOK)
	}
	call(http.MethodPut, "/databases/"+d.ID, `{"connection_string":`+q(markedConn("down.example.com"))+`,"timeout_seconds":5}`, http.StatusOK)
	tested := call(http.MethodPost, "/databases/"+d.ID+"/test", "", http.StatusOK)
	if !strings.Contains(tested, `"class":"auth"`) || !strings.Contains(tested, "check the username and password") {
		t.Errorf("test = %s", tested)
	}
	lines := "A," + "postgres," + markedConn("a.example.com") + "\n" +
		markedConn("b.example.com") + "\n" + // no name, no type
		dbMarkPassword + ",postgres," + markedConn("c.example.com") + "\n" + // a password where the name goes
		"D,redis," + markedConn("d.example.com") + "\n" + // type mismatch
		"E,postgres,postgres://" + dbMarkUser + ":" + dbMarkPassword + "@e.example.com:99999/" + dbMarkDatabase
	call(http.MethodPost, "/databases/import", `{"lines":`+q(lines)+`,"test":true}`, http.StatusOK)
	// Errors from bad input, including an undecodable body.
	call(http.MethodPost, "/databases", `{"name":"X","connection_string":`+q("postgres://"+dbMarkUser+":"+dbMarkPassword+"@[::1/x")+`}`, http.StatusBadRequest)
	call(http.MethodPost, "/databases", `{"name":"X","connection_string":`+q(markedConn("x.example.com"))+`,"bogus":1}`, http.StatusBadRequest)
	call(http.MethodPost, "/databases", `{"name":"X","connection_string":"`+dbMarkPassword+`"`, http.StatusBadRequest)

	logs := f.logs.String()
	for _, secret := range []string{dbMarkUser, dbMarkPassword, dbMarkDatabase, "mark-p", "71c4"} {
		for i, b := range bodies {
			if strings.Contains(b, secret) {
				t.Errorf("response %d holds %q: %s", i, secret, b)
			}
		}
		if strings.Contains(logs, secret) {
			t.Errorf("logs hold %q", secret)
		}
	}
	if !strings.Contains(logs, "database created") || !strings.Contains(logs, "postgres://orders.example.com:6543") {
		t.Errorf("audit log missing the target: %s", logs)
	}
	if got := store.creds[d.ID]; got.Type() != monitor.TypePostgres {
		t.Error("the store did not get the credentials")
	}
}

func importLines(n int, host func(int) string) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "db%d,redis,rediss://:fake@%s\n", i, host(i))
	}
	return b.String()
}

func TestDatabaseImportLimits(t *testing.T) {
	t.Parallel()
	host := func(i int) string { return fmt.Sprintf("h%d.example.com", i) }
	tester := &fakeDatabaseTester{}
	store := newFakeDatabases()
	f := newDatabaseFixture(t, roleAuthorizer{role: user.RoleSuperadmin}, store, tester)
	body := func(lines string, extra string) string {
		b, _ := json.Marshal(lines)
		return `{"lines":` + string(b) + extra + `}`
	}
	if code, out := f.call(http.MethodPost, "/databases/import", body(importLines(51, host), "")); code != http.StatusBadRequest {
		t.Errorf("51 lines: %d %s", code, out)
	}
	if code, out := f.call(http.MethodPost, "/databases/import", body(importLines(50, host), "")); code != http.StatusOK || strings.Count(out, `"valid":true`) != 50 {
		t.Errorf("50 lines to validate: %d", code)
	}
	for _, extra := range []string{`,"test":true`, `,"save":true`} {
		if code, _ := f.call(http.MethodPost, "/databases/import", body(importLines(11, host), extra)); code != http.StatusBadRequest {
			t.Errorf("11 lines %s: %d", extra, code)
		}
	}
	if tester.calls != 0 || store.createCalls != 0 {
		t.Errorf("refused imports tested %d or created %d", tester.calls, store.createCalls)
	}
	if code, _ := f.call(http.MethodPost, "/databases/import", body(importLines(10, host), `,"test":true`)); code != http.StatusOK || tester.calls != 10 {
		t.Errorf("10 lines to test: %d, %d tested", code, tester.calls)
	}
	// The import's own rate limit: an immediate second test is refused.
	if code, _ := f.call(http.MethodPost, "/databases/import", body(importLines(1, host), `,"test":true`)); code != http.StatusTooManyRequests {
		t.Errorf("second test right away: %d", code)
	}
	if code, _ := f.call(http.MethodPost, "/databases/import", body(importLines(1, host), "")); code != http.StatusOK {
		t.Errorf("validation is not limited: %d", code)
	}
}

func TestDatabaseImportSavesAllOrNothing(t *testing.T) {
	t.Parallel()
	type result struct {
		Saved          bool                    `json:"saved"`
		NotSavedReason string                  `json:"not_saved_reason"`
		Lines          []v1.DatabaseImportLine `json:"lines"`
	}
	run := func(t *testing.T, lines, extra string, tester *fakeDatabaseTester, store *fakeDatabases) (int, result) {
		t.Helper()
		f := newDatabaseFixture(t, roleAuthorizer{role: user.RoleSuperadmin}, store, tester)
		b, _ := json.Marshal(lines)
		code, out := f.call(http.MethodPost, "/databases/import", `{"lines":`+string(b)+`,"save":true`+extra+`}`)
		var r result
		_ = json.Unmarshal([]byte(out), &r)
		return code, r
	}
	good := "A,redis,rediss://:fake@a.example.com\nB,postgres,postgres://app:fake@b.example.com/app\n"

	t.Run("all good", func(t *testing.T) {
		t.Parallel()
		store := newFakeDatabases()
		code, r := run(t, good, "", &fakeDatabaseTester{}, store)
		if code != http.StatusOK || !r.Saved || store.createCalls != 1 || len(store.views) != 2 || r.Lines[0].ID == "" || r.Lines[1].ID == "" {
			t.Errorf("code %d, result %+v, %d create calls, %d stored", code, r, store.createCalls, len(store.views))
		}
	})
	t.Run("an invalid line saves nothing", func(t *testing.T) {
		t.Parallel()
		store := newFakeDatabases()
		_, r := run(t, good+"C,redis,ftp://c.example.com\n", `,"save_failed":true`, &fakeDatabaseTester{}, store)
		if r.Saved || r.NotSavedReason == "" || store.createCalls != 0 || r.Lines[2].Valid || r.Lines[2].Name != "" {
			t.Errorf("result %+v, %d create calls", r, store.createCalls)
		}
	})
	t.Run("a duplicate name saves nothing", func(t *testing.T) {
		t.Parallel()
		store := newFakeDatabases()
		_, r := run(t, good+"a,redis,redis://other.example.com\n", "", &fakeDatabaseTester{}, store)
		if r.Saved || store.createCalls != 0 || r.Lines[2].Error == "" {
			t.Errorf("result %+v", r)
		}
	})
	t.Run("a failed test saves nothing", func(t *testing.T) {
		t.Parallel()
		store := newFakeDatabases()
		tester := &fakeDatabaseTester{fail: map[string]monitor.Failure{"b.example.com": monitor.FailureTimeout}}
		_, r := run(t, good, "", tester, store)
		if r.Saved || store.createCalls != 0 || r.Lines[1].Test == nil || r.Lines[1].Test.Error.Class != "timeout" ||
			!strings.Contains(r.Lines[1].Test.Error.Message, "check the port") {
			t.Errorf("result %+v", r)
		}
	})
	t.Run("a failed test is saved when asked", func(t *testing.T) {
		t.Parallel()
		store := newFakeDatabases()
		tester := &fakeDatabaseTester{fail: map[string]monitor.Failure{"b.example.com": monitor.FailureTimeout}}
		_, r := run(t, good, `,"save_failed":true`, tester, store)
		if !r.Saved || store.createCalls != 1 || len(store.views) != 2 {
			t.Errorf("result %+v, stored %d", r, len(store.views))
		}
	})
	t.Run("a store failure saves nothing", func(t *testing.T) {
		t.Parallel()
		store := newFakeDatabases()
		store.failCreate = true
		code, _ := run(t, good, "", &fakeDatabaseTester{}, store)
		if code != http.StatusServiceUnavailable || len(store.views) != 0 {
			t.Errorf("code %d, stored %d", code, len(store.views))
		}
	})
}

func TestDatabaseListShowsUpDownOrUnknown(t *testing.T) {
	t.Parallel()
	now := time.Now()
	ago := func(d time.Duration) *time.Time { at := now.Add(-d); return &at }
	store := newFakeDatabases()
	add := func(id string, typ monitor.Type, live monitor.Live) {
		m := monitor.DatabaseDefaults()
		m.ID, m.Name, m.Type, m.URL, m.Active, m.SecretConfigured = id, id, typ, string(typ)+"://"+id+".example.com:5432", true, true
		store.views[id] = monitor.View{Monitor: m, Live: live}
	}
	ms := 12
	add("up", monitor.TypePostgres, monitor.Live{Status: monitor.StatusUp, LastCheckAt: ago(10 * time.Second), LastResponseMS: &ms})
	add("pending", monitor.TypeRedis, monitor.Live{Status: monitor.StatusPending, LastCheckAt: ago(5 * time.Second), LastFailure: monitor.FailureTimeout, LastResponseMS: &ms})
	add("down", monitor.TypePostgres, monitor.Live{Status: monitor.StatusDown, LastCheckAt: ago(5 * time.Second), DownSince: ago(time.Minute), LastFailure: monitor.FailureAuth})
	add("stale", monitor.TypeRedis, monitor.Live{Status: monitor.StatusUp, LastCheckAt: ago(101 * time.Second), LastResponseMS: &ms})
	add("never", monitor.TypePostgres, monitor.Live{Status: monitor.StatusUnknown})
	add("unreadable", monitor.TypePostgres, monitor.Live{Status: monitor.StatusUnknown, LastCheckAt: ago(time.Second), LastFailure: monitor.FailureCredentials})

	f := newDatabaseFixture(t, roleAuthorizer{role: user.RoleViewer}, store, nil)
	code, out := f.call(http.MethodGet, "/databases", "")
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, out)
	}
	var list v1.ListDatabasesResponse
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		t.Fatal(err)
	}
	got := map[string]v1.DatabaseResponse{}
	for _, d := range list.Databases {
		got[d.ID] = d
		if d.ChannelIDs != nil {
			t.Errorf("%s: a viewer sees the channel selection", d.ID)
		}
	}
	check := func(id, status string, latency, downSince bool, class string) {
		t.Helper()
		d := got[id]
		var c string
		if d.LastError != nil {
			c = d.LastError.Class
			if d.LastError.Message == "" || d.LastError.Level == "" {
				t.Errorf("%s: error without text or level", id)
			}
		}
		if d.Status != status || (d.LatencyMS != nil) != latency || (d.DownSince != nil) != downSince || c != class {
			t.Errorf("%s = %+v", id, d)
		}
	}
	check("up", "up", true, false, "")
	check("pending", "up", true, false, "timeout")
	check("down", "down", false, true, "auth")
	check("stale", "unknown", false, false, "")
	check("never", "unknown", false, false, "")
	check("unreadable", "unknown", false, false, "credentials")
	if !got["pending"].Pending || got["down"].LastError.Level != "warning" {
		t.Errorf("pending %+v, down %+v", got["pending"], got["down"])
	}
	if s := list.Summary; s.Total != 6 || s.Up != 2 || s.Down != 1 || s.Unknown != 3 {
		t.Errorf("summary = %+v", s)
	}
	if code, out := f.call(http.MethodGet, "/databases?status=down&type=postgres", ""); code != http.StatusOK || strings.Count(out, `"id":`) != 1 {
		t.Errorf("filtered: %d %s", code, out)
	}
	if code, _ := f.call(http.MethodGet, "/databases?status=pending", ""); code != http.StatusBadRequest {
		t.Errorf("status=pending: %d", code)
	}
}

func seededHistory(store *fakeDatabases, now time.Time) {
	ms := func(v int) *int { return &v }
	at := func(d time.Duration) time.Time { return now.Add(-d) }
	store.beats["db-1"] = []monitor.Heartbeat{
		{Time: at(5 * time.Hour), Status: monitor.StatusUp, ResponseMS: ms(12)},
		{Time: at(4 * time.Hour), Status: monitor.StatusPending, ResponseMS: ms(10_000), Failure: monitor.FailureAuth},
		{Time: at(3 * time.Hour), Status: monitor.StatusDown, ResponseMS: ms(10_000), Failure: monitor.FailureAuth},
		{Time: at(2 * time.Hour), Status: monitor.StatusUnknown, Failure: monitor.FailureConnect},
		{Time: at(time.Hour), Status: monitor.StatusUp, ResponseMS: ms(9)},
	}
	dur := 7200
	store.events["db-1"] = []monitor.Event{
		{ID: "e3", MonitorID: "db-1", Time: at(time.Hour), Kind: monitor.EventUp, DurationSeconds: &dur},
		{ID: "e2", MonitorID: "db-1", Time: at(2 * time.Hour), Kind: monitor.EventCertWarn},
		{ID: "e1", MonitorID: "db-1", Time: at(3 * time.Hour), Kind: monitor.EventDown, Failure: monitor.FailureAuth},
	}
}

func TestDatabaseHistoryEndpoints(t *testing.T) {
	t.Parallel()
	now := time.Now()
	store := newFakeDatabases()
	seededDatabase(store)
	seededHistory(store, now)
	f := newDatabaseFixture(t, roleAuthorizer{role: user.RoleViewer}, store, nil)
	get := func(path string, into any) string {
		t.Helper()
		code, out := f.call(http.MethodGet, path, "")
		if code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, code, out)
		}
		if err := json.Unmarshal([]byte(out), into); err != nil {
			t.Fatal(err)
		}
		return out
	}

	var hb v1.DatabaseHeartbeatsResponse
	get("/databases/db-1/heartbeats", &hb)
	var got []string
	for _, b := range hb.Heartbeats {
		s := fmt.Sprintf("%s/%v", b.Status, b.Pending)
		if b.LatencyMS != nil {
			s += fmt.Sprintf("/%dms", *b.LatencyMS)
		}
		if b.Error != nil {
			s += "/" + b.Error.Class
			if b.Error.Message == "" || b.Error.Message != monitor.DatabaseFailureMessage(monitor.Failure(b.Error.Class)) {
				t.Errorf("error text = %q", b.Error.Message)
			}
		}
		got = append(got, s)
	}
	want := []string{"up/false/12ms", "up/true/auth", "down/false/auth", "unknown/false/connect", "up/false/9ms"}
	if hb.DatabaseID != "db-1" || strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("heartbeats = %v, want %v", got, want)
	}
	get("/databases/db-1/heartbeats?limit=2", &hb)
	if len(hb.Heartbeats) != 2 || hb.Heartbeats[1].LatencyMS == nil || *hb.Heartbeats[1].LatencyMS != 9 {
		t.Errorf("limit=2 = %+v; want the newest two", hb.Heartbeats)
	}
	for _, bad := range []string{"0", "501", "x"} {
		if code, _ := f.call(http.MethodGet, "/databases/db-1/heartbeats?limit="+bad, ""); code != http.StatusBadRequest {
			t.Errorf("limit=%s: %d", bad, code)
		}
	}

	var hist v1.DatabaseHistoryResponse
	raw := get("/databases/db-1/history", &hist)
	if hist.Day == nil || *hist.Day != 75 || hist.Week == nil || *hist.Week != 75 || hist.Month == nil {
		t.Errorf("history = %s; want 75%% (3 of 4 judged checks)", raw)
	}

	var ev v1.DatabaseEventsResponse
	get("/databases/db-1/events", &ev)
	if len(ev.Events) != 2 || ev.Events[0].Kind != "up" || ev.Events[0].Error != nil || ev.Events[0].DurationSeconds == nil ||
		ev.Events[1].Kind != "down" || ev.Events[1].Error == nil || ev.Events[1].Error.Class != "auth" || ev.Events[1].DurationSeconds != nil {
		t.Errorf("events = %+v; want the recovery then the down, no certificate event", ev.Events)
	}

	var list v1.ListDatabasesResponse
	get("/databases", &list)
	if len(list.Databases) != 1 || len(list.Databases[0].Heartbeats) != 5 || !list.Databases[0].Heartbeats[1].Pending {
		t.Errorf("list heartbeats = %+v", list.Databases)
	}
	store.beats["db-1"] = nil
	for i := range v1.DatabaseListHeartbeats + 5 {
		store.beats["db-1"] = append(store.beats["db-1"], monitor.Heartbeat{Time: now.Add(time.Duration(i-40) * time.Minute), Status: monitor.StatusUp})
	}
	get("/databases", &list)
	if n := len(list.Databases[0].Heartbeats); n != v1.DatabaseListHeartbeats {
		t.Errorf("list carries %d heartbeats, want %d", n, v1.DatabaseListHeartbeats)
	}
	get("/databases/db-1/history", &hist)
	if hist.Month == nil || *hist.Month != 100 {
		t.Errorf("history after all-up = %+v", hist)
	}
}

func TestDatabaseHistoryNotFound(t *testing.T) {
	t.Parallel()
	store := newFakeDatabases()
	seededDatabase(store)
	// A website monitor's ID is unknown to the database store, as the real
	// repository's type scoping makes it; the handler must not reach past it.
	store.beats["site-1"] = []monitor.Heartbeat{{Time: time.Now(), Status: monitor.StatusUp}}
	f := newDatabaseFixture(t, roleAuthorizer{role: user.RoleSuperadmin}, store, nil)
	for _, id := range []string{"missing", "site-1"} {
		for _, p := range []string{"heartbeats", "history", "events"} {
			code, out := f.call(http.MethodGet, "/databases/"+id+"/"+p, "")
			if code != http.StatusNotFound || strings.Contains(out, "heartbeats") {
				t.Errorf("%s/%s: %d %s", id, p, code, out)
			}
		}
	}
	none := newDatabaseFixture(t, roleAuthorizer{role: user.RoleSuperadmin}, nil, nil)
	if code, _ := none.call(http.MethodGet, "/databases/db-1/history", ""); code != http.StatusServiceUnavailable {
		t.Errorf("no store: %d", code)
	}
}
