package monitor

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// Database check timing and limits. Step 3 makes the timing per-monitor
// settings; these are the defaults.
const (
	// DatabaseInterval is how often a healthy database is checked.
	DatabaseInterval = 30 * time.Second
	// DatabaseTimeout bounds a whole check: DNS, connect, TLS, login and
	// query together.
	DatabaseTimeout = 10 * time.Second
	// DatabaseRetryAfter is how soon a first failure is checked again.
	DatabaseRetryAfter = 10 * time.Second
	// DatabaseFailuresToDown consecutive failures make a database down.
	DatabaseFailuresToDown = 2
	// DatabaseMaxConcurrent checks run at once, across all databases.
	DatabaseMaxConcurrent = 10

	// databaseStreakGap: with the default timing, a failure further than
	// this after the previous one starts a new streak instead of confirming
	// it.
	databaseStreakGap = DatabaseRetryAfter + DatabaseTimeout + DatabaseRetryAfter
)

// Failure categories only database checks produce. Dns is never produced:
// a name that does not resolve is [FailureConnect], "cannot reach host".
const (
	// FailureAuth: the server answered, but refused the login.
	FailureAuth Failure = "auth"
	// FailureSaturated: the server refused for lack of connections or other
	// resources.
	FailureSaturated Failure = "too_many_connections"
	// FailureDatabaseNotFound: the server answered, but the database named
	// in the connection string does not exist (Postgres 3D000).
	FailureDatabaseNotFound Failure = "database_not_found"
	// FailureUnknown: any other failure, the server's own text dropped.
	FailureUnknown Failure = "unknown"
)

// AlertLevel is how serious a database failure is.
type AlertLevel string

// The alert levels.
const (
	LevelWarning  AlertLevel = "warning"
	LevelCritical AlertLevel = "critical"
)

// DatabaseFailureLevel is how serious f is: a refused login or a missing
// database is a warning, since the server itself answered; everything else
// is critical.
func DatabaseFailureLevel(f Failure) AlertLevel {
	if f == FailureAuth || f == FailureDatabaseNotFound {
		return LevelWarning
	}
	return LevelCritical
}

// DatabaseFailureMessage is f in plain words, for people who are not
// database administrators. It never contains anything the server said.
func DatabaseFailureMessage(f Failure) string {
	switch f {
	case FailureConnect, FailureDNS:
		return "Cannot reach the host: the name does not resolve, or nothing accepts connections on that port."
	case FailureTimeout:
		return "The check timed out: the database did not answer in time; if the server uses TLS, check the port."
	case FailureTLS:
		return "The encrypted connection failed: TLS could not be set up, the certificate is not trusted, or the connection would not be encrypted."
	case FailureAuth:
		return "Login failed: database is reachable, check the username and password"
	case FailureDatabaseNotFound:
		return "Database not found: the server is reachable, check the database name."
	case FailureCredentials:
		return "The stored credentials cannot be read with the server's encryption key; enter the connection string again."
	case FailureSaturated:
		return "The database is refusing connections: it has too many connections or has run out of resources."
	case FailureBlocked:
		return "This address is not allowed: Atlas does not connect to private or internal addresses unless they are on the server's allow list."
	case FailureNone:
		return ""
	}
	return "The check failed for an unexpected reason."
}

// DecideDatabase is [DecideDatabaseFor] with the default timing.
func DecideDatabase(c Counters, r Result, probeOffline bool, now time.Time) (Counters, Status, *Event, time.Duration) {
	return DecideDatabaseFor(DatabaseDefaults(), c, r, probeOffline, now)
}

