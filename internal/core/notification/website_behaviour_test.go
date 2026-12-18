package notification

import (
	"testing"
	"time"
)

// These tests pin how website monitors are evaluated, so that the stricter
// rules for database monitors cannot leak into them. They use no field a
// website does not need: they pass unchanged on the code from before
// database monitors existed.

func holdWebsiteDown(h *monitorHarness, forSeconds int) {
	h.rules.mu.Lock()
	defer h.rules.mu.Unlock()
	rule := h.rules.rules[TriggerWebsiteDown]
	rule.ForSeconds = forSeconds
	h.rules.rules[TriggerWebsiteDown] = rule
}

func TestWebsitePendingAlertSurvivesAGap(t *testing.T) {
	h := newMonitorHarness(t, nil, upMonitor("site"))
	holdWebsiteDown(h, 120)
	h.markDown("site", 503)
	pendingSince := h.clock.now()
	if got := h.tick(); len(got) != 0 {
		t.Fatalf("a held rule fired at once: %+v", got)
	}

	// The probe loses connectivity for ten minutes.
	h.offline = true
	for range 10 {
		h.clock.advance(time.Minute)
		if got := h.tick(); len(got) != 0 {
			t.Fatalf("sent during the gap: %+v", got)
		}
	}
	s, _ := h.state(TriggerWebsiteDown, "site")
	if s.State != StatePending || !s.StateSince.Equal(pendingSince) {
		t.Fatalf("state after the gap = %+v, want the same pending alert since %v", s, pendingSince)
	}

	// Its hold kept running through the gap, so it fires on the first tick after.
	h.offline = false
	if got := h.tick(); len(got) != 1 || got[0].Kind != KindFiring {
		t.Errorf("after the gap = %+v, want one firing", got)
	}
}

func TestWebsiteStaleResultStillCounts(t *testing.T) {
	h := newMonitorHarness(t, nil, upMonitor("site"), upMonitor("held"))
	holdWebsiteDown(h, 3600)
	h.markDown("held", 503)
	h.tick()

	// No new check result for a day: the last verdict stands, a held alert
	// completes on it and nothing is reset.
	h.clock.advance(24 * time.Hour)
	if got := h.tick(); len(got) != 1 || got[0].MonitorID != "held" || got[0].Kind != KindFiring {
		t.Fatalf("a day-old down = %+v, want one firing", got)
	}
	h.clock.advance(24 * time.Hour)
	if got := h.tick(); len(got) != 0 {
		t.Errorf("a two-day-old down re-sent %+v", got)
	}
	if s, _ := h.state(TriggerWebsiteDown, "held"); s.State != StateFiring {
		t.Errorf("state = %s, want still firing", s.State)
	}

	h.markUp("held")
	h.clock.advance(24 * time.Hour)
	if got := h.tick(); len(got) != 1 || got[0].Kind != KindRecovered {
		t.Errorf("a day-old up = %+v, want one recovered", got)
	}
}
