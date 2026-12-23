//go:build integration

package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/hexane/atlas/internal/platform/config"
	"github.com/hexane/atlas/internal/platform/id"
	"github.com/hexane/atlas/internal/platform/log"
	"github.com/jackc/pgx/v5/pgxpool"
)

const testSecretShareKey = "ICEiIyQlJicoKSorLC0uLzAxMjM0NTY3ODk6Ozw9Pj8="

func secretRequest(t *testing.T, client *http.Client, method, url string, body []byte, name string, header ...string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Atlas-Request", "1")
	if name != "" {
		req.Header.Set("X-Atlas-Secret-Name", name)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func currentUserID(t *testing.T, client *http.Client, base string) string {
	t.Helper()
	code, me := getJSON(t, client, base+"/api/v1/auth/me")
	if code != http.StatusOK {
		t.Fatalf("auth/me: %d", code)
	}
	return me["user_id"].(string)
}

// The whole path through the real composition root: send over HTTP, the
// recipient sees it, reveals it once as an attachment, and it is gone.
func TestSecretShareEndToEnd(t *testing.T) {
	base := bootServerWith(t, func(c *config.Config) { c.SecretShare.EncryptionKey = testSecretShareKey }, log.Discard())
	alice := authenticatedTestClient(t, base, "viewer")
	bob := authenticatedTestClient(t, base, "operator")
	bobID := currentUserID(t, bob, base)

	code, cfg := getJSON(t, alice, base+"/api/v1/secrets/config")
	if code != http.StatusOK || cfg["enabled"] != true || cfg["max_bytes"].(float64) != 5<<20 {
		t.Fatalf("config = %d %v", code, cfg)
	}
	code, rec := getJSON(t, alice, base+"/api/v1/secrets/recipients")
	if code != http.StatusOK || !strings.Contains(mustJSON(t, rec), bobID) {
		t.Fatalf("recipients = %d, bob missing", code)
	}

	const content = "API_TOKEN=fake-integration-value\n"
	resp := secretRequest(t, alice, http.MethodPost, base+"/api/v1/secrets", []byte(content), ".env",
		"X-Atlas-Secret-Recipient", bobID, "X-Atlas-Secret-Kind", "file", "X-Atlas-Secret-TTL-Hours", "1")
	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("send: %d %s", resp.StatusCode, b)
	}
	var created map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&created)
	shareID := created["id"].(string)

	code, inbox := getJSON(t, bob, base+"/api/v1/secrets/inbox")
	if code != http.StatusOK || !strings.Contains(mustJSON(t, inbox), shareID) || strings.Contains(mustJSON(t, inbox), "fake-integration-value") {
		t.Fatalf("inbox = %d %v", code, inbox)
	}

	if resp := secretRequest(t, alice, http.MethodPost, base+"/api/v1/secrets/"+shareID+"/reveal", nil, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("sender reveal: %d", resp.StatusCode)
	}
	resp = secretRequest(t, bob, http.MethodPost, base+"/api/v1/secrets/"+shareID+"/reveal", nil, "")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != content ||
		!strings.HasPrefix(resp.Header.Get("Content-Disposition"), `attachment; filename=".env"`) {
		t.Fatalf("reveal: %d %q", resp.StatusCode, resp.Header.Get("Content-Disposition"))
	}
	if resp := secretRequest(t, bob, http.MethodPost, base+"/api/v1/secrets/"+shareID+"/reveal", nil, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("second reveal: %d", resp.StatusCode)
	}

	code, hist := getJSON(t, alice, base+"/api/v1/secrets/history")
	text := mustJSON(t, hist)
	if code != http.StatusOK || !strings.Contains(text, `"revealed"`) || strings.Contains(text, ".env") {
		t.Fatalf("history = %d %s", code, text)
	}
}