// DecideDatabaseFor advances a database monitor's counters by one check
// result r at now, and says when to check next, using m's interval, retry
// interval and timeout. A first failure makes it pending and is checked
// again after the retry interval; a second consecutive failure makes it
// down. A failure that comes more than two retry intervals plus the timeout
// after the pending one starts a new streak: two failures far apart do not
// confirm each other. One success brings it back up. While probeOffline, a
// network failure changes nothing (see [Apply]).
func DecideDatabaseFor(m Monitor, c Counters, r Result, probeOffline bool, now time.Time) (Counters, Status, *Event, time.Duration) {
	gap := time.Duration(2*m.RetryIntervalSeconds+m.TimeoutSeconds) * time.Second
	m = Monitor{
		Retries: DatabaseFailuresToDown - 1, RecoverySuccesses: 1,
		IntervalSeconds: m.IntervalSeconds, RetryIntervalSeconds: m.RetryIntervalSeconds,
	}
	if !r.Up && c.Status == StatusPending && (c.LastCheckAt == nil || now.Sub(*c.LastCheckAt) > gap) {
		c.ConsecutiveFailures = 0
	}
	next, beat, event := Apply(m, c, r, probeOffline, now)
	if beat != StatusUnknown {
		next.LastCheckAt = &now
	}
	return next, beat, event, NextInterval(m, next)
}

// DatabaseProberOptions configures a [DatabaseProber].
type DatabaseProberOptions struct {
	// Policy decides which addresses may be dialed; nil refuses every
	// non-public address.
	Policy *AddressPolicy
	// RootCAs overrides the system roots; nil uses them.
	RootCAs *x509.CertPool
	// Lookup overrides the system resolver; nil uses it.
	Lookup func(ctx context.Context, host string) ([]netip.Addr, error)
	// MaxConcurrent defaults to [DatabaseMaxConcurrent].
	MaxConcurrent int
	// Timeout defaults to [DatabaseTimeout].
	Timeout time.Duration
}

// DatabaseCheckOptions are a monitor's own settings for a check.
type DatabaseCheckOptions struct {
	// AllowUnencrypted permits sslmode disable, allow and prefer, and
	// redis://. Without it those are refused before anything is dialed.
	AllowUnencrypted bool
	// Timeout bounds this check; zero uses the prober's.
	Timeout time.Duration
}

// DatabaseProber checks Postgres and Redis endpoints: one short-lived
// connection per check, at most MaxConcurrent checks at once, and never two
// at once against the same endpoint.
type DatabaseProber struct {
	timeout   time.Duration
	rootCAs   *x509.CertPool
	dialer    addressDialer
	readLimit time.Duration
	sem       chan struct{}

	mu        sync.Mutex
	endpoints map[string]*endpointLock

	// probe runs the protocol; replaced in tests.
	probe func(ctx context.Context, t Target, c credentials) error
}

type endpointLock struct {
	ch   chan struct{}
	refs int
}

// NewDatabaseProber builds a prober.
func NewDatabaseProber(o DatabaseProberOptions) (*DatabaseProber, error) {
	if o.Policy == nil {
		var err error
		if o.Policy, err = NewAddressPolicy(nil); err != nil {
			return nil, err
		}
	}
	if o.Lookup == nil {
		o.Lookup = systemLookup
	}
	if o.MaxConcurrent <= 0 {
		o.MaxConcurrent = DatabaseMaxConcurrent
	}
	if o.Timeout <= 0 {
		o.Timeout = DatabaseTimeout
	}
	p := &DatabaseProber{
		timeout: o.Timeout, rootCAs: o.RootCAs, readLimit: redisMaxReadTime,
		dialer:    addressDialer{permit: o.Policy.Permit, lookup: o.Lookup},
		sem:       make(chan struct{}, o.MaxConcurrent),
		endpoints: map[string]*endpointLock{},
	}
	p.probe = p.run
	return p, nil
}

// Check checks t with c once. It never returns an error: a failure is a
// [Result] with its [Failure] category, and nothing in it comes from the
// server or the driver. Waiting for a free slot, or for another check of
// the same endpoint, is not part of the timeout; if ctx ends while
// waiting, the result is [FailureUnknown] and the caller should discard it.
func (p *DatabaseProber) Check(ctx context.Context, t Target, c Credentials, o DatabaseCheckOptions) Result {
	cred := c.get()
	if cred.typ != t.Type || (t.Type != TypePostgres && t.Type != TypeRedis) {
		return Result{Failure: FailureUnknown}
	}
	if !cred.tls.Encrypted() && !o.AllowUnencrypted {
		return Result{Failure: FailureTLS}
	}
	release, ok := p.acquire(ctx, string(t.Type)+"://"+strings.ToLower(t.Address()))
	if !ok {
		return Result{Failure: FailureUnknown}
	}
	defer release()

	timeout := p.timeout
	if o.Timeout > 0 {
		timeout = o.Timeout
	}
	start := time.Now()
	deadline := start.Add(timeout)
	checkCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	err := p.probe(checkCtx, t, cred)
	if err == nil {
		return Result{Up: true, ResponseMS: int(time.Since(start).Milliseconds())}
	}
	failure := classifyDatabaseError(err)
	// Running out of time mid-handshake can surface as a TLS or connection
	// error; it was the deadline. A definite answer from the server stays.
	// The socket deadline can fire a moment before the context's own timer,
	// so the clock decides, not checkCtx.Err().
	if !time.Now().Before(deadline) && ctx.Err() == nil &&
		failure != FailureAuth && failure != FailureSaturated && failure != FailureBlocked && failure != FailureDatabaseNotFound {
		failure = FailureTimeout
	}
	return Result{Failure: failure}
}

