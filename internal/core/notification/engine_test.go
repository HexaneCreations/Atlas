package notification

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeChannelStore struct {
	mu       sync.Mutex
	channels map[string]Channel
	// secrets is keyed by channel id, matching the real decrypted secret a
	// Sender decodes. Absent (zero value "") for channels no test cares
	// about the secret's content.
	secrets map[string]string
	// secretErr, when set, is what ChannelSecret always returns instead —
	// a stand-in for a wrong or missing encryption key, which the real
	// Repository.ChannelSecret reports the same way: an error, never a
	// plaintext fallback.
	secretErr error
}

func newFakeChannelStore(channels ...Channel) *fakeChannelStore {
	m := map[string]Channel{}
	for _, c := range channels {
		m[c.ID] = c
	}
	return &fakeChannelStore{channels: m, secrets: map[string]string{}}
}

func (f *fakeChannelStore) ListChannels(context.Context) ([]Channel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Channel, 0, len(f.channels))
	for _, c := range f.channels {
		out = append(out, c)
	}
	return out, nil
}

func (f *fakeChannelStore) GetChannel(_ context.Context, id string) (Channel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.channels[id]
	if !ok {
		return Channel{}, errors.New("not found")
	}
	return c, nil
}

func (f *fakeChannelStore) ChannelSecret(_ context.Context, id string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.secretErr != nil {
		return "", f.secretErr
	}
	return f.secrets[id], nil
}

type fakeDeliveryStore struct {
	mu         sync.Mutex
	deliveries map[string]*Delivery
	seen       map[[2]string]bool // (eventID, channelID) dedup
	seq        int
}

func newFakeDeliveryStore() *fakeDeliveryStore {
	return &fakeDeliveryStore{deliveries: map[string]*Delivery{}, seen: map[[2]string]bool{}}
}

func (f *fakeDeliveryStore) Enqueue(_ context.Context, n Notification, channels []Channel) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	inserted := 0
	for _, c := range channels {
		key := [2]string{n.EventID, c.ID}
		if f.seen[key] {
			continue
		}
		f.seen[key] = true
		inserted++
		f.seq++
		id := "delivery-" + string(rune('a'+f.seq))
		f.deliveries[id] = &Delivery{
			ID: id, EventID: n.EventID, ChannelID: c.ID, ChannelType: c.Type, Kind: n.Kind, Trigger: n.Trigger,
			NodeID: n.NodeID, MonitorID: n.MonitorID, Subject: n.Subject, Severity: n.Severity, Title: n.Title,
			Message: n.Message, Details: n.Details, Status: StatusPending, NextAttemptAt: time.Now(),
		}
	}
	return inserted, nil
}

func (f *fakeDeliveryStore) ClaimDue(_ context.Context, now, lease time.Time, limit int) ([]Delivery, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Delivery
	for _, d := range f.deliveries {
		if d.Status == StatusPending && !d.NextAttemptAt.After(now) {
			d.NextAttemptAt = lease
			out = append(out, *d)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (f *fakeDeliveryStore) ClaimByEvent(_ context.Context, eventID, channelID string, lease time.Time) (Delivery, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, d := range f.deliveries {
		if d.EventID == eventID && d.ChannelID == channelID && d.Status == StatusPending {
			d.NextAttemptAt = lease
			return *d, true, nil
		}
	}
	return Delivery{}, false, nil
}

func (f *fakeDeliveryStore) DeleteTestFireDeliveries(_ context.Context, prefix string, createdBefore time.Time) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for id, d := range f.deliveries {
		if strings.HasPrefix(d.EventID, prefix) && d.CreatedAt.Before(createdBefore) {
			delete(f.deliveries, id)
			n++
		}
	}
	return n, nil
}

func (f *fakeDeliveryStore) SweepDeliveries(_ context.Context, now time.Time) (SweepResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var res SweepResult
	for id, d := range f.deliveries {
		switch {
		case d.Status == StatusDelivered && d.CreatedAt.Before(now.Add(-30*24*time.Hour)):
			delete(f.deliveries, id)
			res.Deleted++
		case d.Status == StatusFailed && d.CreatedAt.Before(now.Add(-90*24*time.Hour)):
			delete(f.deliveries, id)
			res.Deleted++
		case d.Status == StatusPending && d.CreatedAt.Before(now.Add(-24*time.Hour)):
			d.Status, d.LastError = StatusFailed, "expired"
			res.Expired++
		}
	}
	return res, nil
}

func (f *fakeDeliveryStore) MarkDelivered(_ context.Context, id string, at time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	d := f.deliveries[id]
	d.Status, d.UpdatedAt = StatusDelivered, at
	return nil
}

func (f *fakeDeliveryStore) MarkRetry(_ context.Context, id string, attempts int, next time.Time, lastErr string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	d := f.deliveries[id]
	d.Attempts, d.NextAttemptAt, d.LastError = attempts, next, lastErr
	return nil
}

func (f *fakeDeliveryStore) MarkExhausted(_ context.Context, id string, attempts int, lastErr string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	d := f.deliveries[id]
	d.Status, d.Attempts, d.LastError = StatusFailed, attempts, lastErr
	return nil
}

func (f *fakeDeliveryStore) get(id string) Delivery {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *f.deliveries[id]
}

func (f *fakeDeliveryStore) all() []Delivery {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Delivery, 0, len(f.deliveries))
	for _, d := range f.deliveries {
		out = append(out, *d)
	}
	return out
}

type fakeSender struct {
	mu    sync.Mutex
	calls int
	err   error
}

func (f *fakeSender) Send(context.Context, Channel, string, Delivery) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.err
}

