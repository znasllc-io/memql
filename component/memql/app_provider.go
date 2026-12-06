package memql

// The `SubscriptionApp` provider type: a signed-in Fleet app on one
// of the user's own machines, as an INFERENCE DOOR (epic memql#5096, task
// memql#5100, design D3).
//
// THE INVERSION IS THE POINT. Everywhere else in this tree MemQL is the agent
// and a model is its provider. Here the app is the agent -- it has its own
// loop, its own tools, its own judgement -- and MemQL is the thing it calls
// back into over UTCP. So this provider serves the surfaces where MemQL hands
// over a prompt and takes back an answer (chat, and structured chat where the
// harness supports a response schema) and DELIBERATELY NOT MemQL's own
// tool-calling turns: a tool-calling turn is MemQL driving, and driving an app
// that is itself driving produces two agents fighting over one conversation.
//
// WHY IT LOOKS LIKE THE FLEET PROVIDER. It is the same shape for the same
// reason: what exists depends on which machines are awake and which apps a
// person has signed into, so there is ONE base provider and the doors are
// resolved from a live registration read at SELECTION time. A static child
// would be a claim this file cannot keep.
//
// WHAT IS DIFFERENT, AND IT IS ONE THING: the money. A fleet call spends
// electricity; an app call spends a subscription the user already pays for.
// Both are zero dollars to MemQL, so both are excluded from the dollar
// ceiling and included in the loop caps -- a runaway loop on a subscription is
// still a runaway loop, and it is somebody's monthly quota.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/envregistry"
	"github.com/znasllc-io/memql/core/airoute"
	"github.com/znasllc-io/memql/core/common"
	"github.com/znasllc-io/memql/core/costestimate"
)

// AppProviderType is the @type annotation value on the base provider.
const AppProviderType = "SubscriptionApp"

// AppProviderName is the base provider's registry name.
const AppProviderName = "app"

// AppReferencePrefix is how a policy names an app door:
// `@fallback("app:claude-code")`.
//
// IT IS THE SAME WORD THE ROUTING LABEL USES, on purpose (design D10). A
// policy naming `app:claude-code` and a machine advertising the label
// `app:claude-code` are talking about one thing. The two never MEET in code --
// a provider reference resolves through this registry, a label lives on a
// registration -- so the id set behind both is pinned by a test rather than by
// a shared lookup.
const AppReferencePrefix = "app:"

// AppWildcardId is what follows `app:` to mean ANY runnable app, in the
// owner's own order. It is NOT a member of the closed runnable set: it is a
// selector over that set, which is why airoute.IsRunnableApp refuses it.
const AppWildcardId = "*"

// AppWildcard names ANY runnable app, in the owner's own order.
const AppWildcard = AppReferencePrefix + AppWildcardId

// ErrAppUnavailable is what an app call returns when no machine can serve it.
var ErrAppUnavailable = errors.New("no machine can run this app right now")

// AppRefusalCode is the stable tag for a refused app call. It sits beside
// RefusalCodeNoLocalModel in the same vocabulary an operator reads across
// the park card, the log line and the row.
const AppRefusalCode = "no_app_available"

// AppNoOwnerReason is why an app door is shut to a call that acts for nobody:
// a scheduled automation, the maintenance principal, one of the cluster's own
// principals, a connector, the anonymous actor, any other synthetic actor, a
// bare Go call with no actor (auth.ActsForNoPerson).
//
// It is the reason the chain walk records against the app entry -- on the
// decision row Fleet History reads -- and the walk then moves on to the next
// source, so the call is never failed BECAUSE of it. The words are the
// owner's: a session is a person's app on that person's machine, under a
// credential whose subject is that person, and system work has no person to
// name. There is deliberately no shared-app opt-in the way the fleet has one.
const AppNoOwnerReason = "no owner: an app session acts as a person"

// AppDeployableWorkReason is why an app door is shut to a call acting in a
// deployable's Work destination.
//
// Work is kept apart by destination: MemQL OS, and each installed deployable.
// An app session runs on the person's machine under a back-channel credential
// whose subject is that person and which names NO destination, so everything
// the app reads and writes through it is that person's MemQL OS work. Handed a
// step of a deployable's goal, a session would feed MemQL OS work into the
// deployable's run, and the tools it calls back with would be refused as
// coming from another destination, so the step could record nothing.
//
// Like AppNoOwnerReason it is a reason the chain walk records against the app
// entry before it moves on to the route's next source. KNOWN LIMITATION, on
// purpose: an app never ACTS for a deployable's work. It takes no step and
// opens no file there. Lifting that needs the destination carried through the
// session's credential, the worker stream, the tools endpoint and the
// session's recording, which is a design of its own. What an app does for a
// deployable is answer (AppDoorForDeployableWork).
const AppDeployableWorkReason = "deployable work: an app session acts in MemQL OS"

// AppDoorForDeployableWork says what where the call on ctx acts does to an app
// door. Both answers are false for a call acting in MemQL OS, and for a
// context with no actor: whether that call may open a session at all is the
// ownerless rule's to say (auth.ActsForNoPerson), asked beside this one.
//
// In a deployable there are two cases, decided by the shape of the turn:
//
//   - SHUT (AppDeployableWorkReason) to everything that would have the app
//     ACT: a step handed over, which the app drives with its own tools, and a
//     turn carrying images or files, which the app opens with one. Through the
//     session's credential those tools act in the person's MemQL OS work.
//   - OPEN, ON A MACHINE THAT DECLARES IT, to a TOOL-FREE turn
//     (AppCallRequest.ToolFree): one model call with no tools, no images and
//     no files. The app is given a prompt and returns an answer, which is what
//     a local model does. Cockpit discovers no MemQL tools for such a turn, so
//     the app is given nothing that carries the credential and nothing of
//     MemQL OS reaches the deployable's call (Cockpit's own use of the
//     credential is under KNOWN LIMIT), and the session's recording is written
//     under the caller's own actor, which stands in the deployable on the
//     agent that holds the machine too (the forwarded authority carries it).
//     The condition is the second answer: a Cockpit that predates the
//     declaration would run the same turn WITH its tools, so the agent serves
//     it only on a machine whose live descriptor says it runs the app without
//     them (integrations/agent/worker, appToolFreeRefusal).
//
// It is ONE function because every place that can open an app door for a
// deployable asks it: the registry for the session door
// (AppSessionRefusalHere), the router's walk for a vision turn
// (component/router, appTurnRefusal), the app client and the session door
// before anything is sent, and the agent's app gate, which is the last thing
// in front of a machine and which a routed Task passes too. The registry's own
// entry does not ask: it is the chat door's and does not know the turn.
//
// Trigger: the first product on a deployable. Its one model call is a
// structured, tool-free turn pinned to the person's own app, and under the
// earlier rule (no app door at all in a deployable) nothing could serve it.
// Alternative not built: carrying the destination through the session, above.
//
// KNOWN LIMIT. The recording is the deployable's; other things an answered
// turn leaves are not. These kinds are known to have no destination, so the
// person reads them from every destination, MemQL OS included: the session's
// own row (which keeps the prompt and the structured answer), what Cockpit
// stores in the Library for it, and the router's decision record. The
// credential is still minted and sent with every session. On a turn run
// without tools Cockpit asks the tools endpoint for nothing, and it uses the
// credential itself to store in the person's Library the session's
// transcript; the files the session created or changed in its workspace that
// Cockpit counts as output (not those under directories it excludes, such as
// node_modules, nor its own scaffolding, nor a file that holds the session's
// credential, which the manifest lists as left out), each as a file of its own
// or, when there are more than 32, in stored ZIP parts
// (app-session-<id>-outputs-NNN.zip), within its size and count limits; and,
// when it stored such a file, left one out or failed a store, an outputs
// manifest (app-session-<id>-outputs.json) that lists them
// (cockpit/internal/worker/appsession). Decision map: "What a call acting in a
// deployable does not do" (docs/internal/ops/harness-decisions.md).
func AppDoorForDeployableWork(ctx context.Context, toolFree bool) (shut, onDeclaredMachine bool) {
	if currentWorkScope(ctx) == "" {
		return false, false
	}
	return !toolFree, toolFree
}

