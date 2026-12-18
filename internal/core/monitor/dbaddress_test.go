package monitor

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestAddressPolicy(t *testing.T) {
	t.Parallel()
	p, err := NewAddressPolicy([]string{"10.0.5.12:5432", "[fd12::7]:6379", "100.64.3.4:5432", "172.18.0.9:5432"})
	if err != nil {
		t.Fatal(err)
	}
	// Atlas's own container network, as read from its interfaces.
	p.own = []netip.Prefix{netip.MustParsePrefix("172.18.0.0/16")}
	tests := []struct {
		addr  string
		allow bool
	}{
		{"8.8.8.8:5432", true},
		{"[2606:4700::1111]:6379", true},
		{"10.0.5.12:5432", true},     // listed
		{"10.0.5.12:5433", false},    // listed, but another port
		{"10.0.5.13:5432", false},    // RFC 1918
		{"172.17.0.2:5432", false},   // Docker's default bridge
		{"192.168.1.20:6379", false}, // RFC 1918
		{"[fd12::7]:6379", true},     // listed ULA
		{"[fd12::8]:6379", false},    // ULA
		{"100.64.3.4:5432", true},    // listed CGNAT
		{"100.64.3.5:5432", false},   // CGNAT
		{"172.18.0.9:5432", false},   // listed, but on Atlas's own network
		{"172.18.0.2:5432", false},   // Atlas's own network
		{"[::ffff:172.18.0.2]:5432", false},
		{"127.0.0.1:5432", false},
		{"[::1]:5432", false},
		{"[::ffff:127.0.0.1]:5432", false},
		{"[64:ff9b::7f00:1]:5432", false}, // NAT64 for 127.0.0.1
		{"[2002:a9fe:a9fe::]:80", false},  // 6to4 for 169.254.169.254
		{"0.0.0.0:5432", false},
		{"169.254.169.254:80", false},
		{"169.254.170.2:80", false},
		{"169.254.10.10:5432", false},
		{"100.100.100.200:80", false},
		{"168.63.129.16:80", false}, // public, but Azure's platform endpoint
		{"[fd00:ec2::254]:80", false},
		{"[fe80::1]:5432", false},
		{"224.0.0.1:5432", false},
		{"255.255.255.255:5432", false},
	}
	for _, tt := range tests {
		err := p.Permit(netip.MustParseAddrPort(tt.addr))
		if (err == nil) != tt.allow {
			t.Errorf("%s: allowed=%v, want %v", tt.addr, err == nil, tt.allow)
		}
		if err != nil && !errors.Is(err, ErrAddressBlocked) {
			t.Errorf("%s: %v", tt.addr, err)
		}
	}
}

func TestAllowListCannotOpenWhatIsNeverAllowed(t *testing.T) {
	t.Parallel()
	for _, entry := range []string{"127.0.0.1:5432", "[::1]:6379", "169.254.169.254:80", "[fd00:ec2::254]:80",
		"100.100.100.200:80", "0.0.0.0:5432", "[fe80::1]:5432", "[64:ff9b::7f00:1]:5432"} {
		if _, err := NewAddressPolicy([]string{entry}); err == nil {
			t.Errorf("%s accepted on the allow list", entry)
		}
	}
	for _, entry := range []string{"10.0.0.1", "db.internal:5432", "10.0.0.0/8", "10.0.0.1:0", "[fe80::1%eth0]:5432"} {
		if _, err := NewAddressPolicy([]string{entry}); err == nil {
			t.Errorf("%q accepted as an exact address:port", entry)
		}
	}
}

// loopbackPolicy lets tests dial their own listeners: it permits loopback
// only on the given ports and applies the real policy to everything else.
func loopbackPolicy(t *testing.T, ports ...uint16) func(netip.AddrPort) error {
	t.Helper()
	real, err := NewAddressPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	return func(ap netip.AddrPort) error {
		for _, port := range ports {
			if ap == netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), port) {
				return nil
			}
		}
		return real.Permit(ap)
	}
}

func listen(t *testing.T) (net.Listener, uint16) {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	_, portText, _ := net.SplitHostPort(l.Addr().String())
	port, _ := strconv.Atoi(portText)
	return l, uint16(port)
}

func TestDialerChecksTheResolvedAddressAndDialsIt(t *testing.T) {
	t.Parallel()
	l, port := listen(t)
	var accepted atomic.Int32
	acceptedCh := make(chan struct{}, 10)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			acceptedCh <- struct{}{}
			_ = c.Close()
		}
	}()
	var answers []netip.Addr
	d := addressDialer{permit: loopbackPolicy(t, port), lookup: func(context.Context, string) ([]netip.Addr, error) {
		return answers, nil
	}}
	ctx := context.Background()

	// A name that resolves only to refused addresses: nothing is connected to.
	answers = []netip.Addr{netip.MustParseAddr("10.1.2.3"), netip.MustParseAddr("169.254.169.254"), netip.MustParseAddr("::1")}
	if _, err := d.dial(ctx, "db.example.com", port); !errors.Is(err, ErrAddressBlocked) {
		t.Fatalf("refused addresses: %v", err)
	}
	// Rebinding: the same name later resolves elsewhere; each dial checks
	// what it is given now, and the refused address is skipped, never connected to.
	answers = []netip.Addr{netip.MustParseAddr("192.168.0.10"), netip.MustParseAddr("127.0.0.1")}
	conn, err := d.dial(ctx, "db.example.com", port)
	if err != nil {
		t.Fatalf("permitted address: %v", err)
	}
	_ = conn.Close()
	if got := conn.RemoteAddr().String(); got != netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), port).String() {
		t.Errorf("connected to %s", got)
	}
	// An IP literal is never looked up.
	answers = nil
	if _, err := d.dial(ctx, "10.9.9.9", port); !errors.Is(err, ErrAddressBlocked) {
		t.Errorf("a refused literal: %v", err)
	}
	if _, err := d.dial(ctx, "db.example.com", port); err == nil || errors.Is(err, ErrAddressBlocked) {
		t.Errorf("no addresses at all: %v, want a lookup failure", err)
	}
	select {
	case <-acceptedCh:
	case <-time.After(2 * time.Second):
	}
	time.Sleep(50 * time.Millisecond)
	if n := accepted.Load(); n != 1 {
		t.Errorf("accepted %d connections, want only the permitted one", n)
	}
}
