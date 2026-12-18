package monitor

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestDecideDatabase(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	ok, fail := Result{Up: true}, Result{Failure: FailureConnect}
	type step struct {
		after  time.Duration
		r      Result
		status Status
		event  EventKind
		next   time.Duration
	}
	run := func(name string, steps []step) {
		c, now := Counters{Status: StatusUp, StatusSince: start}, start
		for i, s := range steps {
			now = now.Add(s.after)
			next, _, event, wait := DecideDatabase(c, s.r, false, now)
			var kind EventKind
			if event != nil {
				kind = event.Kind
			}
			if next.Status != s.status || kind != s.event || wait != s.next {
				t.Errorf("%s step %d: %s %q next %v, want %s %q next %v", name, i, next.Status, kind, wait, s.status, s.event, s.next)
			}
			c = next
		}
	}
	run("two failures 10 s apart", []step{
		{0, fail, StatusPending, "", DatabaseRetryAfter},
		{DatabaseRetryAfter, fail, StatusDown, EventDown, DatabaseInterval},
		{DatabaseInterval, fail, StatusDown, "", DatabaseInterval},
		{DatabaseInterval, ok, StatusUp, EventUp, DatabaseInterval},
	})
	run("one failure is not down", []step{
		{0, fail, StatusPending, "", DatabaseRetryAfter},
		{DatabaseRetryAfter, ok, StatusUp, "", DatabaseInterval},
		{DatabaseInterval, fail, StatusPending, "", DatabaseRetryAfter},
	})
	run("a retry that ran late starts a new streak", []step{
		{0, fail, StatusPending, "", DatabaseRetryAfter},
		{databaseStreakGap + time.Second, fail, StatusPending, "", DatabaseRetryAfter},
		{DatabaseRetryAfter, fail, StatusDown, EventDown, DatabaseInterval},
	})

	// Offline: a network failure moves nothing.
	c := Counters{Status: StatusPending, ConsecutiveFailures: 1, StatusSince: start, LastCheckAt: &start}
	next, beat, event, wait := DecideDatabase(c, Result{Failure: FailureTimeout}, true, start.Add(DatabaseRetryAfter))
	if next.Status != StatusPending || next.ConsecutiveFailures != 1 || beat != StatusUnknown || event != nil || wait != DatabaseRetryAfter {
		t.Errorf("offline: %+v %s %v %v", next, beat, event, wait)
	}
	// But a refused login is the server's answer, offline or not.
	if next, _, _, _ := DecideDatabase(c, Result{Failure: FailureAuth}, true, start.Add(DatabaseRetryAfter)); next.Status != StatusDown {
		t.Errorf("offline auth failure: %s", next.Status)
	}
}

func TestDatabaseFailureLevelsAndMessages(t *testing.T) {
	t.Parallel()
	all := []Failure{FailureConnect, FailureTimeout, FailureTLS, FailureAuth, FailureSaturated, FailureBlocked, FailureUnknown,
		FailureDatabaseNotFound, FailureCredentials}
	seen := map[string]bool{}
	for _, f := range all {
		msg := DatabaseFailureMessage(f)
		if msg == "" || seen[msg] {
			t.Errorf("%s: message %q missing or shared", f, msg)
		}
		seen[msg] = true
		want := LevelCritical
		if f == FailureAuth || f == FailureDatabaseNotFound {
			want = LevelWarning
		}
		if got := DatabaseFailureLevel(f); got != want {
			t.Errorf("%s: level %s, want %s", f, got, want)
		}
	}
	if got := DatabaseFailureMessage(FailureAuth); got != "Login failed: database is reachable, check the username and password" {
		t.Errorf("auth message = %q", got)
	}
	if got := DatabaseFailureMessage(FailureDatabaseNotFound); got != "Database not found: the server is reachable, check the database name." {
		t.Errorf("database not found message = %q", got)
	}
	if !strings.Contains(DatabaseFailureMessage(FailureTimeout), "if the server uses TLS, check the port") {
		t.Errorf("timeout message = %q", DatabaseFailureMessage(FailureTimeout))
	}
	if DatabaseFailureLevel(FailureSaturated) != LevelCritical {
		t.Error("too many connections must be critical")
	}
}

