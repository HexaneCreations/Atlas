package v1_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"hash/crc32"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/hexane/atlas/internal/api"
	v1 "github.com/hexane/atlas/internal/api/v1"
	"github.com/hexane/atlas/internal/core/pageauthz"
	"github.com/hexane/atlas/internal/core/secretshare"
	"github.com/hexane/atlas/internal/core/user"
	"github.com/hexane/atlas/internal/platform/errs"
	"golang.org/x/time/rate"
)

const (
	secretPassword = "correct horse battery staple"
	secretContent  = "DB_PASSWORD=fake-test-value-123\n"
	recipientID    = "uid-bob"
)

// memSecretStore is an in-memory secretshare.Store: one pending map, a
// lock standing in for the row lock.
type memSecretStore struct {
	mu      sync.Mutex
	pending map[string]secretshare.NewShare
	audit   []secretshare.AuditEntry
}

func newMemSecretStore() *memSecretStore {
	return &memSecretStore{pending: map[string]secretshare.NewShare{}}
}

func shareOf(n secretshare.NewShare) secretshare.Share {
	return secretshare.Share{ID: n.ID, SenderUserID: n.SenderUserID, RecipientUserID: n.RecipientUserID, Kind: n.Kind,
		Name: n.Name, EntryCount: n.EntryCount, ContentBytes: n.ContentBytes, RiskyType: n.RiskyType,
		CreatedAt: n.CreatedAt, ExpiresAt: n.ExpiresAt}
}

func (m *memSecretStore) Create(_ context.Context, n secretshare.NewShare) (secretshare.Share, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n.RecipientUserID != recipientID {
		return secretshare.Share{}, secretshare.ErrNoRecipient
	}
	m.pending[n.ID] = n
	m.audit = append(m.audit, secretshare.AuditEntry{ShareID: n.ID, Action: secretshare.AuditCreated})
	return shareOf(n), nil
}

func (m *memSecretStore) list(match func(secretshare.NewShare) bool) []secretshare.Share {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []secretshare.Share{}
	for _, n := range m.pending {
		if match(n) {
			out = append(out, shareOf(n))
		}
	}
	return out
}

func (m *memSecretStore) Inbox(_ context.Context, userID string, _ time.Time) ([]secretshare.Share, error) {
	return m.list(func(n secretshare.NewShare) bool { return n.RecipientUserID == userID }), nil
}

func (m *memSecretStore) Sent(_ context.Context, userID string, _ time.Time) ([]secretshare.Share, error) {
	return m.list(func(n secretshare.NewShare) bool { return n.SenderUserID == userID }), nil
}

func (m *memSecretStore) Reveal(_ context.Context, shareID, userID string, _ time.Time) (secretshare.Revealed, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.pending[shareID]
	if !ok || n.RecipientUserID != userID {
		return secretshare.Revealed{}, secretshare.ErrNotAvailable
	}
	delete(m.pending, shareID)
	return secretshare.Revealed{Share: shareOf(n), Content: n.Content}, nil
}

func (m *memSecretStore) Revoke(_ context.Context, shareID, userID string, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.pending[shareID]
	if !ok || n.SenderUserID != userID {
		return secretshare.ErrNotAvailable
	}
	delete(m.pending, shareID)
	return nil
}

func (m *memSecretStore) Sweep(context.Context, time.Time) (secretshare.SweepResult, error) {
	return secretshare.SweepResult{}, nil
}

func (m *memSecretStore) History(context.Context, string, int) ([]secretshare.AuditEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]secretshare.AuditEntry{}, m.audit...), nil
}

func (m *memSecretStore) Recipients(context.Context, string) ([]secretshare.Recipient, error) {
	return []secretshare.Recipient{{UserID: recipientID, Username: "bob"}}, nil
}

// noPages refuses every page to everyone: secret sharing must not need one.
type noPages struct{}