func testChannel(id string) Channel {
	return Channel{ID: id, Name: id, Type: ChannelTeams, Enabled: true}
}

func TestNotifyEnqueuesOnlyForEnabledChannels(t *testing.T) {
	channels := newFakeChannelStore(testChannel("c1"), Channel{ID: "c2", Name: "c2", Type: ChannelTeams, Enabled: false})
	deliveries := newFakeDeliveryStore()
	e := NewEngine(Options{Channels: channels, Deliveries: deliveries, Senders: map[ChannelType]Sender{}})

	if err := e.Notify(context.Background(), Notification{EventID: "evt-1", Trigger: TriggerNodeDown}); err != nil {
		t.Fatalf("notify: %v", err)
	}
	all := deliveries.all()
	if len(all) != 1 {
		t.Fatalf("expected 1 delivery (only the enabled channel), got %d", len(all))
	}
	if all[0].ChannelID != "c1" {
		t.Errorf("delivery channel = %q, want c1", all[0].ChannelID)
	}
}

func TestNotifyIsIdempotentPerEventAndChannel(t *testing.T) {
	channels := newFakeChannelStore(testChannel("c1"))
	deliveries := newFakeDeliveryStore()
	e := NewEngine(Options{Channels: channels, Deliveries: deliveries})

	ctx := context.Background()
	if err := e.Notify(ctx, Notification{EventID: "evt-1"}); err != nil {
		t.Fatalf("notify 1: %v", err)
	}
	if err := e.Notify(ctx, Notification{EventID: "evt-1"}); err != nil {
		t.Fatalf("notify 2: %v", err)
	}
	if len(deliveries.all()) != 1 {
		t.Fatalf("expected exactly 1 delivery after two Notify calls for the same event, got %d", len(deliveries.all()))
	}
}

func TestDispatchDueDeliversAndMarksDelivered(t *testing.T) {
	channels := newFakeChannelStore(testChannel("c1"))
	deliveries := newFakeDeliveryStore()
	sender := &fakeSender{}
	e := NewEngine(Options{Channels: channels, Deliveries: deliveries, Senders: map[ChannelType]Sender{ChannelTeams: sender}})

	ctx := context.Background()
	if err := e.Notify(ctx, Notification{EventID: "evt-1"}); err != nil {
		t.Fatalf("notify: %v", err)
	}
	e.dispatchDue(ctx)

	all := deliveries.all()
	if len(all) != 1 || all[0].Status != StatusDelivered {
		t.Fatalf("expected the delivery marked delivered, got %+v", all)
	}
	if sender.calls != 1 {
		t.Errorf("sender called %d times, want 1", sender.calls)
	}
}

