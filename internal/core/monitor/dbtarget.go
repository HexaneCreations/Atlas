package monitor

import (
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/hexane/atlas/internal/platform/errs"
)

// Default ports of the database types.
const (
	PostgresDefaultPort = 5432
	RedisDefaultPort    = 6379
)

// Limits on a database connection string.
const (
	MaxConnStringLength  = 4096
	maxCredentialLength  = 1024
	maxPostgresDBName    = 63
	maxApplicationName   = 63
	redisMaxDatabaseNumb = 65535
)

// TLSMode is how a database connection is encrypted. For Postgres it is the
// sslmode option; a rediss:// string is [TLSVerifyFull] and a redis:// one
// [TLSDisable].
type TLSMode string

// The TLS modes, named as Postgres's sslmode values.
const (
	TLSDisable    TLSMode = "disable"
	TLSAllow      TLSMode = "allow"
	TLSPrefer     TLSMode = "prefer"
	TLSRequire    TLSMode = "require"
	TLSVerifyCA   TLSMode = "verify-ca"
	TLSVerifyFull TLSMode = "verify-full"
)

// Encrypted reports whether m always encrypts. disable, allow and prefer
// may connect without encryption and are only used when a monitor allows it.
func (m TLSMode) Encrypted() bool {
	return m == TLSRequire || m == TLSVerifyCA || m == TLSVerifyFull
}

// Target is the readable half of a database connection string: the only
// part that may be logged, stored in plain text, returned or shown.
type Target struct {
	Type Type
	// Host is a lower-case host name, or an IP address without brackets.
	Host string
	Port uint16
}

// Address is host:port, an IPv6 address in brackets.
func (t Target) Address() string { return net.JoinHostPort(t.Host, strconv.Itoa(int(t.Port))) }

// String is the target as type://host:port; it never holds a credential.
func (t Target) String() string { return string(t.Type) + "://" + t.Address() }

// Credentials is the secret half of a database connection string: user,
// password, database and options. It cannot be printed, logged or
// serialised: fmt and slog show [REDACTED], and JSON and text encoding fail.
// The values are only reachable through a function, which fmt prints as an
// address under every verb, so even a struct that holds Credentials in an
// unexported field (where fmt cannot call its methods) shows no value.
type Credentials struct {
	load func() credentials
}

type credentials struct {
	typ             Type
	user            string
	password        string
	database        string
	tls             TLSMode
	applicationName string
}

// errNotSerializable is returned by every encoder of [Credentials].
var errNotSerializable = errors.New("database credentials cannot be serialised")

func (c Credentials) get() credentials {
	if c.load == nil {
		return credentials{}
	}
	return c.load()
}

// TLS is the encryption the connection string asks for. It is not secret.
func (c Credentials) TLS() TLSMode { return c.get().tls }

// String implements [fmt.Stringer] without the values.
func (Credentials) String() string { return redacted }

// GoString implements [fmt.GoStringer] without the values.
func (Credentials) GoString() string { return redacted }

// Format implements [fmt.Formatter] without the values, for every verb.
func (Credentials) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(redacted)) }

// LogValue implements [slog.LogValuer] without the values.
func (Credentials) LogValue() slog.Value { return slog.StringValue(redacted) }

// MarshalJSON refuses: credentials are never encoded by accident.
func (Credentials) MarshalJSON() ([]byte, error) { return nil, errNotSerializable }

// MarshalText refuses: credentials are never encoded by accident.
func (Credentials) MarshalText() ([]byte, error) { return nil, errNotSerializable }

// GobEncode refuses: credentials are never encoded by accident.
func (Credentials) GobEncode() ([]byte, error) { return nil, errNotSerializable }

// invalidConnString is the only error the parser returns. Its text is fixed:
// nothing from the input, not even the part that was wrong.
func invalidConnString(reason string) error {
	return errs.New(errs.CodeInvalidArgument, "the connection string is not valid: %s", reason).
		WithOp("monitor.ParseConnString").WithDetail("field", "connection_string")
}

