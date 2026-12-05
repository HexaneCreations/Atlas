package v1_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hexane/atlas/internal/api"
	v1 "github.com/hexane/atlas/internal/api/v1"
	"github.com/hexane/atlas/internal/core/notification"
	"github.com/hexane/atlas/internal/core/user"
)

// send runs one request and returns the status and decoded JSON body.
func send(t *testing.T, client *http.Client, base, method, path, body string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, base+"/api/v1"+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func thresholdsOf(t *testing.T, rule map[string]any) map[string]any {
	t.Helper()
	th, ok := rule["thresholds"].(map[string]any)
	if !ok {
		t.Fatalf("rule %v has no thresholds", rule["key"])
	}
	return th
}

func TestNodeAlertRuleThresholdsInheritPerField(t *testing.T) {
	t.Parallel()
	store := &fakeNodeAlertRules{overrides: map[notification.Trigger]bool{}}
	base, client := nodeAlertRuleServer(t, roleAuthorizer{role: user.RoleSuperadmin}, store)

	code, rule := send(t, client, base, http.MethodPut, "/nodes/node-1/alert-rules/ram_pct", `{"warn_threshold":70,"for_seconds":600}`)
	if code != http.StatusOK {
		t.Fatalf("set: %d %v", code, rule)
	}
	th := thresholdsOf(t, rule)
	if th["warn_threshold"] != 70.0 || th["warn_source"] != "node" || th["crit_threshold"] != 95.0 || th["crit_source"] != "global" ||
		th["for_seconds"] != 600.0 || th["for_source"] != "node" || th["hysteresis"] != 5.0 {
		t.Errorf("thresholds = %v", th)
	}
	if rule["source"] != "global" {
		t.Errorf("a threshold change set the enabled override: source = %v", rule["source"])
	}

	// An enabled-only change keeps the stored thresholds.
	_, rule = send(t, client, base, http.MethodPut, "/nodes/node-1/alert-rules/ram_pct", `{"enabled":false}`)
	if th := thresholdsOf(t, rule); th["warn_threshold"] != 70.0 || rule["enabled"] != false {
		t.Errorf("enabled-only change: %v", rule)
	}

	// Naming any threshold replaces all three; null inherits.
	_, rule = send(t, client, base, http.MethodPut, "/nodes/node-1/alert-rules/ram_pct", `{"crit_threshold":90,"warn_threshold":null}`)
	if th := thresholdsOf(t, rule); th["warn_source"] != "global" || th["crit_threshold"] != 90.0 || th["for_source"] != "global" {
		t.Errorf("replace: %v", th)
	}
	if rule["enabled"] != false {
		t.Error("a threshold change without enabled dropped the enabled override")
	}

	// Reset of the thresholds leaves the enabled override in place.
	if code, _ := send(t, client, base, http.MethodDelete, "/nodes/node-1/alert-rules/ram_pct?part=thresholds", ""); code != http.StatusNoContent {
		t.Fatalf("reset thresholds: %d", code)
	}
	_, list := send(t, client, base, http.MethodGet, "/nodes/node-1/alert-rules", "")
	for _, r := range list["rules"].([]any) {
		r := r.(map[string]any)
		if r["key"] != "ram_pct" {
			continue
		}
		th := thresholdsOf(t, r)
		if th["warn_source"] != "global" || th["crit_source"] != "global" || th["for_source"] != "global" || r["override"] != false {
			t.Errorf("after threshold reset: %v", r)
		}
	}

	// Enabled and thresholds in one request.
	_, rule = send(t, client, base, http.MethodPut, "/nodes/node-1/alert-rules/disk_pct", `{"enabled":true,"warn_threshold":60,"crit_threshold":80}`)
	if th := thresholdsOf(t, rule); th["warn_threshold"] != 60.0 || rule["source"] != "node" {
		t.Errorf("combined: %v", rule)
	}
}

func TestNodeAlertRuleThresholdValidation(t *testing.T) {
	t.Parallel()
	store := &fakeNodeAlertRules{overrides: map[notification.Trigger]bool{}}
	base, client := nodeAlertRuleServer(t, roleAuthorizer{role: user.RoleSuperadmin}, store)
	for _, c := range []struct{ name, method, path, body, field string }{
		{"other trigger", http.MethodPut, "/nodes/node-1/alert-rules/node_down", `{"warn_threshold":50}`, ""},
		{"other trigger reset", http.MethodDelete, "/nodes/node-1/alert-rules/service_failed?part=thresholds", "", ""},
		{"bad part", http.MethodDelete, "/nodes/node-1/alert-rules/ram_pct?part=everything", "", "part"},
		{"warn zero", http.MethodPut, "/nodes/node-1/alert-rules/ram_pct", `{"warn_threshold":0}`, "warn_threshold"},
		{"crit over 100", http.MethodPut, "/nodes/node-1/alert-rules/ram_pct", `{"crit_threshold":101}`, "crit_threshold"},
		{"warn above crit", http.MethodPut, "/nodes/node-1/alert-rules/ram_pct", `{"warn_threshold":90,"crit_threshold":80}`, "warn_threshold"},
		// Only warn is custom: it must not pass the inherited 95% critical.
		{"warn above inherited crit", http.MethodPut, "/nodes/node-1/alert-rules/ram_pct", `{"warn_threshold":96}`, ""},
		{"warn within hysteresis", http.MethodPut, "/nodes/node-1/alert-rules/disk_pct", `{"warn_threshold":4}`, "warn_threshold"},
		{"for over a day", http.MethodPut, "/nodes/node-1/alert-rules/disk_pct", `{"for_seconds":86401}`, "for_seconds"},
		{"for negative", http.MethodPut, "/nodes/node-1/alert-rules/disk_pct", `{"for_seconds":-1}`, "for_seconds"},
		{"enabled null", http.MethodPut, "/nodes/node-1/alert-rules/disk_pct", `{"enabled":null}`, "enabled"},
		{"fraction for", http.MethodPut, "/nodes/node-1/alert-rules/disk_pct", `{"for_seconds":1.5}`, ""},
	} {
		code, body := send(t, client, base, c.method, c.path, c.body)
		if code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400 (%v)", c.name, code, body)
			continue
		}
		if c.field != "" {
			errBody, _ := body["error"].(map[string]any)
			details, _ := errBody["details"].(map[string]any)
			if details["field"] != c.field {
				t.Errorf("%s: error %v, want field %s", c.name, body, c.field)
			}
		}
	}
	if len(store.thresholds) != 0 || len(store.overrides) != 0 {
		t.Errorf("a rejected change was stored: %v %v", store.thresholds, store.overrides)
	}
}

