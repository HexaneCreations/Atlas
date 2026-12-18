//go:build integration

package monitor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// The database checks run against Postgres and Redis containers the tests
// start and remove themselves. They need Docker and the images below, and
// run only when ATLAS_TEST_DATABASE_CONTAINERS=1.
const (
	containersEnv = "ATLAS_TEST_DATABASE_CONTAINERS"
	postgresImage = "postgres:17-alpine"
	redisImage    = "redis:7-alpine"
)

type container struct {
	t    *testing.T
	name string
}

func docker(t *testing.T, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s failed: %v", args[0], err) // output not shown: it may echo the test password
	}
	return strings.TrimSpace(string(out))
}

func startContainer(t *testing.T, image string, env map[string]string, ports []string, script string) container {
	t.Helper()
	if os.Getenv(containersEnv) != "1" {
		t.Skipf("%s is not 1", containersEnv)
	}
	c := container{t: t, name: fmt.Sprintf("atlas-dbcheck-test-%d", time.Now().UnixNano())}
	args := []string{"run", "-d", "--name", c.name, "--entrypoint", "sh"}
	for k, v := range env {
		args = append(args, "-e", k+"="+v)
	}
	for _, p := range ports {
		args = append(args, "-p", "127.0.0.1::"+p)
	}
	docker(t, append(args, image, "-c", script)...)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = exec.CommandContext(ctx, "docker", "rm", "-fv", c.name).Run()
	})
	return c
}

func (c container) port(inner string) uint16 {
	c.t.Helper()
	out := docker(c.t, "port", c.name, inner)
	ap, err := netip.ParseAddrPort(strings.Split(out, "\n")[0])
	if err != nil {
		c.t.Fatalf("docker port: %v", err)
	}
	return ap.Port()
}

func fakeSecret(t *testing.T) string {
	t.Helper()
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return "fake-" + hex.EncodeToString(b)
}

