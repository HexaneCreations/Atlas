package app

import (
	"context"
	"strings"
	"testing"

	coreeventstore "github.com/hexane/atlas/internal/core/eventstore"
)

type recordingStore struct{ records []coreeventstore.Record }

func (s *recordingStore) Insert(_ context.Context, rec coreeventstore.Record) error {
	s.records = append(s.records, rec)
	return nil
}

// Both event write paths go through newEventStore: exec events are neither
// stored nor seen by alerting, and what alerting sees is the cleaned record.
func TestNewEventStoreSanitizesBeforeStorageAndAlerting(t *testing.T) {
	repo := &recordingStore{}
	var observed []coreeventstore.Record
	store := newEventStore(repo, func(_ context.Context, rec coreeventstore.Record) { observed = append(observed, rec) })

	ctx := context.Background()
	exec := coreeventstore.Record{ID: "1", NodeID: "n", Topic: "docker.daemon.event",
		Payload: []byte(`{"action":"exec_create: sh -c TOKEN=x"}`)}
	died := coreeventstore.Record{ID: "2", NodeID: "n", Topic: "docker.container.died",
		Payload: []byte(`{"action":"die","attributes":{"secret.label":"x","signal":"9"}}`)}
	for _, rec := range []coreeventstore.Record{exec, died} {
		if err := store.Insert(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	if len(repo.records) != 1 || repo.records[0].ID != "2" {
		t.Fatalf("stored %+v", repo.records)
	}
	if strings.Contains(string(repo.records[0].Payload), "secret.label") {
		t.Errorf("stored payload = %s", repo.records[0].Payload)
	}
	if len(observed) != 1 || string(observed[0].Payload) != string(repo.records[0].Payload) {
		t.Errorf("alerting observed %+v", observed)
	}
}
