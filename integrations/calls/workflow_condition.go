package calls

import (
	"context"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

// A decision reads one provider snapshot under the room gate. No data from the
// requesting client or an unadmitted publisher can select the affirmative path.
func (s *Service) workflowObservedTarget(ctx context.Context, site callrules.SiteRef, room roomRow, r callrules.WorkflowRun, n callrules.WorkflowNode) (string, error) {
	participants, err := s.workflowMuteInventory(ctx, room)
	if err != nil {
		return "", accountRefusal("workflow_media_unavailable")
	}
	seats, err := s.store.seatsForRoom(memql.ContextWithFreshRead(ctx), site.OwnerUserID, site.AccountID, room.ID)
	if err != nil {
		return "", err
	}
	humans := make(map[string]bool)
	for _, seat := range seats {
		if seat.occupying() && seat.Kind == string(callrules.KindPerson) && (n.RoleID == "" || r.Bindings[n.RoleID] == seat.ID) {
			humans[seat.Identity] = true
		}
	}
	if n.RoleID != "" && len(humans) == 0 {
		return "", accountRefusal("workflow_role_unavailable")
	}
	source := "camera"
	if n.Condition.Test == "screen_shared" {
		source = "screen_share"
	}
	for _, p := range participants {
		if p.Kind != string(callrules.KindPerson) || !humans[p.Identity] {
			continue
		}
		for _, tr := range p.Tracks {
			if tr.Source == source && !tr.Muted && tr.SID != "" {
				return n.Condition.YesNodeID, nil
			}
		}
	}
	return n.Condition.NoNodeID, nil
}
