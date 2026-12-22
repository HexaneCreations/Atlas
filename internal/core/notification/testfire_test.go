package notification

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hexane/atlas/internal/platform/errs"
)

type testFireHarness struct {
	t          *testing.T
	engine     *Engine
	deliveries *fakeDeliveryStore
	teams      *recordingSender
	webhook    *recordingSender
	after      chan time.Time
	waited     []time.Duration

	mu  sync.Mutex
	now time.Time
}

func newTestFireHarness(t *testing.T) *testFireHarness {
	t.Helper()
	h := &testFireHarness{
		t: t, deliveries: newFakeDeliveryStore(), teams: &recordingSender{}, webhook: &recordingSender{},
		after: make(chan time.Time), now: time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC),
	}
	channels := newFakeChannelStore(
		Channel{ID: "a", Name: "a", Type: ChannelTeams, Enabled: true, MinSeverity: SeverityWarning},
		Channel{ID: "b", Name: "b", Type: ChannelTeams, Enabled: false, MinSeverity: SeverityCritical},
		Channel{ID: "w", Name: "w", Type: ChannelWebhook, Enabled: true, MinSeverity: SeverityWarning},
	)
	h.engine = NewEngine(Options{
		Channels: channels, Deliveries: h.deliveries,
		Senders:     map[ChannelType]Sender{ChannelTeams: h.teams, ChannelWebhook: h.webhook},
		TestFireNow: h.clock,
		TestFireAfter: func(d time.Duration) <-chan time.Time {
			h.mu.Lock()
			h.waited = append(h.waited, d)
			h.mu.Unlock()
			return h.after
		},
	})
	t.Cleanup(func() { h.engine.Stop(context.Background()) })
	return h
}

func (h *testFireHarness) clock() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.now
}

// elapse moves the clock past the test fire and lets it recover.
func (h *testFireHarness) elapse() {
	h.t.Helper()
	h.mu.Lock()
	h.now = h.now.Add(TestFireDuration)
	now := h.now
	h.mu.Unlock()
	select {
	case h.after <- now:
	case <-time.After(5 * time.Second):
		h.t.Fatal("the test fire never waited for its recovery")
	}
	h.waitIdle()
}