// AppVisionStagingRefusalCode is the stable tag for a vision call through the
// app door whose images could not be landed in the session workspace (issue
// memql#5523).
//
// SEPARATE FROM AppRefusalCode on purpose. "No machine can run this app" is an
// availability answer an operator acts on by waking a laptop or signing in;
// "the image did not land" is a failure INSIDE a door that was open, and the
// remedy is elsewhere entirely. Collapsing them would have a storage outage
// read as "you have no machines".
const AppVisionStagingRefusalCode = "app_vision_staging_failed"

// AppVisionStagingFailed is what a vision call returns when its images could
// not be staged.
//
// It carries the count so the message can distinguish "none of them landed"
// from "two of three did" -- a partial stage is still a refusal, because a
// prompt naming three files of which two exist is worse than no answer.
type AppVisionStagingFailed struct {
	AppId string
	// Images is how many the call carried; Staged is how many landed.
	Images int
	Staged int
	// Reason is what the stager reported, in an operator's terms.
	Reason string
}

// Code is the stable machine-readable tag.
func (e *AppVisionStagingFailed) Code() string { return AppVisionStagingRefusalCode }

func (e *AppVisionStagingFailed) Error() string {
	if e == nil {
		return AppVisionStagingRefusalCode
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %d of %d image(s) reached the session workspace", AppVisionStagingRefusalCode, e.Staged, e.Images)
	if e.AppId != "" {
		fmt.Fprintf(&b, " for %s", e.AppId)
	}
	if e.Reason != "" {
		fmt.Fprintf(&b, ": %s", e.Reason)
	}
	b.WriteString(" -- the call was refused rather than sent, because a prompt naming a file " +
		"that is not there has the app answer about an image it never saw")
	return b.String()
}

// AppMachine is one machine that could run an app.
type AppMachine struct {
	RegistrationId string
	Name           string
	DisplayName    string
	Online         bool
	// Harness is how this machine drives the app ("claude-headless",
	// "codex-app-server", "kimi-print"), empty when the cockpit reported no
	// descriptor.
	Harness string
	// StructuredResult and FollowUps come from the machine's descriptor.
	// Both DEFAULT TRUE when no descriptor was reported: absent is "this
	// cockpit predates the field", not a declared no, and reading silence as
	// a refusal would take structured answers away from every machine that
	// has not upgraded.
	StructuredResult bool
	FollowUps        bool
	// InferenceOnly is what the machine's descriptor says about running the
	// app with no tools at all. FALSE when no descriptor was reported, unlike
	// the two above: a turn admitted only because it runs without tools (a
	// call acting in a deployable, AppDoorForDeployableWork) needs a machine
	// that says so, and silence is not a declaration. Selection reads it
	// (SelectAppForCall); the agent's gate asks the live descriptor again.
	InferenceOnly bool
	// Subscription is what the app REPORTED about itself: unknown, none or
	// present. Never inferred.
	Subscription string
	// LocalStream is true when THIS replica holds the machine's stream, which
	// is the only place a STEP HANDOVER can open (the session door runs its
	// subrun on the replica whose delegate opens it).
	LocalStream bool
	// Forwardable is true when another agent replica holds the stream and
	// this node can forward ONE app-door call there (AppCallForward, the
	// planner/app-source design section 3a). It opens the chat door -- chat,
	// structured and vision turns -- and never the session door.
	Forwardable bool
}

// AppDoor is one app id and the machines behind it.
type AppDoor struct {
	AppId    string
	Machines []AppMachine
}

// Runnable reports whether at least one machine can carry a session opened
// ON THIS REPLICA right now: the SESSION door's predicate, and deliberately
// local-only. A step handover runs as a session subrun on the replica whose
// delegate opens it, and that subrun does not cross the mesh -- so a tool turn
// resolved on a replica without the stream would become a session winner that
// cannot run and, by the park rule, has no remaining chain.
func (d AppDoor) Runnable() bool {
	if d.AppId == airoute.AppKimiCode {
		return false // The Kimi harness only accepts a tool-free model turn.
	}
	for _, m := range d.Machines {
		if m.Online && m.LocalStream {
			return true
		}
	}
	return false
}

// Reachable reports whether at least one machine can answer ONE app-door call
// from this node right now: on a stream this replica holds, or through the
// agent that holds it (AppCallForward). The CHAT door's predicate -- chat,
// structured and vision turns -- and what makes a planner's app source open.
func (d AppDoor) Reachable() bool {
	for _, m := range d.Machines {
		if m.reachable() {
			return true
		}
	}
	return false
}

func (m AppMachine) reachable() bool {
	return m.Online && (m.LocalStream || m.Forwardable)
}

// SupportsStructured reports whether any reachable machine's harness can
// return a structured final answer. It is a chat-door question: a structured
// turn is one call, and it crosses to the holding agent like any other.
func (d AppDoor) SupportsStructured() bool {
	for _, m := range d.Machines {
		if m.reachable() && m.StructuredResult {
			return true
		}
	}
	return false
}

// SupportsVisionInput reports whether a reachable app for this pin or wildcard
// can handle the staged file used by a vision turn.
func (p *appProvider) SupportsVisionInput() bool { return p.supportsVision }

// AppDoorPin says how an app door was reached, for the app gate on the agent
// side (integrations/agent/worker/app_gate.go).
//
// AN APP SESSION OPENS ON THE ACTING USER'S OWN MACHINE, and its consent is
// that machine's apps.allow plus a decision naming the app. A routing rule's
// chain is such a decision: the cluster's routing configuration wrote the
// entry. An EXPLICIT PIN skips every rule (component/router's resolveChain),
// so it is that decision only when the person the session runs for made it --
// their own request naming a provider, their own step override. A pin anybody
// else made (another user's agent, a prompt author's @defaultProvider, a
// deploy-time env var) is not that person's consent to work on their machine,
// and the gate refuses it by name.
//
// The zero value is a rule's chain. The router is the only thing that fills
// it, because it is the only thing that knows which of the two the door was.
type AppDoorPin struct {
	// Pinned is true when the call pinned this door (ResolveRequest.
	// ExplicitProvider) rather than a rule choosing a chain that named it.
	Pinned bool
	// By is the person who made the pin (ResolveRequest.PinnedBy); empty
	// when no person did.
	By string
}

// AllowsAppTurn excludes text-only harnesses before selecting a machine for a
// step handover or staging files for a vision turn.
func (req AppCallRequest) AllowsAppTurn(appID string) bool {
	return appID != airoute.AppKimiCode || (!req.handover && len(req.Inputs) == 0 && len(req.Images) == 0)
}

// ToolFree reports whether this is a TOOL-FREE turn: one that hands the app
// nothing to open and nothing to act on. A turn with images or inputs lands
// files in the session's workspace, and the app reads a file with a tool. A
// step handed over is the opposite case: the app takes the whole step and
// drives its tools, so the request the session door selects an app with is
// never tool-free, although it carries no image and no file of its own.
//
// It is the ONE test of such a turn. The agent sends
// AppSessionStart.inference_only on it and waives an Auto goal's execution
// destination on it (integrations/agent/worker, appTurnToolFree), and a call
// acting in a deployable reaches an app door only when it holds
// (AppDoorForDeployableWork). So no place can admit a turn that another then
// runs with tools.
func (req AppCallRequest) ToolFree() bool {
	return !req.handover && len(req.Images) == 0 && len(req.Inputs) == 0
}

// AppCallRequest is one turn handed to an app.
type AppCallRequest struct {
	// handover is set only by the local step delegate during app selection.
	handover bool
	// OnContent receives only public answer deltas, in order, before Call returns.
	// It must honor the call context when applying backpressure.
	OnContent func(string) `json:"-"`
	// ActingUserId scopes the call to that user's machines. EMPTY IS SYSTEM
	// WORK and reaches nothing: unlike the fleet, there is no shared-app
	// opt-in, because a session runs under a per-run credential whose
	// subject is a PERSON and there is no person to name.
	ActingUserId   string
	AppId          string
	RegistrationId string
	// PreferRegistrationId is the machine selection should use when anything on it
	// can serve the call: the one holding a step's work, on a takeover
	// (app_takeover.go). It is a preference, and RegistrationId is the answer.
	PreferRegistrationId string `json:"-"`
	Messages             []common.ChatMessage
	// Schema is set for a structured call. Its presence is what makes the
	// call require a harness that can return a structured final answer.
	Schema  *common.StructuredSchema
	Purpose string
	RunId   string
	StepId  string

	// Model is the model a policy PINNED with `app:<id>:<model>` (design D8).
	// EMPTY IS NO PIN, and the app runs at its own default.
	Model string
	// Level is the call's LEVEL, one of core/airoute's closed four. It rides
	// AppSessionStart.level, and THE COCKPIT owns the translation into the
	// app's own knobs -- the knob names are the app's, and only the machine
	// knows which app, at which version, is installed. Empty means no level
	// was named, which is what every session did before the field existed.
	Level string
	// Effort is a PERSON'S explicit effort for this one call (epic
	// memql#5414, design D20), bound per resolution the way Level is. It rides
	// AppSessionStart.effort and overrides the level's effort knob on the far
	// side. Empty means the level decides.
	Effort string
	// Inputs are Library artifact ids the cockpit pulls into the session
	// workspace before the run starts.
	Inputs []string

	// Pin is how the router reached this door, bound per resolution the way
	// Level is. The app gate reads it; see AppDoorPin.
	Pin AppDoorPin

	// Images are the images of a VISION call, as bytes (issue memql#5523,
	// design D11 of the app-session record).
	//
	// THE APP READS FILES, NOT MESSAGE PARTS. A cloud vision provider takes
	// the bytes inline in the request; an app is a harness on somebody's
	// machine that reads images natively FROM ITS WORKING DIRECTORY. So the
	// bytes do not travel on the wire as bytes: the agent side stages each
	// one into the session workspace and names it in the prompt, and what
	// reaches AppSessionStart is an artifact id in Inputs -- which is why
	// this needed no proto field.
	//
	// It is the ENGINE's job to land them, so a call whose images cannot be
	// staged REFUSES (AppVisionStagingFailed). Sending a prompt that names a
	// file which is not there would have the app answer about an image it
	// never saw, confidently.
	Images []common.VisionContent
}

// AppCallResult is the answer.
type AppCallResult struct {
	Content string
	// Model and Effort are what the APP REPORTED serving this turn with
	// (epic memql#5391, design D9), never what was asked for. Empty means it
	// did not say, which the decision row records as unknown.
	Model  string
	Effort string
	// Usage is what the APP reported about its own spend, never inferred.
	Usage AppUsage
	// ExecutionSurface names where the call ran, in the
	// `app:<appId>@<registrationId>` form the ledger stores.
	ExecutionSurface string
	MachineLabel     string
	// Billing is "subscription" when the app reported a subscription and
	// "unknown" when it said nothing. It is never "metered" from here: MemQL
	// was not billed for a call it did not make.
	Billing string
}

// AppUsage is what the app REPORTED. Known=false means it said nothing, which
// the ledger records as `unknown` rather than as a free call.
type AppUsage struct {
	InputTokens  int64
	OutputTokens int64
	Known        bool
}

// AppInference is the contract an agent-tagged build fills in. It mirrors
// FleetInference for the reason stated at the top of fleet_provider.go: app
// sessions travel over the WorkerService stream, which terminates on the agent
// node, so the code that can place one is behind `//go:build agent` while this
// package is linked into every binary.
type AppInference interface {
	// Doors returns the apps this user could reach right now, sorted by id.
	// A user with no machines gets an empty list, not an error.
	Doors(ctx context.Context, actingUserId string) ([]AppDoor, error)
	// Call runs one turn through an app session. ErrAppUnavailable when no
	// machine could serve it.
	Call(ctx context.Context, req AppCallRequest) (AppCallResult, error)
	// AppOrder is the owner's preferred app order, from their delegation
	// policy. Nil when they have none, which is most users.
	AppOrder(ctx context.Context, actingUserId string) ([]string, error)
}

// SetAppInference installs the implementation. Called once during cluster
// wiring on a build that has a worker service; every other build leaves it nil
// and reports an unavailable door.
func (r *ProviderRegistry) SetAppInference(a AppInference) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.apps = a
}

