// Package ssrf keeps a connection to an endpoint a user gives from reaching
// this machine or the networks behind it.
package ssrf

import (
	"context"
	"errors"
	"fmt"
	"net"
)

// ErrBlocked is the refusal of a blocked address.
var ErrBlocked = errors.New("refused by the SSRF guard: a private/internal address")

// blockedRanges are the private networks, the shared address space, "this
// network" and the unique local addresses.
var blockedRanges = func() []*net.IPNet {
	var nets []*net.IPNet
	for _, cidr := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "0.0.0.0/8", "fc00::/7"} {
		_, network, err := net.ParseCIDR(cidr)
		if err != nil {
			panic(err)
		}
		nets = append(nets, network)
	}
	return nets
}()

// Blocked reports whether an endpoint a user gives may not reach ip: this
// machine, an unspecified, link-local or private address. Link-local holds
// the clouds' metadata services.
func Blocked(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return true
	}
	for _, network := range blockedRanges {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// DialContext dials with d only a host none of whose addresses is blocked: it
// resolves the host, refuses it when any address is, and dials the first.
func DialContext(d *net.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("invalid address %q: %w", addr, err)
		}
		ips, err := net.DefaultResolver.LookupHost(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve %q: %w", host, err)
		}
		for _, s := range ips {
			if ip := net.ParseIP(s); ip != nil && Blocked(ip) {
				return nil, fmt.Errorf("%w: %s resolves to %s", ErrBlocked, host, s)
			}
		}
		return d.DialContext(ctx, network, net.JoinHostPort(ips[0], port))
	}
}
