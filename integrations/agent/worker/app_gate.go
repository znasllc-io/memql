//go:build agent

package worker

// app_gate.go -- the consent gate in front of every APP SESSION: a step handed
// over through the session door (design D7), and one turn through the chat /
// structured app door. Both front doors ask it, so an app session has one
// consent story whichever way it was reached.
//
// IT IS NOT THE COMPUTER-USE GATE, and that is the owner's decision.
// preDispatchCheck answers "may this AGENT run this command on this user's
// computer": per-task approval, the agent's standing computerUseScope, the
// classifier over the command. An app session is a different act, and its
// consent is two things together:
//
//   - THE MACHINE: the app is in apps.allow of that machine's policy.yaml and
//     somebody signed into it. That is what "allowed and signed in" on the
//     registration reports, what the `app:<id>` routing label means, and what
//     appMachineRefusal asks of the live registration -- which must also be
//     the session owner's own.
//   - A DECISION NAMING THE APP. The router reaches an app door two ways, and
//     only one of them is a decision by construction:
//       - A ROUTING RULE'S CHAIN. The chain names the app because the cluster's
//         routing configuration wrote it there. That configuration is ONE
//         document for the whole cluster (PolicyRegistry.SnapshotRouting has
//         no owner key), not a per-owner policy: what makes the session the
//         owner's is that the door resolves only against their own machines,
//         where their own apps.allow consented to it.
//       - AN EXPLICIT PIN (ResolveRequest.ExplicitProvider). A pin skips every
//         rule, so it is consent only when the person the session runs for
//         made it -- their own request naming the app, their own step
//         override. A pin anybody else made (another user's agent, a prompt
//         author's @defaultProvider, a deploy-time env var) would open this
//         person's machine for a choice they never made, and
//         appDoorPinRefusal refuses it by name. The router says which of the
//         two the door was (memql.AppDoorPin).
//
// Requiring standing scope `full` on top refused every session on a cluster
// where no agent had been granted a shell -- for work the owner had consented
// to on the machine and in the configuration -- so no agentAuthorization row
// is read.
//
// And the one switch the owner can throw from MemQL itself: the computer-use
// kill switch closes app sessions when it is EXPLICITLY engaged and not
// otherwise. A switch that cannot be read is neither, and is refused under its
// own name.

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
	memqlengine "github.com/znasllc-io/memql/component/memql"
	workerservice "github.com/znasllc-io/memql/component/worker"
	"github.com/znasllc-io/memql/core/common"
)

// PreferencesReader is the one read the app gate makes. The dispatcher's Store
// satisfies it, so both doors read the switch from the graph the tool path
// reads it from.
type PreferencesReader interface {
	UserPreferences(ctx context.Context, userId string) (Preferences, error)
}

