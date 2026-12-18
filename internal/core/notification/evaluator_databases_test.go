package notification

import (
	"context"
	"testing"
	"time"
)

// These tests put database alert states in place and drive the shared
// machinery directly; evaluator_databasedown_test.go covers the rule end to
// end.

func databaseMonitor(id string, checkedAt time.Time) EvalMonitor {
	return EvalMonitor{MonitorID: id, Database: true, Active: true, Status: "down", LastCheckAt: &checkedAt, FreshFor: 95 * time.Second}
}

func (h *monitorHarness) seedState(t *testing.T, id string, kind StateKind) {
	t.Helper()
	at := h.clock.now()
	if err := h.states.UpsertState(context.Background(), State{Trigger: TriggerDatabaseDown, MonitorID: id, State: kind,
		Severity: SeverityCritical, StateSince: at, ConditionSince: &at, UpdatedAt: at}); err != nil {
		t.Fatal(err)
	}
}

func TestDatabasePendingAlertDoesNotSurviveAGap(t *testing.T) {
	gaps := map[string]func(*monitorHarness){
		"probe offline":   func(h *monitorHarness) { h.offline = true },
		"result too old":  func(h *monitorHarness) { h.clock.advance(96 * time.Second) },
		"status unknown":  func(h *monitorHarness) { h.source.update("db", func(m *EvalMonitor) { m.Status = "unknown" }) },
		"never completed": func(h *monitorHarness) { h.source.update("db", func(m *EvalMonitor) { m.LastCheckAt = nil }) },
	}
	for name, open := range gaps {
		for _, kind := range []StateKind{StatePending, StateFiring} {
			h := newMonitorHarness(t, nil)
			// A hold, so a seeded pending state is waiting rather than an
			// unsent transition.
			h.rules.rules[TriggerDatabaseDown] = Rule{Trigger: TriggerDatabaseDown, Enabled: true, ForSeconds: 60, SendRecovery: true}
			m := databaseMonitor("db", h.clock.now())
			h.source.monitors["db"] = &m
			h.seedState(t, "db", kind)

			if got := h.tick(); len(got) != 0 {
				t.Fatalf("%s: sent %+v before the gap", name, got)
			}
			if s, _ := h.state(TriggerDatabaseDown, "db"); s.State != kind {
				t.Fatalf("%s: a fresh result changed %s to %s", name, kind, s.State)
			}
			open(h)
			if got := h.tick(); len(got) != 0 {
				t.Errorf("%s: sent %+v", name, got)
			}
			want := StateOK
			if kind == StateFiring {
				want = StateFiring // only a real result may end a sent alert
			}
			if s, _ := h.state(TriggerDatabaseDown, "db"); s.State != want {
				t.Errorf("%s: %s became %s, want %s", name, kind, s.State, want)
			}
		}
	}
}

func TestOnlyANewCheckResultMovesADatabaseAlert(t *testing.T) {
	h := newMonitorHarness(t, nil)
	rule := Rule{Trigger: TriggerDatabaseDown, Enabled: true, ForSeconds: 60, RecoverySeconds: 60, SendRecovery: true}
	m := databaseMonitor("db", h.clock.now())
	evaluate := func(down bool) (StateKind, int) {
		before := len(h.notifier.all())
		h.eval.evaluateMonitorSubject(context.Background(), rule, TriggerDatabaseDown, m, subjectRef{MonitorID: "db"}, down, nil,
			func(*float64) Severity { return SeverityCritical }, h.clock.now(),
			func(Kind, Severity) (string, string) { return "t", "m" }, nil)
		s, _ := h.state(TriggerDatabaseDown, "db")
		return s.State, len(h.notifier.all()) - before
	}
	checked := func() { at := h.clock.now(); m.LastCheckAt = &at }

	if s, n := evaluate(true); s != StatePending || n != 0 {
		t.Fatalf("first failure = %s, %d sent", s, n)
	}
	h.clock.advance(2 * time.Minute)
	if s, n := evaluate(true); s != StatePending || n != 0 {
		t.Fatalf("the hold completed with no new check: %s, %d sent", s, n)
	}
	checked()
	if s, n := evaluate(true); s != StateFiring || n != 1 {
		t.Fatalf("a new failed check after the hold = %s, %d sent", s, n)
	}
	h.clock.advance(time.Second)
	if s, n := evaluate(false); s != StateFiring || n != 0 {
		t.Fatalf("recovery began with no new check: %s, %d sent", s, n)
	}
	checked()
	if s, _ := evaluate(false); s != StateRecovering {
		t.Fatalf("a new good check = %s", s)
	}
	h.clock.advance(2 * time.Minute)
	if s, n := evaluate(false); s != StateRecovering || n != 0 {
		t.Fatalf("recovery completed with no new check: %s, %d sent", s, n)
	}
	checked()
	if s, n := evaluate(false); s != StateOK || n != 1 {
		t.Fatalf("a second good check after the hold = %s, %d sent", s, n)
	}
}

func TestUnsentDatabaseAlertIsRetriedWithoutANewCheck(t *testing.T) {
	h := newMonitorHarness(t, nil)
	rule := Rule{Trigger: TriggerDatabaseDown, Enabled: true, SendRecovery: true}
	m := databaseMonitor("db", h.clock.now().Add(-time.Second))
	h.seedState(t, "db", StatePending) // queued nothing: the enqueue failed
	h.clock.advance(30 * time.Second)
	h.eval.evaluateMonitorSubject(context.Background(), rule, TriggerDatabaseDown, m, subjectRef{MonitorID: "db"}, true, nil,
		func(*float64) Severity { return SeverityCritical }, h.clock.now(),
		func(Kind, Severity) (string, string) { return "t", "m" }, nil)
	if got := h.notifier.all(); len(got) != 1 || got[0].Kind != KindFiring {
		t.Errorf("retry sent %+v, want one firing", got)
	}
}

// The website rules never judge a database monitor, and a website with the
// same age, status and state is judged as it always was.
func TestAgeRulesApplyToDatabasesOnly(t *testing.T) {
	for _, database := range []bool{false, true} {
		h := newMonitorHarness(t, nil)
		m := databaseMonitor("mon", h.clock.now().Add(-24*time.Hour))
		m.Database = database
		h.source.monitors["mon"] = &m
		got := h.tick()
		if database && len(got) != 0 {
			t.Errorf("a day-old database result sent %+v", got)
		}
		if !database && (len(got) != 1 || got[0].Kind != KindFiring) {
			t.Errorf("a day-old website result sent %+v, want one firing", got)
		}
	}
}
