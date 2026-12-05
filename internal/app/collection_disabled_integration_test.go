//go:build integration

package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/hexane/atlas/internal/platform/config"
	"github.com/hexane/atlas/internal/platform/id"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// With collection.enabled=false the server never registers its own host as a
// node, reports no collectors, refuses local inventory, and still ingests
// from an agent.
func TestCollectionDisabledServerIngestsAgentsOnly(t *testing.T) {
	dsn := os.Getenv(testDatabaseURLEnv)
	if dsn == "" {
		t.Skipf("%s is not set; run `make db-up` first", testDatabaseURLEnv)
	}
	localID := "collection-off-" + id.New()
	instance, peerAddr := bootLibP2PFleetServerWith(t, "", func(cfg *config.Config) {
		cfg.Collection.Enabled = false
		cfg.Node.ID = localID
	})
	if got := instance.Collection.Identity().NodeID; got != localID {
		t.Fatalf("local node id = %q, want %q", got, localID)
	}

	agentID := "collection-off-agent-" + id.New()
	runAgentAndAssertObserved(t, instance, peerAddr, agentID)

	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	// The agent has pushed by now; more than one default interval has
	// passed, so a running local scheduler would have written its node.
	time.Sleep(2 * time.Second)
	var one int
	err = pool.QueryRow(context.Background(), `SELECT 1 FROM nodes WHERE node_id = $1`, localID).Scan(&one)
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("local node row lookup = %v, want no row", err)
	}
	var samples int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM metric_samples WHERE node_id = $1`, agentID).Scan(&samples); err != nil {
		t.Fatal(err)
	}
	if samples == 0 {
		t.Error("the agent's metrics were not ingested")
	}

	base := "http://" + waitForBoundAddress(t, instance)
	client := authenticatedTestClient(t, base, "viewer")

	resp, err := client.Get(base + "/api/v1/collectors")
	if err != nil {
		t.Fatal(err)
	}
	var col struct {
		NodeID            string            `json:"node_id"`
		CollectionEnabled bool              `json:"collection_enabled"`
		Plugins           []json.RawMessage `json:"plugins"`
		Collectors        []json.RawMessage `json:"collectors"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&col)
	resp.Body.Close()
	if col.NodeID != localID || col.CollectionEnabled || col.Plugins == nil || len(col.Plugins) != 0 || col.Collectors == nil || len(col.Collectors) != 0 {
		t.Errorf("collectors = %+v, want the local id, collection disabled and empty lists", col)
	}

	resp, err = client.Get(base + "/api/v1/processes")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusPreconditionFailed {
		t.Errorf("local processes status = %d, want 412", resp.StatusCode)
	}

	resp, err = client.Get(base + "/readyz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("readyz = %d, want 200 with nothing to collect", resp.StatusCode)
	}
}
