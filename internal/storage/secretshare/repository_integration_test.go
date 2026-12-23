//go:build integration

package secretshare_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	coresecretshare "github.com/hexane/atlas/internal/core/secretshare"
	"github.com/hexane/atlas/internal/platform/config"
	"github.com/hexane/atlas/internal/platform/errs"
	"github.com/hexane/atlas/internal/platform/id"
	"github.com/hexane/atlas/internal/platform/log"
	"github.com/hexane/atlas/internal/platform/postgres"
	"github.com/hexane/atlas/internal/platform/secretbox"
	"github.com/hexane/atlas/internal/storage/secretshare"
	"github.com/hexane/atlas/migrations"
	"github.com/jackc/pgx/v5/pgxpool"
)

const testDatabaseURLEnv = "ATLAS_TEST_DATABASE_URL"

func newDatabase(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv(testDatabaseURLEnv)
	if dsn == "" {
		t.Skipf("%s is not set; run `make db-up` first", testDatabaseURLEnv)
	}
	parsed, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse %s: %v", testDatabaseURLEnv, err)
	}
	admin, err := pgxpool.NewWithConfig(context.Background(), parsed)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer admin.Close()

	name := fmt.Sprintf("atlas_secretshare_test_%d", time.Now().UnixNano())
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
	return pool.DB()
}

func newKey(t *testing.T) *secretbox.Key {
	t.Helper()
	raw := make([]byte, secretbox.KeySize)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	k, err := secretbox.NewKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func seedUser(t *testing.T, pool *pgxpool.Pool, name string) string {
	t.Helper()
	uid := id.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO users (id, username, password_hash) VALUES ($1, $2, 'x')`, uid, name); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO user_node_roles (id, user_id, node_id, role_name) VALUES ($1, $2, NULL, 'viewer')`, id.New(), uid); err != nil {
		t.Fatalf("seed grant: %v", err)
	}
	return uid
}

type harness struct {
	pool                *pgxpool.Pool
	repo                *secretshare.Repository
	svc                 *coresecretshare.Service
	alice, bob, charlie string
}

func newHarness(t *testing.T) harness {
	t.Helper()
	pool := newDatabase(t)
	repo := secretshare.NewRepository(pool, newKey(t))
	return harness{
		pool: pool, repo: repo, svc: coresecretshare.NewService(repo, 5<<20),
		alice: seedUser(t, pool, "alice"), bob: seedUser(t, pool, "bob"), charlie: seedUser(t, pool, "charlie"),
	}
}

const fakeContent = "DB_PASSWORD=fake-test-value-123\n"