func TestDispatchDueRetriesOnFailureUntilExhausted(t *testing.T) {
	channels := newFakeChannelStore(testChannel("c1"))
	deliveries := newFakeDeliveryStore()
	sender := &fakeSender{err: errors.New("boom")}
	e := NewEngine(Options{
		Channels: channels, Deliveries: deliveries, Senders: map[ChannelType]Sender{ChannelTeams: sender},
		MaxAttempts: 3, BackoffBase: time.Millisecond, BackoffMax: time.Millisecond,
	})

	ctx := context.Background()
	if err := e.Notify(ctx, Notification{EventID: "evt-1"}); err != nil {
		t.Fatalf("notify: %v", err)
	}
	var id string
	for _, d := range deliveries.all() {
		id = d.ID
	}

	// Force each retry due immediately regardless of jittered backoff.
	forceDue := func() {
		deliveries.mu.Lock()
		deliveries.deliveries[id].NextAttemptAt = time.Now().Add(-time.Second)
		deliveries.mu.Unlock()
	}

	forceDue()
	e.dispatchDue(ctx)
	if got := deliveries.get(id); got.Status != StatusPending || got.Attempts != 1 {
		t.Fatalf("after attempt 1: %+v, want pending/attempts=1", got)
	}

	forceDue()
	e.dispatchDue(ctx)
	if got := deliveries.get(id); got.Status != StatusPending || got.Attempts != 2 {
		t.Fatalf("after attempt 2: %+v, want pending/attempts=2", got)
	}

	forceDue()
	e.dispatchDue(ctx)
	got := deliveries.get(id)
	if got.Status != StatusFailed {
		t.Fatalf("after attempt 3 (max): %+v, want failed", got)
	}
	if got.Attempts != 3 {
		t.Errorf("attempts = %d, want 3", got.Attempts)
	}
	if got.LastError == "" {
		t.Error("expected last_error to be recorded")
	}
	if sender.calls != 3 {
		t.Errorf("sender called %d times, want 3", sender.calls)
	}
}

func TestDispatchDueFailsImmediatelyWithNoSenderForChannelType(t *testing.T) {
	channels := newFakeChannelStore(testChannel("c1"))
	deliveries := newFakeDeliveryStore()
	e := NewEngine(Options{Channels: channels, Deliveries: deliveries, Senders: map[ChannelType]Sender{}})

	ctx := context.Background()
	if err := e.Notify(ctx, Notification{EventID: "evt-1"}); err != nil {
		t.Fatalf("notify: %v", err)
	}
	e.dispatchDue(ctx)

	all := deliveries.all()
	if len(all) != 1 || all[0].Status != StatusFailed {
		t.Fatalf("expected immediate failure with no sender registered, got %+v", all)
	}
}

func TestBackoffDoublesAndCaps(t *testing.T) {
	e := NewEngine(Options{BackoffBase: time.Second, BackoffMax: 8 * time.Second})
	cases := []struct {
		attempt int
		want    time.Duration
	}{
		{1, time.Second},
		{2, 2 * time.Second},
		{3, 4 * time.Second},
		{4, 8 * time.Second},
		{5, 8 * time.Second}, // capped
	}
	for _, c := range cases {
		if got := e.backoff(c.attempt); got != c.want {
			t.Errorf("backoff(%d) = %v, want %v", c.attempt, got, c.want)
		}
	}
}

func TestJitterStaysWithinBound(t *testing.T) {
	for range 100 {
		got := jitter(10 * time.Millisecond)
		if got < 0 || got > 10*time.Millisecond {
			t.Fatalf("jitter out of bounds: %v", got)
		}
	}
}

// TestNotifyEnforcesChannelMinSeverity covers fix 1: a channel must not
// receive a notification below its min_severity, except a test
// notification, which always reaches every enabled channel.
func TestNotifyEnforcesChannelMinSeverity(t *testing.T) {
	warnChan := Channel{ID: "warn-chan", Name: "warn-chan", Type: ChannelTeams, Enabled: true, MinSeverity: SeverityWarning}
	critChan := Channel{ID: "crit-chan", Name: "crit-chan", Type: ChannelTeams, Enabled: true, MinSeverity: SeverityCritical}

	for _, tc := range []struct {
		name         string
		kind         Kind
		severity     Severity
		wantChannels []string
	}{
		{"warning reaches only the warning channel", KindFiring, SeverityWarning, []string{"warn-chan"}},
		{"critical reaches both channels", KindFiring, SeverityCritical, []string{"warn-chan", "crit-chan"}},
		{"recovered follows the severity of the alert it resolves", KindRecovered, SeverityWarning, []string{"warn-chan"}},
		{"recovered at critical reaches both", KindRecovered, SeverityCritical, []string{"warn-chan", "crit-chan"}},
		{"test always reaches every enabled channel regardless of severity", KindTest, SeverityWarning, []string{"warn-chan", "crit-chan"}},
		{"test with no severity set still reaches every enabled channel", KindTest, "", []string{"warn-chan", "crit-chan"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			channels := newFakeChannelStore(warnChan, critChan)
			deliveries := newFakeDeliveryStore()
			e := NewEngine(Options{Channels: channels, Deliveries: deliveries})

			if err := e.Notify(context.Background(), Notification{
				EventID: "evt-" + tc.name, Kind: tc.kind, Trigger: TriggerNodeDown, Severity: tc.severity,
			}); err != nil {
				t.Fatalf("notify: %v", err)
			}

			got := map[string]bool{}
			for _, d := range deliveries.all() {
				got[d.ChannelID] = true
			}
			if len(got) != len(tc.wantChannels) {
				t.Fatalf("delivered to %v, want exactly %v", got, tc.wantChannels)
			}
			for _, want := range tc.wantChannels {
				if !got[want] {
					t.Errorf("delivered to %v, want it to include %q", got, want)
				}
			}
		})
	}
}