// admitAppSession is the whole gate short of the machine: whether owner may
// open an app session reached through pin, right now. A nil refusal admits.
//
// It is asked BEFORE a machine is selected, and on the session door before a
// child run is opened, so a refused call never reveals which machines the
// owner has online and never leaves anything behind. Who the call acts for,
// where it acts and the pin are asked first because they need no read.
//
// toolFree says the turn is inference-only (appTurnToolFree). Such a turn is
// admitted in two cases where anything else is refused, and in both on the
// condition needsToolFreeMachine reports: the machine must declare that it
// runs the app without tools (appToolFreeRefusal). The cases are a call that
// acts in a deployable (below), and a run whose destination refused the app
// only because the goal is set to Auto (the waiver further down). Every caller
// applies the condition to the machine it picks; the session door and a routed
// Task pass toolFree false and so never meet it.
func admitAppSession(ctx context.Context, prefs PreferencesReader, logger *slog.Logger, owner string, pin memqlengine.AppDoorPin, runID string, toolFree bool) (needsToolFreeMachine bool, refusal *appGateRefusal) {
	// NOBODY TO ACT FOR, first and with no read: a session runs on a person's
	// own machine under a credential naming that person, and a system actor
	// is a non-empty UserId that names no one. Asked here because all three
	// ways in -- the chat door, the session door, a routed Task -- ask this
	// gate, so one rule covers them.
	if auth.ActsForNoPerson(ctx, owner) {
		return false, &appGateRefusal{code: AppGateNoOwner, message: memqlengine.AppNoOwnerReason}
	}
	// A DEPLOYABLE'S WORK, next and also with no read. In a deployable an app
	// answers and does not act (memqlengine.AppDoorForDeployableWork): the
	// session's back-channel credential names the person and no Work
	// destination, so an app that used it would read and write their MemQL OS
	// work for a goal kept somewhere else. A step, and a turn with a picture or
	// a file, are refused here. A TOOL-FREE turn gives the app no MemQL tool
	// and is admitted, only on a machine that declares it runs the app without
	// tools: a Cockpit that predates the declaration would run the same turn
	// with its tools, which is the case the refusal is for. The credential is
	// still sent with the session, and Cockpit uses it itself to store the
	// session's transcript (memqlengine.AppDoorForDeployableWork, KNOWN LIMIT).
	//
	// The engine's router and app client ask the same rule before a call gets
	// here; this is the last check in front of a machine, and the only one a
	// forwarded call meets on the replica that holds it, whose context carries
	// the caller's verified authority and with it where the caller acts.
	//
	// IT READS THE CONTEXT'S ACTOR, which a routed Task may not carry. That
	// way in names its run, and the run's own read below is then what stops
	// it: a run kept in a deployable is readable only by an actor standing
	// there (refused here); to an actor standing anywhere else it is not an
	// accessible run, and a context with no actor reads no run at all (both
	// refused by CheckAppExecutionDestination, pinned by
	// TestTheExecutionDestinationCheckFindsARunOnlyWhereItIsKept in
	// integrations/work).
	shut, onDeclaredMachine := memqlengine.AppDoorForDeployableWork(ctx, toolFree)
	if shut {
		return false, &appGateRefusal{code: AppGateDeployableWork, message: memqlengine.AppDeployableWorkReason}
	}
	needsToolFreeMachine = onDeclaredMachine
	if refusal := appDoorPinRefusal(pin, owner); refusal != nil {
		return false, refusal
	}
	// A local app can run its own tools. A Workbench-only goal cannot escape
	// through delegated app execution while the native host tools are gated.
	if runID == "" {
		if run, ok := common.RunFromContext(ctx); ok {
			runID = run.RunId
		}
	}
	if runID != "" {
		gate, available := prefs.(interface {
			CheckAppExecutionDestination(context.Context, string) error
		})
		if !available {
			return false, &appGateRefusal{code: AppGateDestination, message: "This goal cannot open a computer app without destination approval"}
		}
		if err := gate.CheckAppExecutionDestination(ctx, runID); err != nil {
			if !toolFreeTurnWaivesDestination(err, toolFree) {
				return false, &appGateRefusal{code: AppGateDestination, message: err.Error()}
			}
			needsToolFreeMachine = true
		}
	}
	return needsToolFreeMachine, appSessionConsent(ctx, prefs, logger, owner)
}

// toolFreeTurnWaivesDestination reports whether a destination refusal is one
// an inference-only turn does not need to meet.
//
// THE DESTINATION IS ABOUT WHERE TOOLS RUN (ParseExecutionDestination), and an
// inference-only turn runs none: Claude Code with `--tools ""`, the Codex
// app-server with its shell, patch, multi-agent and web-search features off,
// and an empty delegated tool scope. It is a model answering a prompt on the
// owner's machine -- what a local model does, which this gate never asks
// about. Refusing it inside an Auto goal is what parked a failed run's
// diagnosis on 2026-10-28: pipeline maintenance opens that goal for the owner
// with no route choice, and there is nobody present to approve a move to the
// computer for a move that is not one.
//
// THE WAIVER IS AS NARROW AS THE OWNER APPROVED IT (spec 2026-10-29, D4):
//   - Auto only. An explicit Workbench goal keeps its refusal, and any other
//     destination error (finished run, another run's destination) is not a
//     destination the turn could satisfy.
//   - Tool-free only. A turn with images or inputs lands files in the
//     session's workspace, and the session door hands over a whole step that
//     runs its tools.
//   - Only on a machine that declares it (needsToolFreeMachine). A Cockpit
//     that predates the declaration would
//     run the same turn with its tools.
func toolFreeTurnWaivesDestination(err error, toolFree bool) bool {
	var required *memqlengine.ExecutionDestinationRequired
	return toolFree && errors.As(err, &required) && required.From == "auto"
}