func (h harness) send(t *testing.T, from, to string) coresecretshare.Share {
	t.Helper()
	s, err := h.svc.Send(context.Background(), coresecretshare.SendInput{
		SenderUserID: from, RecipientUserID: to, Kind: coresecretshare.KindFile, Name: ".env", Content: []byte(fakeContent),
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	return s
}

func count(t *testing.T, pool *pgxpool.Pool, q string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

func TestRoundTripRevealsOnceAndDeletesEverything(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	s := h.send(t, h.alice, h.bob)

	inbox, err := h.repo.Inbox(ctx, h.bob, time.Now())
	if err != nil || len(inbox) != 1 || inbox[0].Name != ".env" || inbox[0].SenderUsername != "alice" || inbox[0].ContentBytes != int64(len(fakeContent)) {
		t.Fatalf("Inbox = %+v, %v", inbox, err)
	}
	if other, _ := h.repo.Inbox(ctx, h.charlie, time.Now()); len(other) != 0 {
		t.Errorf("charlie sees bob's secret")
	}
	sent, _ := h.repo.Sent(ctx, h.alice, time.Now())
	if len(sent) != 1 || sent[0].RecipientUsername != "bob" {
		t.Errorf("Sent = %+v", sent)
	}

	if _, err := h.svc.Reveal(ctx, s.ID, h.charlie); !errs.Is(err, coresecretshare.ErrNotAvailable) {
		t.Fatalf("someone else's Reveal: %v", err)
	}
	if _, err := h.svc.Reveal(ctx, s.ID, h.alice); !errs.Is(err, coresecretshare.ErrNotAvailable) {
		t.Fatalf("the sender's Reveal: %v", err)
	}

	got, err := h.svc.Reveal(ctx, s.ID, h.bob)
	if err != nil || string(got.Content) != fakeContent || got.Share.Name != ".env" {
		t.Fatalf("Reveal = %+v, %v", got, err)
	}
	if _, err := h.svc.Reveal(ctx, s.ID, h.bob); !errs.Is(err, coresecretshare.ErrNotAvailable) {
		t.Fatalf("second Reveal: %v", err)
	}
	if n := count(t, h.pool, `SELECT count(*) FROM secret_shares`) + count(t, h.pool, `SELECT count(*) FROM secret_share_blobs`); n != 0 {
		t.Errorf("%d rows left after reveal", n)
	}
	if err := h.repo.Vacuum(ctx); err != nil {
		t.Errorf("Vacuum: %v", err)
	}
}

func TestStoredValuesAreCiphertext(t *testing.T) {
	h := newHarness(t)
	s := h.send(t, h.alice, h.bob)
	var blob, name []byte
	if err := h.pool.QueryRow(context.Background(), `
		SELECT b.ciphertext, s.name_ciphertext FROM secret_shares s JOIN secret_share_blobs b ON b.share_id = s.id
		WHERE s.id = $1`, s.ID).Scan(&blob, &name); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(blob, []byte("fake-test-value")) || bytes.Contains(name, []byte(".env")) {
		t.Fatal("plaintext stored")
	}

	// A blob copied onto another share does not decrypt there.
	s2 := h.send(t, h.alice, h.charlie)
	if _, err := h.pool.Exec(context.Background(), `UPDATE secret_share_blobs SET ciphertext = $1 WHERE share_id = $2`, blob, s2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Reveal(context.Background(), s2.ID, h.charlie); err == nil {
		t.Fatal("a moved ciphertext decrypted")
	}
	if count(t, h.pool, `SELECT count(*) FROM secret_shares WHERE id = $1`, s2.ID) != 1 {
		t.Error("a secret that failed to decrypt was deleted")
	}
}

func TestAuditIsMetadataOnly(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.send(t, h.alice, h.bob)
	b := h.send(t, h.alice, h.bob)
	if _, err := h.svc.Reveal(ctx, a.ID, h.bob); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Revoke(ctx, b.ID, h.alice); err != nil {
		t.Fatal(err)
	}
	rows, err := h.pool.Query(ctx, `SELECT row_to_json(a)::text FROM secret_share_audit a`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	actions := 0
	for rows.Next() {
		var row string
		if err := rows.Scan(&row); err != nil {
			t.Fatal(err)
		}
		actions++
		if strings.Contains(row, ".env") || strings.Contains(row, "fake-test-value") {
			t.Errorf("audit row carries content or a name: %s", row)
		}
	}
	if actions != 4 {
		t.Errorf("audit rows = %d, want 4 (2 created, revealed, revoked)", actions)
	}
	hist, err := h.repo.History(ctx, h.bob, 10)
	if err != nil || len(hist) != 4 {
		t.Errorf("History = %d rows, %v", len(hist), err)
	}
}

func TestTwoRevealsAtOnceHaveExactlyOneWinner(t *testing.T) {
	h := newHarness(t)
	for round := range 5 {
		s := h.send(t, h.alice, h.bob)
		const callers = 8
		var wg sync.WaitGroup
		results := make(chan error, callers)
		start := make(chan struct{})
		for range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				r, err := h.svc.Reveal(context.Background(), s.ID, h.bob)
				if err == nil && string(r.Content) != fakeContent {
					err = fmt.Errorf("wrong content")
				}
				results <- err
			}()
		}
		close(start)
		wg.Wait()
		close(results)
		wins := 0
		for err := range results {
			switch {
			case err == nil:
				wins++
			case !errs.Is(err, coresecretshare.ErrNotAvailable):
				t.Fatalf("round %d: unexpected error %v", round, err)
			}
		}
		if wins != 1 {
			t.Fatalf("round %d: %d winners, want 1", round, wins)
		}
		if n := count(t, h.pool, `SELECT count(*) FROM secret_share_audit WHERE share_id = $1 AND action = 'revealed'`, s.ID); n != 1 {
			t.Fatalf("round %d: %d revealed audit rows", round, n)
		}
	}
}

func TestRevokeAgainstRevealHasExactlyOneWinner(t *testing.T) {
	h := newHarness(t)
	for round := range 10 {
		s := h.send(t, h.alice, h.bob)
		start := make(chan struct{})
		var revealErr, revokeErr error
		var revealed coresecretshare.Revealed
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			revealed, revealErr = h.svc.Reveal(context.Background(), s.ID, h.bob)
		}()
		go func() {
			defer wg.Done()
			<-start
			revokeErr = h.svc.Revoke(context.Background(), s.ID, h.alice)
		}()
		close(start)
		wg.Wait()

		switch {
		case revealErr == nil && errs.Is(revokeErr, coresecretshare.ErrNotAvailable):
			if string(revealed.Content) != fakeContent {
				t.Fatalf("round %d: wrong content", round)
			}
		case revokeErr == nil && errs.Is(revealErr, coresecretshare.ErrNotAvailable):
		default:
			t.Fatalf("round %d: reveal=%v revoke=%v, want exactly one success", round, revealErr, revokeErr)
		}
		if n := count(t, h.pool, `SELECT count(*) FROM secret_share_audit WHERE share_id = $1 AND action <> 'created'`, s.ID); n != 1 {
			t.Fatalf("round %d: %d terminal audit rows", round, n)
		}
	}
}

func TestRevokeIsTheSendersOnly(t *testing.T) {
	h := newHarness(t)
	s := h.send(t, h.alice, h.bob)
	if err := h.svc.Revoke(context.Background(), s.ID, h.bob); !errs.Is(err, coresecretshare.ErrNotAvailable) {
		t.Fatalf("recipient Revoke: %v", err)
	}
	if err := h.svc.Revoke(context.Background(), s.ID, h.alice); err != nil {
		t.Fatalf("sender Revoke: %v", err)
	}
	if _, err := h.svc.Reveal(context.Background(), s.ID, h.bob); !errs.Is(err, coresecretshare.ErrNotAvailable) {
		t.Fatalf("Reveal after revoke: %v", err)
	}
}

func TestSweepDeletesExpiredSecrets(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	s := h.send(t, h.alice, h.bob)
	later := time.Now().Add(25 * time.Hour)

	if _, err := h.repo.Reveal(ctx, s.ID, h.bob, later); !errs.Is(err, coresecretshare.ErrNotAvailable) {
		t.Fatalf("Reveal after expiry: %v", err)
	}
	if got, _ := h.repo.Inbox(ctx, h.bob, later); len(got) != 0 {
		t.Errorf("expired secret listed")
	}
	res, err := h.repo.Sweep(ctx, later)
	if err != nil || res.Expired != 1 {
		t.Fatalf("Sweep = %+v, %v", res, err)
	}
	if n := count(t, h.pool, `SELECT count(*) FROM secret_share_blobs`); n != 0 {
		t.Errorf("blob left after expiry")
	}
	if n := count(t, h.pool, `SELECT count(*) FROM secret_share_audit WHERE action = 'expired' AND actor_user_id = 'system'`); n != 1 {
		t.Errorf("expired audit rows = %d", n)
	}
	res, err = h.repo.Sweep(ctx, later.Add(coresecretshare.AuditRetention+time.Hour))
	if err != nil || res.AuditDeleted != 2 {
		t.Errorf("audit retention sweep = %+v, %v", res, err)
	}
}

func TestQuotas(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	for range coresecretshare.MaxPendingPerSender {
		h.send(t, h.alice, h.bob)
	}
	_, err := h.svc.Send(ctx, coresecretshare.SendInput{SenderUserID: h.alice, RecipientUserID: h.charlie,
		Kind: coresecretshare.KindFile, Name: "x", Content: []byte("x")})
	if !errs.Is(err, coresecretshare.ErrSenderQuota) {
		t.Fatalf("over sender quota: %v", err)
	}

	// Recipient quota, under concurrent creates from many senders.
	senders := make([]string, coresecretshare.MaxPendingPerRecipient+5)
	for i := range senders {
		senders[i] = seedUser(t, h.pool, fmt.Sprintf("sender%d", i))
	}
	dave := seedUser(t, h.pool, "dave")
	var wg sync.WaitGroup
	for _, from := range senders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = h.svc.Send(ctx, coresecretshare.SendInput{SenderUserID: from, RecipientUserID: dave,
				Kind: coresecretshare.KindFile, Name: "x", Content: []byte("x")})
		}()
	}
	wg.Wait()
	if n := count(t, h.pool, `SELECT count(*) FROM secret_shares WHERE recipient_user_id = $1`, dave); n != coresecretshare.MaxPendingPerRecipient {
		t.Fatalf("dave holds %d secrets, want %d", n, coresecretshare.MaxPendingPerRecipient)
	}
}

