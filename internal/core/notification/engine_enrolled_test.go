package notification

import (
	"context"
	"sort"
	"testing"
)

// TestNotifyNodeEnrolledBypassesMinSeverity: the new-server announcement
// reaches a critical-only channel, while ordinary warning alerts still do
// not, and a disabled channel receives nothing.
func TestNotifyNodeEnrolledBypassesMinSeverity(t *testing.T) {
	warnChan := Channel{ID: "warn-chan", Name: "warn-chan", Type: ChannelTeams, Enabled: true, MinSeverity: SeverityWarning}
	critChan := Channel{ID: "crit-chan", Name: "crit-chan", Type: ChannelTeams, Enabled: true, MinSeverity: SeverityCritical}
	offChan := Channel{ID: "off-chan", Name: "off-chan", Type: ChannelTeams, Enabled: false, MinSeverity: SeverityWarning}
	offCrit := Channel{ID: "off-crit", Name: "off-crit", Type: ChannelTeams, Enabled: false, MinSeverity: SeverityCritical}

	for _, tc := range []struct {
		name    string
		trigger Trigger
		subject string
		want    []string
	}{
		{"node_enrolled reaches every enabled channel", TriggerNodeEnrolled, "", []string{"crit-chan", "warn-chan"}},
		{"a warning disk_pct alert still skips the critical-only channel", TriggerDiskPct, "/data", []string{"warn-chan"}},
		{"a warning container_restart alert still skips the critical-only channel", TriggerContainerRestart, "web", []string{"warn-chan"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deliveries := newFakeDeliveryStore()
			e := NewEngine(Options{Channels: newFakeChannelStore(warnChan, critChan, offChan, offCrit), Deliveries: deliveries})
			if err := e.Notify(context.Background(), Notification{
				EventID: "evt-" + string(tc.trigger), Kind: KindFiring, Trigger: tc.trigger, NodeID: "n1",
				Subject: tc.subject, Severity: SeverityWarning,
			}); err != nil {
				t.Fatalf("notify: %v", err)
			}
			var got []string
			for _, d := range deliveries.all() {
				got = append(got, d.ChannelID)
			}
			sort.Strings(got)
			if len(got) != len(tc.want) {
				t.Fatalf("delivered to %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("delivered to %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// TestNotifyNodeEnrolledWithOnlyDisabledChannels: disabled channels stay
// disabled for the announcement too.
func TestNotifyNodeEnrolledWithOnlyDisabledChannels(t *testing.T) {
	deliveries := newFakeDeliveryStore()
	e := NewEngine(Options{
		Channels: newFakeChannelStore(
			Channel{ID: "off-crit", Name: "off-crit", Type: ChannelTeams, Enabled: false, MinSeverity: SeverityCritical},
			Channel{ID: "off-warn", Name: "off-warn", Type: ChannelWebhook, Enabled: false, MinSeverity: SeverityWarning},
		),
		Deliveries: deliveries,
	})
	if err := e.Notify(context.Background(), Notification{
		EventID: "node_enrolled:n1:1", Kind: KindFiring, Trigger: TriggerNodeEnrolled, NodeID: "n1", Severity: SeverityWarning,
	}); err != nil {
		t.Fatalf("notify: %v", err)
	}
	if got := deliveries.all(); len(got) != 0 {
		t.Fatalf("delivered %d, want 0 to disabled channels", len(got))
	}
}