// appTurnToolFree is the one test of an inference-only turn, and it is the
// engine's (AppCallRequest.ToolFree): it decides AppSessionStart.inference_only
// (callOnWorker), the waiver above and what a call acting in a deployable is
// admitted for, here and in the engine's app client. So no place can admit a
// turn that another then tells the machine to run with tools.
func appTurnToolFree(req memqlengine.AppCallRequest) bool {
	return req.ToolFree()
}

// appDoorPinRefusal refuses an app door reached through a pin that owner did
// not make. A rule's chain (the zero pin) is not a pin and is not refused.
func appDoorPinRefusal(pin memqlengine.AppDoorPin, owner string) *appGateRefusal {
	if !pin.Pinned || sameSubject(pin.By, owner) {
		return nil
	}
	by := "no person"
	if strings.TrimSpace(pin.By) != "" {
		by = strings.TrimSpace(pin.By)
	}
	return &appGateRefusal{
		code: AppGateNotNamedByOwner,
		message: "this app was pinned by " + by + ", not by " + strings.TrimSpace(owner) +
			", and an app session opens on " + strings.TrimSpace(owner) + "'s own machine only for a routing rule " +
			"or their own pin",
	}
}

// appSessionConsent is the kill switch: whether owner has switched computer use
// off. Nil admits.
//
// A nil reader admits: it is a node with no store, which has no switch to read
// -- the tool path's preDispatchCheck skips the switch on the same node.
func appSessionConsent(ctx context.Context, prefs PreferencesReader, logger *slog.Logger, owner string) *appGateRefusal {
	if prefs == nil {
		return nil
	}
	p, err := prefs.UserPreferences(ctx, owner)
	if err != nil {
		if logger == nil {
			logger = slog.Default()
		}
		logger.Warn("app gate: user preferences lookup failed; the app session is refused rather than opened past a switch nobody could read",
			"owner_user_id", owner, "error", err)
		return &appGateRefusal{
			code: AppGateKillSwitchUnreadable,
			message: "the computer-use kill switch for this user could not be read (" + err.Error() + "), " +
				"so whether they switched computer use off is unknown",
		}
	}
	if p.KillSwitchEngaged {
		return &appGateRefusal{
			code: AppGateKillSwitchEngaged,
			message: "computer use is switched off for this user (preferences.computerUseEnabled is false), " +
				"which closes app sessions until it is switched back on",
		}
	}
	return nil
}

// appMachineRefusal says why this LIVE registration cannot carry owner's
// session of appId, or "" when it can.
//
// OWNED, NOT SHARED. App sessions have no sharing opt-in: the session's
// back-channel credential names a person, and a machine lent to the cluster
// for model calls was not lent for somebody else's agent to work on. The fleet
// read is already the owner's machines; this asks the live registration too,
// because that is the thing the session actually opens on.
//
// ALLOWED AND SIGNED IN is RunsApp, the same test the `app:` label derivation
// applies, so the router's answer and this one cannot disagree.
func appMachineRefusal(w *workerservice.Worker, owner, appId string) string {
	if w == nil {
		return "its stream is held by another replica"
	}
	if !sameSubject(w.OwnerUserId, owner) {
		return "it is not " + strings.TrimSpace(owner) + "'s machine; an app session runs only on its owner's machines"
	}
	if !w.RunsApp(appId) {
		if app, reported := w.App(appId); reported {
			return app.NotRunnableReason()
		}
		return appId + " is not allowed and signed in"
	}
	return ""
}