func (noPages) Require(context.Context, string, pageauthz.Page, string) error {
	return errs.New(errs.CodePermissionDenied, "no access to this page")
}
func (noPages) AccessibleNodeIDs(context.Context, string) ([]string, error) { return nil, nil }
func (noPages) EffectiveAccessByPage(context.Context, string) (map[pageauthz.Page]pageauthz.PageReach, error) {
	return map[pageauthz.Page]pageauthz.PageReach{}, nil
}

type secretServer struct {
	base   string
	client *http.Client
	store  *memSecretStore
}

// newSecretServer starts the API with a secret service over store (nil:
// no key configured) and logs in a user with a fleet-wide grant of role.
func newSecretServer(t *testing.T, authz v1.Authorizer, store *memSecretStore, maxBytes int64, opts ...func(*api.Deps)) secretServer {
	t.Helper()
	u := testUser(t, "alice", secretPassword)
	var svc *secretshare.Service
	if store != nil {
		svc = secretshare.NewService(store, maxBytes)
	} else {
		svc = secretshare.NewService(nil, maxBytes)
	}
	opts = append([]func(*api.Deps){func(d *api.Deps) {
		d.Secrets = svc
		d.Config.SecretShare.MaxBytes = maxBytes
	}}, opts...)
	srv := newWriteEndpointTestServer(t, u, authz, nil, opts...)
	client := mustClientWithCookies(t)
	login(t, client, srv.URL, u.Username, secretPassword).Body.Close()
	return secretServer{base: srv.URL + "/api/v1", client: client, store: store}
}

