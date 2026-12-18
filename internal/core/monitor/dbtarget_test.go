package monitor

import (
	"bytes"
	"encoding/gob"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

// Every value here is made up; no test contacts these hosts.
const fakePassword = "Fake-Pa55@word/with#odd?chars:x"

func TestParseConnString(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in                 string
		typ                Type
		host               string
		port               uint16
		user, pass, dbName string
		tls                TLSMode
		appName            string
	}{
		{"postgres://monitor:" + fakePassword + "@db.example.com:6432/orders?sslmode=verify-full",
			TypePostgres, "db.example.com", 6432, "monitor", fakePassword, "orders", TLSVerifyFull, ""},
		{"postgresql://monitor:fake@db.example.com/orders", TypePostgres, "db.example.com", 5432, "monitor", "fake", "orders", TLSRequire, ""},
		{"POSTGRES://monitor:fake@DB.Example.COM./", TypePostgres, "db.example.com", 5432, "monitor", "fake", "", TLSRequire, ""},
		{"postgres://monitor:pa%40ss%2Fw@[2001:db8::1]:5433/app?application_name=atlas-check&sslmode=verify-ca",
			TypePostgres, "2001:db8::1", 5433, "monitor", "pa@ss/w", "app", TLSVerifyCA, "atlas-check"},
		{"postgres://monitor:50%off@10.0.5.12/app", TypePostgres, "10.0.5.12", 5432, "monitor", "50%off", "app", TLSRequire, ""},
		{"postgres://mon%3Aitor:a:b:c@db.example.com/my%20db?sslmode=disable", TypePostgres, "db.example.com", 5432, "mon:itor", "a:b:c", "my db", TLSDisable, ""},
		{"postgres://monitor:@@@db.example.com", TypePostgres, "db.example.com", 5432, "monitor", "@@", "", TLSRequire, ""},
		{"postgres://monitor:a b c@db.example.com", TypePostgres, "db.example.com", 5432, "monitor", "a b c", "", TLSRequire, ""},
		{"redis://:fake-secret@cache.example.com", TypeRedis, "cache.example.com", 6379, "", "fake-secret", "", TLSDisable, ""},
		{"rediss://monitor:" + fakePassword + "@cache.example.com:6380/2", TypeRedis, "cache.example.com", 6380, "monitor", fakePassword, "2", TLSVerifyFull, ""},
		{"redis://cache.example.com", TypeRedis, "cache.example.com", 6379, "", "", "", TLSDisable, ""},
		{"  rediss://cache_1.example.com/0  ", TypeRedis, "cache_1.example.com", 6379, "", "", "0", TLSVerifyFull, ""},
	}
	for _, tt := range tests {
		target, cred, err := ParseConnString(tt.in)
		if err != nil {
			t.Errorf("case %s://...: %v", tt.typ, err)
			continue
		}
		c := cred.get()
		if target.Type != tt.typ || target.Host != tt.host || target.Port != tt.port || c.typ != tt.typ ||
			c.user != tt.user || c.password != tt.pass || c.database != tt.dbName || c.tls != tt.tls ||
			c.applicationName != tt.appName {
			t.Errorf("case %s://%s: got %s with user/db %q/%q tls %s app %q (password match %v)", tt.typ, tt.host,
				target, c.user, c.database, c.tls, c.applicationName, c.password == tt.pass)
		}
		if strings.Contains(target.String(), "fake") || strings.Contains(target.String(), "@") {
			t.Errorf("the target text carries credentials: %s", target)
		}
	}
}

