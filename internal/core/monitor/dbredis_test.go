package monitor

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

// testCA is a throwaway certificate authority and a server certificate it
// signed for hosts.
type testCA struct {
	pool    *x509.CertPool
	certPEM []byte
	keyPEM  []byte
	cert    tls.Certificate
}

func newTestCA(t *testing.T, hosts ...string) testCA {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "atlas test CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: hosts[0]}, DNSNames: hosts,
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	ca := testCA{pool: pool, certPEM: pemBlock("CERTIFICATE", der), keyPEM: pemBlock("EC PRIVATE KEY", keyDER)}
	if ca.cert, err = tls.X509KeyPair(ca.certPEM, ca.keyPEM); err != nil {
		t.Fatal(err)
	}
	return ca
}

func pemBlock(kind string, der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der})
}

// fakeRedis answers each command line with the next scripted reply and
// records what it was sent.
type fakeRedis struct {
	mu       sync.Mutex
	commands []string
	conns    int
}

func (f *fakeRedis) serve(t *testing.T, l net.Listener, tlsCfg *tls.Config, reply func(cmd []string) string) {
	t.Helper()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			f.mu.Lock()
			f.conns++
			f.mu.Unlock()
			go func() {
				defer func() { _ = c.Close() }()
				if tlsCfg != nil {
					c = tls.Server(c, tlsCfg)
				}
				r := bufio.NewReader(c)
				for {
					cmd, err := readCommand(r)
					if err != nil {
						return
					}
					f.mu.Lock()
					f.commands = append(f.commands, strings.Join(cmd, " "))
					f.mu.Unlock()
					if _, err := io.WriteString(c, reply(cmd)); err != nil {
						return
					}
				}
			}()
		}
	}()
}

func readCommand(r *bufio.Reader) ([]string, error) {
	var n int
	if _, err := fmt.Fscanf(r, "*%d\r\n", &n); err != nil {
		return nil, err
	}
	out := make([]string, n)
	for i := range out {
		var size int
		if _, err := fmt.Fscanf(r, "$%d\r\n", &size); err != nil {
			return nil, err
		}
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		out[i] = string(buf[:size])
	}
	return out, nil
}

