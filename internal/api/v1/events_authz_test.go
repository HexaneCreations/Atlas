package v1_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/hexane/atlas/internal/api"
	"github.com/hexane/atlas/internal/core/eventstore"
	"github.com/hexane/atlas/internal/core/user"
)

type stubEventStore struct{}

func (stubEventStore) Query(context.Context, eventstore.Filter) ([]eventstore.Record, error) {
	return []eventstore.Record{}, nil
}

// The event log carries node-scoped payloads: a node filter needs node.read
// on that node, and an unfiltered query needs a fleet-wide grant.
func TestListEventsRequiresNodeRead(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		authz roleAuthorizer
		path  string
		want  int
	}{
		{"fleet-wide viewer, unfiltered", roleAuthorizer{role: user.RoleViewer}, "/events", http.StatusOK},
		{"fleet-wide viewer, node filter", roleAuthorizer{role: user.RoleViewer}, "/events?node=node-1", http.StatusOK},
		{"node-scoped viewer, own node", roleAuthorizer{role: user.RoleViewer, nodeID: "node-1"}, "/events?node=node-1", http.StatusOK},
		{"node-scoped viewer, other node", roleAuthorizer{role: user.RoleViewer, nodeID: "node-1"}, "/events?node=node-2", http.StatusForbidden},
		{"node-scoped viewer, unfiltered", roleAuthorizer{role: user.RoleViewer, nodeID: "node-1"}, "/events", http.StatusForbidden},
		{"node-scoped superadmin, unfiltered", roleAuthorizer{role: user.RoleSuperadmin, nodeID: "node-1"}, "/events", http.StatusForbidden},
		{"fleet-wide superadmin, unfiltered", roleAuthorizer{role: user.RoleSuperadmin}, "/events", http.StatusOK},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			u := testUser(t, "events-caller", "correct horse battery staple")
			srv := newWriteEndpointTestServer(t, u, c.authz, nil, func(d *api.Deps) { d.EventStore = stubEventStore{} })
			client := mustClientWithCookies(t)
			login(t, client, srv.URL, u.Username, "correct horse battery staple").Body.Close()

			if code := do(t, client, srv.URL, guardAction{c.name, http.MethodGet, c.path, ""}); code != c.want {
				t.Fatalf("status = %d, want %d", code, c.want)
			}
		})
	}
}

func TestListEventsRequiresAuthentication(t *testing.T) {
	t.Parallel()

	u := testUser(t, "events-anon", "correct horse battery staple")
	srv := newWriteEndpointTestServer(t, u, roleAuthorizer{role: user.RoleSuperadmin}, nil, func(d *api.Deps) { d.EventStore = stubEventStore{} })

	resp, err := http.Get(srv.URL + "/api/v1/events")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
}
