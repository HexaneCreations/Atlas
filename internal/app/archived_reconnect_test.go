package app

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/hexane/atlas/internal/core/activity"
	coreeventstore "github.com/hexane/atlas/internal/core/eventstore"
	"github.com/hexane/atlas/internal/platform/eventbus"
	"github.com/hexane/atlas/internal/platform/log"
	"github.com/hexane/atlas/internal/storage/metric"
)

type captureStore struct {
	recs []coreeventstore.Record
	err  error
}

func (s *captureStore) Insert(_ context.Context, rec coreeventstore.Record) error {
	s.recs = append(s.recs, rec)
	return s.err
}

func TestRecordArchivedReconnectStoresAndFeedsOneEvent(t *testing.T) {
	store := &captureStore{}
	feed := activity.New(activity.Options{})
	archivedAt := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)

	recordArchivedReconnect(context.Background(), store, feed.Observe, log.Discard(),
		metric.ArchivedReconnect{NodeID: "n1", Hostname: "web-1", ArchivedAt: archivedAt})

	if len(store.recs) != 1 {
		t.Fatalf("stored %d records, want 1", len(store.recs))
	}
	rec := store.recs[0]
	if rec.NodeID != "n1" || rec.Topic != string(activity.TopicArchivedNodeReconnected) || rec.Subject != "web-1" || rec.ID == "" {
		t.Errorf("record = %+v", rec)
	}
	var payload struct {
		ArchivedAt time.Time `json:"archived_at"`
	}
	if err := json.Unmarshal(rec.Payload, &payload); err != nil || !payload.ArchivedAt.Equal(archivedAt) {
		t.Errorf("payload = %s (%v), want archived_at %v", rec.Payload, err, archivedAt)
	}

	entries := feed.Recent(0)
	if len(entries) != 1 || entries[0].ID != rec.ID || entries[0].Title != "Archived node reconnected" {
		t.Errorf("feed = %+v, want one entry with the stored id", entries)
	}
}

func TestRecordArchivedReconnectFeedsEvenWhenStoreFails(t *testing.T) {
	store := &captureStore{err: errors.New("down")}
	var fed []eventbus.Event
	recordArchivedReconnect(context.Background(), store, func(e eventbus.Event) { fed = append(fed, e) }, log.Discard(),
		metric.ArchivedReconnect{NodeID: "n2", ArchivedAt: time.Now()})
	if len(fed) != 1 || fed[0].Subject != "n2" {
		t.Errorf("fed = %+v, want one event with the node id as subject", fed)
	}
}