// fakeGlobalAlertRules is an in-memory [v1.GlobalAlertRuleStore].
type fakeGlobalAlertRules struct {
	mu     sync.Mutex
	specs  map[notification.Trigger]notification.RuleSpec
	calls  int
	actors []string
}

func newFakeGlobalAlertRules() *fakeGlobalAlertRules {
	f := &fakeGlobalAlertRules{specs: map[notification.Trigger]notification.RuleSpec{}}
	for _, e := range notification.Catalog {
		f.specs[e.Key] = fakeGlobalSpec(e.Key)
	}
	return f
}

func (f *fakeGlobalAlertRules) ListGlobalRules(context.Context) ([]notification.RuleSpec, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	out := []notification.RuleSpec{}
	for _, e := range notification.Catalog {
		out = append(out, f.specs[e.Key])
	}
	return out, nil
}

func (f *fakeGlobalAlertRules) SetGlobalThresholds(_ context.Context, key notification.Trigger, th notification.Thresholds, by string) (notification.RuleSpec, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	spec := f.specs[key]
	spec.WarnThreshold, spec.CritThreshold, spec.ForSeconds = &th.Warn, &th.Crit, &th.ForSeconds
	rule, err := notification.MergeRule(spec, nil, "")
	if err == nil {
		err = rule.ValidateThresholds()
	}
	if err != nil {
		return notification.RuleSpec{}, err
	}
	spec.UpdatedBy, spec.UpdatedAt = by, time.Now()
	f.specs[key] = spec
	f.actors = append(f.actors, by)
	return spec, nil
}

var _ v1.GlobalAlertRuleStore = (*fakeGlobalAlertRules)(nil)

func globalAlertRuleServer(t *testing.T, authz v1.Authorizer, store *fakeGlobalAlertRules) (string, *http.Client) {
	t.Helper()
	u := testUser(t, "global-rules", "correct horse battery staple")
	srv := newWriteEndpointTestServer(t, u, authz, nil, func(d *api.Deps) { d.GlobalAlertRules = store })
	client := mustClientWithCookies(t)
	login(t, client, srv.URL, u.Username, "correct horse battery staple").Body.Close()
	return srv.URL, client
}

