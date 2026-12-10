// Package clientip finds who a request comes from, for Postbox and the mail MCP server alike.
package clientip

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// From is the caller's address: the proxy's header when one is configured and present and the
// connection comes from the trusted proxy, otherwise the connection's. Any other peer could
// write the header itself. The rightmost entry is used because a proxy appends the address it
// saw, and anything to its left came from the client.
func From(r *http.Request, header string, trustedProxy netip.Addr) netip.Addr {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, _ := netip.ParseAddr(host)
	peer = peer.Unmap().WithZone("")
	if header == "" || !trustedProxy.IsValid() || peer != trustedProxy {
		return peer
	}
	if v := r.Header.Values(header); len(v) > 0 {
		last := v[len(v)-1]
		last = strings.TrimSpace(last[strings.LastIndexByte(last, ',')+1:])
		if ip, err := netip.ParseAddr(last); err == nil {
			return ip.Unmap().WithZone("")
		}
	}
	return peer
}

// Key is the address sign-in limits count against. An IPv6 address counts as its /64, because
// one ordinary connection is given a whole /64 and could otherwise use a fresh address for
// every attempt.
func Key(ip netip.Addr) string {
	ip = ip.Unmap().WithZone("")
	if ip.Is6() {
		return netip.PrefixFrom(ip, 64).Masked().String()
	}
	return ip.String()
}
