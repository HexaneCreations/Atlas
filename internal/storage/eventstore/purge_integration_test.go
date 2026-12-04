//go:build integration

package eventstore_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	coreeventstore "github.com/hexane/atlas/internal/core/eventstore"
	"github.com/hexane/atlas/internal/core/transport"
	"github.com/hexane/atlas/internal/platform/eventbus"
	"github.com/hexane/atlas/internal/plugin/docker"
	"github.com/hexane/atlas/internal/storage/eventstore"
	"github.com/jackc/pgx/v5/pgxpool"
)

const daemonTopic = "docker.daemon.event"

func sanitized(repo *eventstore.Repository) coreeventstore.Store {
	return coreeventstore.Sanitize(repo, func(rec *coreeventstore.Record) bool {
		payload, keep := docker.SanitizePayload(rec.Topic, rec.Payload)
		rec.Payload = payload
		return keep
	})
}

// An agent that predates the exec rules still forwards exec events: the
// control plane acknowledges them (so the agent dequeues) and stores nothing.
func TestReceiverAcknowledgesButNeverStoresExecEvents(t *testing.T) {
	repo := newRepository(t)
	ctx := context.Background()
	recv := eventstore.NewReceiver(sanitized(repo))

	send := func(topic eventbus.Topic, payload map[string]any) {
		t.Helper()
		env := transport.NewEnvelopeOf(transport.Origin{NodeID: "node-1"}, transport.Events{Event: eventbus.Event{
			ID: fmt.Sprintf("evt-%d", time.Now().UnixNano()), Topic: topic, Source: "plugin.docker",
			Subject: "abc", Time: time.Now(), Payload: payload,
		}})
		if err := recv.Receive(ctx, env); err != nil {
			t.Fatalf("receive %s: %v", topic, err)
		}
	}

	send(eventbus.Topic(daemonTopic), map[string]any{
		"action": "exec_create: /bin/sh -c TOKEN=s3cret curl x", "attributes": map[string]string{"execID": "e1"},
	})
	send(docker.TopicContainerDied, map[string]any{
		"action": "die", "name": "web", "exit_code": "1",
		"attributes": map[string]string{
			"traefik.http.middlewares.auth.basicauth.users": "admin:$apr1$x",
			"com.docker.compose.service":                    "web",
		},
	})

	got, err := repo.Query(ctx, coreeventstore.Filter{NodeID: "node-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Topic != string(docker.TopicContainerDied) {
		t.Fatalf("stored %d events: %+v", len(got), got)
	}
	if strings.Contains(string(got[0].Payload), "traefik") {
		t.Errorf("label stored: %s", got[0].Payload)
	}
	var payload map[string]any
	if err := json.Unmarshal(got[0].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if attrs, _ := payload["attributes"].(map[string]any); attrs["com.docker.compose.service"] != "web" {
		t.Errorf("allowlisted attribute lost: %s", got[0].Payload)
	}
}

func insertEvents(t *testing.T, pool *pgxpool.Pool, prefix, topic string, start time.Time, n int) {
	t.Helper()
	_, err := pool.Exec(context.Background(), `
		INSERT INTO events (id, time, node_id, topic, source, subject, payload)
		SELECT $1 || g, $2::timestamptz + g * interval '1 second', 'node-' || (g % 3), $3, 'plugin.docker', 'c', '{"action":"exec_start: x"}'
		FROM generate_series(1, $4) g`, prefix, start, topic, n)
	if err != nil {
		t.Fatalf("insert %s: %v", prefix, err)
	}
}

func countTopic(t *testing.T, pool *pgxpool.Pool, topic string) int64 {
	t.Helper()
	var n int64
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM events WHERE topic = $1`, topic).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The purge empties the topic from compressed and uncompressed chunks,
// leaves every other topic alone, never decompresses, and is idempotent.
func TestPurgeTopicRemovesCompressedAndUncompressedRows(t *testing.T) {
	pool := newTestPool(t)
	repo := eventstore.NewRepository(pool)
	ctx := context.Background()

	old := time.Now().Add(-30 * 24 * time.Hour).UTC().Truncate(24 * time.Hour)
	recent := time.Now().Add(-1 * time.Hour).UTC()
	insertEvents(t, pool, "old-daemon-", daemonTopic, old, 3000)
	insertEvents(t, pool, "old-died-", "docker.container.died", old, 500)
	insertEvents(t, pool, "new-daemon-", daemonTopic, recent, 1200)
	insertEvents(t, pool, "new-died-", "docker.container.died", recent, 300)

	if _, err := pool.Exec(ctx, `SELECT compress_chunk(c) FROM show_chunks('events', older_than => now() - interval '14 days') c`); err != nil {
		t.Fatalf("compress: %v", err)
	}
	// A row written into the compressed chunk afterwards makes it partial.
	insertEvents(t, pool, "late-daemon-", daemonTopic, old.Add(time.Hour), 7)

	dry, err := repo.PurgeTopic(ctx, eventstore.PurgeOptions{Topic: daemonTopic, DryRun: true})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if dry.Remaining != 3000+1200+7 || countTopic(t, pool, daemonTopic) != dry.Remaining {
		t.Fatalf("dry run counted %d", dry.Remaining)
	}
	var sawCompressed bool
	for _, c := range dry.Chunks {
		sawCompressed = sawCompressed || c.Compressed
	}
	if !sawCompressed {
		t.Fatal("test setup: no compressed chunk holds the topic")
	}

	var batches int
	res, err := repo.PurgeTopic(ctx, eventstore.PurgeOptions{
		Topic: daemonTopic, BatchSize: 500,
		Progress: func(p eventstore.PurgeProgress) {
			if p.Chunk != "" {
				batches++
				if p.Deleted > 500 {
					t.Errorf("batch of %d exceeds the batch size", p.Deleted)
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if res.Remaining != 0 || countTopic(t, pool, daemonTopic) != 0 {
		t.Fatalf("remaining = %d", res.Remaining)
	}
	if res.DeletedUncompressed != 1200+7 || res.DeletedCompressed != 3000 {
		t.Errorf("deleted uncompressed %d, compressed %d", res.DeletedUncompressed, res.DeletedCompressed)
	}
	if batches < 3 {
		t.Errorf("only %d batches for 1207 uncompressed rows at 500 per batch", batches)
	}
	if n := countTopic(t, pool, "docker.container.died"); n != 800 {
		t.Errorf("other topic has %d rows, want 800", n)
	}

	// Deleting whole compressed batches must not decompress: only the
	// late rows ever made the chunk partial (status 9), and no chunk
	// became partial because of the purge itself.
	var partial int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM _timescaledb_catalog.chunk c
		JOIN _timescaledb_catalog.hypertable h ON h.id = c.hypertable_id
		WHERE h.table_name = 'events' AND c.status & 1 = 1 AND c.status & 8 = 8`).Scan(&partial); err != nil {
		t.Fatal(err)
	}
	if partial > 1 {
		t.Errorf("%d partial chunks after the purge", partial)
	}

	again, err := repo.PurgeTopic(ctx, eventstore.PurgeOptions{Topic: daemonTopic})
	if err != nil || len(again.Chunks) != 0 || again.DeletedCompressed+again.DeletedUncompressed != 0 {
		t.Errorf("second run: %+v, %v", again, err)
	}
}
