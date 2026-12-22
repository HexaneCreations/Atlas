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

// A user holding secrets.share but no access to the Secrets page cannot be
// sent a secret, and is not offered as a recipient.
func TestSecretShareRecipientWithoutThePage(t *testing.T) {
	base := bootServerWith(t, func(c *config.Config) { c.SecretShare.EncryptionKey = testSecretShareKey }, log.Discard())
	alice := authenticatedTestClient(t, base, "viewer")
	carol := authenticatedTestClient(t, base, "viewer")
	carolID := currentUserID(t, carol, base)

	pool, err := pgxpool.New(context.Background(), os.Getenv(testDatabaseURLEnv))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(context.Background(),
		`DELETE FROM user_page_access WHERE user_id = $1 AND page_key = 'secrets'`, carolID); err != nil {
		t.Fatal(err)
	}

	_, rec := getJSON(t, alice, base+"/api/v1/secrets/recipients")
	if strings.Contains(mustJSON(t, rec), carolID) {
		t.Error("a user without the Secrets page was offered as a recipient")
	}
	resp := secretRequest(t, alice, http.MethodPost, base+"/api/v1/secrets", []byte("x"), "a.txt",
		"X-Atlas-Secret-Recipient", carolID, "X-Atlas-Secret-Kind", "file")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("send to a user without the page: %d", resp.StatusCode)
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