// ParseConnString splits a Postgres (postgres://, postgresql://) or Redis
// (redis://, rediss://) connection string into its readable [Target] and its
// secret [Credentials]. It does not resolve or contact anything.
//
// The authority ends at the last "@", so a password may hold "@", "/", "#",
// "?", ":" and any other printable character, raw or percent-encoded;
// consequently the host, database and options after it cannot contain "@".
// The user is everything before the first ":" of the part before that "@".
// A user or password is percent-decoded when every "%" in it starts a valid
// escape, and taken as written otherwise.
//
// Postgres accepts the database as the path and two options, sslmode
// (default require) and application_name. Redis accepts a database number as
// the path and no options. Errors never contain any part of raw.
func ParseConnString(raw string) (Target, Credentials, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > MaxConnStringLength {
		return Target{}, Credentials{}, invalidConnString(fmt.Sprintf("it must be 1 to %d characters", MaxConnStringLength))
	}
	if strings.ContainsFunc(raw, unicode.IsControl) {
		return Target{}, Credentials{}, invalidConnString("it must not contain control characters or line breaks")
	}
	schemeEnd := strings.Index(raw, "://")
	if schemeEnd < 0 {
		return Target{}, Credentials{}, invalidConnString("it must start with postgres://, postgresql://, redis:// or rediss://")
	}
	c := &credentials{}
	t := Target{}
	switch strings.ToLower(raw[:schemeEnd]) {
	case "postgres", "postgresql":
		t.Type, t.Port, c.tls = TypePostgres, PostgresDefaultPort, TLSRequire
	case "redis":
		t.Type, t.Port, c.tls = TypeRedis, RedisDefaultPort, TLSDisable
	case "rediss":
		t.Type, t.Port, c.tls = TypeRedis, RedisDefaultPort, TLSVerifyFull
	default:
		return Target{}, Credentials{}, invalidConnString("it must start with postgres://, postgresql://, redis:// or rediss://")
	}
	c.typ = t.Type

	rest := raw[schemeEnd+3:]
	hostPart, hasUserinfo := rest, false
	var userinfo string
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		userinfo, hostPart, hasUserinfo = rest[:at], rest[at+1:], true
	}
	hostPort, tail := hostPart, ""
	if i := strings.IndexAny(hostPart, "/?#"); i >= 0 {
		hostPort, tail = hostPart[:i], hostPart[i:]
	}
	if strings.Contains(tail, "#") {
		return Target{}, Credentials{}, invalidConnString("a # may only appear in the user name or password")
	}
	host, port, err := parseHostPort(hostPort)
	if err != nil {
		return Target{}, Credentials{}, err
	}
	t.Host = host
	if port != 0 {
		t.Port = port
	}
	path, query, _ := strings.Cut(tail, "?")
	if err := parseDatabase(t.Type, path, c); err != nil {
		return Target{}, Credentials{}, err
	}
	if err := parseOptions(t.Type, query, strings.Contains(tail, "?"), c); err != nil {
		return Target{}, Credentials{}, err
	}
	if hasUserinfo {
		user, password, _ := strings.Cut(userinfo, ":")
		c.user, c.password = decodeUserinfo(user), decodeUserinfo(password)
		if len(c.user) > maxCredentialLength || len(c.password) > maxCredentialLength {
			return Target{}, Credentials{}, invalidConnString(fmt.Sprintf("the user name and password must be at most %d characters each", maxCredentialLength))
		}
	}
	if t.Type == TypePostgres && c.user == "" {
		return Target{}, Credentials{}, invalidConnString("a Postgres connection string must name a user")
	}
	values := *c
	return t, Credentials{load: func() credentials { return values }}, nil
}

