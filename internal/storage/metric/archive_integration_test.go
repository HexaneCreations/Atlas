//go:build integration

package metric_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/hexane/atlas/internal/storage/metric"
)

type reconnectRecorder struct {
	mu  sync.Mutex
	got []metric.ArchivedReconnect
}

func (r *reconnectRecorder) record(_ context.Context, rc metric.ArchivedReconnect) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, rc)
}

func (r *reconnectRecorder) calls() []metric.ArchivedReconnect {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]metric.ArchivedReconnect(nil), r.got...)
}

func archivedAtOf(t *testing.T, repo *metric.Repository, nodeID string) *time.Time {
	t.Helper()
	n, err := repo.GetNode(context.Background(), nodeID)
	if err != nil {
		t.Fatalf("GetNode: %v", err)
	}
	return n.ArchivedAt
}

func TestIngestUnarchivesAnArchivedNodeAndReportsIt(t *testing.T) {
	repo, pool := newRepository(t)
	rec := &reconnectRecorder{}
	repo.WithArchivedReconnect(rec.record)
	ctx := context.Background()
	now := time.Now().UTC()

	if err := insertBatch(t, repo, ctx, envelope("n1", "c", "cpu", now, 1)); err != nil {
		t.Fatalf("first insert: %v", err)
	}
	if got := rec.calls(); len(got) != 0 {
		t.Fatalf("a new node reported a reconnect: %+v", got)
	}

	archivedAt := now.Add(-time.Hour).Truncate(time.Microsecond)
	if _, err := pool.Exec(ctx, `UPDATE nodes SET archived_at = $2 WHERE node_id = $1`, "n1", archivedAt); err != nil {
		t.Fatalf("archive: %v", err)
	}

	if err := insertBatch(t, repo, ctx, envelope("n1", "c", "cpu", now.Add(time.Minute), 2)); err != nil {
		t.Fatalf("second insert: %v", err)
	}
	if a := archivedAtOf(t, repo, "n1"); a != nil {
		t.Fatalf("archived_at = %v after the node reported, want nil", a)
	}
	got := rec.calls()
	if len(got) != 1 {
		t.Fatalf("reconnects = %d, want 1: %+v", len(got), got)
	}
	if got[0].NodeID != "n1" || got[0].Hostname != "host-n1" || !got[0].ArchivedAt.Equal(archivedAt) {
		t.Errorf("reconnect = %+v, want n1/host-n1/%v", got[0], archivedAt)
	}

	if err := insertBatch(t, repo, ctx, envelope("n1", "c", "cpu", now.Add(2*time.Minute), 3)); err != nil {
		t.Fatalf("third insert: %v", err)
	}
	if got := rec.calls(); len(got) != 1 {
		t.Errorf("an unarchived node reported another reconnect: %+v", got)
	}
}

func TestEnsureNodeUnarchives(t *testing.T) {
	repo, pool := newRepository(t)
	rec := &reconnectRecorder{}
	repo.WithArchivedReconnect(rec.record)
	ctx := context.Background()

	env := envelope("n2", "c", "cpu", time.Now())
	if err := repo.EnsureNode(ctx, env); err != nil {
		t.Fatalf("EnsureNode: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE nodes SET archived_at = now() WHERE node_id = 'n2'`); err != nil {
		t.Fatalf("archive: %v", err)
	}
	// An empty batch is still evidence of life and takes the touch path.
	if err := insertBatch(t, repo, ctx, env); err != nil {
		t.Fatalf("empty insert: %v", err)
	}
	if a := archivedAtOf(t, repo, "n2"); a != nil {
		t.Fatalf("archived_at = %v after an empty batch, want nil", a)
	}
	if got := rec.calls(); len(got) != 1 || got[0].NodeID != "n2" {
		t.Errorf("reconnects = %+v, want one for n2", got)
	}
}
