package monitor

import (
	"context"
	"testing"
	"time"
)

// A website whose secret cannot be decrypted keeps its last status: its
// check is only put off, whatever that status was. Database monitors turn
// unknown instead; this pins that websites do not.
func TestWebsiteWithUnreadableSecretKeepsItsStatus(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	for _, status := range []Status{StatusUnknown, StatusUp, StatusPending, StatusDown} {
		d := dueMonitor("site", "site.example")
		d.SecretUnreadable, d.Counters.Status = true, status
		store, checker := &fakeStore{due: []Due{d}}, &fakeChecker{}
		s := NewScheduler(SchedulerOptions{Store: store, Checker: checker, Now: func() time.Time { return now }})
		s.RunDue(context.Background())
		s.Wait()
		if len(store.records) != 0 || len(checker.secrets) != 0 {
			t.Errorf("%s: recorded %+v, checked %d; want neither", status, store.records, len(checker.secrets))
		}
		if at := store.resched["site"]; !at.Equal(now.Add(time.Minute)) {
			t.Errorf("%s: rescheduled to %v, want one interval later", status, at)
		}
	}
}
