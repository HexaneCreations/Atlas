package monitor

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

const storedFakePassword = "fake-p@ss/w#rd?:%zz"

func TestCredentialsEncodeDecodeRoundTrip(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"postgres://app:" + storedFakePassword + "@db.example.com:6543/orders?sslmode=verify-full&application_name=atlas-x",
		"rediss://default:" + storedFakePassword + "@cache.example.com/3",
		"redis://cache.example.com",
	} {
		target, c, err := ParseConnString(raw)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		plain, err := EncodeCredentials(c)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		back, err := DecodeCredentials(plain)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		if back.get() != c.get() || back.Type() != target.Type {
			t.Errorf("round trip changed the credentials of a %s string", target.Type)
		}
		for _, shown := range []string{fmt.Sprint(back), fmt.Sprintf("%+v %#v", back, struct{ C Credentials }{back})} {
			if strings.Contains(shown, "fake-p") || strings.Contains(shown, "orders") {
				t.Errorf("decoded credentials print a secret: %q", shown)
			}
		}
	}
}

func TestDecodeCredentialsRefusesWhatEncodeNeverWrites(t *testing.T) {
	t.Parallel()
	for _, plain := range []string{
		``, `not json ` + storedFakePassword, `{"type":"http","tls":"require"}`,
		`{"type":"postgres","tls":"require","password":"` + storedFakePassword + `"}`,
		`{"type":"redis","tls":"sometimes","password":"` + storedFakePassword + `"}`,
	} {
		_, err := DecodeCredentials([]byte(plain))
		if err == nil {
			t.Errorf("decoded %q", plain)
			continue
		}
		if strings.Contains(err.Error(), "fake-p") {
			t.Errorf("error leaks the password: %v", err)
		}
	}
	if _, err := EncodeCredentials(Credentials{}); err == nil {
		t.Error("encoded empty credentials")
	}
}

func TestMonitorTargetAndValidateDatabase(t *testing.T) {
	t.Parallel()
	target, _, err := ParseConnString("postgresql://app:" + storedFakePassword + "@[2001:db8::7]:6543/x")
	if err != nil {
		t.Fatal(err)
	}
	m := DatabaseDefaults()
	m.Name, m.Type, m.URL = "orders", target.Type, DatabaseURL(target)
	if strings.Contains(m.URL, "app") || strings.Contains(m.URL, "fake") {
		t.Fatalf("stored url holds a credential: %q", m.URL)
	}
	if got, ok := MonitorTarget(m); !ok || got != target {
		t.Fatalf("MonitorTarget = %+v %v, want %+v", got, ok, target)
	}
	if err := ValidateDatabase(m); err != nil {
		t.Fatalf("defaults invalid: %v", err)
	}
	if m.IntervalSeconds != 30 || m.TimeoutSeconds != 10 || m.RetryIntervalSeconds != 10 || m.Retries != 1 {
		t.Errorf("defaults = %d/%d/%d/%d", m.IntervalSeconds, m.TimeoutSeconds, m.RetryIntervalSeconds, m.Retries)
	}
	bad := []func(*Monitor){
		func(m *Monitor) { m.RetryIntervalSeconds = 9 },
		func(m *Monitor) { m.TimeoutSeconds = 30 },
		func(m *Monitor) { m.TimeoutSeconds = 0 },
		func(m *Monitor) { m.IntervalSeconds = 19 },
		func(m *Monitor) { m.Name = " " },
		func(m *Monitor) { m.Type = TypeHTTP },
		func(m *Monitor) { m.URL = "redis://" + target.Address() },
		func(m *Monitor) { m.URL = "postgres://db.example.com" },
	}
	for i, change := range bad {
		c := m
		change(&c)
		if err := ValidateDatabase(c); err == nil {
			t.Errorf("case %d validated", i)
		}
	}
}

func TestDecideDatabaseForUsesTheMonitorsTiming(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	m := DatabaseDefaults()
	m.IntervalSeconds, m.TimeoutSeconds = 120, 20
	fail := Result{Failure: FailureConnect}
	c, _, _, wait := DecideDatabaseFor(m, Counters{Status: StatusUp}, fail, false, start)
	if c.Status != StatusPending || wait != 10*time.Second {
		t.Fatalf("first failure: %s, next %v", c.Status, wait)
	}
	// Two retry intervals and the timeout later still confirms it ...
	if next, _, ev, wait := DecideDatabaseFor(m, c, fail, false, start.Add(40*time.Second)); next.Status != StatusDown || ev == nil || wait != 2*time.Minute {
		t.Errorf("confirming failure: %s %v next %v", next.Status, ev, wait)
	}
	// ... a moment more starts a new streak.
	if next, _, _, _ := DecideDatabaseFor(m, c, fail, false, start.Add(41*time.Second)); next.Status != StatusPending {
		t.Errorf("late failure: %s", next.Status)
	}
}