// appSourcesNotOnThisNode is why an app source is passed over on a node with no
// app door wired at all -- neither sessions of its own (the agent) nor a
// forward to the agent holding the machine (the planner, AppCallForward).
//
// IT SAYS WHERE APP SOURCES DO RUN, because that is what a reader of the
// decision record can act on (the planner/app-source design, section 3a). An
// app session travels over the machine's WorkerService stream, which
// terminates on the agent replica holding it. "This node has no app sessions
// installed" read like a fault to repair on the node that said it, which is
// not where the fix is.
//
// The node type is MEMQL_NODE_TYPE, the identity every other per-node reading
// uses (envregistry.ResolveNodeType).
func appSourcesNotOnThisNode() string {
	return "app sources run on the agent holding the machine; this " +
		envregistry.ResolveNodeType() + " node cannot open one"
}

// AppInferenceInstalled reports whether this node can open app sessions at
// all, which distinguishes "you have not signed in anywhere" from "the node
// answering this request has no worker service".
func (r *ProviderRegistry) AppInferenceInstalled() bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.apps != nil
}

// AppDoors returns the doors open to an acting user.
func (r *ProviderRegistry) AppDoors(ctx context.Context, actingUserId string) ([]AppDoor, error) {
	if r == nil {
		return nil, nil
	}
	r.mu.RLock()
	a := r.apps
	r.mu.RUnlock()
	if a == nil {
		return nil, nil
	}
	doors, err := a.Doors(ctx, actingUserId)
	if err != nil {
		return nil, err
	}
	sort.Slice(doors, func(i, j int) bool { return doors[i].AppId < doors[j].AppId })
	return doors, nil
}

