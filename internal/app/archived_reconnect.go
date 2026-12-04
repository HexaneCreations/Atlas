package app

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/hexane/atlas/internal/core/activity"
	coreeventstore "github.com/hexane/atlas/internal/core/eventstore"
	"github.com/hexane/atlas/internal/platform/eventbus"
	"github.com/hexane/atlas/internal/platform/id"
	"github.com/hexane/atlas/internal/storage/metric"
)

// archivedReconnectSource is the event source of an auto-unarchive.
const archivedReconnectSource = "fleet.ingest"

// archivedReconnectPayload is the stored payload of an auto-unarchive event.
type archivedReconnectPayload struct {
	ArchivedAt time.Time `json:"archived_at"`
}

// recordArchivedReconnect stores an "archived node reconnected" event against
// the node itself, and shows it in the activity feed. It runs on the ingest
// path after the unarchive committed, so a failure is logged, never returned:
// the node is already back in fleet status either way.
func recordArchivedReconnect(ctx context.Context, store coreeventstore.Store, feed func(eventbus.Event),
	logger *slog.Logger, r metric.ArchivedReconnect) {
	now := time.Now().UTC()
	subject := r.Hostname
	if subject == "" {
		subject = r.NodeID
	}
	payload, _ := json.Marshal(archivedReconnectPayload{ArchivedAt: r.ArchivedAt})
	rec := coreeventstore.Record{
		ID: id.New(), Time: now, NodeID: r.NodeID, Topic: string(activity.TopicArchivedNodeReconnected),
		Source: archivedReconnectSource, Subject: subject, Payload: payload, ReceivedAt: now,
	}

	logger.InfoContext(ctx, "archived node reconnected and was unarchived",
		slog.String("node_id", r.NodeID), slog.Time("archived_at", r.ArchivedAt))
	if store != nil {
		if err := store.Insert(ctx, rec); err != nil {
			logger.WarnContext(ctx, "could not record the archived node reconnect event",
				slog.String("node_id", r.NodeID), slog.String("error", err.Error()))
		}
	}
	if feed != nil {
		feed(eventbus.Event{
			ID: rec.ID, Topic: activity.TopicArchivedNodeReconnected, Source: archivedReconnectSource,
			Subject: subject, Time: now,
		})
	}
}