func parseHostPort(s string) (string, uint16, error) {
	if s == "" {
		return "", 0, invalidConnString("it must name a host")
	}
	host, portText := s, ""
	if strings.HasPrefix(s, "[") {
		end := strings.Index(s, "]")
		if end < 0 {
			return "", 0, invalidConnString("an IPv6 address must be closed with ]")
		}
		host = s[1:end]
		after := s[end+1:]
		if after != "" {
			if !strings.HasPrefix(after, ":") {
				return "", 0, invalidConnString("the host is not valid")
			}
			portText = after[1:]
		}
		addr, err := netip.ParseAddr(host)
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return "", 0, invalidConnString("the address in brackets must be an IPv6 address without a zone")
		}
		host = addr.String()
	} else {
		if strings.Count(s, ":") > 1 {
			return "", 0, invalidConnString("an IPv6 address must be written in brackets")
		}
		if i := strings.LastIndex(s, ":"); i >= 0 {
			host, portText = s[:i], s[i+1:]
		}
		var err error
		if host, err = validDBHost(host); err != nil {
			return "", 0, err
		}
	}
	if portText == "" {
		if strings.HasSuffix(s, ":") {
			return "", 0, invalidConnString("the port must be a number from 1 to 65535")
		}
		return host, 0, nil
	}
	n, err := strconv.ParseUint(portText, 10, 16)
	if err != nil || n == 0 || strings.Trim(portText, "0123456789") != "" {
		return "", 0, invalidConnString("the port must be a number from 1 to 65535")
	}
	return host, uint16(n), nil
}

// validDBHost accepts an IPv4 address or a DNS name, and refuses anything a
// resolver might read as a numeric address in another form (127.1,
// 0x7f000001).
func validDBHost(host string) (string, error) {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "" || len(host) > 253 {
		return "", invalidConnString("the host must be 1 to 253 characters")
	}
	if addr, err := netip.ParseAddr(host); err == nil && addr.Is4() {
		return addr.String(), nil
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") ||
			strings.Trim(label, "abcdefghijklmnopqrstuvwxyz0123456789-_") != "" {
			return "", invalidConnString("the host must be a DNS name or an IP address")
		}
	}
	last := host[strings.LastIndex(host, ".")+1:]
	if strings.HasPrefix(last, "0x") || strings.Trim(last, "0123456789") == "" {
		return "", invalidConnString("the host looks like a numeric address; write it as a dotted IPv4 address")
	}
	return host, nil
}

func parseDatabase(typ Type, path string, c *credentials) error {
	if path == "" || path == "/" {
		return nil
	}
	name, err := url.PathUnescape(path[1:])
	if err != nil || strings.ContainsFunc(name, unicode.IsControl) || strings.Contains(name, "/") {
		return invalidConnString("the database name is not valid")
	}
	if typ == TypeRedis {
		n, err := strconv.Atoi(name)
		if err != nil || n < 0 || n > redisMaxDatabaseNumb || strings.Trim(name, "0123456789") != "" {
			return invalidConnString("a Redis database must be a number")
		}
		c.database = strconv.Itoa(n)
		return nil
	}
	if len(name) > maxPostgresDBName {
		return invalidConnString(fmt.Sprintf("the database name must be at most %d characters", maxPostgresDBName))
	}
	c.database = name
	return nil
}

func parseOptions(typ Type, query string, present bool, c *credentials) error {
	if !present {
		return nil
	}
	if typ == TypeRedis {
		return invalidConnString("a Redis connection string takes no options; use rediss:// for TLS")
	}
	values, err := url.ParseQuery(query)
	if err != nil {
		return invalidConnString("the options are not valid")
	}
	for key, vals := range values {
		if len(vals) != 1 {
			return invalidConnString("each option may be given once")
		}
		v := vals[0]
		switch key {
		case "sslmode":
			mode := TLSMode(v)
			switch mode {
			case TLSDisable, TLSAllow, TLSPrefer, TLSRequire, TLSVerifyCA, TLSVerifyFull:
				c.tls = mode
			default:
				return invalidConnString("sslmode must be disable, allow, prefer, require, verify-ca or verify-full")
			}
		case "application_name":
			if v == "" || len(v) > maxApplicationName ||
				strings.Trim(v, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_.") != "" {
				return invalidConnString("application_name must be 1 to 63 letters, digits, dots, dashes or underscores")
			}
			c.applicationName = v
		default:
			return invalidConnString("only the sslmode and application_name options are supported")
		}
	}
	return nil
}

// decodeUserinfo percent-decodes s when every "%" in it starts a valid
// escape, and returns s unchanged otherwise: a raw password such as
// "50%off" is taken as written.
func decodeUserinfo(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			b.WriteByte(s[i])
			continue
		}
		if i+2 >= len(s) {
			return s
		}
		v, err := hex.DecodeString(s[i+1 : i+3])
		if err != nil {
			return s
		}
		b.Write(v)
		i += 2
	}
	return b.String()
}