func (p *DatabaseProber) run(ctx context.Context, t Target, c credentials) error {
	if t.Type == TypeRedis {
		return p.checkRedis(ctx, t, c)
	}
	return p.checkPostgres(ctx, t, c)
}

// acquire takes the endpoint's lock, then a global slot, waiting for both
// until ctx ends.
func (p *DatabaseProber) acquire(ctx context.Context, key string) (func(), bool) {
	p.mu.Lock()
	l := p.endpoints[key]
	if l == nil {
		l = &endpointLock{ch: make(chan struct{}, 1)}
		p.endpoints[key] = l
	}
	l.refs++
	p.mu.Unlock()
	drop := func() {
		p.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(p.endpoints, key)
		}
		p.mu.Unlock()
	}

	select {
	case l.ch <- struct{}{}:
	case <-ctx.Done():
		drop()
		return nil, false
	}
	select {
	case p.sem <- struct{}{}:
	case <-ctx.Done():
		<-l.ch
		drop()
		return nil, false
	}
	return func() {
		<-p.sem
		<-l.ch
		drop()
	}, true
}

// classError carries a category decided from a server reply whose text is
// not kept.
type classError struct{ failure Failure }

func (e *classError) Error() string { return "database check failed: " + string(e.failure) }

// classifyDatabaseError maps a check error to a [Failure]. The error itself
// is dropped: driver and server text can quote the target and options.
func classifyDatabaseError(err error) Failure {
	var ce *classError
	var pgErr *pgconn.PgError
	var dnsErr *net.DNSError
	var certErr *tls.CertificateVerificationError
	var unknownAuthority x509.UnknownAuthorityError
	var hostnameErr x509.HostnameError
	var invalidCert x509.CertificateInvalidError
	var recordErr tls.RecordHeaderError
	var alertErr tls.AlertError
	var netErr net.Error
	var opErr *net.OpError
	switch {
	case errors.Is(err, ErrAddressBlocked):
		return FailureBlocked
	case errors.As(err, &ce):
		return ce.failure
	case errors.As(err, &pgErr):
		return postgresFailure(pgErr.Code)
	case errors.As(err, &certErr), errors.As(err, &unknownAuthority), errors.As(err, &hostnameErr),
		errors.As(err, &invalidCert), errors.As(err, &recordErr), errors.As(err, &alertErr),
		strings.Contains(err.Error(), "server refused TLS connection"),
		strings.Contains(err.Error(), "tls: "):
		return FailureTLS
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded),
		errors.As(err, &netErr) && netErr.Timeout():
		return FailureTimeout
	case errors.As(err, &dnsErr), errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, syscall.ECONNRESET),
		errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH),
		errors.As(err, &opErr) && opErr.Op == "dial":
		return FailureConnect
	}
	return FailureUnknown
}

// postgresFailure maps a Postgres SQLSTATE to a [Failure].
func postgresFailure(code string) Failure {
	switch {
	case code == "28P01", code == "28000", code == "42501":
		// Wrong password, no pg_hba entry for this login, or no CONNECT
		// privilege: reachable, but this login may not use it.
		return FailureAuth
	case code == "3D000":
		return FailureDatabaseNotFound
	case strings.HasPrefix(code, "53"):
		// Insufficient resources: too many connections, out of memory or
		// disk, configuration limit exceeded.
		return FailureSaturated
	}
	return FailureUnknown
}
