// Package visit classifies one HTTP request into the fields a website
// statistic is counted by. It is pure: no database, no network, so the edge's
// request handler can call it on the hot path and tests need no fixtures.
package visit

import (
	"net/http"
	"net/netip"

	"github.com/znasllc-io/memql/core/clientaddr"
)

// ipv6KeyBits is the prefix an IPv6 address is keyed on: one subscriber is
// handed a /64, so keying on the whole address would let a single household
// look like many visitors.
const ipv6KeyBits = 64

// ClientAddress is the address a request is attributed to: the right-most
// valid X-Forwarded-For entry, else the peer. The right-most entry is the one
// the ingress itself appended; every entry to its left is the caller's own
// claim and trivially forged. The same rule bounds access-code guessing, so a
// statistic and a rate limit never disagree about who a visitor is.
//
// THE COST: the right-most entry is the visitor only when the ingress is the
// first proxy to see them. Behind another proxy, visitors share that proxy's
// address. The second result is false when neither source yields an address.
//
// The rule itself is core/clientaddr's, which the bff's WebSocket bridge uses
// too (2026-12-06), so the edge and the bff never disagree about who a
// visitor is either.
func ClientAddress(r *http.Request) (netip.Addr, bool) {
	return clientaddr.FromRequest(r)
}

// AddressKey is what one visitor is counted under: an IPv4 address, an
// IPv4-mapped one as the address it maps, and an IPv6 address as its /64.
func AddressKey(a netip.Addr) string {
	a = a.Unmap()
	if a.Is6() {
		return netip.PrefixFrom(a, ipv6KeyBits).Masked().String()
	}
	return a.String()
}