// AppReachableFor reports whether any of the person's app doors can be
// reached from this node now: the app door of inferenceStatus's appEligible,
// for one named person. A node with no provider registry reaches none.
func (e *MemQLEngine) AppReachableFor(ctx context.Context, actingUserId string) (bool, error) {
	if e == nil || e.providers == nil {
		return false, nil
	}
	doors, err := e.providers.AppDoors(ctx, actingUserId)
	if err != nil {
		return false, err
	}
	for _, door := range doors {
		if door.Reachable() {
			return true, nil
		}
	}
	return false, nil
}

// SplitAppReference decomposes an app door reference into the app id and the
// MODEL PIN a policy may write after it (`app:<id>:<model>`, design D8).
//
// The wildcard answers ("*", "", true): `app:*` names any signed-in app and
// carries no pin, because a model name belongs to one app. The parser refuses
// `app:*:<model>` at load, so a pinned wildcard cannot reach here.
func SplitAppReference(name string) (appId, model string, ok bool) {
	name = strings.TrimSpace(name)
	if !strings.HasPrefix(name, AppReferencePrefix) {
		return "", "", false
	}
	rest := strings.TrimSpace(strings.TrimPrefix(name, AppReferencePrefix))
	if rest == "" {
		return "", "", false
	}
	appId, model, _ = strings.Cut(rest, ":")
	appId = strings.TrimSpace(appId)
	model = strings.TrimSpace(model)
	if appId == "" {
		return "", "", false
	}
	return appId, model, true
}

// IsAppReference reports whether a provider name refers to an app door, and
// returns the app id. The wildcard returns "*".
//
// It answers the APP ID and NOT the model pin: `app:claude-code:sonnet` is a
// door on claude-code with a model asked for, and a caller resolving the door
// must look up "claude-code". SplitAppReference is the one that returns both.
func IsAppReference(name string) (string, bool) {
	appId, _, ok := SplitAppReference(name)
	return appId, ok
}

// IsAppWildcard reports whether a reference names ANY runnable app.
func IsAppWildcard(name string) bool {
	return strings.TrimSpace(name) == AppWildcard
}

// appEntry synthesizes the registry entry for `app:<appId>` and, since epic
// memql#5391, for `app:<appId>:<model>` -- the model a policy PINNED.
//
// entryName is the reference an AUTHOR WROTE, and it is what the entry is named
// after rather than a re-composition from appId: the decision record has to
// say what the policy said, and `app:claude-code` where the policy wrote
// `app:claude-code:claude-opus-5` would hide the pin from the one reader who
// needs to see it.
//
// Resolved in EntryForUser rather than at load, for the reason fleetEntry
// states about its own subject: an app that nobody has signed into must not
// refuse boot, and signing in must not need a reload.
func (r *ProviderRegistry) appEntry(ctx context.Context, actingUserId, appId, model, entryName string) (*ProviderConfigEntry, bool) {
	r.mu.RLock()
	a := r.apps
	r.mu.RUnlock()

	wildcard := appId == AppWildcardId
	cfg := ProviderConfig{
		Name:  entryName,
		Type:  AppProviderType,
		Model: appId,
	}
	client := &appProvider{registry: r, appId: appId, model: model, actingUserId: actingUserId, wildcard: wildcard}
	entry := &ProviderConfigEntry{Config: cfg, Client: client}
	// NOBODY TO ACT FOR IS ASKED FIRST, before whether this node can open a
	// session at all: it is true on every node, it needs no machine read, and
	// "app sources run on the agent holding the machine"
	// (appSourcesNotOnThisNode) would send a reader to the agent for a call
	// no replica could serve.
	if auth.ActsForNoPerson(ctx, actingUserId) {
		entry.err = errors.New(AppNoOwnerReason)
		return entry, true
	}
	// WHERE THE CALL ACTS IS NOT ASKED HERE. This entry is the chat door's,
	// and a deployable's tool-free turn is served through it
	// (AppDoorForDeployableWork). What a deployable's call may not do is
	// decided where the turn is known: the session door
	// (AppSessionRefusalHere) and the client's own call.
	if a == nil {
		entry.err = errors.New(appSourcesNotOnThisNode())
		return entry, true
	}

	doors, err := a.Doors(ctx, actingUserId)
	if err != nil {
		entry.err = err
		return entry, true
	}
	// REACHABLE, not Runnable: the entry is the chat door's, and a chat turn
	// crosses to the agent holding the machine. The session door asks its
	// own, local-only question (AppSessionRefusalHere) before it takes a step.
	for _, d := range doors {
		if !wildcard && d.AppId != appId {
			continue
		}
		if d.Reachable() {
			entry.Available = true
			client.supportsVision = client.supportsVision || d.AppId != airoute.AppKimiCode
		}
	}
	if entry.Available {
		return entry, true
	}
	if wildcard {
		entry.err = fmt.Errorf("no app is allowed, signed in and online on a machine this node can reach")
		return entry, true
	}
	entry.err = fmt.Errorf("no machine has %s allowed, signed in and online on a stream this node can reach", appId)
	return entry, true
}