func (h *testFireHarness) waitIdle() {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		h.engine.testFire.mu.Lock()
		busy := h.engine.testFire.busy
		h.engine.testFire.mu.Unlock()
		if !busy {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatal("the test fire never finished")
}

func (h *testFireHarness) sent() []Delivery {
	h.teams.mu.Lock()
	defer h.teams.mu.Unlock()
	return append([]Delivery(nil), h.teams.sent...)
}

func cardText(t *testing.T, d Delivery) (title, body string) {
	t.Helper()
	card := buildCard(d, "")
	raw, err := json.Marshal(card)
	if err != nil {
		t.Fatal(err)
	}
	return card["body"].([]map[string]any)[0]["text"].(string), string(raw)
}

func TestTestFireFiresThenRecoversThroughTheRealPipeline(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		typ                        TestFireType
		firing, recovered, lasting string
		severity                   Severity
	}{
		{TestFireNodeDown, "TEST: Node unreachable: test-node", "TEST: Recovered: test-node is reporting again", `"Down for"`, SeverityCritical},
		{TestFireContainerExited, "TEST: Container stopped: test-container", "TEST: Recovered: test-container is running again", `"Down for"`, SeverityCritical},
		{TestFireDiskHigh, "TEST: Disk usage high: /test-data on test-node", "TEST: Recovered: /test-data on test-node is back below the threshold", `"Lasted"`, SeverityCritical},
		{TestFireMemoryHigh, "TEST: Memory usage high: test-node", "TEST: Recovered: test-node memory is back below the threshold", `"Lasted"`, SeverityCritical},
		{TestFireWebsiteDown, "TEST: Website down: Test website", "TEST: Recovered: Test website is up again", `"Down for"`, SeverityCritical},
		{TestFireDatabaseDown, "TEST: Database down: Test database", "TEST: Recovered: Test database is reachable again", `"Down for"`, SeverityCritical},
		{TestFireDatabaseLoginFailed, "TEST: Database down: Test database", "TEST: Recovered: Test database is reachable again", `"Down for"`, SeverityWarning},
	} {
		t.Run(string(tc.typ), func(t *testing.T) {
			t.Parallel()
			h := newTestFireHarness(t)
			out, err := h.engine.StartTestFire(context.Background(), "b", tc.typ)
			if err != nil || !out.Delivered || out.RecoversIn != TestFireDuration {
				t.Fatalf("StartTestFire = %+v, %v", out, err)
			}
			sent := h.sent()
			if len(sent) != 1 || sent[0].Kind != KindFiring || sent[0].Severity != tc.severity {
				t.Fatalf("after firing, sent = %+v", sent)
			}
			if title, _ := cardText(t, sent[0]); title != tc.firing {
				t.Errorf("firing title = %q, want %q", title, tc.firing)
			}
			if len(h.deliveries.all()) != 1 {
				t.Errorf("deliveries while running = %d, want the firing row", len(h.deliveries.all()))
			}

			h.elapse()
			sent = h.sent()
			if len(sent) != 2 || sent[1].Kind != KindRecovered {
				t.Fatalf("after recovery, sent = %+v", sent)
			}
			title, body := cardText(t, sent[1])
			if title != tc.recovered {
				t.Errorf("recovered title = %q, want %q", title, tc.recovered)
			}
			for _, want := range []string{`"Resolved"`, tc.lasting, `"1m"`, "This is a test, not a real incident."} {
				if !strings.Contains(body, want) {
					t.Errorf("recovered card lacks %s: %s", want, body)
				}
			}
			for _, d := range sent {
				if d.ChannelID != "b" || d.Synthetic != SyntheticTest || !isTestFire(d.EventID) {
					t.Errorf("delivery = %+v, want a marked test fire to b", d)
				}
			}
			if n := len(h.webhook.sent); n != 0 {
				t.Errorf("a webhook received %d test fire deliveries", n)
			}
			if rows := h.deliveries.all(); len(rows) != 0 {
				t.Errorf("rows left after the test fire: %+v", rows)
			}
			if len(h.waited) != 1 || h.waited[0] != TestFireDuration {
				t.Errorf("waited %v, want one %v", h.waited, TestFireDuration)
			}
		})
	}
}

func TestTestFireCardsNameOnlyFakeSubjects(t *testing.T) {
	t.Parallel()
	ipRE := regexp.MustCompile(`\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b`)
	for _, typ := range TestFireTypes {
		h := newTestFireHarness(t)
		if _, err := h.engine.StartTestFire(context.Background(), "a", typ); err != nil {
			t.Fatal(err)
		}
		h.elapse()
		for _, d := range h.sent() {
			title, body := cardText(t, d)
			if !strings.HasPrefix(title, "TEST: ") || !strings.Contains(body, "This is a test, not a real incident.") {
				t.Errorf("%s: card not marked as a test: %s", typ, body)
			}
			for _, ip := range ipRE.FindAllString(body, -1) {
				if !strings.HasPrefix(ip, "192.0.2.") {
					t.Errorf("%s: address %s is not from TEST-NET-1", typ, ip)
				}
			}
			named := false
			for _, n := range []string{TestFireNodeID, TestFireContainer, TestFireWebsiteName, TestFireDatabaseName} {
				named = named || strings.Contains(title, n)
			}
			if !named {
				t.Errorf("%s: title %q names no test subject", typ, title)
			}
		}
	}
}