func TestRecipientMustExistAndBeEnabled(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	in := coresecretshare.SendInput{SenderUserID: h.alice, RecipientUserID: id.New(), Kind: coresecretshare.KindFile, Name: "x", Content: []byte("x")}
	if _, err := h.svc.Send(ctx, in); !errs.Is(err, coresecretshare.ErrNoRecipient) {
		t.Fatalf("unknown recipient: %v", err)
	}
	if _, err := h.pool.Exec(ctx, `UPDATE users SET disabled_at = now() WHERE id = $1`, h.bob); err != nil {
		t.Fatal(err)
	}
	in.RecipientUserID = h.bob
	if _, err := h.svc.Send(ctx, in); !errs.Is(err, coresecretshare.ErrNoRecipient) {
		t.Fatalf("disabled recipient: %v", err)
	}

	grant := func(uid string, node any, role string, revoked bool) {
		t.Helper()
		var revokedAt any
		if revoked {
			revokedAt = time.Now()
		}
		if _, err := h.pool.Exec(ctx,
			`INSERT INTO user_node_roles (id, user_id, node_id, role_name, revoked_at) VALUES ($1, $2, $3, $4, $5)`,
			id.New(), uid, node, role, revokedAt); err != nil {
			t.Fatal(err)
		}
	}
	newUser := func(name string) string {
		t.Helper()
		uid := id.New()
		if _, err := h.pool.Exec(ctx, `INSERT INTO users (id, username, password_hash) VALUES ($1, $2, 'x')`, uid, name); err != nil {
			t.Fatal(err)
		}
		return uid
	}

	// Any active grant counts, whatever its scope; several grants list once.
	eve := newUser("eve")
	grant(eve, "node-1", "operator", false)
	frank := newUser("frank")
	grant(frank, nil, "admin", false)
	grant(frank, "node-1", "operator", false)
	grant(frank, "node-2", "viewer", false)
	// Only revoked grants, at either scope: not a recipient.
	gina := newUser("gina")
	grant(gina, nil, "admin", true)
	grant(gina, "node-1", "operator", true)
	// No grant at all.
	hank := newUser("hank")

	for name, uid := range map[string]string{"gina": gina, "hank": hank} {
		in.RecipientUserID = uid
		if _, err := h.svc.Send(ctx, in); !errs.Is(err, coresecretshare.ErrNoRecipient) {
			t.Fatalf("%s as recipient: %v", name, err)
		}
	}
	in.RecipientUserID = eve
	if _, err := h.svc.Send(ctx, in); err != nil {
		t.Fatalf("node-scoped recipient: %v", err)
	}
	got, err := h.svc.Recipients(ctx, h.alice)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, r := range got {
		names = append(names, r.Username)
	}
	if strings.Join(names, ",") != "charlie,eve,frank" {
		t.Errorf("Recipients(alice) = %v, want [charlie eve frank] (bob disabled, gina revoked, hank no grant, alice self)", names)
	}
}