// containerProber resolves every name to 127.0.0.1 and lets loopback
// through on the given ports only; every other address meets the real
// policy.
func containerProber(t *testing.T, ca testCA, ports ...uint16) *DatabaseProber {
	t.Helper()
	p, err := NewDatabaseProber(DatabaseProberOptions{Timeout: 3 * time.Second, RootCAs: ca.pool,
		Lookup: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	p.dialer.permit = loopbackPolicy(t, ports...)
	return p
}

func check(t *testing.T, p *DatabaseProber, raw string, o DatabaseCheckOptions) Result {
	t.Helper()
	target, c, err := ParseConnString(raw)
	if err != nil {
		t.Fatal(err)
	}
	return p.Check(context.Background(), target, c, o)
}

func waitUp(t *testing.T, p *DatabaseProber, raw string, o DatabaseCheckOptions) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for {
		r := check(t, p, raw, o)
		if r.Up {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("never came up: last %s", r.Failure)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func expect(t *testing.T, name string, r Result, want Failure) {
	t.Helper()
	if r.Up != (want == FailureNone) || r.Failure != want {
		t.Errorf("%s: up=%v failure=%q, want %q", name, r.Up, r.Failure, want)
	}
}

const tlsFilesScript = `umask 077; printf '%s' "$TLS_CERT" > /tmp/server.crt; printf '%s' "$TLS_KEY" > /tmp/server.key; `

func TestPostgresCheckAgainstARealServer(t *testing.T) {
	ca := newTestCA(t, "pg.test")
	password := fakeSecret(t)
	c := startContainer(t, postgresImage,
		map[string]string{"POSTGRES_USER": "monitor", "POSTGRES_PASSWORD": password, "POSTGRES_DB": "app",
			"TLS_CERT": string(ca.certPEM), "TLS_KEY": string(ca.keyPEM)},
		[]string{"5432"},
		tlsFilesScript+`chown postgres:postgres /tmp/server.*; exec docker-entrypoint.sh postgres -c ssl=on `+
			`-c ssl_cert_file=/tmp/server.crt -c ssl_key_file=/tmp/server.key `+
			`-c max_connections=4 -c superuser_reserved_connections=0 -c reserved_connections=0`)
	port := c.port("5432")
	p := containerProber(t, ca, port)
	url := func(host, pass, db, mode string) string {
		return fmt.Sprintf("postgres://monitor:%s@%s:%d/%s?sslmode=%s", pass, host, port, db, mode)
	}
	strict := DatabaseCheckOptions{}
	waitUp(t, p, url("pg.test", password, "app", "verify-full"), strict)

	expect(t, "verify-full", check(t, p, url("pg.test", password, "app", "verify-full"), strict), FailureNone)
	expect(t, "verify-ca, another name", check(t, p, url("other.test", password, "app", "verify-ca"), strict), FailureNone)
	expect(t, "verify-full, another name", check(t, p, url("other.test", password, "app", "verify-full"), strict), FailureTLS)
	untrusted := containerProber(t, newTestCA(t, "pg.test"), port)
	expect(t, "verify-full, untrusted", check(t, untrusted, url("pg.test", password, "app", "verify-full"), strict), FailureTLS)
	expect(t, "verify-ca, untrusted", check(t, untrusted, url("pg.test", password, "app", "verify-ca"), strict), FailureTLS)
	expect(t, "require, untrusted", check(t, untrusted, url("pg.test", password, "app", "require"), strict), FailureNone)
	expect(t, "wrong password", check(t, p, url("pg.test", "fake-wrong", "app", "verify-full"), strict), FailureAuth)
	if DatabaseFailureLevel(FailureAuth) != LevelWarning {
		t.Error("a refused login must be a warning")
	}
	expect(t, "unknown database", check(t, p, url("pg.test", password, "nope", "verify-full"), strict), FailureDatabaseNotFound)
	// A server that asks for the password in cleartext gets nothing.
	docker(t, "exec", c.name, "sh", "-c",
		`sed -i 's/scram-sha-256$/password/' /var/lib/postgresql/data/pg_hba.conf && su postgres -c "pg_ctl reload -D /var/lib/postgresql/data" >/dev/null`)
	expect(t, "cleartext password requested", check(t, p, url("pg.test", password, "app", "require"), strict), FailureUnknown)
	docker(t, "exec", c.name, "sh", "-c",
		`sed -i 's/password$/scram-sha-256/' /var/lib/postgresql/data/pg_hba.conf && su postgres -c "pg_ctl reload -D /var/lib/postgresql/data" >/dev/null`)
	waitUp(t, p, url("pg.test", password, "app", "verify-full"), strict)

	expect(t, "disable, not allowed", check(t, p, url("pg.test", password, "app", "disable"), strict), FailureTLS)
	expect(t, "disable, allowed", check(t, p, url("pg.test", password, "app", "disable"), DatabaseCheckOptions{AllowUnencrypted: true}), FailureNone)
	expect(t, "prefer, allowed", check(t, p, url("pg.test", password, "app", "prefer"), DatabaseCheckOptions{AllowUnencrypted: true}), FailureNone)

	// Too many connections: fill every slot, then check.
	var held []*pgconn.PgConn
	for range 4 {
		conn, err := pgconn.Connect(context.Background(),
			fmt.Sprintf("host=127.0.0.1 port=%d user=monitor password=%s dbname=app sslmode=disable", port, password))
		if err != nil {
			break
		}
		held = append(held, conn)
	}
	if len(held) != 4 {
		t.Fatalf("held %d connections, want 4", len(held))
	}
	expect(t, "too many connections", check(t, p, url("pg.test", password, "app", "verify-full"), strict), FailureSaturated)
	for _, conn := range held {
		_ = conn.Close(context.Background())
	}

	// Frozen: the port accepts, nothing answers.
	docker(t, "pause", c.name)
	start := time.Now()
	expect(t, "paused", check(t, p, url("pg.test", password, "app", "verify-full"), strict), FailureTimeout)
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("a timed-out check took %v", took)
	}
	docker(t, "unpause", c.name)

	// Killed and restored.
	docker(t, "stop", "-t", "1", c.name)
	expect(t, "stopped", check(t, p, url("pg.test", password, "app", "verify-full"), strict), FailureConnect)
	docker(t, "start", c.name)
	port = c.port("5432")
	p = containerProber(t, ca, port)
	waitUp(t, p, url("pg.test", password, "app", "verify-full"), strict)
}

func TestRedisCheckAgainstARealServer(t *testing.T) {
	ca := newTestCA(t, "cache.test")
	password := fakeSecret(t)
	c := startContainer(t, redisImage,
		map[string]string{"REDIS_PASS": password, "TLS_CERT": string(ca.certPEM), "TLS_KEY": string(ca.keyPEM)},
		[]string{"6379", "6380"},
		tlsFilesScript+`chown redis /tmp/server.*; exec redis-server --requirepass "$REDIS_PASS" --port 6379 `+
			`--tls-port 6380 --tls-cert-file /tmp/server.crt --tls-key-file /tmp/server.key --tls-auth-clients no`)
	plainPort, tlsPort := c.port("6379"), c.port("6380")
	p := containerProber(t, ca, plainPort, tlsPort)
	allow := DatabaseCheckOptions{AllowUnencrypted: true}
	strict := DatabaseCheckOptions{}
	rediss := fmt.Sprintf("rediss://:%s@cache.test:%d", password, tlsPort)
	waitUp(t, p, rediss, strict)

	expect(t, "rediss", check(t, p, rediss, strict), FailureNone)
	expect(t, "redis, allowed", check(t, p, fmt.Sprintf("redis://:%s@cache.test:%d", password, plainPort), allow), FailureNone)
	expect(t, "redis, not allowed", check(t, p, fmt.Sprintf("redis://:%s@cache.test:%d", password, plainPort), strict), FailureTLS)
	expect(t, "rediss, untrusted", check(t, containerProber(t, newTestCA(t, "cache.test"), tlsPort), rediss, strict), FailureTLS)
	expect(t, "rediss, another name", check(t, p, fmt.Sprintf("rediss://:%s@other.test:%d", password, tlsPort), strict), FailureTLS)
	// Redis reads a TLS hello on its plain port as an unfinished command and
	// waits: the check cannot tell that apart from a hung server.
	expect(t, "rediss to the plain port", check(t, p, fmt.Sprintf("rediss://:%s@cache.test:%d", password, plainPort), strict), FailureTimeout)
	expect(t, "wrong password", check(t, p, fmt.Sprintf("rediss://:fake-wrong@cache.test:%d", tlsPort), strict), FailureAuth)
	expect(t, "no password", check(t, p, fmt.Sprintf("rediss://cache.test:%d", tlsPort), strict), FailureAuth)

	cli := func(args ...string) {
		docker(t, append([]string{"exec", "-e", "REDISCLI_AUTH=" + password, c.name, "redis-cli"}, args...)...)
	}
	userPass := fakeSecret(t)
	cli("ACL", "SETUSER", "monitor", "on", ">"+userPass, "-@all", "+ping")
	cli("ACL", "SETUSER", "noping", "on", ">"+userPass, "-@all")
	expect(t, "ACL user with only PING", check(t, p, fmt.Sprintf("rediss://monitor:%s@cache.test:%d", userPass, tlsPort), strict), FailureNone)
	expect(t, "ACL user without PING", check(t, p, fmt.Sprintf("rediss://noping:%s@cache.test:%d", userPass, tlsPort), strict), FailureAuth)

	// Saturated: one client allowed, and one is already connected.
	cli("CONFIG", "SET", "maxclients", "1")
	dialer := net.Dialer{}
	hold, err := dialer.DialContext(context.Background(), "tcp", "127.0.0.1:"+strconv.Itoa(int(plainPort)))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	expect(t, "max clients", check(t, p, fmt.Sprintf("redis://:%s@cache.test:%d", password, plainPort), allow), FailureSaturated)
	_ = hold.Close()
	time.Sleep(200 * time.Millisecond)
	cli("CONFIG", "SET", "maxclients", "100")

	docker(t, "pause", c.name)
	expect(t, "paused", check(t, p, rediss, strict), FailureTimeout)
	docker(t, "unpause", c.name)

	docker(t, "stop", "-t", "1", c.name)
	expect(t, "stopped", check(t, p, rediss, strict), FailureConnect)
	docker(t, "start", c.name)
	tlsPort = c.port("6380")
	p = containerProber(t, ca, tlsPort)
	waitUp(t, p, fmt.Sprintf("rediss://:%s@cache.test:%d", password, tlsPort), strict)
}
