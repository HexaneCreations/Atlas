package monitor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"syscall"

	"github.com/hexane/atlas/internal/platform/safehttp"
)

// ErrAddressBlocked means a database target resolved to an address the
// policy refuses. Its text names no address.
var ErrAddressBlocked = errors.New("refusing to connect to a non-public address")

// metadataAddrs are cloud instance-metadata and platform endpoints. Some sit
// in link-local space, some in CGNAT or public space; none is ever dialed.
var metadataAddrs = []netip.Prefix{
	netip.MustParsePrefix("169.254.169.254/32"), // AWS, GCP, Azure, Oracle, DigitalOcean, OpenStack
	netip.MustParsePrefix("169.254.170.2/32"),   // AWS ECS task metadata
	netip.MustParsePrefix("100.100.100.200/32"), // Alibaba Cloud
	netip.MustParsePrefix("168.63.129.16/32"),   // Azure WireServer
	netip.MustParsePrefix("fd00:ec2::/32"),      // AWS IPv6 metadata (fd00:ec2::254)
}

var (
	thisNetwork = netip.MustParsePrefix("0.0.0.0/8")
	reserved    = netip.MustParsePrefix("240.0.0.0/4")
	nat64Prefix = netip.MustParsePrefix("64:ff9b::/96")
	sixToFour   = netip.MustParsePrefix("2002::/16")
)

// AddressPolicy decides which addresses a database check may connect to.
//
// Public addresses are allowed. Private ranges (RFC 1918, CGNAT, IPv6
// unique-local) are refused unless the exact address and port are on the
// allow list. Loopback, link-local, unspecified, multicast, reserved, the
// cloud metadata addresses and every network atlas-server itself is attached
// to (its own Docker networks, where its Postgres lives) are refused even
// when listed.
type AddressPolicy struct {
	allow map[netip.AddrPort]struct{}
	own   []netip.Prefix
}

// NewAddressPolicy builds a policy from an allow list of exact address:port
// entries ("10.0.5.12:5432", "[fd12::7]:6379"). A list entry that could
// never be allowed is a configuration error. The networks of the machine's
// own interfaces are read once, now.
func NewAddressPolicy(allow []string) (*AddressPolicy, error) {
	p := &AddressPolicy{allow: map[netip.AddrPort]struct{}{}, own: ownNetworks()}
	for _, entry := range allow {
		ap, err := netip.ParseAddrPort(entry)
		if err != nil || ap.Port() == 0 || ap.Addr().Zone() != "" {
			return nil, fmt.Errorf("database allow list entry %q must be an exact address:port", entry)
		}
		ap = netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
		if neverAllowed(ap.Addr()) {
			return nil, fmt.Errorf("database allow list entry %q is an address that can never be allowed", entry)
		}
		p.allow[ap] = struct{}{}
	}
	return p, nil
}

// ownNetworks are the subnets of the machine's interfaces: in production,
// atlas-server's container networks.
func ownNetworks() []netip.Prefix {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []netip.Prefix
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		addr, ok := netip.AddrFromSlice(ipnet.IP)
		if !ok {
			continue
		}
		ones, _ := ipnet.Mask.Size()
		if prefix, err := addr.Unmap().Prefix(ones); err == nil {
			out = append(out, prefix)
		}
	}
	return out
}

// neverAllowed is what no allow list can open.
func neverAllowed(ip netip.Addr) bool {
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || thisNetwork.Contains(ip) || reserved.Contains(ip) {
		return true
	}
	for _, m := range metadataAddrs {
		if m.Contains(ip) {
			return true
		}
	}
	if embedded, ok := embeddedV4(ip); ok {
		return neverAllowed(embedded)
	}
	return false
}

// embeddedV4 is the IPv4 address a NAT64 or 6to4 address carries.
func embeddedV4(ip netip.Addr) (netip.Addr, bool) {
	if !ip.Is6() {
		return netip.Addr{}, false
	}
	b := ip.As16()
	switch {
	case nat64Prefix.Contains(ip):
		return netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}), true
	case sixToFour.Contains(ip):
		return netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]}), true
	}
	return netip.Addr{}, false
}

func (p *AddressPolicy) isOwn(ip netip.Addr) bool {
	for _, n := range p.own {
		if n.Contains(ip) {
			return true
		}
	}
	if embedded, ok := embeddedV4(ip); ok {
		return p.isOwn(embedded)
	}
	return false
}

// Permit returns nil when ap may be dialed, else [ErrAddressBlocked].
func (p *AddressPolicy) Permit(ap netip.AddrPort) error {
	ip := ap.Addr().Unmap()
	if ip.Zone() != "" || neverAllowed(ip) || p.isOwn(ip) {
		return ErrAddressBlocked
	}
	if _, ok := p.allow[netip.AddrPortFrom(ip, ap.Port())]; ok {
		return nil
	}
	if safehttp.IsPublicAddr(net.IP(ip.AsSlice())) {
		return nil
	}
	return ErrAddressBlocked
}

// addressDialer resolves a target and dials one permitted address, checking
// the IP that is actually dialed: a name that resolves, or re-resolves, to a
// refused address cannot be used to reach it.
type addressDialer struct {
	permit func(netip.AddrPort) error
	lookup func(ctx context.Context, host string) ([]netip.Addr, error)
}

func (d addressDialer) dial(ctx context.Context, host string, port uint16) (net.Conn, error) {
	var addrs []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{ip}
	} else {
		addrs, err = d.lookup(ctx, host)
		if err != nil {
			return nil, err
		}
	}
	var lastErr error
	for _, a := range addrs {
		ap := netip.AddrPortFrom(a.Unmap(), port)
		if d.permit(ap) != nil {
			continue
		}
		dialer := net.Dialer{Control: func(_, address string, _ syscall.RawConn) error {
			got, err := netip.ParseAddrPort(address)
			if err != nil || netip.AddrPortFrom(got.Addr().Unmap(), got.Port()) != ap {
				return ErrAddressBlocked
			}
			return d.permit(ap)
		}}
		conn, err := dialer.DialContext(ctx, "tcp", ap.String())
		if err == nil {
			return conn, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	if len(addrs) == 0 {
		return nil, &net.DNSError{Err: "no addresses", IsNotFound: true}
	}
	return nil, ErrAddressBlocked
}

func systemLookup(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}
