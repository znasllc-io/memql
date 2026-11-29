package app

import (
	"fmt"
	"github.com/znasllc-io/memql/component/automations"
	"github.com/znasllc-io/memql/component/campaigns"
	"github.com/znasllc-io/memql/component/envregistry"
	"github.com/znasllc-io/memql/component/node"
	"strings"
)

type placedSchedule struct {
	automation string
	nodeType   node.NodeType
	scope      string
}

// nativeLeaseScopes are the cron leader scopes Go code holds for itself, each
// with what holds it. An authored lease naming one would share its advisory
// lock: the schedule would fire only where the native holder happened to be
// placed, and the native work would sit on that schedule's node type. So the
// placement refuses it at boot, naming the holder.
var nativeLeaseScopes = map[string]string{
	campaigns.DrainLeaseScope: "the campaign drain (component/campaigns/drain_lease.go)",
}

// Placement is authored beside the schedule. Go validates the deployment role
// and provides the shared PostgreSQL lease; no workflow names are encoded here.
func schedulePlacements(definitions []*automations.Automation) ([]placedSchedule, error) {
	out := []placedSchedule{}
	scopes := map[string]bool{}
	for _, a := range definitions {
		if a.ScheduleNode == "" {
			continue
		}
		role := node.NodeType(a.ScheduleNode)
		if _, ok := node.RoleFor(role); !ok {
			return nil, fmt.Errorf("automation %s names unknown schedule node %q", a.Name, a.ScheduleNode)
		}
		if !a.IsScheduled() || a.IsEventTriggered() || a.BeforeWrite != nil || a.Template {
			return nil, fmt.Errorf("automation %s placement requires a scheduled automation", a.Name)
		}
		scope := strings.TrimSpace(a.ScheduleLease)
		if scope == "" {
			scope = "schedule:" + a.Name
		}
		if scopes[scope] {
			return nil, fmt.Errorf("automation %s repeats schedule lease %q", a.Name, scope)
		}
		if holder, native := nativeLeaseScopes[scope]; native {
			return nil, fmt.Errorf("automation %s names schedule lease %q, which is held by %s; choose another lease", a.Name, scope, holder)
		}
		scopes[scope] = true
		out = append(out, placedSchedule{automation: a.Name, nodeType: role, scope: scope})
	}
	return out, nil
}

func (a *App) scheduledAutomationGate(leader *automations.CronLeader, definitions []*automations.Automation) (func(string) bool, error) {
	placements, err := schedulePlacements(definitions)
	if err != nil {
		return nil, err
	}
	nodeType := envregistry.ResolveNodeType()
	leases := map[string]func() bool{}
	for _, p := range placements {
		if nodeType != string(p.nodeType) {
			continue
		}
		leases[p.automation] = leader.ScopedGate(p.scope)
	}
	return scheduledAutomationGateForNode(nodeType, leader.IsLeader, leases, placements), nil
}

func scheduledAutomationGateForNode(nodeType string, general func() bool, leases map[string]func() bool, placements []placedSchedule) func(string) bool {
	placed := map[string]node.NodeType{}
	for _, p := range placements {
		placed[p.automation] = p.nodeType
	}
	return func(name string) bool {
		if want, ok := placed[name]; ok {
			lease := leases[name]
			return nodeType == string(want) && lease != nil && lease()
		}
		return general == nil || general()
	}
}