// AppSessionRefusalHere says why a STEP HANDOVER to appId cannot open on this
// node, or "" when it can. The session door asks it before it takes a step.
//
// LOCAL-ONLY, and that is the point (the planner/app-source design, section
// 3a, precondition 3). The entry the router reads is the chat door's, which
// is open wherever a call can be forwarded to the agent holding the machine.
// A handover does not cross: it runs as a session subrun on the replica whose
// delegate opens it. Without this question, a tool turn on a replica that
// holds no stream would take the app as a session winner that cannot run --
// and a session winner has no remaining chain by the park rule, so the
// fallback behind it would never be tried.
//
// The wildcard answers for ANY app.
func (r *ProviderRegistry) AppSessionRefusalHere(ctx context.Context, actingUserId, appId string) string {
	// A DEPLOYABLE'S STEP, first and with no read: a handover has the app
	// drive its own tools, which act in MemQL OS (AppDoorForDeployableWork).
	// Answered HERE so the walk passes the app and tries the route's next
	// source. Left to the session door's own refusal, the app would be taken
	// as a session winner, which has no chain behind it, and the step would
	// park on a door that no change to a machine opens.
	if shut, _ := AppDoorForDeployableWork(ctx, false); shut {
		return AppDeployableWorkReason
	}
	if appId == airoute.AppKimiCode {
		return "Kimi Code only supports tool-free text and structured inference"
	}
	if r == nil {
		return appSourcesNotOnThisNode()
	}
	r.mu.RLock()
	a := r.apps
	r.mu.RUnlock()
	if a == nil {
		return appSourcesNotOnThisNode()
	}
	doors, err := a.Doors(ctx, actingUserId)
	if err != nil {
		return err.Error()
	}
	for _, d := range doors {
		if appId != AppWildcardId && d.AppId != appId {
			continue
		}
		if d.Runnable() {
			return ""
		}
	}
	return "a step handover opens its session on the agent holding the machine's stream, and this " +
		envregistry.ResolveNodeType() + " node holds none with it allowed, signed in and online"
}

// appProvider is the client behind an `app:<appId>` entry.
type appProvider struct {
	registry *ProviderRegistry
	appId    string
	// model is the model a policy PINNED with `app:<id>:<model>` (design D8).
	// EMPTY IS NO PIN, and the app runs at its own default -- which is every
	// call that came through `app:*` or a bare `app:<id>`.
	model          string
	actingUserId   string
	wildcard       bool
	supportsVision bool

	// level is the call's LEVEL, bound per RESOLUTION rather than held on the
	// registry entry (epic memql#5391, design D8). The entry is per (user,
	// reference) and is shared by every call that resolves to it; a level is
	// one call's, so binding it on the entry would let a `fast` turn run at
	// whatever the last `reasoning` turn asked for.
	level string
	// effort is a person's explicit effort for this one call (epic
	// memql#5414), bound per resolution for the reason level is.
	effort string
	// pin is how the router reached this door (AppDoorPin), bound per
	// resolution for the reason level is: the entry is shared by a pinned
	// call and a routed one alike.
	pin AppDoorPin

	lastMu      sync.Mutex
	lastSurface string
	lastUsage   AppUsage
	lastBilling string
	lastModel   string
	lastEffort  string
}

// LastCall reports the machine, usage and billing of the most recent call. The
// provider interfaces return a bare string, so the accounting is read back
// rather than returned -- the same shape fleetProvider uses.
// ExecutionSurface reports where the last call ran, for the router's decision
// row (epic memql#5146). See the fleet provider's for the seam's shape.
func (p *appProvider) ExecutionSurface() string {
	if p == nil {
		return ""
	}
	p.lastMu.Lock()
	defer p.lastMu.Unlock()
	return p.lastSurface
}

func (p *appProvider) LastCall() (surface string, usage AppUsage, billing string) {
	if p == nil {
		return "", AppUsage{}, ""
	}
	p.lastMu.Lock()
	defer p.lastMu.Unlock()
	return p.lastSurface, p.lastUsage, p.lastBilling
}

func (p *appProvider) inference() AppInference {
	if p == nil || p.registry == nil {
		return nil
	}
	p.registry.mu.RLock()
	defer p.registry.mu.RUnlock()
	return p.registry.apps
}

