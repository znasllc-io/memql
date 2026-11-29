package app

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/events"
	"github.com/znasllc-io/memql/component/node"
	workspine "github.com/znasllc-io/memql/integrations/work"
)

type recordingWorkSeams struct {
	claimer   workspine.RunClaimer
	publisher func(events.Event)
}

func (r *recordingWorkSeams) SetRunClaimer(c workspine.RunClaimer)         { r.claimer = c }
func (r *recordingWorkSeams) SetAppRecoveryPublisher(p func(events.Event)) { r.publisher = p }

type yesClaimer struct{}

func (yesClaimer) ClaimWithTTL(context.Context, string, string, time.Duration) bool { return true }

// The identity node leads cron as often as any node, and the work sweep it
// runs there must be able to offer a stale Apps run to the agents and observe
// their claim (work_recovery_off_mesh.go). Without these seams every pass on
// identity answered "Apps recovery requires shared claim observation" and the
// run was never recovered or closed.
func TestWorkRecoveryOffMeshInstallsTheSweepsSeams(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	bus := events.NewBus()
	substrate := node.NewSubstrateWithStore(func() *bun.DB { return nil }, logger)
	self := &node.Identity{ID: "identity-1", Type: node.NodeTypeIdentity}

	seams := &recordingWorkSeams{}
	rd := wireWorkRecoveryOffMesh(seams, yesClaimer{}, bus, self, substrate, logger)
	if rd == nil {
		t.Fatal("no run delivery: the recovery hint would have no durable way off this node")
	}
	if seams.claimer == nil {
		t.Error("no run claimer: the sweep cannot observe an agent's claim")
	}
	if seams.publisher == nil {
		t.Error("no recovery publisher: the sweep cannot offer the run")
	}

	// Missing inputs install nothing, rather than half a wiring.
	for name, call := range map[string]func(*recordingWorkSeams) *node.RunDelivery{
		"no claimer": func(s *recordingWorkSeams) *node.RunDelivery {
			return wireWorkRecoveryOffMesh(s, nil, bus, self, substrate, logger)
		},
		"no bus": func(s *recordingWorkSeams) *node.RunDelivery {
			return wireWorkRecoveryOffMesh(s, yesClaimer{}, nil, self, substrate, logger)
		},
		"no substrate": func(s *recordingWorkSeams) *node.RunDelivery {
			return wireWorkRecoveryOffMesh(s, yesClaimer{}, bus, self, nil, logger)
		},
	} {
		s := &recordingWorkSeams{}
		if rd := call(s); rd != nil || s.claimer != nil || s.publisher != nil {
			t.Errorf("%s: wired %v / %v / %v, want nothing", name, rd != nil, s.claimer != nil, s.publisher != nil)
		}
	}
}