// fakeDatabases is a [DatabaseChecker] returning results by monitor id.
type fakeDatabases struct {
	mu      sync.Mutex
	results map[string]Result
	seen    map[string]Credentials
}

func (f *fakeDatabases) CheckMonitor(_ context.Context, m Monitor, c Credentials) Result {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.seen == nil {
		f.seen = map[string]Credentials{}
	}
	f.seen[m.ID] = c
	return f.results[m.ID]
}

func dueDatabase(t *testing.T, id, raw string) Due {
	t.Helper()
	target, c, err := ParseConnString(raw)
	if err != nil {
		t.Fatal(err)
	}
	m := DatabaseDefaults()
	m.ID, m.Name, m.Type, m.URL = id, id, target.Type, DatabaseURL(target)
	return Due{Monitor: m, Credentials: c, Counters: Counters{Status: StatusUp}}
}

func TestSchedulerDispatchesDatabasesByType(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	pg := dueDatabase(t, "pg", "postgres://app:"+storedFakePassword+"@pg.example.com/app")
	rd := dueDatabase(t, "rd", "rediss://:"+storedFakePassword+"@cache.example.com")
	web := dueMonitor("web", "web.example.com")
	store, websites := &fakeStore{due: []Due{pg, rd, web}}, &fakeChecker{results: map[string]Result{"web": {Up: true}}}
	dbs := &fakeDatabases{results: map[string]Result{"pg": {Up: true, ResponseMS: 7}, "rd": {Failure: FailureAuth}}}
	s := NewScheduler(SchedulerOptions{Store: store, Checker: websites, Databases: dbs, Now: func() time.Time { return now }})
	s.RunDue(context.Background())
	s.Wait()

	if len(websites.secrets) != 1 || len(dbs.seen) != 2 {
		t.Fatalf("website checks %d, database checks %d; want 1 and 2", len(websites.secrets), len(dbs.seen))
	}
	if dbs.seen["pg"].get() != pg.Credentials.get() {
		t.Error("the database checker did not get the monitor's credentials")
	}
	recs := map[string]CheckRecord{}
	for _, r := range store.records {
		recs[r.MonitorID] = r
	}
	if r := recs["pg"]; r.Counters.Status != StatusUp || !r.NextCheckAt.Equal(now.Add(30*time.Second)) {
		t.Errorf("postgres record = %+v", r)
	}
	if r := recs["rd"]; r.Counters.Status != StatusPending || r.Result.Failure != FailureAuth ||
		!r.NextCheckAt.Equal(now.Add(10*time.Second)) || r.KeepLastCheck {
		t.Errorf("redis record = %+v", r)
	}
	if r := recs["web"]; r.Counters.Status != StatusUp || !r.NextCheckAt.Equal(now.Add(time.Minute)) {
		t.Errorf("website record = %+v", r)
	}
}

func TestSchedulerKeepsADatabasesLastCheckWhenOffline(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	outage := NewOutageDetector(nil)
	var due []Due
	results := map[string]Result{}
	for i := range 4 {
		id := fmt.Sprintf("db%d", i)
		due = append(due, dueDatabase(t, id, fmt.Sprintf("redis://cache%d.example.com", i)))
		results[id] = Result{Failure: FailureTimeout}
	}
	store := &fakeStore{due: due}
	s := NewScheduler(SchedulerOptions{Store: store, Databases: &fakeDatabases{results: results}, Outage: outage,
		MaxConcurrent: 1, Now: func() time.Time { return now }})
	for range due {
		s.RunDue(context.Background())
		s.Wait()
	}
	last := store.records[len(store.records)-1]
	if last.Heartbeat != StatusUnknown || !last.KeepLastCheck || last.Counters.Status != StatusUp {
		t.Errorf("with the probe offline, record = %+v; want unknown, last check kept, status unchanged", last)
	}
}

func TestSchedulerWithoutADatabaseCheckerReschedules(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	store := &fakeStore{due: []Due{dueDatabase(t, "pg", "postgres://app:"+storedFakePassword+"@pg.example.com/app")}}
	s := NewScheduler(SchedulerOptions{Store: store, Checker: &fakeChecker{}, Now: func() time.Time { return now }})
	s.RunDue(context.Background())
	s.Wait()
	if len(store.records) != 0 || !store.resched["pg"].Equal(now.Add(30*time.Second)) {
		t.Errorf("records %d, rescheduled %v", len(store.records), store.resched)
	}
}
