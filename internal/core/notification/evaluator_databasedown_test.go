package notification

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func (h *monitorHarness) checkDatabase(id, status, failure, text string, warning bool) time.Time {
	at := h.clock.now()
	h.source.update(id, func(m *EvalMonitor) {
		if m.Status != status {
			m.StatusSince = at
		}
		if status == "down" && m.Status != "down" {
			m.DownSince = &at
		}
		if status != "down" {
			m.DownSince = nil
		}
		m.Status, m.LastFailure, m.FailureText, m.FailureWarning, m.LastCheckAt = status, failure, text, warning, &at
	})
	return at
}

func freshDatabase(id string, at time.Time) EvalMonitor {
	return EvalMonitor{MonitorID: id, Database: true, Active: true, Status: "up", LastCheckAt: &at, FreshFor: 100 * time.Second}
}

func TestDatabaseDownFiresAndRecovers(t *testing.T) {
	h := newMonitorHarness(t, nil)
	m := freshDatabase("db", h.clock.now())
	h.source.monitors["db"] = &m

	h.clock.advance(10 * time.Second)
	h.checkDatabase("db", "pending", "connect", "Cannot reach the host.", false)
	if got := h.tick(); len(got) != 0 {
		t.Fatalf("one failure (pending) sent %+v", got)
	}
	h.clock.advance(10 * time.Second)
	downAt := h.checkDatabase("db", "down", "connect", "Cannot reach the host.", false)
	got := h.tick()
	if len(got) != 1 {
		t.Fatalf("down sent %d, want 1", len(got))
	}
	n := got[0]
	if n.Trigger != TriggerDatabaseDown || n.Kind != KindFiring || n.Severity != SeverityCritical || n.MonitorID != "db" {
		t.Fatalf("notification = %+v", n)
	}
	if n.Title != "Database down" || n.Message != "The database is down. Cannot reach the host." ||
		n.Details.Failure != "connect" || n.Details.DownSince == nil || !n.Details.DownSince.Equal(downAt) {
		t.Errorf("text or details = %q %q %+v", n.Title, n.Message, n.Details)
	}
	if s, _ := h.state(TriggerWebsiteDown, "db"); s.State != "" {
		t.Errorf("a database monitor got a website_down state: %+v", s)
	}

	h.clock.advance(30 * time.Second)
	h.checkDatabase("db", "down", "connect", "Cannot reach the host.", false)
	if got := h.tick(); len(got) != 0 {
		t.Errorf("still down re-sent %+v", got)
	}
	h.clock.advance(30 * time.Second)
	h.checkDatabase("db", "up", "", "", false)
	got = h.tick()
	if len(got) != 1 || got[0].Kind != KindRecovered || got[0].Message != "The database is up again." ||
		got[0].Details.OutageSeconds == nil || *got[0].Details.OutageSeconds != 60 {
		t.Fatalf("recovery = %+v", got)
	}
}

func TestDatabaseDownSeverityFollowsTheFailureClass(t *testing.T) {
	for _, c := range []struct {
		failure string
		warning bool
		want    Severity
	}{
		{"auth", true, SeverityWarning},
		{"database_not_found", true, SeverityWarning},
		{"too_many_connections", false, SeverityCritical},
		{"timeout", false, SeverityCritical},
		{"tls", false, SeverityCritical},
		{"blocked", false, SeverityCritical},
	} {
		h := newMonitorHarness(t, nil)
		m := freshDatabase("db", h.clock.now())
		h.source.monitors["db"] = &m
		h.clock.advance(time.Second)
		h.checkDatabase("db", "down", c.failure, "text", c.warning)
		got := h.tick()
		if len(got) != 1 || got[0].Severity != c.want {
			t.Errorf("%s: sent %+v, want one %s", c.failure, got, c.want)
		}
	}
}

func TestDatabaseDownWaitsOutAGapButKeepsAFiredAlert(t *testing.T) {
	h := newMonitorHarness(t, nil)
	m := freshDatabase("db", h.clock.now())
	h.source.monitors["db"] = &m
	h.clock.advance(time.Second)
	h.checkDatabase("db", "down", "timeout", "text", false)
	if got := h.tick(); len(got) != 1 {
		t.Fatalf("down sent %d", len(got))
	}
	// Atlas loses its own network: the stored verdict is down, then up,
	// but nothing moves the sent alert until a fresh result comes in.
	h.offline = true
	h.clock.advance(time.Minute)
	h.source.update("db", func(m *EvalMonitor) { m.Status = "up" })
	if got := h.tick(); len(got) != 0 {
		t.Errorf("offline sent %+v", got)
	}
	h.clock.advance(5 * time.Minute) // the result is now too old as well
	h.offline = false
	if got := h.tick(); len(got) != 0 {
		t.Errorf("stale result sent %+v", got)
	}
	if s, _ := h.state(TriggerDatabaseDown, "db"); s.State != StateFiring {
		t.Fatalf("fired alert became %s across the gap", s.State)
	}
	h.checkDatabase("db", "up", "", "", false)
	if got := h.tick(); len(got) != 1 || got[0].Kind != KindRecovered {
		t.Errorf("a fresh good result sent %+v, want the recovery", got)
	}
}

func TestDatabaseDownNeverJudgesAWebsite(t *testing.T) {
	h := newMonitorHarness(t, nil, upMonitor("web"))
	h.markDown("web", 503)
	got := h.tick()
	if len(got) != 1 || got[0].Trigger != TriggerWebsiteDown {
		t.Fatalf("website down sent %+v", got)
	}
	if s, _ := h.state(TriggerDatabaseDown, "web"); s.State != "" {
		t.Errorf("a website got a database_down state: %+v", s)
	}
}

func TestDatabaseDownRuleSpec(t *testing.T) {
	if TriggerDatabaseDown.SubjectKind() != SubjectDatabase {
		t.Fatal("database_down is not a database trigger")
	}
	if err := (RuleSpec{Trigger: TriggerDatabaseDown, NodeID: "n1"}).Validate(); err == nil {
		t.Error("a node override of database_down validated")
	}
	if err := (RuleSpec{Trigger: TriggerDatabaseDown, MonitorID: "db"}).Validate(); err != nil {
		t.Errorf("a database override: %v", err)
	}
	for _, r := range MonitorRules(nil, "web") {
		if r.Key == TriggerDatabaseDown {
			t.Error("a website's rule list offers database_down")
		}
	}
}

func TestDatabaseCardShowsNameTypeAddressAndClassOnly(t *testing.T) {
	d := Delivery{Kind: KindFiring, Trigger: TriggerDatabaseDown, MonitorID: "db", MonitorName: "Orders",
		MonitorHost: "postgres://db.example.com:5432", Severity: SeverityWarning, Title: "Database down",
		Message: "The database is down. Login failed: database is reachable, check the username and password",
		Details: MonitorDetails{Failure: "auth"}}
	facts := monitorFacts(d)
	if facts[0] != [2]string{"Database", "Orders"} || facts[1] != [2]string{"Address", "postgres://db.example.com:5432"} {
		t.Errorf("facts = %v", facts)
	}
	raw, _ := json.Marshal(facts)
	for _, word := range []string{"password=", "@db.example.com", "user="} {
		if strings.Contains(string(raw), word) {
			t.Errorf("card facts hold %q: %s", word, raw)
		}
	}
}