func TestClassifyDatabaseError(t *testing.T) {
	t.Parallel()
	wrap := func(err error) error { return fmt.Errorf("connect to postgres://u:secret@h failed: %w", err) }
	tests := []struct {
		err  error
		want Failure
	}{
		{wrap(ErrAddressBlocked), FailureBlocked},
		{wrap(&pgconn.PgError{Code: "28P01"}), FailureAuth},
		{wrap(&pgconn.PgError{Code: "28000"}), FailureAuth},
		{wrap(&pgconn.PgError{Code: "42501"}), FailureAuth},
		{wrap(&pgconn.PgError{Code: "53300"}), FailureSaturated},
		{wrap(&pgconn.PgError{Code: "53200"}), FailureSaturated},
		{wrap(&pgconn.PgError{Code: "57P03"}), FailureUnknown},
		{wrap(&pgconn.PgError{Code: "3D000"}), FailureDatabaseNotFound},
		{wrap(&net.DNSError{Err: "no such host", IsNotFound: true}), FailureConnect},
		{wrap(&net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}), FailureConnect},
		{wrap(syscall.ECONNRESET), FailureConnect},
		{wrap(os.ErrDeadlineExceeded), FailureTimeout},
		{wrap(context.DeadlineExceeded), FailureTimeout},
		{wrap(x509.UnknownAuthorityError{}), FailureTLS},
		{wrap(x509.HostnameError{}), FailureTLS},
		{wrap(&tls.CertificateVerificationError{}), FailureTLS},
		{wrap(errors.New("server refused TLS connection")), FailureTLS},
		{wrap(&classError{failure: FailureSaturated}), FailureSaturated},
		{wrap(errors.New("something new")), FailureUnknown},
	}
	for _, tt := range tests {
		if got := classifyDatabaseError(tt.err); got != tt.want {
			t.Errorf("%T: %s, want %s", errors.Unwrap(tt.err), got, tt.want)
		}
	}
}

func mustParse(t *testing.T, raw string) (Target, Credentials) {
	t.Helper()
	target, c, err := ParseConnString(raw)
	if err != nil {
		t.Fatal(err)
	}
	return target, c
}