func TestGlobalAlertRuleEndpointsRequireNotificationsManageFleetWide(t *testing.T) {
	t.Parallel()
	actions := []nodeAction{
		{guardAction{"list", http.MethodGet, "/notifications/rules", ""}, http.StatusOK},
		{guardAction{"set", http.MethodPut, "/notifications/rules/ram_pct", `{"warn_threshold":80,"crit_threshold":90,"for_seconds":300}`}, http.StatusOK},
	}
	for _, c := range []struct {
		name  string
		authz roleAuthorizer
		allow bool
	}{
		{"superadmin", roleAuthorizer{role: user.RoleSuperadmin}, true},
		{"superadmin on one node only", roleAuthorizer{role: user.RoleSuperadmin, nodeID: "node-1"}, false},
		{"admin", roleAuthorizer{role: user.RoleAdmin}, false},
		{"viewer", roleAuthorizer{role: user.RoleViewer}, false},
	} {
		for _, a := range actions {
			t.Run(c.name+"/"+a.name, func(t *testing.T) {
				t.Parallel()
				store := newFakeGlobalAlertRules()
				base, client := globalAlertRuleServer(t, c.authz, store)
				want := http.StatusForbidden
				if c.allow {
					want = a.ok
				}
				if code := do(t, client, base, a.guardAction); code != want {
					t.Fatalf("status = %d, want %d", code, want)
				}
				if !c.allow && store.calls != 0 {
					t.Error("a refused call reached the store")
				}
			})
		}
	}
	base, _ := globalAlertRuleServer(t, roleAuthorizer{role: user.RoleSuperadmin}, newFakeGlobalAlertRules())
	for _, a := range actions {
		if code := do(t, http.DefaultClient, base, a.guardAction); code != http.StatusUnauthorized {
			t.Errorf("%s unauthenticated: %d, want 401", a.name, code)
		}
	}
}

func TestGlobalAlertRuleUpdate(t *testing.T) {
	t.Parallel()
	store := newFakeGlobalAlertRules()
	base, client := globalAlertRuleServer(t, roleAuthorizer{role: user.RoleSuperadmin}, store)

	code, list := send(t, client, base, http.MethodGet, "/notifications/rules", "")
	if code != http.StatusOK {
		t.Fatalf("list: %d", code)
	}
	editable := map[string]bool{}
	for _, r := range list["rules"].([]any) {
		r := r.(map[string]any)
		editable[r["key"].(string)] = r["editable"].(bool)
	}
	if !editable["ram_pct"] || !editable["disk_pct"] || editable["node_down"] {
		t.Errorf("editable = %v", editable)
	}

	code, rule := send(t, client, base, http.MethodPut, "/notifications/rules/disk_pct", `{"warn_threshold":75,"crit_threshold":90,"for_seconds":900}`)
	if code != http.StatusOK || rule["warn_threshold"] != 75.0 || rule["for_seconds"] != 900.0 || rule["updated_by"] != "global-rules" {
		t.Fatalf("set: %d %v", code, rule)
	}

	for _, c := range []struct{ name, path, body string }{
		{"missing for", "/notifications/rules/ram_pct", `{"warn_threshold":80,"crit_threshold":90}`},
		{"null warn", "/notifications/rules/ram_pct", `{"warn_threshold":null,"crit_threshold":90,"for_seconds":0}`},
		{"warn above crit", "/notifications/rules/ram_pct", `{"warn_threshold":95,"crit_threshold":90,"for_seconds":0}`},
		{"crit over 100", "/notifications/rules/ram_pct", `{"warn_threshold":80,"crit_threshold":120,"for_seconds":0}`},
		{"warn within hysteresis", "/notifications/rules/ram_pct", `{"warn_threshold":5,"crit_threshold":90,"for_seconds":0}`},
		{"for over a day", "/notifications/rules/ram_pct", `{"warn_threshold":80,"crit_threshold":90,"for_seconds":90000}`},
		{"other trigger", "/notifications/rules/container_exit", `{"warn_threshold":80,"crit_threshold":90,"for_seconds":0}`},
	} {
		if code, body := send(t, client, base, http.MethodPut, c.path, c.body); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400 (%v)", c.name, code, body)
		}
	}
	if code, _ := send(t, client, base, http.MethodPut, "/notifications/rules/cpu_pct", `{}`); code != http.StatusNotFound {
		t.Errorf("unknown key: %d, want 404", code)
	}
	if *store.specs[notification.TriggerRAMPct].WarnThreshold != 85 {
		t.Error("a rejected update changed the stored rule")
	}
}
