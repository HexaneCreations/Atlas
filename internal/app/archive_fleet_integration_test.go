//go:build integration

package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type fleetListing struct {
	Nodes []struct {
		NodeID string `json:"node_id"`
	} `json:"nodes"`
	Total    int `json:"total"`
	Archived int `json:"archived"`
}

func getFleet(t *testing.T, client *http.Client, url string) (int, fleetListing, string) {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out fleetListing
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode %s: %v", url, err)
		}
	}
	return resp.StatusCode, out, string(raw)
}

func (l fleetListing) has(nodeID string) bool {
	for _, n := range l.Nodes {
		if n.NodeID == nodeID {
			return true
		}
	}
	return false
}

// Archiving through the real endpoint takes a node out of every fleet
// aggregation, include_archived=true brings it back, and unarchiving
// restores it.
func TestFleetAggregationsExcludeArchivedNodes(t *testing.T) {
	dsn := os.Getenv(testDatabaseURLEnv)
	if dsn == "" {
		t.Skipf("%s is not set; run `make db-up` first", testDatabaseURLEnv)
	}
	root := bootServer(t)
	base := root + "/api/v1"
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	suffix := time.Now().UnixNano()
	live := fmt.Sprintf("archivetest-live-%d", suffix)
	gone := fmt.Sprintf("archivetest-gone-%d", suffix)
	for _, n := range []struct {
		id   string
		seen time.Time
	}{{live, time.Now()}, {gone, time.Now().Add(-8 * 24 * time.Hour)}} {
		if _, err := pool.Exec(ctx, `INSERT INTO nodes (node_id, hostname, last_seen_at) VALUES ($1, $1, $2)`, n.id, n.seen); err != nil {
			t.Fatalf("seed %s: %v", n.id, err)
		}
	}

	super := authenticatedTestClient(t, root, "superadmin")
	viewer := authenticatedTestClient(t, root, "viewer")
	if code, out := notificationCall(t, super, http.MethodPost, base+"/nodes/"+gone+"/archive", ""); code != http.StatusOK || out["archived_at"] == nil {
		t.Fatalf("archive: %d %v", code, out)
	}

	endpoints := []string{"/health/fleet", "/signals/fleet", "/cost/fleet", "/capacity/fleet"}
	for _, ep := range endpoints {
		code, got, raw := getFleet(t, viewer, base+ep)
		if code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", ep, code, raw)
		}
		if !got.has(live) {
			t.Errorf("%s: live node missing", ep)
		}
		if got.has(gone) {
			t.Errorf("%s: archived node listed by default", ep)
		}
		if got.Archived < 1 {
			t.Errorf("%s: archived = %d, want at least 1", ep, got.Archived)
		}
		if got.Total != len(got.Nodes) {
			t.Errorf("%s: total = %d, len(nodes) = %d", ep, got.Total, len(got.Nodes))
		}

		code, all, raw := getFleet(t, viewer, base+ep+"?include_archived=true")
		if code != http.StatusOK {
			t.Fatalf("%s include_archived: status %d: %s", ep, code, raw)
		}
		if !all.has(gone) || !all.has(live) || all.Archived != 0 {
			t.Errorf("%s include_archived: has(gone)=%v has(live)=%v archived=%d", ep, all.has(gone), all.has(live), all.Archived)
		}

		if code, _, _ := getFleet(t, viewer, base+ep+"?include_archived=maybe"); code != http.StatusBadRequest {
			t.Errorf("%s include_archived=maybe: status %d, want 400", ep, code)
		}
	}

	if code, out := notificationCall(t, super, http.MethodDelete, base+"/nodes/"+gone+"/archive", ""); code != http.StatusNoContent {
		t.Fatalf("unarchive: %d %v", code, out)
	}
	for _, ep := range endpoints {
		if _, got, _ := getFleet(t, viewer, base+ep); !got.has(gone) {
			t.Errorf("%s: unarchived node still missing", ep)
		}
	}
}