func (s secretServer) request(t *testing.T, method, path string, body []byte, header map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, s.base+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if method != http.MethodGet {
		req.Header.Set("X-Atlas-Request", "1")
	}
	for k, v := range header {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := s.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func (s secretServer) send(t *testing.T, content []byte, query string, header map[string]string) *http.Response {
	t.Helper()
	if header == nil {
		header = map[string]string{}
	}
	if _, ok := header["X-Atlas-Secret-Name"]; !ok {
		header["X-Atlas-Secret-Name"] = ".env"
	}
	if query == "" {
		query = "recipient_user_id=" + recipientID + "&kind=file&ttl_hours=24"
	}
	return s.request(t, http.MethodPost, "/secrets", content, uploadHeaders(query, header))
}

// uploadHeaders turns "recipient_user_id=..&kind=..&ttl_hours=.." into the
// upload's headers, keeping any already in header.
func uploadHeaders(query string, header map[string]string) map[string]string {
	if header == nil {
		header = map[string]string{}
	}
	names := map[string]string{
		"recipient_user_id": "X-Atlas-Secret-Recipient", "kind": "X-Atlas-Secret-Kind", "ttl_hours": "X-Atlas-Secret-TTL-Hours",
	}
	for _, pair := range strings.Split(query, "&") {
		k, v, _ := strings.Cut(pair, "=")
		if _, set := header[names[k]]; !set && names[k] != "" {
			header[names[k]] = v
		}
	}
	return header
}

func decodeSecret(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func errorCode(t *testing.T, resp *http.Response) string {
	t.Helper()
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(raw, &body)
	return body.Error.Code + ": " + body.Error.Message
}

func TestSecretSendAndRevealAsAttachment(t *testing.T) {
	t.Parallel()
	s := newSecretServer(t, roleAuthorizer{role: user.RoleViewer}, newMemSecretStore(), 1<<20)

	resp := s.send(t, []byte(secretContent), "", map[string]string{"X-Atlas-Secret-Name": "r%C3%A9sum%C3%A9%20%22v2%22.sh"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("send: %d %s", resp.StatusCode, errorCode(t, resp))
	}
	created := decodeSecret(t, resp)
	shareID := created["id"].(string)
	if created["name"] != `résumé _v2_.sh` || created["risky_type"] != true || created["content_bytes"].(float64) != float64(len(secretContent)) {
		t.Errorf("created = %v", created)
	}
	if _, has := created["content"]; has {
		t.Error("the response carries content")
	}

	// Sent as alice, revealed as bob: the fake store keys on user id, so
	// reveal through the store directly as a second session is not needed —
	// alice is not the recipient and gets the common 404.
	resp = s.request(t, http.MethodPost, "/secrets/"+shareID+"/reveal", nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("sender reveal: %d", resp.StatusCode)
	}

	// Retarget the pending secret at alice to reveal it over HTTP.
	s.store.mu.Lock()
	n := s.store.pending[shareID]
	n.RecipientUserID, n.SenderUserID = "uid-alice", recipientID
	s.store.pending[shareID] = n
	s.store.mu.Unlock()

	resp = s.request(t, http.MethodPost, "/secrets/"+shareID+"/reveal", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reveal: %d %s", resp.StatusCode, errorCode(t, resp))
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != secretContent {
		t.Error("revealed bytes differ")
	}
	for header, want := range map[string]string{
		"Content-Type":            "application/octet-stream",
		"Content-Disposition":     `attachment; filename="r_sum_ _v2_.sh"; filename*=UTF-8''r%C3%A9sum%C3%A9%20_v2_.sh`,
		"X-Content-Type-Options":  "nosniff",
		"Cache-Control":           "no-store",
		"Content-Security-Policy": "default-src 'none'; sandbox",
		"X-Atlas-Secret-Risky":    "true",
	} {
		if got := resp.Header.Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}

	resp = s.request(t, http.MethodPost, "/secrets/"+shareID+"/reveal", nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("second reveal: %d", resp.StatusCode)
	}
}

// Unknown, someone else's, malformed and already-opened ids all get the
// same body.
func TestSecretNotAvailableIsIdentical(t *testing.T) {
	t.Parallel()
	s := newSecretServer(t, roleAuthorizer{role: user.RoleViewer}, newMemSecretStore(), 1<<20)
	resp := s.send(t, []byte(secretContent), "", nil)
	shareID := decodeSecret(t, resp)["id"].(string)

	var bodies []string
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/secrets/" + shareID + "/reveal"},                 // someone else's
		{http.MethodPost, "/secrets/" + strings.Repeat("a", 32) + "/reveal"}, // unknown
		{http.MethodPost, "/secrets/not-an-id/reveal"},                       // malformed
		{http.MethodDelete, "/secrets/" + strings.Repeat("b", 32)},           // unknown revoke
	} {
		resp := s.request(t, tc.method, tc.path, nil, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s %s: %d", tc.method, tc.path, resp.StatusCode)
		}
		var body struct {
			Error struct {
				Code, Message string
				Details       map[string]any
			}
		}
		_ = json.NewDecoder(resp.Body).Decode(&body)
		b, _ := json.Marshal(body.Error)
		bodies = append(bodies, string(b))
	}
	for _, b := range bodies[1:] {
		if b != bodies[0] {
			t.Errorf("404 bodies differ:\n%s\n%s", bodies[0], b)
		}
	}
}

func TestSecretRoutesRequireTheRequestHeaderAndSameOrigin(t *testing.T) {
	t.Parallel()
	s := newSecretServer(t, roleAuthorizer{role: user.RoleViewer}, newMemSecretStore(), 1<<20)

	if resp := s.send(t, []byte("x"), "", map[string]string{"X-Atlas-Request": ""}); resp.StatusCode != http.StatusForbidden {
		t.Errorf("no X-Atlas-Request: %d", resp.StatusCode)
	}
	if resp := s.send(t, []byte("x"), "", map[string]string{"X-Atlas-Request": "true"}); resp.StatusCode != http.StatusForbidden {
		t.Errorf("wrong X-Atlas-Request: %d", resp.StatusCode)
	}
	for _, site := range []string{"cross-site", "same-site", "none"} {
		if resp := s.send(t, []byte("x"), "", map[string]string{"Sec-Fetch-Site": site}); resp.StatusCode != http.StatusForbidden {
			t.Errorf("Sec-Fetch-Site %s on send: %d", site, resp.StatusCode)
		}
		if resp := s.request(t, http.MethodGet, "/secrets/inbox", nil, map[string]string{"Sec-Fetch-Site": site}); resp.StatusCode != http.StatusForbidden {
			t.Errorf("Sec-Fetch-Site %s on inbox: %d", site, resp.StatusCode)
		}
	}
	if resp := s.send(t, []byte("x"), "", map[string]string{"Sec-Fetch-Site": "same-origin"}); resp.StatusCode != http.StatusCreated {
		t.Errorf("same-origin: %d %s", resp.StatusCode, errorCode(t, resp))
	}
	if len(s.store.pending) != 1 {
		t.Errorf("refused requests stored secrets: %d pending", len(s.store.pending))
	}
}

// Every route needs secrets.share held fleet-wide, and nothing else: a
// caller without a single page reaches them all.
func TestSecretRoutesRequireThePermissionNotAPage(t *testing.T) {
	t.Parallel()
	routes := []struct{ method, path string }{
		{http.MethodGet, "/secrets/config"}, {http.MethodGet, "/secrets/recipients"},
		{http.MethodGet, "/secrets/inbox"}, {http.MethodGet, "/secrets/sent"}, {http.MethodGet, "/secrets/history"},
		{http.MethodPost, "/secrets"},
		{http.MethodPost, "/secrets/" + strings.Repeat("a", 32) + "/reveal"},
		{http.MethodDelete, "/secrets/" + strings.Repeat("a", 32)},
	}
	for _, role := range []string{user.RoleViewer, user.RoleOperator, user.RoleAdmin, user.RoleSuperadmin} {
		s := newSecretServer(t, roleAuthorizer{role: role}, newMemSecretStore(), 1<<20, withNoPages)
		for _, rt := range []string{"/secrets/config", "/secrets/recipients", "/secrets/inbox", "/secrets/sent", "/secrets/history"} {
			if resp := s.request(t, http.MethodGet, rt, nil, nil); resp.StatusCode != http.StatusOK {
				t.Errorf("%s without pages: GET %s = %d, want 200", role, rt, resp.StatusCode)
			}
		}
		if resp := s.send(t, []byte("x"), "", nil); resp.StatusCode != http.StatusCreated {
			t.Errorf("%s without pages: send = %d, want 201", role, resp.StatusCode)
		}
	}

	// A node-scoped grant is enough: sharing is between people, not nodes.
	scoped := newSecretServer(t, roleAuthorizer{role: user.RoleOperator, nodeID: "node-1"}, newMemSecretStore(), 1<<20, withNoPages)
	if resp := scoped.send(t, []byte("x"), "", nil); resp.StatusCode != http.StatusCreated {
		t.Errorf("node-scoped operator: send = %d, want 201", resp.StatusCode)
	}
	if resp := scoped.request(t, http.MethodGet, "/secrets/inbox", nil, nil); resp.StatusCode != http.StatusOK {
		t.Errorf("node-scoped operator: inbox = %d, want 200", resp.StatusCode)
	}

	// No active grant at all: every route refused, nothing stored.
	none := newSecretServer(t, noGrants{}, newMemSecretStore(), 1<<20)
	for _, rt := range routes {
		if resp := none.request(t, rt.method, rt.path, []byte("x"), uploadHeaders("recipient_user_id="+recipientID+"&kind=file", nil)); resp.StatusCode != http.StatusForbidden {
			t.Errorf("no grant: %s %s = %d, want 403", rt.method, rt.path, resp.StatusCode)
		}
	}
	if len(none.store.pending) != 0 {
		t.Error("a refused send was stored")
	}
}

// noGrants is a user whose grants are all revoked, or who never had one.
type noGrants struct{}

func (noGrants) Require(context.Context, user.Principal, user.Permission, string) error {
	return user.ErrPermissionDenied
}
func (noGrants) AuthorizedNodes(context.Context, user.Principal, user.Permission) (bool, map[string]bool, error) {
	return false, map[string]bool{}, nil
}

func withNoPages(d *api.Deps) { d.PageAuthz = noPages{} }

func TestSecretUploadOverTheLimitIs413(t *testing.T) {
	t.Parallel()
	const limit = 2048
	s := newSecretServer(t, roleAuthorizer{role: user.RoleViewer}, newMemSecretStore(), limit)

	if resp := s.send(t, bytes.Repeat([]byte("x"), limit), "", nil); resp.StatusCode != http.StatusCreated {
		t.Fatalf("at the limit: %d %s", resp.StatusCode, errorCode(t, resp))
	}
	resp := s.send(t, bytes.Repeat([]byte("x"), limit+1), "", nil)
	if code := errorCode(t, resp); resp.StatusCode != http.StatusRequestEntityTooLarge || !strings.HasPrefix(code, "payload_too_large") {
		t.Fatalf("over the content limit: %d %s", resp.StatusCode, code)
	}
	// Past the route's body cap, the read itself is cut off.
	big := bytes.Repeat([]byte("x"), limit+(256<<10)+1)
	if resp := s.send(t, big, "", nil); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("over the body cap: %d", resp.StatusCode)
	}
	// Chunked, so no Content-Length tells the handler in advance.
	req, _ := http.NewRequest(http.MethodPost, s.base+"/secrets", io.MultiReader(bytes.NewReader(big)))
	req.ContentLength = -1
	req.Header.Set("X-Atlas-Request", "1")
	req.Header.Set("X-Atlas-Secret-Recipient", recipientID)
	req.Header.Set("X-Atlas-Secret-Kind", "file")
	chunked, err := s.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer chunked.Body.Close()
	if chunked.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("chunked over the body cap: %d", chunked.StatusCode)
	}
	if len(s.store.pending) != 1 {
		t.Errorf("pending = %d, want 1", len(s.store.pending))
	}
}

// The larger cap belongs to the upload route only.
func TestOtherRoutesKeepTheServerBodyCap(t *testing.T) {
	t.Parallel()
	s := newSecretServer(t, roleAuthorizer{role: user.RoleSuperadmin}, newMemSecretStore(), 5<<20)
	body := `{"name":"` + strings.Repeat("x", 2<<20) + `"}`
	resp := s.request(t, http.MethodPost, "/notifications/channels", []byte(body), map[string]string{"Content-Type": "application/json"})
	if resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusOK {
		t.Fatalf("a 2 MiB body was accepted on another route: %d", resp.StatusCode)
	}
}

func storedTestZip(t *testing.T, names ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, n := range names {
		fw, err := w.CreateRaw(&zip.FileHeader{Name: n, Method: zip.Store, CRC32: crc32.ChecksumIEEE([]byte("x")),
			CompressedSize64: 1, UncompressedSize64: 1})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fw.Write([]byte("x"))
	}
	_ = w.Close()
	return buf.Bytes()
}

func TestSecretArchiveIsCheckedNotExtracted(t *testing.T) {
	t.Parallel()
	s := newSecretServer(t, roleAuthorizer{role: user.RoleViewer}, newMemSecretStore(), 1<<20)
	q := "recipient_user_id=" + recipientID + "&kind=archive&ttl_hours=1"
	resp := s.send(t, storedTestZip(t, "keys/.env", "keys/id_rsa"), q, map[string]string{"X-Atlas-Secret-Name": "keys"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("archive: %d %s", resp.StatusCode, errorCode(t, resp))
	}
	if got := decodeSecret(t, resp); got["name"] != "keys.zip" || got["entry_count"].(float64) != 2 {
		t.Errorf("archive = %v", got)
	}
	resp = s.send(t, storedTestZip(t, "../escape"), q, nil)
	if code := errorCode(t, resp); resp.StatusCode != http.StatusBadRequest || strings.Contains(code, "escape") {
		t.Fatalf("bad archive: %d %s", resp.StatusCode, code)
	}
}

func TestSecretBadInputs(t *testing.T) {
	t.Parallel()
	s := newSecretServer(t, roleAuthorizer{role: user.RoleViewer}, newMemSecretStore(), 1<<20,
		func(d *api.Deps) { d.SecretSendLimiter = secretshare.NewUserLimiter(rate.Inf, 1, time.Now) })
	for name, q := range map[string]string{
		"bad ttl":      "recipient_user_id=" + recipientID + "&kind=file&ttl_hours=5",
		"ttl not int":  "recipient_user_id=" + recipientID + "&kind=file&ttl_hours=x",
		"bad kind":     "recipient_user_id=" + recipientID + "&kind=text",
		"to self":      "recipient_user_id=uid-alice&kind=file",
		"no such user": "recipient_user_id=uid-nobody&kind=file",
		"no recipient": "kind=file",
	} {
		if resp := s.send(t, []byte("x"), q, nil); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, resp.StatusCode, errorCode(t, resp))
		}
	}
	if resp := s.send(t, []byte("x"), "", map[string]string{"X-Atlas-Secret-Name": "%zz"}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("bad name encoding: %d", resp.StatusCode)
	}
}

func TestSecretSendIsRateLimitedPerUser(t *testing.T) {
	t.Parallel()
	limiter := secretshare.NewUserLimiter(rate.Limit(0.001), 2, time.Now)
	s := newSecretServer(t, roleAuthorizer{role: user.RoleViewer}, newMemSecretStore(), 1<<20,
		func(d *api.Deps) { d.SecretSendLimiter = limiter })
	for range 2 {
		if resp := s.send(t, []byte("x"), "", nil); resp.StatusCode != http.StatusCreated {
			t.Fatalf("within the burst: %d", resp.StatusCode)
		}
	}
	resp := s.send(t, []byte("x"), "", nil)
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("over the rate: %d retry-after=%q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
}

func TestSecretGateRefusesAFifthConcurrentUpload(t *testing.T) {
	t.Parallel()
	gate := secretshare.NewGate(secretshare.MaxConcurrent)
	var held []func()
	for range secretshare.MaxConcurrent {
		release, ok := gate.TryEnter()
		if !ok {
			t.Fatal("gate full early")
		}
		held = append(held, release)
	}
	s := newSecretServer(t, roleAuthorizer{role: user.RoleViewer}, newMemSecretStore(), 1<<20,
		func(d *api.Deps) { d.SecretGate = gate })
	if resp := s.send(t, []byte("x"), "", nil); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("with %d in flight: %d", secretshare.MaxConcurrent, resp.StatusCode)
	}
	held[0]()
	if resp := s.send(t, []byte("x"), "", nil); resp.StatusCode != http.StatusCreated {
		t.Fatalf("after a release: %d", resp.StatusCode)
	}
}

// Without a key, config says so and everything else is 503.
func TestSecretsWithoutAKey(t *testing.T) {
	t.Parallel()
	s := newSecretServer(t, roleAuthorizer{role: user.RoleViewer}, nil, 1<<20)
	resp := s.request(t, http.MethodGet, "/secrets/config", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("config: %d", resp.StatusCode)
	}
	cfg := decodeSecret(t, resp)
	if cfg["enabled"] != false || cfg["max_bytes"].(float64) != 1<<20 || cfg["default_ttl_hours"].(float64) != 24 {
		t.Errorf("config = %v", cfg)
	}
	for _, rt := range []struct{ method, path string }{
		{http.MethodGet, "/secrets/inbox"}, {http.MethodGet, "/secrets/sent"}, {http.MethodGet, "/secrets/history"},
		{http.MethodGet, "/secrets/recipients"}, {http.MethodPost, "/secrets?recipient_user_id=" + recipientID + "&kind=file"},
		{http.MethodPost, "/secrets/" + strings.Repeat("a", 32) + "/reveal"}, {http.MethodDelete, "/secrets/" + strings.Repeat("a", 32)},
	} {
		if resp := s.request(t, rt.method, rt.path, []byte("x"), nil); resp.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("%s %s = %d, want 503", rt.method, rt.path, resp.StatusCode)
		}
	}
}

