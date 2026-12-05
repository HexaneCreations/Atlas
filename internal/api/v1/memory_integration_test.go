//go:build integration

package v1_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/hexane/atlas/internal/api"
	v1 "github.com/hexane/atlas/internal/api/v1"
	"github.com/hexane/atlas/internal/core/collect"
	"github.com/hexane/atlas/internal/core/transport"
	"github.com/hexane/atlas/internal/core/user"
	"github.com/hexane/atlas/internal/platform/config"
	"github.com/hexane/atlas/internal/platform/log"
	"github.com/hexane/atlas/internal/platform/postgres"
	"github.com/hexane/atlas/internal/storage/metric"
	"github.com/hexane/atlas/migrations"
	"github.com/jackc/pgx/v5/pgxpool"
)

type repoCollection struct {
	fakeCollection
	repo *metric.Repository
}

func (c repoCollection) Repository() *metric.Repository { return c.repo }

func newMemoryTestRepository(t *testing.T) (*metric.Repository, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("ATLAS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("ATLAS_TEST_DATABASE_URL is not set")
	}
	parsed, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	admin, err := pgxpool.NewWithConfig(context.Background(), parsed)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer admin.Close()

	name := fmt.Sprintf("atlas_v1_memory_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(context.Background(), "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		cleanup, err := pgxpool.NewWithConfig(context.Background(), parsed)
		if err != nil {
			return
		}
		defer cleanup.Close()
		_, _ = cleanup.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
	})

	cfg := config.Default()
	cfg.Database.Host = parsed.ConnConfig.Host
	cfg.Database.Port = int(parsed.ConnConfig.Port)
	cfg.Database.Name = name
	cfg.Database.User = parsed.ConnConfig.User
	cfg.Database.Password = parsed.ConnConfig.Password
	cfg.Database.SSLMode = "disable"

	pool := postgres.NewPool(cfg.Database, log.Discard())
	if err := pool.Start(context.Background()); err != nil {
		t.Fatalf("pool start: %v", err)
	}
	t.Cleanup(func() { _ = pool.Stop(context.Background()) })
	if _, err := postgres.NewMigrator(pool.DB(), migrations.FS, log.Discard()).Apply(context.Background()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	return metric.NewRepository(pool.DB()), pool.DB()
}

func writeMemorySamples(t *testing.T, repo *metric.Repository, nodeID, collectorID string, samples ...collect.Sample) {
	t.Helper()
	env := transport.Envelope{
		ID:      fmt.Sprintf("%s-%s-%d", nodeID, collectorID, time.Now().UnixNano()),
		Origin:  transport.Origin{NodeID: nodeID, Hostname: "host-" + nodeID},
		Payload: transport.Metrics{Batch: collect.Batch{CollectorID: collectorID, Samples: samples}},
	}
	batch, _ := transport.MetricsOf(env)
	if err := repo.InsertBatch(context.Background(), env, batch); err != nil {
		t.Fatalf("InsertBatch: %v", err)
	}
}

func memSample(name string, labels map[string]string, v float64, at time.Time) collect.Sample {
	return collect.Sample{Metric: name, Labels: labels, Value: v, Unit: collect.UnitBytes, Kind: collect.KindGauge, Time: at}
}

func TestNodeMemoryReadsLatestConsumers(t *testing.T) {
	repo, pool := newMemoryTestRepository(t)
	now := time.Now().UTC().Truncate(time.Second)

	writeMemorySamples(t, repo, "node-1", "system.memory",
		memSample("system.memory.usage", nil, 72, now),
		memSample("system.memory.cached", nil, 3e9, now),
		memSample("system.memory.buffers", nil, 2e8, now))
	writeMemorySamples(t, repo, "node-1", "docker.stats",
		memSample("docker.container.memory.usage", map[string]string{"container": "db"}, 5e8, now),
		memSample("docker.container.memory.limit", map[string]string{"container": "db"}, 1e9, now),
		memSample("docker.container.memory.percent", map[string]string{"container": "db"}, 50, now))
	writeMemorySamples(t, repo, "node-1", "process",
		memSample("process.top.memory", map[string]string{"process": "postgres"}, 6e8, now))
	// node-2 reports only CPU; node-3 is archived with memory data.
	writeMemorySamples(t, repo, "node-2", "system.cpu", memSample("system.cpu.usage", nil, 10, now))
	writeMemorySamples(t, repo, "node-3", "system.memory", memSample("system.memory.usage", nil, 90, now))
	if _, err := pool.Exec(context.Background(), `UPDATE nodes SET archived_at = now() WHERE node_id = 'node-3'`); err != nil {
		t.Fatalf("archive node-3: %v", err)
	}

	get := func(authz roleAuthorizer, nodeID string) (int, v1.NodeMemoryResponse) {
		t.Helper()
		u := testUser(t, "memory-reader", "correct horse battery staple")
		srv := newWriteEndpointTestServer(t, u, authz, nil, func(d *api.Deps) { d.Collection = repoCollection{repo: repo} })
		client := mustClientWithCookies(t)
		login(t, client, srv.URL, u.Username, "correct horse battery staple").Body.Close()
		resp, err := client.Get(srv.URL + "/api/v1/memory/consumers?node=" + nodeID)
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		defer resp.Body.Close()
		var body v1.NodeMemoryResponse
		if resp.StatusCode == http.StatusOK {
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatalf("decode: %v", err)
			}
		}
		return resp.StatusCode, body
	}

	scoped := roleAuthorizer{role: user.RoleViewer, nodeID: "node-1"}
	code, got := get(scoped, "node-1")
	if code != http.StatusOK || got.State != v1.MemoryConsumersOK {
		t.Fatalf("own node: status %d, state %q", code, got.State)
	}
	if got.Host == nil || got.Host.UsedPercent != 72 || got.Host.CachedBytes == nil || *got.Host.CachedBytes != 3e9 {
		t.Errorf("host = %+v", got.Host)
	}
	if len(got.Containers) != 1 || got.Containers[0].Name != "db" || got.Containers[0].LimitBytes == nil {
		t.Errorf("containers = %+v", got.Containers)
	}
	if len(got.Processes) != 1 || got.Processes[0].Name != "postgres" {
		t.Errorf("processes = %+v", got.Processes)
	}

	if code, _ := get(scoped, "node-2"); code != http.StatusForbidden {
		t.Errorf("other node: status %d, want 403", code)
	}

	fleet := roleAuthorizer{role: user.RoleViewer}
	if code, got := get(fleet, "node-2"); code != http.StatusOK || got.State != v1.MemoryConsumersNoData ||
		got.Host != nil || len(got.Containers) != 0 || len(got.Processes) != 0 {
		t.Errorf("no memory data: status %d, body %+v", code, got)
	}
	if code, got := get(fleet, "node-3"); code != http.StatusOK || got.State != v1.MemoryConsumersArchived || got.Host != nil {
		t.Errorf("archived: status %d, body %+v", code, got)
	}
	if code, _ := get(fleet, "node-missing"); code != http.StatusNotFound {
		t.Errorf("unknown node: status %d, want 404", code)
	}
}