func TestUnencryptedIsRefusedBeforeDialing(t *testing.T) {
	t.Parallel()
	var lookups atomic.Int32
	p, err := NewDatabaseProber(DatabaseProberOptions{Lookup: func(context.Context, string) ([]netip.Addr, error) {
		lookups.Add(1)
		return nil, &net.DNSError{Err: "no such host", IsNotFound: true}
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		"postgres://monitor:fake@db.example.com/app?sslmode=disable",
		"postgres://monitor:fake@db.example.com/app?sslmode=allow",
		"postgres://monitor:fake@db.example.com/app?sslmode=prefer",
		"redis://:fake@cache.example.com",
	} {
		target, c := mustParse(t, raw)
		if r := p.Check(context.Background(), target, c, DatabaseCheckOptions{}); r.Up || r.Failure != FailureTLS {
			t.Errorf("%s: %+v", target, r)
		}
	}
	if n := lookups.Load(); n != 0 {
		t.Errorf("%d lookups for refused checks", n)
	}
	// Allowed, the check goes ahead (and here fails at the lookup).
	target, c := mustParse(t, "redis://:fake@cache.example.com")
	if r := p.Check(context.Background(), target, c, DatabaseCheckOptions{AllowUnencrypted: true}); r.Failure != FailureConnect || lookups.Load() != 1 {
		t.Errorf("allowed unencrypted: %+v after %d lookups", r, lookups.Load())
	}
	// Credentials of one type never check a target of another.
	pg, _ := mustParse(t, "postgres://monitor:fake@db.example.com/app")
	if r := p.Check(context.Background(), pg, c, DatabaseCheckOptions{AllowUnencrypted: true}); r.Failure != FailureUnknown {
		t.Errorf("mismatched types: %+v", r)
	}
}

func TestDatabaseProberLimitsConcurrency(t *testing.T) {
	t.Parallel()
	p, err := NewDatabaseProber(DatabaseProberOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	inFlight, peak := 0, 0
	perEndpoint, endpointPeak := map[string]int{}, 0
	p.probe = func(_ context.Context, target Target, _ credentials) error {
		mu.Lock()
		inFlight++
		perEndpoint[target.Address()]++
		peak, endpointPeak = max(peak, inFlight), max(endpointPeak, perEndpoint[target.Address()])
		mu.Unlock()
		time.Sleep(15 * time.Millisecond)
		mu.Lock()
		inFlight--
		perEndpoint[target.Address()]--
		mu.Unlock()
		return nil
	}
	var wg sync.WaitGroup
	for i := range 60 {
		target, c := mustParse(t, fmt.Sprintf("postgres://monitor:fake@db%d.example.com/app", i%20))
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r := p.Check(context.Background(), target, c, DatabaseCheckOptions{}); !r.Up {
				t.Errorf("%+v", r)
			}
		}()
	}
	wg.Wait()
	if peak > DatabaseMaxConcurrent || peak < 2 {
		t.Errorf("peak concurrency %d, want 2..%d", peak, DatabaseMaxConcurrent)
	}
	if endpointPeak != 1 {
		t.Errorf("one endpoint was checked %d times at once", endpointPeak)
	}
	if len(p.endpoints) != 0 {
		t.Errorf("%d endpoint locks left behind", len(p.endpoints))
	}

	// Waiting is not checking: a caller that gives up while another check of
	// the same endpoint runs gets an unknown result, and nothing is probed.
	block, started := make(chan struct{}), make(chan struct{})
	var probes atomic.Int32
	p.probe = func(context.Context, Target, credentials) error {
		if probes.Add(1) == 1 {
			close(started)
		}
		<-block
		return nil
	}
	target, c := mustParse(t, "postgres://monitor:fake@db.example.com/app")
	go p.Check(context.Background(), target, c, DatabaseCheckOptions{})
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if r := p.Check(ctx, target, c, DatabaseCheckOptions{}); r.Up || r.Failure != FailureUnknown || probes.Load() != 1 {
		t.Errorf("a waiting check that gave up = %+v with %d probes", r, probes.Load())
	}
	close(block)
}

func TestDatabaseTimeoutCoversTheWholeCheck(t *testing.T) {
	t.Parallel()
	l, port := listen(t)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }() // accept, then never answer
		}
	}()
	p, err := NewDatabaseProber(DatabaseProberOptions{Timeout: 300 * time.Millisecond, Lookup: func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	p.dialer.permit = loopbackPolicy(t, port)
	p.readLimit = time.Minute
	for _, raw := range []string{
		fmt.Sprintf("postgres://monitor:fake@db.example.com:%d/app?sslmode=verify-full", port),
		fmt.Sprintf("postgres://monitor:fake@db.example.com:%d/app?sslmode=disable", port),
		fmt.Sprintf("rediss://:fake@cache.example.com:%d", port),
		fmt.Sprintf("redis://:fake@cache.example.com:%d", port),
	} {
		target, c := mustParse(t, raw)
		start := time.Now()
		r := p.Check(context.Background(), target, c, DatabaseCheckOptions{AllowUnencrypted: true})
		if took := time.Since(start); r.Failure != FailureTimeout || took > 2*time.Second {
			t.Errorf("%s (%s): %+v after %v", target, c.TLS(), r, took)
		}
	}
}

func TestPostgresTLSModes(t *testing.T) {
	t.Parallel()
	roots := x509.NewCertPool()
	if postgresTLS("db.example.com", TLSDisable, roots) != nil || postgresTLS("db.example.com", TLSAllow, roots) != nil {
		t.Error("disable and allow must not use TLS")
	}
	for _, mode := range []TLSMode{TLSRequire, TLSPrefer} {
		if c := postgresTLS("db.example.com", mode, roots); c == nil || !c.InsecureSkipVerify || c.VerifyConnection != nil {
			t.Errorf("%s: %+v", mode, c)
		}
	}
	if c := postgresTLS("db.example.com", TLSVerifyCA, roots); c == nil || !c.InsecureSkipVerify || c.VerifyConnection == nil {
		t.Error("verify-ca must verify the chain itself")
	}
	if c := postgresTLS("db.example.com", TLSVerifyFull, roots); c == nil || c.InsecureSkipVerify || c.ServerName != "db.example.com" || c.RootCAs != roots {
		t.Error("verify-full must verify the chain and the host name")
	}
}
