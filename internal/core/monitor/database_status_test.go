package monitor

import (
	"context"
	"testing"
	"time"
)

func TestDatabaseWithUnreadableCredentialsTurnsUnknown(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	since := now.Add(-time.Hour)
	for _, typ := range []Type{TypePostgres, TypeRedis} {
		for _, status := range []Status{StatusUnknown, StatusUp, StatusPending, StatusDown} {
			d := dueMonitor("db", "db.example")
			d.Monitor.Type, d.SecretUnreadable = typ, true
			d.Counters = Counters{Status: status, StatusSince: since, ConsecutiveFailures: 2, ConsecutiveSuccesses: 1, DownSince: &since}
			store, checker := &fakeStore{due: []Due{d}}, &fakeChecker{}
			s := NewScheduler(SchedulerOptions{Store: store, Checker: checker, Now: func() time.Time { return now }})
			s.RunDue(context.Background())
			s.Wait()
			if len(checker.secrets) != 0 || len(store.records) != 1 {
				t.Fatalf("%s %s: checked %d, recorded %d; want 0 and 1", typ, status, len(checker.secrets), len(store.records))
			}
			wantSince := now
			if status == StatusUnknown {
				wantSince = since
			}
			rec := store.records[0]
			if c := rec.Counters; c.Status != StatusUnknown || c.ConsecutiveFailures != 0 || c.ConsecutiveSuccesses != 0 ||
				c.DownSince != nil || !c.StatusSince.Equal(wantSince) {
				t.Errorf("%s %s: counters = %+v", typ, status, c)
			}
			if rec.Heartbeat != StatusUnknown || rec.Result.Failure != FailureCredentials || rec.Event != nil ||
				!rec.NextCheckAt.Equal(now.Add(time.Minute)) {
				t.Errorf("%s %s: record = %+v", typ, status, rec)
			}
		}
	}
}

func TestCurrentStatus(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) *time.Time { at := now.Add(-d); return &at }
	m := Monitor{Type: TypePostgres, Active: true, IntervalSeconds: 30, RetryIntervalSeconds: 20, TimeoutSeconds: 5}
	if m.FreshFor() != 95*time.Second {
		t.Fatalf("FreshFor = %v, want three intervals and the timeout", m.FreshFor())
	}
	tests := []struct {
		name   string
		typ    Type
		active bool
		last   *time.Time
		want   Status
	}{
		{"fresh postgres", TypePostgres, true, ago(95 * time.Second), StatusDown},
		{"stale postgres", TypePostgres, true, ago(96 * time.Second), StatusUnknown},
		{"stale redis", TypeRedis, true, ago(time.Hour), StatusUnknown},
		{"never checked", TypeRedis, true, nil, StatusUnknown},
		{"paused", TypePostgres, false, ago(time.Hour), StatusDown},
		{"stale website", TypeHTTP, true, ago(24 * time.Hour), StatusDown},
		{"website with no type set", "", true, nil, StatusDown},
	}
	for _, tt := range tests {
		m.Type, m.Active = tt.typ, tt.active
		v := View{Monitor: m, Live: Live{Status: StatusDown, LastCheckAt: tt.last}}
		if got := v.CurrentStatus(now); got != tt.want {
			t.Errorf("%s: %s, want %s", tt.name, got, tt.want)
		}
	}
}
