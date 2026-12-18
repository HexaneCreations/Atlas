package monitor

import (
	"context"
	"encoding/json"
	"net"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/hexane/atlas/internal/platform/errs"
)

// Limits on a database monitor's own settings.
const (
	// MinDatabaseRetrySeconds is the shortest retry interval a database
	// monitor may have; websites keep [MinIntervalSeconds].
	MinDatabaseRetrySeconds = 10
	// MaxDatabaseTimeoutSeconds bounds a database check's timeout.
	MaxDatabaseTimeoutSeconds = 60
)

// DatabaseDefaults is a new database monitor's configuration: checked every
// [DatabaseInterval], [DatabaseTimeout] per check, a first failure retried
// after [DatabaseRetryAfter], down after [DatabaseFailuresToDown] failures.
// The website-only fields keep their defaults and are never used.
func DatabaseDefaults() Monitor {
	m := Defaults()
	m.Type = TypePostgres
	m.IntervalSeconds = int(DatabaseInterval / time.Second)
	m.TimeoutSeconds = int(DatabaseTimeout / time.Second)
	m.RetryIntervalSeconds = int(DatabaseRetryAfter / time.Second)
	m.Retries = DatabaseFailuresToDown - 1
	m.RecoverySuccesses = 1
	m.CertNotify = false
	return m
}

// DatabaseURL is the readable form a database monitor's target is stored
// in, in the url column: type://host:port, never a credential.
func DatabaseURL(t Target) string { return t.String() }

// MonitorTarget reads a database monitor's target back from its stored
// URL; ok is false when it is not one this package wrote.
func MonitorTarget(m Monitor) (Target, bool) {
	scheme, rest, found := strings.Cut(m.URL, "://")
	if !found || Type(scheme) != m.Type || !m.Type.Database() {
		return Target{}, false
	}
	host, portText, err := net.SplitHostPort(rest)
	if err != nil || host == "" {
		return Target{}, false
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil || port == 0 {
		return Target{}, false
	}
	return Target{Type: m.Type, Host: host, Port: uint16(port)}, true
}

// ValidateDatabase checks a database monitor's configuration. The
// credentials are validated by [ParseConnString] when they are entered.
func ValidateDatabase(m Monitor) error {
	switch {
	case strings.TrimSpace(m.Name) == "" || len(m.Name) > MaxNameLength || strings.ContainsFunc(m.Name, unicode.IsControl):
		return invalid("name", "name must be 1 to %d characters", MaxNameLength)
	case !m.Type.Database():
		return invalid("type", "type must be postgres or redis")
	case m.IntervalSeconds < MinIntervalSeconds || m.IntervalSeconds > MaxIntervalSeconds:
		return invalid("interval_seconds", "the interval must be between %d and %d seconds", MinIntervalSeconds, MaxIntervalSeconds)
	case m.RetryIntervalSeconds < MinDatabaseRetrySeconds || m.RetryIntervalSeconds > MaxIntervalSeconds:
		return invalid("retry_interval_seconds", "the retry interval must be between %d and %d seconds", MinDatabaseRetrySeconds, MaxIntervalSeconds)
	case m.TimeoutSeconds < 1 || m.TimeoutSeconds > MaxDatabaseTimeoutSeconds:
		return invalid("timeout_seconds", "the timeout must be between 1 and %d seconds", MaxDatabaseTimeoutSeconds)
	case m.TimeoutSeconds >= m.IntervalSeconds:
		return invalid("timeout_seconds", "the timeout must be shorter than the interval")
	case len(m.Description) > MaxDescription:
		return invalid("description", "the description must be at most %d characters", MaxDescription)
	}
	if _, ok := MonitorTarget(m); !ok {
		return invalid("connection_string", "the database address is not valid")
	}
	return validateTags(m.Tags)
}

// Type is the database type the credentials were parsed for.
func (c Credentials) Type() Type { return c.get().typ }

// credentialsWire is the sealed plaintext of [Credentials]. It exists only
// between [EncodeCredentials] and the seal, and between the open and
// [DecodeCredentials].
type credentialsWire struct {
	Type            string `json:"type"`
	User            string `json:"user,omitempty"`
	Password        string `json:"password,omitempty"`
	Database        string `json:"database,omitempty"`
	TLS             string `json:"tls"`
	ApplicationName string `json:"application_name,omitempty"`
}

func credentialsUnreadable(op string) error {
	return errs.New(errs.CodeInternal, "the database credentials are not readable").WithOp(op)
}

// EncodeCredentials is the plaintext the repository seals. The error
// carries no credential.
func EncodeCredentials(c Credentials) ([]byte, error) {
	v := c.get()
	if !v.typ.Database() {
		return nil, credentialsUnreadable("monitor.EncodeCredentials")
	}
	b, err := json.Marshal(credentialsWire{ //nolint:gosec // the plaintext being sealed; never served or logged
		Type: string(v.typ), User: v.user, Password: v.password, Database: v.database,
		TLS: string(v.tls), ApplicationName: v.applicationName,
	})
	if err != nil {
		return nil, credentialsUnreadable("monitor.EncodeCredentials")
	}
	return b, nil
}

// DecodeCredentials reverses [EncodeCredentials]. The error carries no
// credential.
func DecodeCredentials(b []byte) (Credentials, error) {
	const op = "monitor.DecodeCredentials"
	var w credentialsWire
	if err := json.Unmarshal(b, &w); err != nil {
		return Credentials{}, credentialsUnreadable(op)
	}
	v := credentials{
		typ: Type(w.Type), user: w.User, password: w.Password, database: w.Database,
		tls: TLSMode(w.TLS), applicationName: w.ApplicationName,
	}
	switch v.tls {
	case TLSDisable, TLSAllow, TLSPrefer, TLSRequire, TLSVerifyCA, TLSVerifyFull:
	default:
		return Credentials{}, credentialsUnreadable(op)
	}
	if !v.typ.Database() || (v.typ == TypePostgres && v.user == "") {
		return Credentials{}, credentialsUnreadable(op)
	}
	return Credentials{load: func() credentials { return v }}, nil
}

// CheckMonitor checks a saved database monitor once, with its own timeout
// and unencrypted setting. It implements [DatabaseChecker].
func (p *DatabaseProber) CheckMonitor(ctx context.Context, m Monitor, c Credentials) Result {
	t, ok := MonitorTarget(m)
	if !ok {
		return Result{Failure: FailureUnknown}
	}
	return p.Check(ctx, t, c, DatabaseCheckOptions{
		AllowUnencrypted: m.AllowUnencrypted, Timeout: time.Duration(m.TimeoutSeconds) * time.Second,
	})
}

// DatabaseDraft is a database monitor to create, with its credentials.
type DatabaseDraft struct {
	Monitor     Monitor
	Credentials Credentials
}

// DatabaseUpdateFunc computes a database monitor's new configuration and
// credentials from the stored ones, inside the store's update transaction.
type DatabaseUpdateFunc = func(stored Monitor, c Credentials) (Monitor, Credentials, error)