// Over the 5 MiB default the upload route answers 413; the request header
// is required.
func TestSecretShareLimitsThroughTheServer(t *testing.T) {
	base := bootServerWith(t, func(c *config.Config) { c.SecretShare.EncryptionKey = testSecretShareKey }, log.Discard())
	alice := authenticatedTestClient(t, base, "viewer")
	bob := authenticatedTestClient(t, base, "viewer")
	url := base + "/api/v1/secrets"
	to := []string{"X-Atlas-Secret-Recipient", currentUserID(t, bob, base), "X-Atlas-Secret-Kind", "file"}

	if resp := secretRequest(t, alice, http.MethodPost, url, bytes.Repeat([]byte("x"), 5<<20+1), "big.bin", to...); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("over 5 MiB: %d", resp.StatusCode)
	}
	if resp := secretRequest(t, alice, http.MethodPost, url, bytes.Repeat([]byte("x"), 5<<20), "big.bin", to...); resp.StatusCode != http.StatusCreated {
		t.Fatalf("exactly 5 MiB: %d", resp.StatusCode)
	}
	resp, err := alice.Post(url, "application/octet-stream", strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("without X-Atlas-Request: %d", resp.StatusCode)
	}
}

// Sharing needs only secrets.share held fleet-wide: viewers with no page
// access and no access bundle see it, are offered as recipients, receive
// and reveal once. A user whose role grant is revoked gets none of it.
func TestSecretShareNeedsOnlyThePermission(t *testing.T) {
	base := bootServerWith(t, func(c *config.Config) { c.SecretShare.EncryptionKey = testSecretShareKey }, log.Discard())
	alice := authenticatedTestClient(t, base, "viewer")
	carol := authenticatedTestClient(t, base, "viewer")
	dave := authenticatedTestClient(t, base, "viewer")
	aliceID, carolID, daveID := currentUserID(t, alice, base), currentUserID(t, carol, base), currentUserID(t, dave, base)

	pool, err := pgxpool.New(context.Background(), os.Getenv(testDatabaseURLEnv))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DELETE FROM user_page_access WHERE user_id = ANY($1)`, []string{aliceID, carolID}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE user_node_roles SET revoked_at = now() WHERE user_id = $1 AND revoked_at IS NULL`, daveID); err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct {
		client *http.Client
		want   bool
	}{"alice": {alice, true}, "carol": {carol, true}, "dave": {dave, false}} {
		_, me := getJSON(t, c.client, base+"/api/v1/auth/me")
		if me["can_share_secrets"] != c.want {
			t.Errorf("%s: can_share_secrets = %v, want %v", name, me["can_share_secrets"], c.want)
		}
		if pages, _ := me["page_access"].([]any); c.want && len(pages) != 0 {
			t.Errorf("%s still has page access: %v", name, pages)
		}
	}

	code, rec := getJSON(t, alice, base+"/api/v1/secrets/recipients")
	text := mustJSON(t, rec)
	if code != http.StatusOK || !strings.Contains(text, carolID) || strings.Contains(text, daveID) || strings.Contains(text, aliceID) {
		t.Fatalf("recipients = %d %s: want carol, not dave or the caller", code, text)
	}

	const content = "API_TOKEN=fake-no-page-value\n"
	resp := secretRequest(t, alice, http.MethodPost, base+"/api/v1/secrets", []byte(content), "creds.txt",
		"X-Atlas-Secret-Recipient", carolID, "X-Atlas-Secret-Kind", "file")
	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("send to a viewer with no pages: %d %s", resp.StatusCode, b)
	}
	var created map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&created)
	shareID := created["id"].(string)

	if code, inbox := getJSON(t, carol, base+"/api/v1/secrets/inbox"); code != http.StatusOK || !strings.Contains(mustJSON(t, inbox), shareID) {
		t.Fatalf("carol's inbox = %d", code)
	}
	resp = secretRequest(t, carol, http.MethodPost, base+"/api/v1/secrets/"+shareID+"/reveal", nil, "")
	if body, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusOK || string(body) != content {
		t.Fatalf("carol's reveal: %d", resp.StatusCode)
	}
	again := secretRequest(t, carol, http.MethodPost, base+"/api/v1/secrets/"+shareID+"/reveal", nil, "")
	unknown := secretRequest(t, carol, http.MethodPost, base+"/api/v1/secrets/"+strings.Repeat("0", 32)+"/reveal", nil, "")
	if again.StatusCode != http.StatusNotFound || unknown.StatusCode != http.StatusNotFound || errorMessage(t, again) != errorMessage(t, unknown) {
		t.Fatalf("second reveal %d and unknown id %d must be the same 404", again.StatusCode, unknown.StatusCode)
	}

	// Without secrets.share: no routes, not a recipient.
	if code, _ := getJSON(t, dave, base+"/api/v1/secrets/inbox"); code != http.StatusForbidden {
		t.Errorf("dave's inbox = %d, want 403", code)
	}
	if resp := secretRequest(t, dave, http.MethodPost, base+"/api/v1/secrets", []byte("x"), "a.txt",
		"X-Atlas-Secret-Recipient", carolID, "X-Atlas-Secret-Kind", "file"); resp.StatusCode != http.StatusForbidden {
		t.Errorf("dave's send = %d, want 403", resp.StatusCode)
	}
	if resp := secretRequest(t, alice, http.MethodPost, base+"/api/v1/secrets", []byte("x"), "a.txt",
		"X-Atlas-Secret-Recipient", daveID, "X-Atlas-Secret-Kind", "file"); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("send to dave = %d, want 400", resp.StatusCode)
	}
}

