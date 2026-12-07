package adminops

import (
	"context"
	"strings"
)

// THE ADDRESS AN ADMIN ACTION CAME FROM (2026-12-06;
// TestEveryAdminActionNamesTheAddressItCameFrom).
//
// The privacy notice says records of administrative actions carry the
// request's network address ("Security records",
// component/identity/web/legal/privacy.md). The transport knows the address and
// this service does not, so the transport puts it on the context once, before
// it dispatches, and emit, the one audit write of this surface, records it on
// every event. An enrolment link's row records the same value. A new operation
// therefore names the address without anyone remembering to.
//
// The stream's transport (component/grpc, handleIdentityAdmin) hands over the
// address the bff's WebSocket bridge vouched for, else the right-most
// X-Forwarded-For entry the ingress wrote, else the peer. A context with none
// records none: the service never invents one.

type sourceIPKey struct{}

// ContextWithSourceIP returns ctx carrying the address the request asking for
// an admin action came from.
func ContextWithSourceIP(ctx context.Context, ip string) context.Context {
	return context.WithValue(ctx, sourceIPKey{}, strings.TrimSpace(ip))
}

// sourceIPFrom is the address ContextWithSourceIP put on ctx, or "".
func sourceIPFrom(ctx context.Context) string {
	ip, _ := ctx.Value(sourceIPKey{}).(string)
	return ip
}
