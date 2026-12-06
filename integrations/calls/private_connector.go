package calls

import (
	"context"
	"slices"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

func privateConnectorAllows(grant *delegationRow, resourceID string, room roomRow) bool {
	return grant != nil && grant.KeyID == room.KeyID && grant.SiteID == room.SiteID && room.PrivateRoomID != "" &&
		slices.Contains(grant.State.Request.Scopes, "resources_publish") &&
		slices.Contains(grant.State.Request.ResourceIDs, resourceID) && slices.Contains(grant.State.Request.PrivateRoomIDs, room.PrivateRoomID)
}

// privateConnectorLease binds a read to its connector before returning the lease's
// publisher credential. The reconcile pass holds that binding until the lease stops.
func (s *Service) privateConnectorLease(ctx context.Context, site callrules.SiteRef, approved *delegationRow, privateRoomID, resourceID string) (callrules.PrivateLease, error) {
	none := callrules.PrivateLease{}
	if len(resourceID) > 128 || resourceID == "" {
		return none, callrules.ErrInvalid
	}
	saved, err := s.store.privateRoom(ctx, site.OwnerUserID, site.AccountID, site.SiteID, privateRoomID)
	if err != nil || !saved.active() || saved.KeyID != approved.KeyID {
		return none, callrules.ErrNotFound
	}
	open, err := s.privateVisitOpen(ctx, site, saved.KeyID, saved.ID)
	if err != nil || open == nil {
		return none, callrules.ErrNotFound
	}
	release, err := s.gates(ctx, accountGate(saved.KeyID), keyGate(saved.KeyID), roomGate(open.ID), serverGate(open.MediaServerID))
	if err != nil {
		return none, err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	now := s.now()
	approved, err = s.store.delegation(fresh, site.OwnerUserID, site.AccountID, approved.ID)
	if err != nil || approved == nil || !approved.State.RevokedAt.IsZero() || !now.Before(approved.State.Request.ExpiresAt) {
		return none, callrules.ErrNotFound
	}
	saved, err = s.store.privateRoom(fresh, site.OwnerUserID, site.AccountID, site.SiteID, privateRoomID)
	if err != nil || !saved.active() || saved.KeyID != approved.KeyID {
		return none, callrules.ErrNotFound
	}
	open, err = s.privateVisitOpen(fresh, site, saved.KeyID, saved.ID)
	if err != nil || open == nil || !open.open() {
		return none, callrules.ErrNotFound
	}
	if !privateConnectorAllows(approved, resourceID, *open) {
		return none, accountRefusal("delegation_resource_scope")
	}
	policy, err := s.store.PolicyFor(fresh, site.OwnerUserID, site.AccountID, site.SiteID)
	if err != nil {
		return none, err
	}
	if !policy.PrivateRooms {
		return none, privateRoomsDisabled()
	}
	state, err := s.store.resourceState(fresh, site.OwnerUserID, site.AccountID, site.SiteID, saved.KeyID)
	if err != nil {
		return none, err
	}
	for i := range state.State.Leases {
		lease := &state.State.Leases[i]
		if lease.RoomID != open.ID || lease.ResourceID != resourceID || !lease.active() || lease.Status == "revoking" || !now.Before(lease.ExpiresAt) {
			continue
		}
		if lease.IngressID == "" {
			return none, resourceRefusal("resource_gateway_unavailable")
		}
		if lease.ConnectorGrantID != "" && lease.ConnectorGrantID != approved.ID {
			return none, resourceRefusal("resource_connector_bound")
		}
		if lease.ConnectorGrantID == "" {
			lease.ConnectorGrantID = approved.ID
			if err := s.store.saveResourceState(fresh, state, now); err != nil {
				return none, err
			}
		}
		backend, err := s.resourceMediaFor(fresh, *open)
		if err != nil {
			return none, err
		}
		bounded, cancel := context.WithTimeout(fresh, 10*time.Second)
		ingress, err := backend.FindResourceIngress(bounded, open.MediaRoom, lease.ID)
		cancel()
		if err != nil {
			return none, err
		}
		if ingress == nil || ingress.ID != lease.IngressID || ingress.Identity != lease.Identity {
			return none, resourceRefusal("resource_lease_ended")
		}
		return callrules.PrivateLease{URL: ingress.URL, StreamKey: ingress.StreamKey, ExpiresAt: lease.ExpiresAt}, nil
	}
	return none, callrules.ErrNotFound
}