func (p *appProvider) call(ctx context.Context, req AppCallRequest) (AppCallResult, error) {
	a := p.inference()
	if a == nil {
		return AppCallResult{}, fmt.Errorf("%w: %s", ErrAppUnavailable, appSourcesNotOnThisNode())
	}
	req.AppId = p.appId
	if strings.TrimSpace(req.Model) == "" {
		req.Model = p.model
	}
	if strings.TrimSpace(req.Level) == "" {
		req.Level = p.level
	}
	if strings.TrimSpace(req.Effort) == "" {
		req.Effort = p.effort
	}
	req.ActingUserId = p.actingUserId
	if strings.TrimSpace(req.ActingUserId) == "" {
		req.ActingUserId = actingUserFromContext(ctx)
	}
	// DEFENCE IN DEPTH: the router never hands out this client for a call
	// that acts for nobody (appEntry shuts the door first), and a caller that
	// holds one anyway is refused here, before any machine is asked.
	if auth.ActsForNoPerson(ctx, req.ActingUserId) {
		return AppCallResult{}, &AppUnavailable{AppId: p.appId, NoOwner: true}
	}
	// A DEPLOYABLE'S CALL IS SERVED ONLY AS A TOOL-FREE TURN
	// (AppDoorForDeployableWork). One that carries images is refused here,
	// before any machine is asked and before anything is staged; the agent
	// holding the machine asks again, and it is the one that holds the turn to
	// a machine that declares it runs the app without tools.
	if shut, _ := AppDoorForDeployableWork(ctx, req.ToolFree()); shut {
		return AppCallResult{}, &AppUnavailable{AppId: p.appId, DeployableWork: true}
	}
	req.Pin = p.pin
	// THE CALLING RUN AND STEP, filled only if empty -- applyCallAttribution's
	// rule, for its reason. A model call answered by an app is made inside a
	// step, and without these the session it opens names no run: it cannot be
	// traced to the work that caused it, and its recording opens as a goal of
	// its own. StepId is the step KEY, the run context's own currency and the
	// session door's handover contract; the recorder is what decides that one
	// model call claims nothing on that step (worker.RecordingOpen.ModelCall).
	if rc, inRun := common.RunFromContext(ctx); inRun && strings.TrimSpace(rc.RunId) != "" {
		if strings.TrimSpace(req.RunId) == "" {
			req.RunId = rc.RunId
		}
		if strings.TrimSpace(req.StepId) == "" {
			req.StepId = rc.StepKey
		}
	}

	// AN ANSWER ALREADY SHOWN CANNOT BE TAKEN BACK, so a stream that has shown part of
	// one does not move to another app, whose answer would follow it. The doc's rule for
	// a model call: a partial streamed response is not retried automatically.
	var shown atomic.Bool
	if onContent := req.OnContent; onContent != nil {
		req.OnContent = func(delta string) {
			shown.Store(true)
			onContent(delta)
		}
	}
	var res AppCallResult
	var err error
	var excluded []string
	// THE LAST REFUSAL OUTLIVES THE SELECTION THAT FINDS NOTHING LEFT: "no enabled
	// app matches" after a refusal would hide why the call failed, and send
	// somebody to look at a setting when their login has expired.
	var lastRefusal error
	for {
		req.AppId = p.appId
		selected := AppSelection{AppId: p.appId}
		if selector, ok := a.(AppSelector); ok {
			var selectErr error
			selected, selectErr = selector.SelectApp(ctx, req, false, excluded)
			if selectErr != nil {
				if lastRefusal != nil {
					return res, lastRefusal
				}
				return AppCallResult{}, selectErr
			}
			req.AppId, req.RegistrationId = selected.AppId, selected.RegistrationId
		} else if p.wildcard {
			req.AppId, err = p.resolveWildcard(ctx, a, req)
			if err != nil {
				return AppCallResult{}, err
			}
		}
		if err := GuardLocalModelCall(ctx, AppCallFingerprint(req)); err != nil {
			return AppCallResult{}, err
		}
		res, err = a.Call(ctx, req)
		if err == nil {
			break
		}
		// A PIN STAYS ITS APP without a rule of its own: req.AppId is reset to
		// p.appId above, so the selector offers a pinned call that app on another
		// machine and never a different app. Anything but a proven pre-work
		// refusal may have caused effects and is returned as it is.
		exclude, moves := appRefusalExclusion(err, selected)
		if !moves || ctx.Err() != nil || shown.Load() {
			return res, err
		}
		if _, ok := a.(AppSelector); !ok {
			return res, err
		}
		lastRefusal = err
		excluded = append(excluded, exclude)
		if len(excluded) >= 16 {
			return res, err
		}
	}
	common.ReportProviderUsage(ctx, common.ProviderUsage{Model: res.Model, Vendor: airoute.AppVendor(req.AppId), Usage: costestimate.Usage{Input: res.Usage.InputTokens, Output: res.Usage.OutputTokens, Known: res.Usage.Known, Aggregate: true}})
	p.lastMu.Lock()
	p.lastSurface = res.ExecutionSurface
	p.lastUsage = res.Usage
	p.lastBilling = res.Billing
	p.lastModel = res.Model
	p.lastEffort = res.Effort
	p.lastMu.Unlock()
	return res, nil
}

// WithLevel binds one resolution's level without changing the registry client
// or another resolution, the way fleetProvider.WithMinContextTokens binds a
// floor -- and for the same reason: the entry is shared and a level is one
// call's. Constructing a fresh provider also keeps the per-call bookkeeping
// and its mutex independent, which is what lets ServedModel answer about THIS
// call rather than about whichever finished last.
func (p *appProvider) WithLevel(level string) any {
	if p == nil {
		return p
	}
	q := p.rebound()
	q.level = strings.TrimSpace(level)
	return q
}

// WithEffort binds one resolution's effort (epic memql#5414, design D20), for
// WithLevel's reasons: the entry is shared and an effort is one call's.
func (p *appProvider) WithEffort(effort string) any {
	if p == nil {
		return p
	}
	q := p.rebound()
	q.effort = strings.TrimSpace(effort)
	return q
}

// WithAppDoorPin binds how the router reached this door for one resolution,
// for WithLevel's reasons: the entry is shared by a pinned call and a routed
// one alike, and the app gate must not read one call's pin as another's.
func (p *appProvider) WithAppDoorPin(pin AppDoorPin) any {
	if p == nil {
		return p
	}
	q := p.rebound()
	q.pin = pin
	return q
}

// rebound is a fresh provider carrying every per-resolution binding forward, so
// the order the router applies them in cannot drop one, and with its own
// per-call bookkeeping.
func (p *appProvider) rebound() *appProvider {
	return &appProvider{
		registry:       p.registry,
		appId:          p.appId,
		model:          p.model,
		actingUserId:   p.actingUserId,
		wildcard:       p.wildcard,
		supportsVision: p.supportsVision,
		level:          p.level,
		effort:         p.effort,
		pin:            p.pin,
	}
}

// Billing reports who PAID for the most recent turn, for the router's decision
// row: "subscription" when the app reported one, "unknown" when it said
// nothing. Never "metered" -- MemQL was not billed for a call it did not make.
//
// LastCall has returned this since the app door landed and nothing read it, so
// every app-served decision row said `metered`. This is the accessor the
// router's structural seam can reach.
func (p *appProvider) Billing() string {
	if p == nil {
		return ""
	}
	p.lastMu.Lock()
	defer p.lastMu.Unlock()
	return p.lastBilling
}

// ServedModel reports what the APP said it served the most recent turn with,
// for the router's decision row (epic memql#5391, design D9).
//
// The same structural seam ExecutionSurface rides, and for the same reason:
// component/router pins this module at a published version. Two empty strings
// means the app said nothing, which the row records as unknown -- never the
// app id, never the level, never a guess.
func (p *appProvider) ServedModel() (string, string) {
	if p == nil {
		return "", ""
	}
	p.lastMu.Lock()
	defer p.lastMu.Unlock()
	return p.lastModel, p.lastEffort
}

