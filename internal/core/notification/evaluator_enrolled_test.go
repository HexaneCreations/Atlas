package notification

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func enrolledSent(h *evalHarness) []Notification {
	var out []Notification
	for _, n := range h.notifier.all() {
		if n.Trigger == TriggerNodeEnrolled {
			out = append(out, n)
		}
	}
	return out
}

func TestEvaluatorAnnouncesANewNodeOnce(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	first := start.Add(-time.Minute)
	h := newHarness(t, []EvalNode{{NodeID: "n1", LastSeenAt: start, FirstSeenAt: first}}, "")

	h.eval.EvaluateOnce(context.Background())
	h.clock.advance(30 * time.Second)
	h.eval.EvaluateOnce(context.Background())

	got := enrolledSent(h)
	if len(got) != 1 {
		t.Fatalf("sent %d new-server notifications, want 1", len(got))
	}
	n := got[0]
	wantID := "node_enrolled:n1:" + jsonInt(first.Unix())
	if n.EventID != wantID || n.Kind != KindFiring || n.Severity != SeverityWarning || n.NodeID != "n1" {
		t.Errorf("notification = %+v, want id %s, firing, warning, node n1", n, wantID)
	}
}

func TestEvaluatorRetriesANewNodeAfterAFailedEnqueue(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	h := newHarness(t, []EvalNode{{NodeID: "n1", LastSeenAt: start, FirstSeenAt: start}}, "")
	h.notifier.err = context.DeadlineExceeded
	h.eval.EvaluateOnce(context.Background())
	h.notifier.mu.Lock()
	h.notifier.err = nil
	h.notifier.mu.Unlock()
	h.eval.EvaluateOnce(context.Background())
	if got := enrolledSent(h); len(got) != 1 {
		t.Fatalf("sent %d after a failed then a good tick, want 1", len(got))
	}
}

func TestEvaluatorDoesNotAnnounce(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	recent := start.Add(-time.Minute)
	muted := start.Add(time.Hour)
	for name, tc := range map[string]struct {
		node  EvalNode
		local string
	}{
		"old node":         {node: EvalNode{NodeID: "n1", LastSeenAt: start, FirstSeenAt: start.Add(-NodeEnrolledWindow)}},
		"existing at boot": {node: EvalNode{NodeID: "n1", LastSeenAt: start, FirstSeenAt: start.AddDate(0, -2, 0)}},
		"no first seen":    {node: EvalNode{NodeID: "n1", LastSeenAt: start}},
		"muted":            {node: EvalNode{NodeID: "n1", LastSeenAt: start, FirstSeenAt: recent, AlertsMutedUntil: &muted}},
		"archived":         {node: EvalNode{NodeID: "n1", LastSeenAt: start, FirstSeenAt: recent, ArchivedAt: &recent}},
		"local":            {node: EvalNode{NodeID: "n1", LastSeenAt: start, FirstSeenAt: recent}, local: "n1"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, []EvalNode{tc.node}, tc.local)
			h.eval.EvaluateOnce(context.Background())
			if got := enrolledSent(h); len(got) != 0 {
				t.Fatalf("sent %d new-server notifications, want 0", len(got))
			}
		})
	}
}

func TestEvaluatorStopsAnnouncingAfterTheWindow(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	h := newHarness(t, []EvalNode{{NodeID: "n1", LastSeenAt: start, FirstSeenAt: start.Add(-NodeEnrolledWindow + time.Second)}}, "")
	h.notifier.err = context.DeadlineExceeded
	h.eval.EvaluateOnce(context.Background())
	h.notifier.mu.Lock()
	h.notifier.err = nil
	h.notifier.mu.Unlock()
	h.clock.advance(time.Second)
	h.eval.EvaluateOnce(context.Background())
	if got := enrolledSent(h); len(got) != 0 {
		t.Fatalf("sent %d past the window, want 0", len(got))
	}
}

func jsonInt(v int64) string { b, _ := json.Marshal(v); return string(b) }

func enrolledDelivery() Delivery {
	return Delivery{
		Kind: KindFiring, Trigger: TriggerNodeEnrolled, NodeID: "n1", NodeName: "web-7", NodeAddress: "10.0.0.7",
		Severity: SeverityWarning, Title: "New server joined", Message: "A new server started reporting to Atlas.",
		CreatedAt: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC),
	}
}

func TestAdaptiveCardNewServerJoined(t *testing.T) {
	t.Parallel()
	card := buildCard(enrolledDelivery(), "https://atlas.example.test")
	body := card["body"].([]map[string]any)
	if body[0]["text"] != "New server joined: web-7" || body[0]["color"] != "Accent" {
		t.Errorf("title = %v, want New server joined: web-7 in Accent", body[0])
	}
	if !strings.HasPrefix(body[1]["text"].(string), "Joined {{DATE(") {
		t.Errorf("time line = %q, want Joined in local time", body[1]["text"])
	}
	b, _ := json.Marshal(card)
	s := string(b)
	for _, bad := range []string{"warning", "Severity", "node_enrolled", "Fired", `"Node"`} {
		if strings.Contains(s, bad) {
			t.Errorf("card contains %q: %s", bad, s)
		}
	}
	for _, want := range []string{`"Server"`, "web-7", "10.0.0.7", "A new server started reporting to Atlas."} {
		if !strings.Contains(s, want) {
			t.Errorf("card lacks %q: %s", want, s)
		}
	}
	actions := card["actions"].([]map[string]any)
	if len(actions) != 1 || actions[0]["title"] != "Open in Atlas" || actions[0]["url"] != "https://atlas.example.test/nodes" {
		t.Errorf("actions = %v, want Open in Atlas to /nodes", actions)
	}
	if fb := cardFallbackText(enrolledDelivery()); !strings.HasPrefix(fb, "New server joined: web-7\n") {
		t.Errorf("fallback = %q", fb)
	}
}

func TestAdaptiveCardNewServerJoinedWithoutAName(t *testing.T) {
	t.Parallel()
	d := enrolledDelivery()
	d.NodeName = ""
	if got := cardTitle(d); got != "New server joined: n1" {
		t.Errorf("title = %q, want New server joined: n1", got)
	}
}
