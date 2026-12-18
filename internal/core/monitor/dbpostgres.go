package monitor

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// postgresBase is a fixed, harmless connection string pgconn parses, only
// because pgconn requires a Config to come from its parser. Every field is
// then replaced from the parsed [Target] and [Credentials]: no user input
// ever reaches pgconn's parser, and the password and sslmode it names keep
// the parser from reading a password file or client certificates.
const postgresBase = "host=atlas-check.invalid port=5432 user=atlas password=unused dbname=atlas sslmode=disable"

var postgresBaseKeys = []string{"host", "port", "user", "password", "dbname", "sslmode"}

// postgresRequireAuth is libpq's require_auth: every method but cleartext.
const postgresRequireAuth = "!password"

// postgresCloseTimeout bounds the polite Terminate at the end of a check.
const postgresCloseTimeout = time.Second

// checkPostgres connects, logs in and runs SELECT 1 over one connection.
func (p *DatabaseProber) checkPostgres(ctx context.Context, t Target, c credentials) error {
	cfg, err := pgconn.ParseConfigWithOptions(postgresBase, pgconn.ParseConfigOptions{ConnStringAllowedKeys: postgresBaseKeys})
	if err != nil {
		return errors.New("could not build the Postgres connection settings")
	}
	cfg.Host, cfg.Port, cfg.User, cfg.Password = t.Host, t.Port, c.user, c.password
	cfg.Database = c.database
	if cfg.Database == "" {
		cfg.Database = c.user // libpq's default
	}
	appName := c.applicationName
	if appName == "" {
		appName = "atlas-monitor"
	}
	cfg.RuntimeParams = map[string]string{"application_name": appName}
	cfg.ConnectTimeout = 0 // ctx bounds the whole check
	cfg.KerberosSrvName, cfg.KerberosSpn, cfg.OAuthTokenProvider = "", "", nil
	// Never the cleartext password method: under sslmode require the server
	// is not verified, and whoever answers could ask for the password itself.
	// SCRAM and md5 never send it.
	cfg.RequireAuth = postgresRequireAuth
	cfg.ValidateConnect, cfg.AfterConnect, cfg.AfterNetConnect = nil, nil, nil
	cfg.OnNotice, cfg.OnNotification = nil, nil
	// The target was resolved by nobody yet: the dialer resolves it, checks
	// the address and dials exactly that IP, every time pgconn dials.
	cfg.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
	cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) { return p.dialer.dial(ctx, t.Host, t.Port) }
	cfg.TLSConfig = postgresTLS(t.Host, c.tls, p.rootCAs)
	cfg.Fallbacks = nil
	if c.tls == TLSPrefer {
		// prefer falls back to an unencrypted second attempt; only reached
		// when the monitor allows unencrypted connections.
		cfg.Fallbacks = []*pgconn.FallbackConfig{{Host: t.Host, Port: t.Port}}
	}

	conn, err := pgconn.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), postgresCloseTimeout)
		defer cancel()
		_ = conn.Close(closeCtx)
	}()
	results, err := conn.Exec(ctx, "SELECT 1").ReadAll()
	if err != nil {
		return err
	}
	if len(results) != 1 || len(results[0].Rows) != 1 || len(results[0].Rows[0]) != 1 || string(results[0].Rows[0][0]) != "1" {
		return &classError{failure: FailureUnknown}
	}
	return nil
}

// postgresTLS is the TLS configuration for mode, as libpq reads it: require
// encrypts without checking the certificate, verify-ca checks it against
// the roots, verify-full also checks that it names host. nil means no TLS.
func postgresTLS(host string, mode TLSMode, roots *x509.CertPool) *tls.Config {
	switch mode {
	case TLSRequire, TLSPrefer:
		// libpq's require: encrypted, certificate not verified.
		return &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12, InsecureSkipVerify: true} //nolint:gosec // sslmode=require
	case TLSVerifyCA:
		return &tls.Config{
			ServerName: host, MinVersion: tls.VersionTLS12,
			InsecureSkipVerify: true, //nolint:gosec // the chain is verified below, without the host name
			VerifyConnection: func(cs tls.ConnectionState) error {
				if len(cs.PeerCertificates) == 0 {
					return errors.New("tls: no server certificate")
				}
				inter := x509.NewCertPool()
				for _, c := range cs.PeerCertificates[1:] {
					inter.AddCert(c)
				}
				_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: roots, Intermediates: inter})
				return err
			},
		}
	case TLSVerifyFull:
		return &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12, RootCAs: roots}
	}
	return nil
}