// resolveWildcard picks which app an `app:*` call runs.
//
// The owner's delegationPolicy.appOrder wins, then the engine's own closed
// order. A structured call additionally requires a harness that can return a
// structured answer, so a fleet whose only signed-in app cannot do that
// refuses the structured turn rather than answering it in prose -- the caller
// is about to parse the reply.
func (p *appProvider) resolveWildcard(ctx context.Context, a AppInference, req AppCallRequest) (string, error) {
	doors, err := a.Doors(ctx, req.ActingUserId)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrAppUnavailable, err)
	}
	order, err := a.AppOrder(ctx, req.ActingUserId)
	if err != nil {
		// A policy read that failed must not decide the app; the engine's
		// own order is the honest degrade.
		order = nil
	}

	considered := map[string]string{}
	for _, d := range orderDoors(doors, order) {
		switch {
		case !req.AllowsAppTurn(d.AppId):
			considered[d.AppId] = "its harness only supports tool-free text and structured inference"
		case !d.Reachable():
			considered[d.AppId] = "not allowed, signed in and online on a machine this node can reach"
		case req.Schema != nil && !d.SupportsStructured():
			considered[d.AppId] = "its harness on this machine cannot return a structured answer"
		default:
			return d.AppId, nil
		}
	}
	return "", &AppUnavailable{AppId: "*", Considered: considered, Total: len(doors)}
}

// orderDoors ranks the doors: the owner's preference for the ids it names,
// then the engine's own closed order (which is alphabetical and stable, so
// every replica agrees with no shared state).
func orderDoors(doors []AppDoor, preference []string) []AppDoor {
	out := make([]AppDoor, len(doors))
	copy(out, doors)

	rank := make(map[string]int, len(preference))
	for i, id := range preference {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, seen := rank[id]; !seen {
			rank[id] = i
		}
	}
	prefRank := func(d AppDoor) int {
		if r, ok := rank[d.AppId]; ok {
			return r
		}
		return len(preference) + 1
	}
	sort.SliceStable(out, func(i, j int) bool {
		if ra, rb := prefRank(out[i]), prefRank(out[j]); ra != rb {
			return ra < rb
		}
		return out[i].AppId < out[j].AppId
	})
	return out
}

// AppCallFingerprint derives the loop-breaker key for an app call. It hashes
// what makes two calls the same call -- the app and the exact conversation --
// exactly as FleetCallFingerprint does, and for the same reason: the purpose,
// the run id and a timestamp all vary across a genuine loop and would make
// every repetition look novel.
//
// THE IMAGES ARE PART OF THE CALL (issue memql#5523). A vision turn's prompt
// is often identical across images -- "describe this screenshot" twice over
// two different screenshots -- so a fingerprint over the conversation alone
// would have the second call read as a repetition of the first and be tripped
// by the identical-request breaker. The BYTES are hashed rather than the count
// or the length, because two images of one size are a collision waiting for a
// dashboard screenshot.
func AppCallFingerprint(req AppCallRequest) string {
	h := sha256.New()
	// The acting user leads the hash, for FleetCallFingerprint's reason (epic
	// memql#5327, design D13): a loop is one caller repeating itself, and two
	// people asking an app the same question are not a loop. Kept identical to
	// the fleet form deliberately -- the two breakers share one guard, and a
	// key shape that differed between them would make "why did this trip"
	// depend on which door answered.
	h.Write([]byte(req.ActingUserId))
	h.Write([]byte{0xff})
	h.Write([]byte(req.AppId))
	for _, m := range req.Messages {
		h.Write([]byte{0})
		h.Write([]byte(m.Role))
		h.Write([]byte{1})
		h.Write([]byte(m.Content))
	}
	if req.Schema != nil {
		h.Write([]byte{2})
		h.Write([]byte(req.Schema.Name))
		h.Write(req.Schema.Schema)
	}
	for _, img := range req.Images {
		h.Write([]byte{3})
		h.Write([]byte(img.MimeType))
		h.Write([]byte{4})
		h.Write(img.Data)
	}
	return "app:" + hex.EncodeToString(h.Sum(nil))
}

// Call implements AIProvider -- the bare prompt form.
func (p *appProvider) Call(ctx context.Context, prompt string) (any, error) {
	res, err := p.call(ctx, AppCallRequest{
		Messages: []common.ChatMessage{{Role: "user", Content: prompt}},
	})
	if err != nil {
		return nil, err
	}
	return res.Content, nil
}

// CallChat implements common.ChatAIProvider.
func (p *appProvider) CallChat(ctx context.Context, messages []common.ChatMessage) (string, error) {
	res, err := p.call(ctx, AppCallRequest{Messages: messages})
	if err != nil {
		return "", err
	}
	return res.Content, nil
}

// CallChatStream relays public answer deltas as the app produces them.
// Older workers that only report a final result still deliver that result once.
func (p *appProvider) CallChatStream(ctx context.Context, messages []common.ChatMessage) (<-chan common.StreamChunk, error) {
	out := make(chan common.StreamChunk, 16)
	go func() {
		defer close(out)
		send := func(chunk common.StreamChunk) {
			select {
			case out <- chunk:
			case <-ctx.Done():
			}
		}
		var streamed strings.Builder
		published := ""
		res, err := p.call(ctx, AppCallRequest{Messages: messages, OnContent: func(delta string) {
			streamed.WriteString(delta)
			// The terminal app answer is trimmed. Hold trailing whitespace until
			// more text arrives so a final newline cannot invalidate the stream.
			text := strings.TrimSpace(streamed.String())
			if suffix := strings.TrimPrefix(text, published); suffix != "" {
				send(common.StreamChunk{Content: suffix})
			}
			published = text
		}})
		if err != nil {
			send(common.StreamChunk{Error: err})
			return
		}
		// Completion may supply a suffix omitted by an older harness or a transcript
		// cap. Never repeat already published text or silently accept a different answer.
		content := strings.TrimSpace(res.Content)
		if !strings.HasPrefix(content, published) {
			send(common.StreamChunk{Error: fmt.Errorf("app answer changed after streaming")})
			return
		}
		if suffix := strings.TrimPrefix(content, published); suffix != "" {
			send(common.StreamChunk{Content: suffix})
		}
		send(common.StreamChunk{Done: true})
	}()
	return out, nil
}

// CallChatStructured implements common.ChatStructuredProvider.
//
// The schema is the app's OWN structured-output option (`claude --json-schema`,
// the Codex app-server turn), handed to the harness rather than described in
// the prompt -- so a harness that cannot honour it refuses instead of
// answering prose the caller is about to parse.
func (p *appProvider) CallChatStructured(ctx context.Context, messages []common.ChatMessage, schema common.StructuredSchema) (string, error) {
	res, err := p.call(ctx, AppCallRequest{Messages: messages, Schema: &schema})
	if err != nil {
		return "", err
	}
	return res.Content, nil
}

