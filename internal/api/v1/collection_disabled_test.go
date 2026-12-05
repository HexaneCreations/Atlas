package v1_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	coreinventory "github.com/hexane/atlas/internal/core/inventory"
	"github.com/hexane/atlas/internal/plugin/docker"
	"github.com/hexane/atlas/internal/plugin/process"
)

// disabledCollection is collection.enabled=false: the local node id is
// still known, but nothing here may read the host.
type disabledCollection struct{ scopeCollection }

func (f *disabledCollection) LocalCollectionEnabled() bool { return false }

func (f *disabledCollection) DockerClient() docker.Client {
	panic("a disabled local collection must never be asked for its Docker client")
}

// With local collection off, every inventory and log request for the local
// node is refused with a clear reason — never served from a local read, and
// never from a snapshot stored under the local id.
func TestLocalCollectionDisabledRefusesEveryLocalRead(t *testing.T) {
	t.Parallel()

	inv := newFakeInventoryStore()
	payload, _ := json.Marshal([]process.Process{{PID: 1, Name: "stale"}})
	if err := inv.Put(context.Background(), coreinventory.StoredSnapshot{
		NodeID: scopeTestNode, Subject: coreinventory.SubjectProcesses,
		ObservedAt: time.Now(), ContentHash: "h", Data: payload,
	}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	coll := &disabledCollection{}
	srv := newFallbackServer(t, coll, inv)

	since := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	paths := []string{
		"/processes", "/services", "/services/graph", "/services/nginx.service", "/cron", "/ports", "/mounts",
		"/containers", "/containers/abc", "/containers/abc/logs",
		"/containers/abc/logs?limit=10&since=" + since, "/containers/abc/logs/follow",
	}
	for _, node := range []string{"", scopeTestNode} {
		for _, p := range paths {
			u, err := url.Parse(srv.URL + "/api/v1" + p)
			if err != nil {
				t.Fatal(err)
			}
			if node != "" {
				q := u.Query()
				q.Set("node", node)
				u.RawQuery = q.Encode()
			}
			req, _ := http.NewRequest(http.MethodGet, u.String(), nil)
			if strings.HasSuffix(u.Path, "/follow") {
				req.Header.Set("Connection", "Upgrade")
				req.Header.Set("Upgrade", "websocket")
				req.Header.Set("Sec-WebSocket-Version", "13")
				req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("GET %s: %v", u, err)
			}
			var body struct {
				Error struct {
					Code    string            `json:"code"`
					Message string            `json:"message"`
					Details map[string]string `json:"details"`
				} `json:"error"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusPreconditionFailed || body.Error.Details["reason"] != "local_collection_disabled" {
				t.Errorf("GET %s: status %d %+v, want 412 local_collection_disabled", u, resp.StatusCode, body.Error)
			}
		}
	}
	if coll.gotScope != (coreinventory.Scope{}) {
		t.Errorf("a local reader was called with %+v", coll.gotScope)
	}
}

// A remote node is unaffected by local collection being off.
func TestLocalCollectionDisabledLeavesRemoteNodesAlone(t *testing.T) {
	t.Parallel()

	inv := newFakeInventoryStore()
	payload, _ := json.Marshal([]process.Process{{PID: 7, Name: "agent"}})
	const remote = "remote-node"
	if err := inv.Put(context.Background(), coreinventory.StoredSnapshot{
		NodeID: remote, Subject: coreinventory.SubjectProcesses,
		ObservedAt: time.Now(), ContentHash: "h", Data: payload,
	}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	srv := newFallbackServer(t, &disabledCollection{}, inv)
	resp, err := http.Get(srv.URL + "/api/v1/processes?node=" + remote)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusPreconditionFailed {
		t.Fatalf("remote node refused as local-collection-disabled")
	}
}
