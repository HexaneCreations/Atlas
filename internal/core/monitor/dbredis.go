package monitor

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

// Limits on what a Redis check reads. A reply larger than these, or any
// reply that is not a short status, error, number or string, ends the
// check: nothing a server sends can make it read or wait for long.
const (
	redisMaxReadTime      = 5 * time.Second
	redisMaxResponseBytes = 4096
	redisMaxLine          = 512
)

// errRedisProtocol: a reply that is not what AUTH or PING answer.
var errRedisProtocol = &classError{failure: FailureUnknown}

// checkRedis connects, authenticates when the connection string has a user
// or password, and sends PING, over one connection. It speaks just enough
// RESP for that: a redirect (MOVED, ASK) or any other surprise is a failure,
// never followed.
func (p *DatabaseProber) checkRedis(ctx context.Context, t Target, c credentials) error {
	raw, err := p.dialer.dial(ctx, t.Host, t.Port)
	if err != nil {
		return err
	}
	defer func() { _ = raw.Close() }()
	readBy := time.Now().Add(p.readLimit)
	if d, ok := ctx.Deadline(); ok && d.Before(readBy) {
		readBy = d
	}
	if err := raw.SetDeadline(readBy); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = raw.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	conn := raw
	if c.tls == TLSVerifyFull {
		tc := tls.Client(raw, &tls.Config{ServerName: t.Host, MinVersion: tls.VersionTLS12, RootCAs: p.rootCAs})
		if err := tc.HandshakeContext(ctx); err != nil {
			var netErr net.Error
			if ctx.Err() != nil || (errors.As(err, &netErr) && netErr.Timeout()) {
				return err
			}
			// Also a server that drops the handshake: it does not speak TLS.
			return &classError{failure: FailureTLS}
		}
		conn = tc
	}
	r := bufio.NewReaderSize(io.LimitReader(conn, redisMaxResponseBytes), redisMaxLine)

	if c.user != "" || c.password != "" {
		args := []string{"AUTH", c.password}
		if c.user != "" {
			args = []string{"AUTH", c.user, c.password}
		}
		if err := redisCall(conn, r, args, "OK"); err != nil {
			return err
		}
	}
	return redisCall(conn, r, []string{"PING"}, "PONG")
}

// redisCall sends one command and expects the simple-string reply want.
func redisCall(w io.Writer, r *bufio.Reader, args []string, want string) error {
	var buf bytes.Buffer
	buf.WriteString("*" + strconv.Itoa(len(args)) + "\r\n")
	for _, a := range args {
		buf.WriteString("$" + strconv.Itoa(len(a)) + "\r\n" + a + "\r\n")
	}
	if _, err := w.Write(buf.Bytes()); err != nil {
		return err
	}
	reply, err := redisReadReply(r)
	if err != nil {
		return err
	}
	if reply != want {
		return errRedisProtocol
	}
	return nil
}

// redisReadReply reads one reply: a simple string or a short bulk string,
// returned; an error reply, classified with its text dropped; anything
// else, refused.
func redisReadReply(r *bufio.Reader) (string, error) {
	line, err := redisReadLine(r)
	if err != nil {
		return "", err
	}
	if line == "" {
		return "", errRedisProtocol
	}
	switch line[0] {
	case '+':
		return line[1:], nil
	case '-':
		return "", &classError{failure: redisErrorFailure(line[1:])}
	case '$':
		n, err := strconv.Atoi(line[1:])
		if err != nil || n < 0 || n > redisMaxLine {
			return "", errRedisProtocol
		}
		body := make([]byte, n+2)
		if _, err := io.ReadFull(r, body); err != nil {
			return "", err
		}
		if !bytes.HasSuffix(body, []byte("\r\n")) {
			return "", errRedisProtocol
		}
		return string(body[:n]), nil
	}
	return "", errRedisProtocol
}

func redisReadLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) || (err == nil && !bytes.HasSuffix(line, []byte("\r\n"))) {
		return "", errRedisProtocol
	}
	if err != nil {
		if errors.Is(err, io.EOF) {
			return "", errRedisProtocol // closed, or the response budget is spent
		}
		return "", err
	}
	return string(line[:len(line)-2]), nil
}

// redisErrorFailure maps a Redis error reply to a [Failure].
func redisErrorFailure(msg string) Failure {
	code, _, _ := strings.Cut(msg, " ")
	upper := strings.ToUpper(msg)
	switch {
	case code == "WRONGPASS", code == "NOAUTH", code == "NOPERM":
		return FailureAuth
	case code == "ERR" && strings.Contains(upper, "MAX NUMBER OF CLIENTS"):
		return FailureSaturated
	case code == "ERR" && (strings.Contains(upper, "PASSWORD") || strings.Contains(upper, "AUTH")):
		// invalid password, invalid username-password pair, AUTH called
		// without any password configured.
		return FailureAuth
	case code == "OOM":
		return FailureSaturated
	}
	// MOVED, ASK, LOADING, BUSY, MASTERDOWN, DENIED (protected mode), ...
	return FailureUnknown
}