// CallVision implements common.VisionAIProvider -- the door that makes a
// vision call resolve to an app at all (issue memql#5523).
//
// THE REGISTRATION IS THE FEATURE. The router's resolveChain skips a chain
// entry that does not implement the modality it needs, so without this method
// every vision call walked past every app door silently -- and an operator
// reading a decision row saw a chain that considered the app and chose
// something else, which is indistinguishable from a policy that meant to.
//
// The prompt and the images travel together and are separated on the agent
// side: the stager lands each image in the session workspace, and the prompt
// the app receives names the files by the names the engine chose. Nothing here
// decides those names -- a filename invented on this side and a filename
// written on that side would be two literals describing one file.
func (p *appProvider) CallVision(ctx context.Context, prompt string, images []common.VisionContent) (string, error) {
	res, err := p.call(ctx, AppCallRequest{
		Messages: []common.ChatMessage{{Role: "user", Content: prompt}},
		Images:   images,
	})
	if err != nil {
		return "", err
	}
	return res.Content, nil
}

// The tool-calling surfaces are DELIBERATELY ABSENT, and their absence is
// enforced by the router: resolveChain skips a chain entry that does not
// implement the modality it needs, so a tool turn walks past every app door
// without a special case. See the file header for why -- the app is the agent
// on this path, and MemQL is its tool provider over UTCP.
var (
	_ AIProvider                    = (*appProvider)(nil)
	_ common.ChatAIProvider         = (*appProvider)(nil)
	_ common.ChatStructuredProvider = (*appProvider)(nil)
	_ common.ChatStreamProvider     = (*appProvider)(nil)
	_ common.VisionAIProvider       = (*appProvider)(nil)
)

// AppUnavailable is the typed refusal: no machine could run the app, WITH the
// apps considered and why each was ruled out. It is the app-door twin of
// FleetUnavailable and reads in the same grammar, because an operator looking
// at a parked run should not have to learn two vocabularies for "no door
// opened".
type AppUnavailable struct {
	AppId string
	// NoOwner is true when the call acts for nobody (AppNoOwnerReason). No
	// machine was asked, so there is nothing to count or consider, and the
	// refusal says the one thing that is true.
	NoOwner bool
	// DeployableWork is true when the call acts in a deployable's Work
	// destination and would have the app act there: a step, or a turn with
	// images or files (AppDoorForDeployableWork). As with NoOwner, no machine
	// was asked and the refusal says the one thing that is true.
	DeployableWork bool
	// Considered maps app id -> the reason it was ruled out.
	Considered map[string]string
	// Total is how many doors were looked at before filtering, which
	// separates "you have signed into nothing" from "none of your two fit".
	Total int
	// LastError is the failure of the last app actually attempted.
	LastError string
}

// Code is the stable machine-readable tag.
func (e *AppUnavailable) Code() string { return AppRefusalCode }

func (e *AppUnavailable) Error() string {
	if e == nil {
		return ErrAppUnavailable.Error()
	}
	if e.NoOwner {
		return AppRefusalCode + ": " + AppNoOwnerReason
	}
	if e.DeployableWork {
		return AppRefusalCode + ": " + AppDeployableWorkReason
	}
	var b strings.Builder
	if e.AppId == "*" {
		fmt.Fprintf(&b, "%s: no app door is open", AppRefusalCode)
	} else {
		fmt.Fprintf(&b, "%s: no machine can run %s", AppRefusalCode, e.AppId)
	}
	if e.Total == 0 {
		b.WriteString(" (no machine reports an app this engine drives)")
	}
	for _, k := range e.consideredKeys() {
		fmt.Fprintf(&b, "; %s: %s", k, e.Considered[k])
	}
	if e.LastError != "" {
		fmt.Fprintf(&b, "; last attempt: %s", e.LastError)
	}
	return b.String()
}

func (e *AppUnavailable) consideredKeys() []string {
	keys := make([]string, 0, len(e.Considered))
	for k := range e.Considered {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Unwrap makes errors.Is(err, ErrAppUnavailable) true.
func (e *AppUnavailable) Unwrap() error { return ErrAppUnavailable }

// AsMap renders the refusal for a park card. The list is a SLICE so the order
// a person reads is the order every reader gets.
func (e *AppUnavailable) AsMap() map[string]any {
	if e == nil {
		return nil
	}
	considered := make([]map[string]any, 0, len(e.Considered))
	for _, k := range e.consideredKeys() {
		considered = append(considered, map[string]any{"app": k, "reason": e.Considered[k]})
	}
	out := map[string]any{
		"code":         AppRefusalCode,
		"app":          e.AppId,
		"appsTotal":    e.Total,
		"appsRuledOut": considered,
	}
	if e.NoOwner {
		out["reason"] = AppNoOwnerReason
	} else if e.DeployableWork {
		out["reason"] = AppDeployableWorkReason
	}
	if e.LastError != "" {
		out["lastError"] = e.LastError
	}
	return out
}

// AppRefusal builds the typed refusal by asking the doors what is open, so the
// report and the decision read the same source.
func (r *ProviderRegistry) AppRefusal(ctx context.Context, actingUserId, appId string) *AppUnavailable {
	out := &AppUnavailable{AppId: appId, Considered: map[string]string{}}
	if auth.ActsForNoPerson(ctx, actingUserId) {
		out.NoOwner = true
		return out
	}
	if r == nil {
		return out
	}
	r.mu.RLock()
	a := r.apps
	r.mu.RUnlock()
	if a == nil {
		// ONE SENTENCE, NOT A PER-APP LIST. Nothing about any app or machine
		// was looked at, so a line per app would be a list of the same fact;
		// the router inlines Considered beside the entry's own reason, which
		// already says it.
		out.LastError = appSourcesNotOnThisNode()
		return out
	}
	doors, err := a.Doors(ctx, actingUserId)
	if err != nil {
		out.LastError = err.Error()
		return out
	}
	out.Total = len(doors)
	for _, d := range doors {
		if appId != "*" && d.AppId != appId {
			continue
		}
		switch {
		case len(d.Machines) == 0:
			out.Considered[d.AppId] = "no machine reports it"
		case !d.Reachable():
			out.Considered[d.AppId] = "not allowed, signed in and online on a machine this node can reach"
		default:
			out.Considered[d.AppId] = "runnable, but not eligible for what this call needs"
		}
	}
	if len(out.Considered) == 0 && appId != "*" {
		out.Considered[appId] = "no machine reports this app at all"
	}
	return out
}