func redisProber(t *testing.T, port uint16, roots *x509.CertPool) *DatabaseProber {
	t.Helper()
	p, err := NewDatabaseProber(DatabaseProberOptions{Timeout: 2 * time.Second, RootCAs: roots,
		Lookup: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	p.dialer.permit = loopbackPolicy(t, port)
	return p
}

var plain = DatabaseCheckOptions{AllowUnencrypted: true}

func TestRedisCheckReplies(t *testing.T) {
	t.Parallel()
	pong := func(cmd []string) string {
		if cmd[0] == "AUTH" {
			return "+OK\r\n"
		}
		return "+PONG\r\n"
	}
	tests := []struct {
		name  string
		raw   string
		reply func([]string) string
		want  Failure
		sent  []string
	}{
		{"no auth", "redis://cache.example.com:%d", pong, FailureNone, []string{"PING"}},
		{"password", "redis://:fake-pass@cache.example.com:%d", pong, FailureNone, []string{"AUTH fake-pass", "PING"}},
		{"acl user", "redis://monitor:fake-pass@cache.example.com:%d", pong, FailureNone, []string{"AUTH monitor fake-pass", "PING"}},
		{"bulk pong", "redis://cache.example.com:%d", func([]string) string { return "$4\r\nPONG\r\n" }, FailureNone, nil},
		{"wrong password", "redis://:fake-pass@cache.example.com:%d",
			func([]string) string { return "-WRONGPASS invalid username-password pair or user is disabled.\r\n" }, FailureAuth, nil},
		{"old wrong password", "redis://:fake-pass@cache.example.com:%d",
			func([]string) string { return "-ERR invalid password\r\n" }, FailureAuth, nil},
		{"no password given", "redis://cache.example.com:%d",
			func([]string) string { return "-NOAUTH Authentication required.\r\n" }, FailureAuth, nil},
		{"no ping permission", "redis://monitor:fake-pass@cache.example.com:%d", func(cmd []string) string {
			if cmd[0] == "AUTH" {
				return "+OK\r\n"
			}
			return "-NOPERM User monitor has no permissions to run the 'ping' command\r\n"
		}, FailureAuth, nil},
		{"max clients", "redis://cache.example.com:%d",
			func([]string) string { return "-ERR max number of clients reached\r\n" }, FailureSaturated, nil},
		{"loading", "redis://cache.example.com:%d",
			func([]string) string { return "-LOADING Redis is loading the dataset in memory\r\n" }, FailureUnknown, nil},
		{"cluster redirect", "redis://cache.example.com:%d",
			func([]string) string { return "-MOVED 3999 10.0.0.9:6381\r\n" }, FailureUnknown, []string{"PING"}},
		{"ask redirect", "redis://cache.example.com:%d",
			func([]string) string { return "-ASK 3999 10.0.0.9:6381\r\n" }, FailureUnknown, []string{"PING"}},
		{"wrong reply", "redis://cache.example.com:%d", func([]string) string { return "+NOPE\r\n" }, FailureUnknown, nil},
		{"array reply", "redis://cache.example.com:%d", func([]string) string { return "*1\r\n$4\r\nPONG\r\n" }, FailureUnknown, nil},
		{"long line", "redis://cache.example.com:%d", func([]string) string { return "+" + strings.Repeat("x", 4000) + "\r\n" }, FailureUnknown, nil},
		{"huge bulk", "redis://cache.example.com:%d", func([]string) string { return "$100000000\r\n" }, FailureUnknown, nil},
		{"bare newline", "redis://cache.example.com:%d", func([]string) string { return "+PONG\n" }, FailureUnknown, nil},
	}
	for _, tt := range tests {
		l, port := listen(t)
		f := &fakeRedis{}
		f.serve(t, l, nil, tt.reply)
		p := redisProber(t, port, nil)
		target, c := mustParse(t, fmt.Sprintf(tt.raw, port))
		r := p.Check(context.Background(), target, c, plain)
		if r.Up != (tt.want == FailureNone) || r.Failure != tt.want {
			t.Errorf("%s: %+v, want %q", tt.name, r, tt.want)
		}
		f.mu.Lock()
		if tt.sent != nil && strings.Join(f.commands, "|") != strings.Join(tt.sent, "|") {
			t.Errorf("%s: sent %q, want %q", tt.name, f.commands, tt.sent)
		}
		if f.conns != 1 {
			t.Errorf("%s: %d connections, want one", tt.name, f.conns)
		}
		f.mu.Unlock()
	}
}

func TestRedisReadIsBounded(t *testing.T) {
	t.Parallel()
	// A server that answers forever, one byte at a time, within no line.
	l, port := listen(t)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				_, _ = io.WriteString(c, "+")
				for range 1000 {
					if _, err := io.WriteString(c, "x"); err != nil {
						return
					}
					time.Sleep(20 * time.Millisecond)
				}
			}()
		}
	}()
	p := redisProber(t, port, nil)
	p.readLimit = 300 * time.Millisecond
	target, c := mustParse(t, fmt.Sprintf("redis://cache.example.com:%d", port))
	start := time.Now()
	r := p.Check(context.Background(), target, c, plain)
	if took := time.Since(start); r.Up || took > time.Second {
		t.Errorf("a dripping server: %+v after %v, want a failure within the read limit", r, took)
	}

	// A flood larger than the response budget ends the check too.
	l2, port2 := listen(t)
	go func() {
		c, err := l2.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		_, _ = io.WriteString(c, "$300\r\n"+strings.Repeat("y", 300)+"\r\n"+strings.Repeat("z", 1<<20))
	}()
	p2 := redisProber(t, port2, nil)
	target, c = mustParse(t, fmt.Sprintf("redis://cache.example.com:%d", port2))
	if r := p2.Check(context.Background(), target, c, plain); r.Up || r.Failure != FailureUnknown {
		t.Errorf("a flood: %+v", r)
	}
}

func TestRedissVerifiesTheServer(t *testing.T) {
	t.Parallel()
	ca := newTestCA(t, "cache.example.com")
	pong := func([]string) string { return "+PONG\r\n" }
	l, port := listen(t)
	(&fakeRedis{}).serve(t, l, &tls.Config{Certificates: []tls.Certificate{ca.cert}, MinVersion: tls.VersionTLS12}, pong)

	target, c := mustParse(t, fmt.Sprintf("rediss://cache.example.com:%d", port))
	if r := redisProber(t, port, ca.pool).Check(context.Background(), target, c, DatabaseCheckOptions{}); !r.Up {
		t.Errorf("trusted certificate: %+v", r)
	}
	if r := redisProber(t, port, x509.NewCertPool()).Check(context.Background(), target, c, DatabaseCheckOptions{}); r.Failure != FailureTLS {
		t.Errorf("untrusted certificate: %+v", r)
	}
	other, c2 := mustParse(t, fmt.Sprintf("rediss://other.example.com:%d", port))
	if r := redisProber(t, port, ca.pool).Check(context.Background(), other, c2, DatabaseCheckOptions{}); r.Failure != FailureTLS {
		t.Errorf("certificate for another name: %+v", r)
	}
	// A plain server behind rediss:// fails as TLS, without sending anything.
	l2, port2 := listen(t)
	plainServer := &fakeRedis{}
	plainServer.serve(t, l2, nil, pong)
	target, c = mustParse(t, fmt.Sprintf("rediss://cache.example.com:%d", port2))
	if r := redisProber(t, port2, ca.pool).Check(context.Background(), target, c, DatabaseCheckOptions{}); r.Failure != FailureTLS {
		t.Errorf("rediss to a plain server: %+v", r)
	}
	plainServer.mu.Lock()
	defer plainServer.mu.Unlock()
	if len(plainServer.commands) != 0 {
		t.Errorf("sent %q over an unverified connection", plainServer.commands)
	}
}
