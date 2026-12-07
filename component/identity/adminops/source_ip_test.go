package adminops

import (
	"testing"

	"github.com/znasllc-io/memql/component/auth"
)

// EVERY ADMIN ACTION NAMES THE ADDRESS IT CAME FROM (2026-12-06).
//
// The privacy notice says records of administrative actions carry the
// request's network address ("Security records",
// component/identity/web/legal/privacy.md). emit is the one audit write of
// this surface, and it wrote none. The transport hands the address over on
// the context (ContextWithSourceIP), once, for every operation, so a new
// operation records it without anyone remembering to.
func TestEveryAdminActionNamesTheAddressItCameFrom(t *testing.T) {
	const visitor = "203.0.113.7"
	for _, op := range allOperations {
		t.Run(op.name, func(t *testing.T) {
			svc, _, audit := newTestService(t)
			op.call(svc, ContextWithSourceIP(ctxAs(auth.RoleOwner), visitor))
			if len(audit.events) == 0 {
				t.Fatalf("%s wrote no audit event", op.name)
			}
			for _, ev := range audit.events {
				if ev.SourceIP != visitor {
					t.Errorf("%s audited %q with SourceIP %q; want %s", op.name, ev.Action, ev.SourceIP, visitor)
				}
			}
		})
	}
	t.Run("an address nobody handed over is not invented", func(t *testing.T) {
		svc, _, audit := newTestService(t)
		allOperations[0].call(svc, ctxAs(auth.RoleOwner))
		for _, ev := range audit.events {
			if ev.SourceIP != "" {
				t.Errorf("audited %q with SourceIP %q; want none", ev.Action, ev.SourceIP)
			}
		}
	})
	t.Run("a blank address is none", func(t *testing.T) {
		svc, _, audit := newTestService(t)
		allOperations[0].call(svc, ContextWithSourceIP(ctxAs(auth.RoleOwner), "  "))
		for _, ev := range audit.events {
			if ev.SourceIP != "" {
				t.Errorf("audited %q with SourceIP %q; want none", ev.Action, ev.SourceIP)
			}
		}
	})
}