func TestSecretListsAndRevoke(t *testing.T) {
	t.Parallel()
	s := newSecretServer(t, roleAuthorizer{role: user.RoleViewer}, newMemSecretStore(), 1<<20)
	shareID := decodeSecret(t, s.send(t, []byte(secretContent), "", nil))["id"].(string)

	var sent struct{ Secrets []map[string]any }
	_ = json.NewDecoder(s.request(t, http.MethodGet, "/secrets/sent", nil, nil).Body).Decode(&sent)
	if len(sent.Secrets) != 1 || sent.Secrets[0]["id"] != shareID {
		t.Fatalf("sent = %v", sent)
	}
	var recipients struct{ Recipients []map[string]any }
	_ = json.NewDecoder(s.request(t, http.MethodGet, "/secrets/recipients", nil, nil).Body).Decode(&recipients)
	if len(recipients.Recipients) != 1 || recipients.Recipients[0]["username"] != "bob" {
		t.Fatalf("recipients = %v", recipients)
	}
	if resp := s.request(t, http.MethodDelete, "/secrets/"+shareID, nil, nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("revoke: %d", resp.StatusCode)
	}
	if resp := s.request(t, http.MethodDelete, "/secrets/"+shareID, nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("second revoke: %d", resp.StatusCode)
	}
	if resp := s.request(t, http.MethodGet, "/secrets/history?limit=0", nil, nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad history limit: %d", resp.StatusCode)
	}
	var hist struct{ History []map[string]any }
	_ = json.NewDecoder(s.request(t, http.MethodGet, "/secrets/history", nil, nil).Body).Decode(&hist)
	if len(hist.History) != 1 {
		t.Fatalf("history = %v", hist)
	}
}

