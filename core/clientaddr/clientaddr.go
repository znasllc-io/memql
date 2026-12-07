// Package clientaddr says which address a request came from, by one rule for
// the edge and the bff, and lets the bff's WebSocket bridge vouch for that
// address to the stream it opens.
//
// A package of its own because the ends live in different modules (the edge
// in the root module, the bridge in component/server, the stream in
// component/grpc), the reason core/grpclimits gives too. One copy of the rule
// is the point: a second copy would disagree about who a visitor is.
package clientaddr

import (
	"crypto/rand"
	"crypto/subtle"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// FromRequest is the address an HTTP request is attributed to. See
// FromForwarded.
func FromRequest(r *http.Request) (netip.Addr, bool) {
	return FromForwarded(r.Header.Values("X-Forwarded-For"), r.RemoteAddr)
}

// FromForwarded is the address a request is attributed to: the right-most
// valid entry across its X-Forwarded-For lines, else the peer ("host:port" or
// a bare host). The right-most entry is the one the hop in front wrote; every
// entry to its left is the caller's own claim and trivially forged.
//
// THE COST: the right-most entry is the visitor only when the hop in front is
// the first proxy to see them. Behind another proxy, visitors share that
// proxy's address. And a caller that reaches this process with no proxy in
// front writes the header itself: the address is as trustworthy as the hop in
// front of the reader. The second result is false when neither source yields
// an address.
func FromForwarded(forwardedFor []string, peer string) (netip.Addr, bool) {
	if entry := rightMost(forwardedFor); entry != "" {
		if addr, err := netip.ParseAddr(entry); err == nil && addr.Zone() == "" {
			return addr, true
		}
	}
	host, _, err := net.SplitHostPort(peer)
	if err != nil {
		host = strings.TrimSpace(peer)
	}
	// The peer's own zone is nobody's to choose and says nothing about who this is.
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.WithZone(""), true
	}
	return netip.Addr{}, false
}

// rightMost is the right-most non-empty entry across every header line, last
// line first (an ingress may add its own line rather than extend the
// caller's). It scans from the right without splitting, since the header's
// length is the caller's to choose.
func rightMost(lines []string) string {
	for i := len(lines) - 1; i >= 0; i-- {
		rest := lines[i]
		for {
			comma := strings.LastIndexByte(rest, ',')
			if entry := strings.TrimSpace(rest[comma+1:]); entry != "" {
				return entry
			}
			if comma < 0 {
				break
			}
			rest = rest[:comma]
		}
	}
	return ""
}

// VouchKey is the gRPC metadata key on which the bff's WebSocket bridge hands
// the stream it opens the address its HTTP request came from.
//
// WHY A VOUCH AND NOT X-Forwarded-For. The bridge opens its stream to this
// process's own gRPC listener, so the stream's peer is loopback for every
// browser (measured: 127.0.0.1). The stream reads the first x-forwarded-for
// metadata entry into the address it records as geo.ip on every row a person
// writes, and recording a person's address on their content is a decision the
// privacy notice does not describe. So the bridge's address travels apart,
// read only where a security record wants it (component/grpc,
// streamSourceAddress).
const VouchKey = "x-memql-client-address"

// processKey is this process's secret: 128 bits from crypto/rand. It never
// leaves the process. The bridge sends it only to its own process's gRPC
// listener, and nothing logs metadata or forwards it to another node.
var processKey = rand.Text()

// Vouch is the metadata value the bridge sends under VouchKey for addr.
func Vouch(addr netip.Addr) string {
	return processKey + " " + addr.Unmap().String()
}

// Vouched is the address a stream's VouchKey values vouch for: exactly one
// value, carrying this process's key and an address. Anything else is
// vouched for by nobody, whoever wrote it, so a caller that opens a stream
// from outside this process cannot choose the address its records name.
func Vouched(values []string) (netip.Addr, bool) {
	if len(values) != 1 {
		return netip.Addr{}, false
	}
	key, rest, found := strings.Cut(values[0], " ")
	if !found || subtle.ConstantTimeCompare([]byte(key), []byte(processKey)) != 1 {
		return netip.Addr{}, false
	}
	addr, err := netip.ParseAddr(rest)
	if err != nil || addr.Zone() != "" {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}
