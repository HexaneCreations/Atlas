package v1_test

import (
	"net/http"
	"testing"

	"github.com/hexane/atlas/internal/core/user"
)

// Authorization is decided before any repository read, so these need no
// database; the allowed path is covered by the integration test.
func TestNodeMemoryRequiresNodeRead(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		authz roleAuthorizer
		path  string
		want  int
	}{
		{"node-scoped viewer, other node", roleAuthorizer{role: user.RoleViewer, nodeID: "node-1"}, "/memory/consumers?node=node-2", http.StatusForbidden},
		{"role without node.read", roleAuthorizer{role: "none"}, "/memory/consumers?node=node-1", http.StatusForbidden},
		{"missing node", roleAuthorizer{role: user.RoleViewer}, "/memory/consumers", http.StatusBadRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			u := testUser(t, "memory-caller", "correct horse battery staple")
			srv := newWriteEndpointTestServer(t, u, c.authz, nil)
			client := mustClientWithCookies(t)
			login(t, client, srv.URL, u.Username, "correct horse battery staple").Body.Close()

			if code := do(t, client, srv.URL, guardAction{c.name, http.MethodGet, c.path, ""}); code != c.want {
				t.Fatalf("status = %d, want %d", code, c.want)
			}
		})
	}

	t.Run("unauthenticated", func(t *testing.T) {
		t.Parallel()
		u := testUser(t, "memory-anon", "correct horse battery staple")
		srv := newWriteEndpointTestServer(t, u, roleAuthorizer{role: user.RoleSuperadmin}, nil)
		resp, err := http.Get(srv.URL + "/api/v1/memory/consumers?node=node-1")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", resp.StatusCode)
		}
	})
}
