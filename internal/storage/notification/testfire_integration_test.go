//go:build integration

package notification_test

import (
	"context"
	"sync"
	"testing"
	"time"

	corenotification "github.com/hexane/atlas/internal/core/notification"
)

type channelRecorder struct {
	mu   sync.Mutex
	sent []corenotification.Delivery
}

func (s *channelRecorder) Send(_ context.Context, _ corenotification.Channel, _ string, d corenotification.Delivery) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, d)
	return nil
}

func (s *channelRecorder) all() []corenotification.Delivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]corenotification.Delivery(nil), s.sent...)
}

func teamsInput(name string) corenotification.ChannelInput {
	return corenotification.ChannelInput{
		Name: name, Type: corenotification.ChannelTeams, Enabled: true, MinSeverity: corenotification.SeverityWarning,
		Config: map[string]any{}, Secret: ptr(`{"url":"https://example.logic.azure.com/workflows/x"}`),
	}
}

// TestTestFireLeavesNothingInTheDatabase runs a whole test fire against the
// real repository: while it runs its row is not in the delivery log and no
// alert state exists; after it, nothing of it is left.
func TestTestFireLeavesNothingInTheDatabase(t *testing.T) {
	repo, pool := newRepository(t)
	ctx := context.Background()
	if _, err := repo.CreateChannel(ctx, teamsInput("a")); err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}
	b, err := repo.CreateChannel(ctx, teamsInput("b"))
	if err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}
	if _, err := repo.CreateChannel(ctx, channelInput("mail", nil)); err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}

	count := func(table string) int {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		return n
	}
	listed := func() int {
		page, err := repo.ListDeliveries(ctx, corenotification.DeliveryFilter{})
		if err != nil {
			t.Fatalf("ListDeliveries: %v", err)
		}
		return len(page.Deliveries)
	}

	var mu sync.Mutex
	now := time.Now().UTC()
	after := make(chan time.Time)
	sender := &channelRecorder{}
	engine := corenotification.NewEngine(corenotification.Options{
		Channels: repo, Deliveries: repo,
		Senders:       map[corenotification.ChannelType]corenotification.Sender{corenotification.ChannelTeams: sender, corenotification.ChannelEmail: sender},
		TestFireNow:   func() time.Time { mu.Lock(); defer mu.Unlock(); return now },
		TestFireAfter: func(time.Duration) <-chan time.Time { return after },
	})
	t.Cleanup(func() { engine.Stop(ctx) })

	// A real delivery, which the log must keep showing.
	if _, err := repo.Enqueue(ctx, notificationFor("real-evt"), []corenotification.Channel{b}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	out, err := engine.StartTestFire(ctx, b.ID, corenotification.TestFireContainerExited)
	if err != nil || !out.Delivered {
		t.Fatalf("StartTestFire = %+v, %v", out, err)
	}
	if got := count("notification_deliveries"); got != 2 {
		t.Errorf("rows while running = %d, want the real one and the firing one", got)
	}
	if got := listed(); got != 1 {
		t.Errorf("delivery log while running lists %d, want only the real delivery", got)
	}
	if got := count("notification_state"); got != 0 {
		t.Errorf("notification_state has %d rows while running, want none", got)
	}
	if active, err := repo.ListActiveStates(ctx); err != nil || len(active) != 0 {
		t.Errorf("active states while running = %+v, %v", active, err)
	}

	mu.Lock()
	now = now.Add(corenotification.TestFireDuration)
	mu.Unlock()
	after <- now
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && count("notification_deliveries") != 1 {
		time.Sleep(20 * time.Millisecond)
	}

	sent := sender.all()
	if len(sent) != 2 || sent[0].Kind != corenotification.KindFiring || sent[1].Kind != corenotification.KindRecovered {
		t.Fatalf("sent = %+v, want firing then recovered", sent)
	}
	for _, d := range sent {
		if d.ChannelID != b.ID || d.Synthetic != corenotification.SyntheticTest {
			t.Errorf("sent %+v, want a marked test fire to %s only", d, b.ID)
		}
	}
	if d := sent[1].Details; d.OutageSeconds == nil || *d.OutageSeconds != 60 {
		t.Errorf("recovered details = %+v, want an outage of 60 s read back from the stored row", d)
	}
	if got := count("notification_deliveries"); got != 1 {
		t.Errorf("rows after the test fire = %d, want only the real delivery", got)
	}
	if got := count("notification_state"); got != 0 {
		t.Errorf("notification_state has %d rows after the test fire, want none", got)
	}
}

func TestDeleteTestFireDeliveries(t *testing.T) {
	repo, _ := newRepository(t)
	ctx := context.Background()
	c, err := repo.CreateChannel(ctx, channelInput("c", nil))
	if err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}
	for _, id := range []string{corenotification.TestFireEventPrefix + "run1-firing", "real-evt", "testfirex-evt"} {
		if _, err := repo.Enqueue(ctx, notificationFor(id), []corenotification.Channel{c}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
	}
	if _, err := repo.DeleteTestFireDeliveries(ctx, "real-", time.Now().Add(time.Hour)); err == nil {
		t.Error("a prefix that is not a test fire's was accepted")
	}
	if n, err := repo.DeleteTestFireDeliveries(ctx, corenotification.TestFireEventPrefix, time.Now().Add(-time.Hour)); err != nil || n != 0 {
		t.Errorf("deleted %d, %v, want nothing older than an hour", n, err)
	}
	if n, err := repo.DeleteTestFireDeliveries(ctx, corenotification.TestFireEventPrefix, time.Now().Add(time.Minute)); err != nil || n != 1 {
		t.Errorf("deleted %d, %v, want the one test fire row", n, err)
	}
	page, err := repo.ListDeliveries(ctx, corenotification.DeliveryFilter{})
	if err != nil || len(page.Deliveries) != 2 {
		t.Errorf("left = %+v, %v, want the two other rows", page.Deliveries, err)
	}
}