func TestTestFireRefusesASecondRunAndOtherChannelTypes(t *testing.T) {
	t.Parallel()
	h := newTestFireHarness(t)
	if _, err := h.engine.StartTestFire(context.Background(), "a", TestFireDiskHigh); err != nil {
		t.Fatal(err)
	}
	_, err := h.engine.StartTestFire(context.Background(), "b", TestFireNodeDown)
	if !errors.Is(err, ErrTestFireRunning) || errs.CodeOf(err) != errs.CodeAlreadyExists {
		t.Errorf("second test fire = %v, want ErrTestFireRunning", err)
	}
	if n := len(h.sent()); n != 1 {
		t.Errorf("sent %d, want only the first run's firing card", n)
	}
	h.elapse()
	if _, err := h.engine.StartTestFire(context.Background(), "b", TestFireNodeDown); err != nil {
		t.Errorf("a test fire after the first finished = %v", err)
	}

	if _, err := h.engine.StartTestFire(context.Background(), "w", TestFireNodeDown); err == nil {
		t.Error("a test fire was accepted for a webhook channel")
	}
	if len(h.webhook.sent) != 0 {
		t.Errorf("a webhook received a test fire: %+v", h.webhook.sent)
	}
	for _, bad := range []string{"", "node_recovered", "website_recovered", "website_cert_expiry", "NODE_DOWN"} {
		if _, err := ParseTestFireType(bad); err == nil {
			t.Errorf("ParseTestFireType(%q) accepted", bad)
		}
	}
	if len(TestFireTypes) != 7 {
		t.Errorf("%d test fire types, want 7", len(TestFireTypes))
	}
}

func TestTestFireStoppedEarlySendsNoResolvedCardAndLeavesNothing(t *testing.T) {
	t.Parallel()
	h := newTestFireHarness(t)
	if _, err := h.engine.StartTestFire(context.Background(), "a", TestFireContainerExited); err != nil {
		t.Fatal(err)
	}
	h.engine.Stop(context.Background())
	if sent := h.sent(); len(sent) != 1 || sent[0].Kind != KindFiring {
		t.Errorf("sent = %+v, want only the firing card", sent)
	}
	if rows := h.deliveries.all(); len(rows) != 0 {
		t.Errorf("rows left after a stopped test fire: %+v", rows)
	}
}

func TestEngineDeletesLeftoverTestFiresOnStartAndMarksAnyItSends(t *testing.T) {
	t.Parallel()
	h := newTestFireHarness(t)
	ctx := context.Background()
	left := Notification{EventID: TestFireEventPrefix + "old-firing", Kind: KindFiring, Trigger: TriggerNodeDown,
		NodeID: TestFireNodeID, Severity: SeverityCritical, Title: "Node unreachable", Message: "m"}
	if _, err := h.deliveries.Enqueue(ctx, left, []Channel{{ID: "a", Type: ChannelTeams}}); err != nil {
		t.Fatal(err)
	}

	// A test fire row the dispatcher claims first is still marked.
	h.engine.DispatchOnce(ctx)
	if sent := h.sent(); len(sent) != 1 || sent[0].Synthetic != SyntheticTest || sent[0].NodeAddress != TestFireNodeAddress {
		t.Errorf("dispatched test fire = %+v, want it marked", sent)
	}

	if _, err := h.deliveries.Enqueue(ctx, Notification{EventID: TestFireEventPrefix + "old-recovered", Kind: KindRecovered,
		Trigger: TriggerNodeDown, NodeID: TestFireNodeID, Title: "t", Message: "m"}, []Channel{{ID: "a", Type: ChannelTeams}}); err != nil {
		t.Fatal(err)
	}
	real := Notification{EventID: "real-event", Kind: KindFiring, Trigger: TriggerNodeDown, NodeID: "n1", Title: "t", Message: "m"}
	if _, err := h.deliveries.Enqueue(ctx, real, []Channel{{ID: "a", Type: ChannelTeams}}); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { h.engine.Run(runCtx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && len(h.deliveries.all()) != 1 {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	rows := h.deliveries.all()
	if len(rows) != 1 || rows[0].EventID != "real-event" {
		t.Errorf("rows after start = %+v, want only the real one", rows)
	}
}