func TestParseConnStringErrorsNeverEchoTheInput(t *testing.T) {
	t.Parallel()
	secret := "Fake-Leak-Canary-7Q"
	bad := []string{
		"",
		"mysql://monitor:" + secret + "@db.example.com",
		"postgres://monitor:" + secret + "@",
		"postgres://monitor:" + secret + "@db.example.com:0",
		"postgres://monitor:" + secret + "@db.example.com:70000",
		"postgres://monitor:" + secret + "@db.example.com:54x2",
		"postgres://monitor:" + secret + "@db.example.com:",
		"postgres://monitor:" + secret + "@127.1",
		"postgres://monitor:" + secret + "@0x7f000001",
		"postgres://monitor:" + secret + "@2001:db8::1/app",
		"postgres://monitor:" + secret + "@[fe80::1%25eth0]/app",
		"postgres://monitor:" + secret + "@[10.0.0.1]/app",
		"postgres://monitor:" + secret + "@db..example.com",
		"postgres://monitor:" + secret + "@db.example.com/app#" + secret,
		"postgres://monitor:" + secret + "@db.example.com/app?sslmode=" + secret,
		"postgres://monitor:" + secret + "@db.example.com/app?sslrootcert=/etc/passwd",
		"postgres://monitor:" + secret + "@db.example.com/app?options=-c%20x",
		"postgres://monitor:" + secret + "@db.example.com/app?sslmode=require&sslmode=disable",
		"postgres://monitor:" + secret + "@db.example.com/app?application_name=" + secret + "%21",
		"postgres://monitor:" + secret + "@db.example.com/a%zz",
		"postgres://:" + secret + "@db.example.com/app",
		"postgres://" + secret + "\n@db.example.com/app",
		"redis://:" + secret + "@cache.example.com/" + secret,
		"redis://:" + secret + "@cache.example.com/?ssl_cert_reqs=none",
		"postgres://monitor:" + strings.Repeat(secret, 300) + "@db.example.com",
		"postgres://monitor:" + strings.Repeat("x", 1100) + "@db.example.com",
	}
	for i, in := range bad {
		_, cred, err := ParseConnString(in)
		if err == nil {
			t.Errorf("case %d: accepted", i)
			continue
		}
		if cred.load != nil {
			t.Errorf("case %d: credentials returned with an error", i)
		}
		msg := err.Error() + fmt.Sprintf("%+v %#v", err, err)
		if !strings.Contains(msg, "the connection string is not valid") {
			t.Errorf("case %d: unexpected error text %q", i, err.Error())
		}
		for _, piece := range []string{secret[:4], secret[len(secret)-4:], "example", "passwd", "eth0", "7Q"} {
			if strings.Contains(msg, piece) {
				t.Errorf("case %d: the error repeats part of the input (%q): %s", i, piece, err.Error())
			}
		}
	}
}

type holder struct {
	inner Credentials
	Outer Credentials
	Ptr   *Credentials
}

func TestCredentialsNeverPrintOrSerialise(t *testing.T) {
	t.Parallel()
	_, c, err := ParseConnString("postgres://fake-user-x:" + fakePassword + "@db.example.com/fake-db-y")
	if err != nil {
		t.Fatal(err)
	}
	h := holder{inner: c, Outer: c, Ptr: &c}
	var out strings.Builder
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
		out.WriteString(fmt.Sprintf(verb, c) + fmt.Sprintf(verb, h) + fmt.Sprintf(verb, &h) + "\n")
	}
	var logs bytes.Buffer
	for _, handler := range []slog.Handler{slog.NewJSONHandler(&logs, nil), slog.NewTextHandler(&logs, nil)} {
		slog.New(handler).Info("check", "credentials", c, "holder", h, "any", any(c))
	}
	out.WriteString(logs.String())
	if b, err := json.Marshal(c); err == nil {
		out.Write(b)
		t.Error("json.Marshal of credentials succeeded")
	}
	if b, err := json.Marshal(h); err == nil {
		out.Write(b)
		t.Error("json.Marshal of a struct holding credentials succeeded")
	}
	if err := gob.NewEncoder(&bytes.Buffer{}).Encode(c); err == nil {
		t.Error("gob encoding of credentials succeeded")
	}
	for _, piece := range []string{"Pa55", "odd?chars", "fake-user-x", "fake-db-y"} {
		if strings.Contains(out.String(), piece) {
			t.Fatalf("credentials leaked %q in:\n%s", piece, out.String())
		}
	}
	if !strings.Contains(out.String(), "[REDACTED]") {
		t.Error("no redaction marker shown")
	}
	if c.TLS() != TLSRequire {
		t.Errorf("TLS() = %s", c.TLS())
	}
}