type recordingSender struct {
	mu   sync.Mutex
	sent []Delivery
}

func (s *recordingSender) Send(_ context.Context, _ Channel, _ string, d Delivery) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, d)
	return nil
}

type fakeNodeInfo struct {
	mu    sync.Mutex
	nodes map[string][2]string
	err   error
	calls int
}

func (f *fakeNodeInfo) NodeInfo(_ context.Context, nodeID string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return "", "", f.err
	}
	n := f.nodes[nodeID]
	return n[0], n[1], nil
}

func dispatchWithNodeInfo(t *testing.T, info NodeInfoSource, nodeIDs ...string) (*recordingSender, *fakeDeliveryStore) {
	t.Helper()
	deliveries := newFakeDeliveryStore()
	sender := &recordingSender{}
	e := NewEngine(Options{Channels: newFakeChannelStore(testChannel("c1")), Deliveries: deliveries,
		Senders: map[ChannelType]Sender{ChannelTeams: sender}, NodeInfo: info})
	ctx := context.Background()
	for i, nodeID := range nodeIDs {
		if err := e.Notify(ctx, Notification{EventID: fmt.Sprintf("evt-%d", i), NodeID: nodeID, Kind: KindFiring,
			Severity: SeverityCritical}); err != nil {
			t.Fatalf("notify: %v", err)
		}
	}
	e.dispatchDue(ctx)
	return sender, deliveries
}

func TestDispatchFillsNodeNameAndAddressBeforeSend(t *testing.T) {
	info := &fakeNodeInfo{nodes: map[string][2]string{"n1": {"web-01", "203.0.113.7"}}}
	sender, deliveries := dispatchWithNodeInfo(t, info, "n1", "n1")
	if len(sender.sent) != 2 {
		t.Fatalf("sent %d, want 2", len(sender.sent))
	}
	for _, d := range sender.sent {
		if d.NodeName != "web-01" || d.NodeAddress != "203.0.113.7" {
			t.Errorf("sent delivery node = %q/%q, want web-01/203.0.113.7", d.NodeName, d.NodeAddress)
		}
	}
	if info.calls != 1 {
		t.Errorf("node looked up %d times in one batch, want 1", info.calls)
	}
	for _, d := range deliveries.all() {
		if d.NodeName != "" || d.NodeAddress != "" || d.Status != StatusDelivered {
			t.Errorf("stored delivery = %+v, want delivered with no node name or address", d)
		}
	}
}

func TestDispatchFallsBackToTheNodeIDWhenLookupFails(t *testing.T) {
	for name, info := range map[string]*fakeNodeInfo{
		"error":   {err: errors.New("database unavailable")},
		"unknown": {nodes: map[string][2]string{}},
	} {
		t.Run(name, func(t *testing.T) {
			sender, deliveries := dispatchWithNodeInfo(t, info, "n1")
			if len(sender.sent) != 1 {
				t.Fatalf("sent %d, want 1", len(sender.sent))
			}
			d := sender.sent[0]
			if d.NodeID != "n1" || d.NodeName != "" || d.NodeAddress != "" {
				t.Errorf("sent delivery = %+v, want the id with no name or address", d)
			}
			if got := adaptiveCard(d); !strings.Contains(fmt.Sprint(got), "n1") {
				t.Errorf("card does not show the node id: %v", got)
			}
			if deliveries.all()[0].Status != StatusDelivered {
				t.Errorf("delivery not delivered: %+v", deliveries.all()[0])
			}
		})
	}
}