func TestDeletingAUserDeletesTheirSecrets(t *testing.T) {
	h := newHarness(t)
	h.send(t, h.alice, h.bob)
	if _, err := h.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, h.bob); err != nil {
		t.Fatal(err)
	}
	if n := count(t, h.pool, `SELECT count(*) FROM secret_share_blobs`); n != 0 {
		t.Errorf("blob outlived its recipient")
	}
}

func TestAnotherKeyCannotReadOrSee(t *testing.T) {
	h := newHarness(t)
	s := h.send(t, h.alice, h.bob)
	other := secretshare.NewRepository(h.pool, newKey(t))
	if got, err := other.Inbox(context.Background(), h.bob, time.Now()); err != nil || len(got) != 0 {
		t.Fatalf("other key Inbox = %+v, %v", got, err)
	}
	if _, err := other.Reveal(context.Background(), s.ID, h.bob, time.Now()); !errs.Is(err, coresecretshare.ErrNotAvailable) {
		t.Fatalf("other key Reveal: %v", err)
	}
	if _, err := secretshare.NewRepository(h.pool, nil).Inbox(context.Background(), h.bob, time.Now()); !errs.HasCode(err, errs.CodeUnavailable) {
		t.Fatalf("nil key: %v", err)
	}
}

func TestDatabaseConstraints(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	base := `INSERT INTO secret_shares (id, sender_user_id, recipient_user_id, kind, entry_count, content_bytes,
		stored_bytes, name_ciphertext, key_id, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, 100, $7, '0123456789abcdef', now(), now() + $8::interval)`
	name := bytes.Repeat([]byte{1}, 40)
	for label, args := range map[string][]any{
		"to self":         {id.New(), h.alice, h.alice, "file", 1, 1, name, "1 hour"},
		"bad kind":        {id.New(), h.alice, h.bob, "text", 1, 1, name, "1 hour"},
		"file of two":     {id.New(), h.alice, h.bob, "file", 2, 1, name, "1 hour"},
		"too many":        {id.New(), h.alice, h.bob, "archive", 257, 1, name, "1 hour"},
		"too big":         {id.New(), h.alice, h.bob, "file", 1, 52428801, name, "1 hour"},
		"over seven days": {id.New(), h.alice, h.bob, "file", 1, 1, name, "8 days"},
	} {
		if _, err := h.pool.Exec(ctx, base, args...); err == nil {
			t.Errorf("%s: accepted", label)
		}
	}
	if _, err := h.pool.Exec(ctx, base, id.New(), h.alice, h.bob, "archive", 256, 52428800, name, "7 days"); err != nil {
		t.Errorf("at the limits: %v", err)
	}
	var perms int
	perms = count(t, h.pool, `SELECT count(*) FROM role_permissions WHERE permission_key = 'secrets.share'`)
	if perms != 4 {
		t.Errorf("secrets.share granted to %d roles, want 4", perms)
	}
	if count(t, h.pool, `SELECT count(*) FROM pages WHERE key = 'secrets' AND fleet_only`) != 1 ||
		count(t, h.pool, `SELECT count(*) FROM role_access_pages WHERE role_access_name = 'full-access' AND page_key = 'secrets'`) != 1 {
		t.Error("secrets page not seeded")
	}
}
