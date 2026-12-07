package memql

import (
	"context"

	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"

	"github.com/znasllc-io/memql/core/clientaddr"
)

// streamSourceAddress is the network address the request on this stream came
// from, for SECURITY RECORDS: the identity admin audit events and the
// enrolment link's row (2026-12-06; TestAnAdminActionNamesTheAddressItCameFrom).
//
// Three sources, first that answers:
//
//  1. The address the bff's WebSocket bridge vouched for (clientaddr.Vouch,
//     component/server/memqlws). MemQL OS opens its stream through the
//     bridge, which dials this process's own listener, so the stream's peer
//     is loopback for every browser. A vouch is taken only when it carries
//     this process's key, so a caller who sends the metadata key itself names
//     nobody.
//  2. The right-most X-Forwarded-For entry, else the peer: a client that dials
//     the front door directly reaches this listener through the ingress,
//     which writes the address it saw as the last entry (ingress-nginx
//     replaces the header with its peer). Entries to its left are whatever
//     the client sent.
//  3. Nothing, which records no address: never an invented one.
//
// KNOWN LIMIT. A caller that reaches this listener without passing the ingress
// (from another pod inside the cluster; no NetworkPolicy closes the bff's
// listener to them) can write the X-Forwarded-For entry itself, and so the
// address on its own audit events. It still needs a credential that admits the
// action: what it can misstate is where it was, never who it is.
//
// It is deliberately NOT extractRequestMeta's ClientIP. That one becomes geo.ip
// in the metadata of every row a person writes, and recording a person's
// address on their content is a decision the privacy notice does not describe,
// so geo.ip stays the stream's own view: the bridge's loopback address for
// MemQL OS, the left-most forwarded entry otherwise.
func streamSourceAddress(ctx context.Context) string {
	md, _ := metadata.FromIncomingContext(ctx)
	if addr, ok := clientaddr.Vouched(md.Get(clientaddr.VouchKey)); ok {
		return addr.String()
	}
	peerAddr := ""
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
		peerAddr = p.Addr.String()
	}
	if addr, ok := clientaddr.FromForwarded(md.Get("x-forwarded-for"), peerAddr); ok {
		return addr.Unmap().String()
	}
	return ""
}