// The upload's details travel in headers; a query string is refused, so
// nothing about a secret lands in an access log by mistake.
func TestSecretSendRefusesDetailsInTheURL(t *testing.T) {
	t.Parallel()
	s := newSecretServer(t, roleAuthorizer{role: user.RoleViewer}, newMemSecretStore(), 1<<20)
	resp := s.request(t, http.MethodPost, "/secrets?recipient_user_id="+recipientID+"&kind=file", []byte("x"), nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("query string: %d", resp.StatusCode)
	}
	if len(s.store.pending) != 0 {
		t.Error("stored a secret sent with a query string")
	}
}

// A recipient with no page access at all is offered, can be sent a
// secret, and can reveal it once.
func TestSecretRecipientNeedsNoPage(t *testing.T) {
	t.Parallel()
	s := newSecretServer(t, roleAuthorizer{role: user.RoleViewer}, newMemSecretStore(), 1<<20, withNoPages)

	var list struct{ Recipients []map[string]any }
	_ = json.NewDecoder(s.request(t, http.MethodGet, "/secrets/recipients", nil, nil).Body).Decode(&list)
	if len(list.Recipients) != 1 || list.Recipients[0]["user_id"] != recipientID || len(list.Recipients[0]) != 2 {
		t.Fatalf("recipients = %v, want only {user_id, username} of the recipient", list.Recipients)
	}
	resp := s.send(t, []byte("x"), "", nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("send to a recipient without pages: %d", resp.StatusCode)
	}
	if len(s.store.pending) != 1 {
		t.Fatal("the secret was not stored")
	}
}

// /auth/me reports can_share_secrets for any active grant, fleet-wide or
// node-scoped, with no page access; not for a user with no grant.
func TestCurrentUserReportsCanShareSecrets(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		authz v1.Authorizer
		want  bool
	}{
		{"viewer", roleAuthorizer{role: user.RoleViewer}, true},
		{"operator", roleAuthorizer{role: user.RoleOperator}, true},
		{"admin", roleAuthorizer{role: user.RoleAdmin}, true},
		{"superadmin", roleAuthorizer{role: user.RoleSuperadmin}, true},
		{"node-scoped operator", roleAuthorizer{role: user.RoleOperator, nodeID: "node-1"}, true},
		{"no grant", noGrants{}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := newSecretServer(t, c.authz, newMemSecretStore(), 1<<20, withNoPages)
			var me map[string]any
			if err := json.NewDecoder(s.request(t, http.MethodGet, "/auth/me", nil, nil).Body).Decode(&me); err != nil {
				t.Fatal(err)
			}
			if got, ok := me["can_share_secrets"].(bool); !ok || got != c.want {
				t.Errorf("can_share_secrets = %v, want %v", me["can_share_secrets"], c.want)
			}
		})
	}
}