func errorMessage(t *testing.T, resp *http.Response) string {
	t.Helper()
	var body struct {
		Error struct {
			Code, Message string
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	return body.Error.Code + ":" + body.Error.Message
}

// The grant's scope does not matter: a node-scoped operator shares like a
// fleet-wide admin. A disabled user and a user whose grants are all revoked
// can do nothing and cannot be sent to.
func TestSecretShareAnyGrantScope(t *testing.T) {
	base := bootServerWith(t, func(c *config.Config) { c.SecretShare.EncryptionKey = testSecretShareKey }, log.Discard())
	admin := authenticatedTestClient(t, base, "admin")
	oscar := authenticatedTestClient(t, base, "viewer")
	dan := authenticatedTestClient(t, base, "viewer")
	rita := authenticatedTestClient(t, base, "viewer")
	adminID, oscarID := currentUserID(t, admin, base), currentUserID(t, oscar, base)
	danID, ritaID := currentUserID(t, dan, base), currentUserID(t, rita, base)

	pool, err := pgxpool.New(context.Background(), os.Getenv(testDatabaseURLEnv))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Oscar: no fleet-wide role, two node-scoped grants.
	exec(`UPDATE user_node_roles SET revoked_at = now() WHERE user_id = $1 AND revoked_at IS NULL`, oscarID)
	exec(`INSERT INTO user_node_roles (id, user_id, node_id, role_name, granted_by) VALUES
		($1, $3, 'node-a-'||$3, 'operator', 'integration-test'), ($2, $3, 'node-b-'||$3, 'viewer', 'integration-test')`,
		id.New(), id.New(), oscarID)
	exec(`UPDATE user_node_roles SET revoked_at = now() WHERE user_id = $1 AND revoked_at IS NULL`, ritaID)
	exec(`UPDATE users SET disabled_at = now() WHERE id = $1`, danID)

	if _, me := getJSON(t, oscar, base+"/api/v1/auth/me"); me["can_share_secrets"] != true {
		t.Errorf("node-scoped operator: can_share_secrets = %v", me["can_share_secrets"])
	}
	if _, me := getJSON(t, rita, base+"/api/v1/auth/me"); me["can_share_secrets"] != false {
		t.Errorf("revoked user: can_share_secrets = %v", me["can_share_secrets"])
	}
	if code, _ := getJSON(t, dan, base+"/api/v1/auth/me"); code != http.StatusUnauthorized {
		t.Errorf("disabled user: auth/me = %d, want 401", code)
	}

	_, rec := getJSON(t, admin, base+"/api/v1/secrets/recipients")
	text := mustJSON(t, rec)
	if strings.Count(text, oscarID) != 1 || strings.Contains(text, danID) || strings.Contains(text, ritaID) {
		t.Fatalf("admin's recipients %s: want oscar once, not dan or rita", text)
	}
	if _, rec := getJSON(t, oscar, base+"/api/v1/secrets/recipients"); !strings.Contains(mustJSON(t, rec), adminID) {
		t.Fatal("oscar's recipients miss the admin")
	}

	send := func(from *http.Client, to, content string) *http.Response {
		t.Helper()
		return secretRequest(t, from, http.MethodPost, base+"/api/v1/secrets", []byte(content), "creds.txt",
			"X-Atlas-Secret-Recipient", to, "X-Atlas-Secret-Kind", "file")
	}
	const content = "DB_PASSWORD=fake-scope-value\n"
	resp := send(admin, oscarID, content)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("admin to node-scoped operator: %d", resp.StatusCode)
	}
	var created map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&created)
	shareID := created["id"].(string)
	if code, inbox := getJSON(t, oscar, base+"/api/v1/secrets/inbox"); code != http.StatusOK || !strings.Contains(mustJSON(t, inbox), shareID) {
		t.Fatalf("oscar's inbox = %d", code)
	}
	resp = secretRequest(t, oscar, http.MethodPost, base+"/api/v1/secrets/"+shareID+"/reveal", nil, "")
	if body, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusOK || string(body) != content {
		t.Fatalf("oscar's reveal: %d", resp.StatusCode)
	}
	again := secretRequest(t, oscar, http.MethodPost, base+"/api/v1/secrets/"+shareID+"/reveal", nil, "")
	unknown := secretRequest(t, oscar, http.MethodPost, base+"/api/v1/secrets/"+strings.Repeat("0", 32)+"/reveal", nil, "")
	if again.StatusCode != http.StatusNotFound || errorMessage(t, again) != errorMessage(t, unknown) {
		t.Fatalf("second reveal = %d, want the same 404 as an unknown id", again.StatusCode)
	}
	if code, hist := getJSON(t, admin, base+"/api/v1/secrets/history"); code != http.StatusOK || !strings.Contains(mustJSON(t, hist), `"revealed"`) {
		t.Fatalf("history = %d", code)
	}
	if resp := send(oscar, adminID, "x"); resp.StatusCode != http.StatusCreated {
		t.Fatalf("node-scoped operator sending: %d", resp.StatusCode)
	}

	for name, to := range map[string]string{"disabled": danID, "revoked": ritaID} {
		if resp := send(admin, to, "x"); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("send to the %s user = %d, want 400", name, resp.StatusCode)
		}
	}
	if code, _ := getJSON(t, rita, base+"/api/v1/secrets/inbox"); code != http.StatusForbidden {
		t.Errorf("revoked user's inbox = %d, want 403", code)
	}
	if code, _ := getJSON(t, dan, base+"/api/v1/secrets/inbox"); code != http.StatusUnauthorized {
		t.Errorf("disabled user's inbox = %d, want 401", code)
	}
	// Other permissions keep their scope: user.manage is still refused.
	if code, _ := getJSON(t, oscar, base+"/api/v1/users"); code != http.StatusForbidden {
		t.Errorf("node-scoped operator on /users = %d, want 403", code)
	}
}

func TestSecretShareWithoutAKeyIsNotConfigured(t *testing.T) {
	base := bootServer(t)
	alice := authenticatedTestClient(t, base, "viewer")
	code, cfg := getJSON(t, alice, base+"/api/v1/secrets/config")
	if code != http.StatusOK || cfg["enabled"] != false {
		t.Fatalf("config = %d %v", code, cfg)
	}
	if code, _ := getJSON(t, alice, base+"/api/v1/secrets/inbox"); code != http.StatusServiceUnavailable {
		t.Fatalf("inbox = %d, want 503", code)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
