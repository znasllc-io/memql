package memql

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// A call acting in a deployable reaches an app only as a turn run without
// tools, on a machine whose Cockpit says it runs the app that way
// (AppDoorForDeployableWork). The agent's gate refuses any other machine by
// name, and nothing after selection chooses a second machine for that
// refusal: the route's next source is what is tried. So selection is where
// the machine has to be chosen. A person with two machines, one of which says
// so, is given that one on every such call, although the other sorts first.
//
// The same person in MemQL OS, and a deployable's call when no machine says
// so, are given what they were given before: this is a preference among the
// machines selection offers anyway, never a refusal of its own.
func TestAppSelectionDBGivesADeployablesToolFreeTurnAMachineThatDeclaresIt(t *testing.T) {
	_, db, _ := sharedReadMergeEngine(t)
	peer, err := New(db)
	require.NoError(t, err)
	require.NoError(t, bootPrivateEngine(peer, memorynodes.DefaultRegistry()))

	// twoMachines is a person with two machines that both run Claude Code and
	// are both ready. Selection breaks a tie between machines by registration
	// id, so `first` is the one it reaches first.
	twoMachines := func(name string) (owner, first, second string) {
		key := uniqueSuffix("app-toolfree-" + name)
		owner = "v1:identity:user:" + key
		first, second = WorkerRegistrationConcept+":"+key+"-a", WorkerRegistrationConcept+":"+key+"-b"
		for _, id := range []string{first, second} {
			raw, _ := json.Marshal(map[string]any{
				"ownerUserId": owner, "identityId": "test", "name": "Tool-free test", "capabilities": []string{"HEADLESS"},
				"concurrency": map[string]any{}, "registeredAt": time.Now().UTC().Format(time.RFC3339Nano),
				"apps": []map[string]any{{
					"id": "claude-code", "version": "1", "signedIn": true, "allowed": true, "subscription": "present",
					"readiness": "ready", "readinessCheckedAt": time.Now().UTC().Format(time.RFC3339),
				}},
				"appRouting": map[string]any{"mode": "auto", "revision": "r1"},
			})
			row := memorynodes.MemoryNode{ID: id, Concept: WorkerRegistrationConcept, CreatedAt: time.Now().UTC(), CreatedBy: owner, Type: memorynodes.NodeTypeObject, Payload: raw}
			_, err := db.NewInsert().Model(&row).Exec(context.Background())
			require.NoError(t, err)
			t.Cleanup(func() {
				_, err := db.NewDelete().Model((*memorynodes.MemoryNode)(nil)).Where("id = ?", id).Exec(context.Background())
				require.NoError(t, err)
			})
		}
		return owner, first, second
	}
	doors := func(first, second string, secondDeclares bool) []AppDoor {
		return []AppDoor{{AppId: "claude-code", Machines: []AppMachine{
			{RegistrationId: first, Online: true, LocalStream: true, StructuredResult: true},
			{RegistrationId: second, Online: true, LocalStream: true, StructuredResult: true, InferenceOnly: secondDeclares},
		}}}
	}
	turn := func(owner string) AppCallRequest {
		req := AppCallRequest{ActingUserId: owner, AppId: "claude-code"}
		require.True(t, req.ToolFree(), "the fixture's turn must be the tool-free one a deployable is served")
		return req
	}

	for i, destination := range deployableDestinations {
		t.Run(destination, func(t *testing.T) {
			owner, silent, declaring := twoMachines(fmt.Sprintf("deployable-%d", i))
			for call := 1; call <= 3; call++ {
				selected, err := peer.SelectAppForCall(inDeployable(owner, destination), turn(owner), true, nil, doors(silent, declaring, true))
				require.NoError(t, err)
				require.Equal(t, declaring, selected.RegistrationId,
					"call %d was given the machine that does not say it runs the app without tools; the gate refuses it there and no other machine is tried", call)
			}
		})
	}

	t.Run("MemQL OS keeps its order", func(t *testing.T) {
		owner, silent, declaring := twoMachines("os")
		selected, err := peer.SelectAppForCall(inDeployable(owner, ""), turn(owner), true, nil, doors(silent, declaring, true))
		require.NoError(t, err)
		require.Equal(t, silent, selected.RegistrationId, "a call in MemQL OS may use the app's tools, so what a machine declares about running without them does not order its machines")
	})

	t.Run("no machine declares it", func(t *testing.T) {
		owner, first, second := twoMachines("none")
		selected, err := peer.SelectAppForCall(inDeployable(owner, deployableDestinations[0]), turn(owner), true, nil, doors(first, second, false))
		require.NoError(t, err, "selection refused the call; the gate in front of the machine is the one that says why it cannot run")
		require.Equal(t, first, selected.RegistrationId)
	})
}
