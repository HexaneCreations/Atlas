package eventstore_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/hexane/atlas/internal/core/eventstore"
	"github.com/hexane/atlas/internal/platform/eventbus"
)

type fakeStore struct {
	mu      sync.Mutex
	records []eventstore.Record
}

func (f *fakeStore) Insert(_ context.Context, rec eventstore.Record) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.records = append(f.records, rec)
	return nil
}

func (f *fakeStore) all() []eventstore.Record {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]eventstore.Record(nil), f.records...)
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met in time")
}

func TestWriterPersistsBusEvents(t *testing.T) {
	bus := eventbus.New(eventbus.Options{})
	defer bus.Close()
	store := &fakeStore{}

	w := eventstore.New(eventstore.Options{Bus: bus, Store: store, NodeID: "node-1"})
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer w.Stop(context.Background())

	bus.Publish(context.Background(), eventbus.Event{
		Topic: "docker.container.started", Source: "plugin.docker", Subject: "abc123",
	})

	waitFor(t, func() bool { return len(store.all()) == 1 })

	rec := store.all()[0]
	if rec.NodeID != "node-1" || rec.Topic != "docker.container.started" || rec.Subject != "abc123" {
		t.Errorf("unexpected record: %+v", rec)
	}
	if rec.ID == "" {
		t.Error("record has no id")
	}
}

func TestWriterStartRequiresBusAndStore(t *testing.T) {
	w := eventstore.New(eventstore.Options{})
	if err := w.Start(context.Background()); err == nil {
		t.Fatal("expected an error with no bus or store configured")
	}
}

func TestWriterStopIsIdempotent(t *testing.T) {
	bus := eventbus.New(eventbus.Options{})
	defer bus.Close()
	w := eventstore.New(eventstore.Options{Bus: bus, Store: &fakeStore{}})
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := w.Stop(context.Background()); err != nil {
		t.Fatalf("first stop: %v", err)
	}
	if err := w.Stop(context.Background()); err != nil {
		t.Fatalf("second stop: %v", err)
	}
}

func TestSanitizeRewritesAndRefusesBeforeTheTapSeesThem(t *testing.T) {
	inner := &fakeStore{}
	var observed []string
	tapped := eventstore.Tap(inner, func(_ context.Context, rec eventstore.Record) {
		observed = append(observed, string(rec.Payload))
	})
	store := eventstore.Sanitize(tapped, func(rec *eventstore.Record) bool {
		if rec.Topic == "refused" {
			return false
		}
		rec.Payload = []byte(`{"clean":true}`)
		return true
	})

	ctx := context.Background()
	if err := store.Insert(ctx, eventstore.Record{ID: "1", Topic: "refused", Payload: []byte(`{"secret":1}`)}); err != nil {
		t.Fatalf("refused insert returned %v, want nil", err)
	}
	if err := store.Insert(ctx, eventstore.Record{ID: "2", Topic: "kept", Payload: []byte(`{"secret":1}`)}); err != nil {
		t.Fatal(err)
	}

	got := inner.all()
	if len(got) != 1 || got[0].ID != "2" || string(got[0].Payload) != `{"clean":true}` {
		t.Fatalf("stored = %+v", got)
	}
	if len(observed) != 1 || observed[0] != `{"clean":true}` {
		t.Errorf("tap observed %v, want only the sanitized record", observed)
	}
}
