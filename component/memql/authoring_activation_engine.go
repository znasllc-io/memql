package memql

// authoring_activation_engine.go -- the engine-backed Gate-3 activation
// orchestrator (epic memql#954, issue #961, increment 1).
//
// authoring_activation.go holds the pure plan (BuildApprovalArtifact,
// PlanBundleActivation) -- the testable decisions. This file drives them
// against a live engine: load the persisted bundle + its constructs, run the
// lifecycle mutations (status transitions), register the closure into the
// owner-scoped authored runtime, promote net-new deps into the catalog, and
// emit the activation audit event.
//
// The graph reads/writes go through a narrow ActivationStore the tests fake (no
// DB needed), mirroring the worker dispatcher's store seam. The authored-runtime
// registration is the real AuthoredRuntimeRegistry plus an injected scheduler
// register hook (app wires it to AuthoredScheduler.Activate). The catalog
// promotion reuses the real PromoteConstructToCatalog (#957). Audit goes to the
// injected AuthoredAuditSink (app wires it to the identity audit logger).

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	langparser "github.com/znasllc-io/memql/component/language/parser"
)

// ActivationStore is the narrow graph surface the activation orchestrator needs:
// load a bundle + its constructs, and run the lifecycle mutations. *MemQLEngine
// satisfies it via engineActivationStore; tests fake it.
type ActivationStore interface {
	// LoadBundle returns the persisted bundle row by id, scoped to owner.
	LoadBundle(ctx context.Context, bundleId string) (AuthoringBundleRow, error)
	// LoadConstructs returns the bundle's member construct rows.
	LoadConstructs(ctx context.Context, bundleId string) ([]AuthoringConstructRow, error)
	// SetBundleActive runs activateAuthoringBundle.
	SetBundleActive(ctx context.Context, bundleId string) error
	// SetBundleRetired runs retireAuthoringBundle.
	SetBundleRetired(ctx context.Context, bundleId string) error
	// SetConstructStatus runs setConstructStatus.
	SetConstructStatus(ctx context.Context, constructId, status string) error
}

// AuthoredRuntimeDeps bundles the live runtime collaborators the activation
// orchestrator drives: the owner-scoped registry, the scheduler register /
// deregister hooks, the catalog promoter, and the audit sink. Every field is
// optional EXCEPT Registry -- a nil scheduler hook / promoter / audit sink
// degrades gracefully (the registry registration still makes constructs
// resolvable), so a binary that does not link the scheduler still activates
// the runtime layer.
type AuthoredRuntimeDeps struct {
	// Registry is the owner-scoped authored-construct runtime. Required.
	Registry *AuthoredRuntimeRegistry
	// RegisterHook hands an activated automation to the live scheduler. nil =
	// scheduler not linked (registry-only activation).
	RegisterHook AuthoredRegisterHook
	// DeregisterHook tears down a retired automation's scheduler entry.
	DeregisterHook AuthoredDeregisterHook
	// PromoteCatalog promotes a net-new dependency construct into the owner's
	// catalog. nil = catalog promotion skipped (the constructs are still live;
	// they just aren't reusable by later bundles yet). Wired to
	// MemQLEngine.PromoteConstructToCatalog.
	PromoteCatalog func(ctx context.Context, constructID, kind, name, source, fromBundleID string) (CatalogPromotion, error)
	// Audit receives activation/retirement events. nil = slog-only.
	Audit AuthoredAuditSink
	// Logger for the orchestrator's own transition logs. nil tolerated.
	Logger *slog.Logger
}

// ActivationResult reports what an activation did: the plan that was applied
// plus the catalog promotions that succeeded. Returned so the caller (and
// tests) can assert the end state.
type ActivationResult struct {
	Plan     BundleActivationPlan `json:"plan"`
	Promoted []CatalogPromotion   `json:"promoted"`
	Retired  string               `json:"retiredBundleId,omitempty"`
}

// ActivateApprovedBundle is the Gate-3 -> active transition: it loads the
// dryRunPassed bundle, applies the activation plan (runtime registration, then
// the status transitions -- the bundle's last, so a refused activation leaves
// it inactive -- and catalog promotion of net-new deps), retires any superseded
// prior version, and emits the activation audit event. It is idempotent-safe to
// the extent the underlying mutations are (re-activating an active bundle is
// rejected up front).
//
// Owner is the AUTHENTICATED actor approving -- it MUST equal the bundle owner
// (no cross-owner activation); a mismatch is rejected before any mutation runs.
// This is the authority gate at the bundle grain (the per-call capability gate
// for the automation's RUNTIME actions lands in increment 2).
func (e *MemQLEngine) ActivateApprovedBundle(ctx context.Context, owner, bundleId string, deps AuthoredRuntimeDeps) (ActivationResult, error) {
	return e.activateApprovedBundleWithStore(ctx, &engineActivationStore{engine: e}, owner, bundleId, deps)
}

// activateApprovedBundleWithStore is ActivateApprovedBundle over an injected
// store: the store-driven core below, and then -- only once the activation has
// succeeded -- the authoring.arm broadcast that arms the bundle on every OTHER
// replica (memql#6022, F1). The core arms only the deps it is handed, which are
// this node's; without the broadcast every other replica learned of the bundle
// at its next boot. Split from the exported method so the cross-node test can
// drive two engines over one fake store.
func (e *MemQLEngine) activateApprovedBundleWithStore(ctx context.Context, store ActivationStore, owner, bundleId string, deps AuthoredRuntimeDeps) (ActivationResult, error) {
	// The lock a peer's broadcast and a reconcile pass are applied under: this
	// node's own change rewrites the same runtime, so they take turns.
	e.arming.applying.Lock()
	defer e.arming.applying.Unlock()
	res, err := ActivateApprovedBundleWithStore(ctx, store, owner, bundleId, deps)
	if err != nil {
		return res, err
	}
	// The plan's owner is the bundle row's ownerUserId: the spelling every
	// replica registers under, and the envelope it reads the bundle with.
	e.publishAuthoringArm(bundleId, res.Plan.OwnerUserId)
	return res, nil
}

// ActivateApprovedBundleWithStore is the store-driven core of an activation,
// split out so it is unit testable with a fake ActivationStore (no live DB). It
// arms the bundle in the deps it is given and broadcasts nothing; the engine's
// activateApprovedBundleWithStore adds the broadcast.
func ActivateApprovedBundleWithStore(ctx context.Context, store ActivationStore, owner, bundleId string, deps AuthoredRuntimeDeps) (ActivationResult, error) {
	// A STORED JOB IS MANAGED FROM MEMQL OS (work_stored_jobs.go). An
	// automation armed here fires later as its author on a context that names
	// no Work destination, so a call acting in a deployable arms nothing.
	// Asked first: it needs no read, and a refused call must leave the store,
	// the registry and the scheduler untouched.
	if err := StoredJobRefusal(ctx); err != nil {
		return ActivationResult{}, err
	}
	if deps.Registry == nil {
		return ActivationResult{}, fmt.Errorf("authoring: activation requires an authored runtime registry")
	}
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return ActivationResult{}, fmt.Errorf("authoring: activation requires an authenticated owner")
	}

	bundle, err := store.LoadBundle(ctx, bundleId)
	if err != nil {
		return ActivationResult{}, fmt.Errorf("authoring: load bundle %q: %w", bundleId, err)
	}
	if bundle.Id == "" {
		return ActivationResult{}, fmt.Errorf("authoring: bundle %q not found (or not owned by %q)", bundleId, owner)
	}
	// Authority gate: the approver must be the bundle owner. The authored
	// automation runs under the author's envelope, so only the author can
	// activate it -- no privilege escalation by activating someone else's bundle.
	//
	// It compares PEOPLE, not spellings, as the owner checks across this package
	// do (BareShortId on both sides). The row stores ownerUserId canonical,
	// stamped from actor.userId; a caller at a wire seam hands over the BARE
	// id, as every seam does. Compared as strings, the owner was refused their
	// own bundle (memql#6022 follow-up). Anybody else is refused in either
	// spelling, and an empty owner never reaches here.
	if BareShortId(bundle.OwnerUserId) != BareShortId(owner) {
		return ActivationResult{}, fmt.Errorf("authoring: actor %q cannot activate bundle owned by %q", owner, bundle.OwnerUserId)
	}
	// From here the owner is spelled as the row spells it, so what the
	// activation records (its audit event, its logs) does not depend on the
	// spelling its caller used. Retirement does the same.
	owner = bundle.OwnerUserId

	constructs, err := store.LoadConstructs(ctx, bundleId)
	if err != nil {
		return ActivationResult{}, fmt.Errorf("authoring: load constructs for %q: %w", bundleId, err)
	}

	plan, err := PlanBundleActivation(bundle, constructs)
	if err != nil {
		return ActivationResult{}, err
	}

	// NOTHING IS MARKED ACTIVE UNTIL EVERYTHING BEFORE IT HAS SUCCEEDED
	// (memql#6022). The bundle row is what every reconcile pass and every boot
	// re-arm arms from, so a refused activation -- a name another live bundle
	// holds, a definition this node refuses, a row write that failed -- must
	// leave it as it found it: dryRunPassed, so it can be retried, and never
	// armed anywhere. The rows used to be flipped first, which left a refused
	// activation's bundle active: reported failed, then armed by every replica
	// at its next pass, as a second live bundle defining the same name.
	//
	// So: register (1), then the construct rows (2), then the bundle row (3),
	// the one write that makes the activation real. Each failure undoes what
	// came before it (activationUndo).
	//
	// 1. Register the closure into the owner-scoped authored runtime. The
	// registry registration makes every construct resolvable; the automation
	// constructs additionally go to the scheduler so their triggers fire. The
	// boot re-arm (authoring_rearm.go) registers the same plan, so a restart
	// restores identical runtime state.
	//
	// An entry already under one of these names is replaced unless it is this
	// very construct, or belongs to another bundle that still reads active at
	// the same or a newer version (armConstruct). Comparing versions alone
	// refused a resume outright: a paused email rule comes back at version 1
	// under the same bundle id, and a node that missed the pause's disarm still
	// holds version 1.
	live := newBundleLiveness(func(ctx context.Context, _, id string) (AuthoringBundleRow, error) {
		return store.LoadBundle(ContextWithFreshRead(ctx), id)
	})
	live.note(plan.BundleId, true)
	var undo activationUndo
	for _, c := range plan.Register {
		verdict, other, err := armConstruct(ctx, c, deps, live)
		if err == nil && verdict == armConflict {
			err = fmt.Errorf("authoring: %s %q is already armed for this owner by bundle %q, which is still active; retire that bundle before activating another that defines the same name",
				c.Kind, c.Name, other.BundleId)
		}
		if err != nil {
			undo.run(ctx, store, deps, live)
			return ActivationResult{}, err
		}
		undo.armed = append(undo.armed, armedForActivation{construct: c, replaced: other})
	}

	// 2. Member constructs draft -> active.
	prior := make(map[string]string, len(constructs))
	for _, row := range constructs {
		prior[row.Id] = row.Status
	}
	for _, id := range plan.ConstructIds {
		if err := store.SetConstructStatus(ctx, id, "active"); err != nil {
			undo.run(ctx, store, deps, live)
			return ActivationResult{}, fmt.Errorf("authoring: activate construct %q: %w", id, err)
		}
		undo.flipped = append(undo.flipped, flippedConstruct{id: id, prior: prior[id]})
	}

	// 3. Lifecycle: bundle dryRunPassed -> active. The commit point.
	//
	// The commit write itself already runs on a bounded context the caller
	// cannot cancel (memql#6022). A hang-up in the middle of the statement can
	// commit the row and still report "context canceled" -- and undoing an
	// activation around a bundle row that reads active leaves every replica's
	// reconcile arming it while the caller, and the rule, read it as never
	// turned on.
	committed := context.WithoutCancel(ctx)
	commitCtx, cancelCommit := context.WithTimeout(committed, armApplyTimeout)
	defer cancelCommit()
	if err := store.SetBundleActive(commitCtx, bundleId); err != nil {
		undo.run(ctx, store, deps, live)
		return ActivationResult{}, fmt.Errorf("authoring: activate bundle %q: %w", bundleId, err)
	}

	// FROM HERE THE ACTIVATION HAS HAPPENED, and is reported as such, so
	// everything after the commit point finishes whatever the caller does
	// (memql#6022): each step below runs on a context the caller cannot
	// cancel, with its own bound. A client that hung up here used to leave the
	// superseded version active for good -- nothing else retires it, and the
	// reconcile pass and boot re-arm treat it as live -- so turning the rule
	// off later re-armed its OLD definition on every replica.

	// 4. Promote net-new deps into the owner's reusable catalog. Best-effort per
	// construct: a promotion failure does not unwind the activation (the
	// capability is live; the dep just isn't reusable yet) but IS surfaced.
	result := ActivationResult{Plan: plan, Retired: plan.SupersedesBundleId}
	if deps.PromoteCatalog != nil {
		promoteCtx, cancelPromote := context.WithTimeout(committed, armApplyTimeout)
		defer cancelPromote()
		for _, t := range plan.PromoteToCatalog {
			promo, perr := deps.PromoteCatalog(promoteCtx, t.ConstructId, t.Kind, t.Name, t.Source, bundleId)
			if perr != nil {
				if deps.Logger != nil {
					deps.Logger.Warn("authored dep catalog promotion failed (capability is live; dep not yet reusable)",
						"bundleId", bundleId, "construct", t.Kind+":"+t.Name, "error", perr)
				}
				continue
			}
			result.Promoted = append(result.Promoted, promo)
		}
	}

	// 5. Retire the superseded prior version (edit/version path). Its constructs
	// are unregistered so the old behavior stops firing the instant the new one
	// goes live -- except the ones this version registers under the same kind
	// and name. Those were replaced in place by step 1, and the registry and the
	// scheduler key by name, so tearing the old one down would tear the new one
	// down with it.
	if plan.SupersedesBundleId != "" {
		retireCtx, cancelRetire := context.WithTimeout(committed, armApplyTimeout)
		defer cancelRetire()
		if err := retireBundleRuntime(retireCtx, store, plan.SupersedesBundleId, owner, deps, plan.registeredKeys()); err != nil {
			if deps.Logger != nil {
				deps.Logger.Warn("authored superseded-bundle retirement failed (new version is live)",
					"bundleId", bundleId, "supersedes", plan.SupersedesBundleId, "error", err)
			}
		}
	}

	// 6. Audit: every activation is recorded.
	auditCtx, cancelAudit := context.WithTimeout(committed, armApplyTimeout)
	defer cancelAudit()
	emitAuthoredAudit(auditCtx, deps, AuthoredAuditEvent{
		Action:      AuditActionBundleActivated,
		OwnerUserId: owner,
		BundleId:    bundleId,
		Detail:      plan.auditDetail(),
		OccurredAt:  time.Now().UTC(),
	})
	if deps.Logger != nil {
		deps.Logger.Info("authored bundle activated",
			"bundleId", bundleId, "owner", owner, "version", plan.Version,
			"registered", len(plan.Register), "promoted", len(result.Promoted))
	}
	return result, nil
}

// activationUndo is what an activation has done so far, so a refused one can
// be put back: the constructs it armed with the entries they replaced, and the
// construct rows it marked active.
type activationUndo struct {
	armed   []armedForActivation
	flipped []flippedConstruct
}

// armedForActivation is one construct an activation armed (or found already
// armed), and the entry that was held under its name before, if any.
type armedForActivation struct {
	construct *AuthoredConstruct
	replaced  *AuthoredConstruct
}

// flippedConstruct is one construct row an activation marked active, and the
// status it read before.
type flippedConstruct struct{ id, prior string }

// run undoes the activation. It runs on a context the caller cannot cancel --
// the failure being undone may be the caller's own cancellation -- bounded
// like a broadcast's reads. The construct rows go back to what they read
// before, everything the activation armed comes out, and an entry it replaced
// for another bundle that still reads active is armed again: that is what the
// database says this node should be running.
func (u *activationUndo) run(ctx context.Context, store ActivationStore, deps AuthoredRuntimeDeps, live *bundleLiveness) {
	work, cancel := context.WithTimeout(context.WithoutCancel(ctx), armApplyTimeout)
	defer cancel()
	for i := len(u.flipped) - 1; i >= 0; i-- {
		f := u.flipped[i]
		prior := f.prior
		if prior == "" {
			prior = "draft"
		}
		if err := store.SetConstructStatus(work, f.id, prior); err != nil && deps.Logger != nil {
			deps.Logger.Warn("refused activation: a construct row could not be put back",
				"constructId", f.id, "status", prior, "error", err)
		}
	}
	for i := len(u.armed) - 1; i >= 0; i-- {
		c := u.armed[i].construct
		if cur, ok := deps.Registry.Lookup(c.OwnerUserId, c.Kind, c.Name); ok && sameAuthoredConstruct(cur, c) {
			disarmEntry(cur, deps)
		}
		restoreReplaced(work, u.armed[i].replaced, c, deps, live)
	}
}

// restoreReplaced arms again an entry an undone activation replaced, when it
// was live and belongs to another bundle that still reads active. A stale copy
// of the activating bundle itself is never put back, nor an entry this node
// held paused.
func restoreReplaced(ctx context.Context, replaced, c *AuthoredConstruct, deps AuthoredRuntimeDeps, live *bundleLiveness) {
	if replaced == nil || replaced.BundleId == c.BundleId || replaced.Status != AuthoredActive {
		return
	}
	if cur, ok := deps.Registry.Lookup(replaced.OwnerUserId, replaced.Kind, replaced.Name); ok && sameAuthoredConstruct(cur, replaced) {
		return
	}
	active, err := live.active(ctx, replaced.OwnerUserId, replaced.BundleId)
	if err != nil || !active {
		return
	}
	if err := registerArmed(replaced, deps); err != nil && deps.Logger != nil {
		deps.Logger.Warn("refused activation: the entry it replaced could not be armed again; the next reconcile pass retries",
			"owner", replaced.OwnerUserId, "construct", replaced.Kind+":"+replaced.Name, "bundleId", replaced.BundleId, "error", err)
	}
}

// retireBundleRuntime tears down an active bundle: flip status -> retired,
// unregister its constructs from the runtime (+ scheduler), and emit the
// retirement audit. Used both for an explicit retire (keep nil) and for
// retiring a superseded prior version during a version bump, where keep holds
// the constructKey of everything the superseding version registers: those rows
// are still retired, but their runtime entries are the NEW version's and stay.
//
// The runtime teardown is not by name. The registry and the scheduler key by
// kind and name, and the name may by now be held for another bundle that is
// live -- the resumed version of a paused rule -- so an entry comes out only
// when its OWN bundle no longer reads active (disarmStaleEntries). The read is
// fresh: this node's result cache hears of the retire just written only by a
// broadcast of its own.
//
// ONCE THE RETIRE IS UNDER WAY IT FINISHES, whatever the caller does
// (memql#6022). The write, the construct rows, the teardown and its reads run
// on a context the caller cannot cancel, bounded like a broadcast's reads: a
// client that hung up between the write and the teardown used to leave the
// retired automation armed and firing on this node until its next reconcile
// pass. And the bundle it has just retired is known not to be active, so the
// teardown does not ask the database about it -- as a disarm broadcast notes
// the bundle it read.
func retireBundleRuntime(ctx context.Context, store ActivationStore, bundleId, owner string, deps AuthoredRuntimeDeps, keep map[string]bool) error {
	constructs, err := store.LoadConstructs(ctx, bundleId)
	if err != nil {
		return fmt.Errorf("authoring: load constructs to retire %q: %w", bundleId, err)
	}
	work, cancel := context.WithTimeout(context.WithoutCancel(ctx), armApplyTimeout)
	defer cancel()
	if err := store.SetBundleRetired(work, bundleId); err != nil {
		return fmt.Errorf("authoring: retire bundle %q: %w", bundleId, err)
	}
	for _, c := range constructs {
		_ = store.SetConstructStatus(work, c.Id, "retired")
	}
	if deps.Registry != nil {
		live := newBundleLiveness(func(ctx context.Context, _, id string) (AuthoringBundleRow, error) {
			return store.LoadBundle(ContextWithFreshRead(ctx), id)
		})
		live.note(bundleId, false)
		for _, c := range constructs {
			live.note(c.BundleId, false) // the id as the rows spell it, which is how the entries carry it
		}
		if _, err := disarmStaleEntries(work, constructs, keep, deps, live); err != nil && deps.Logger != nil {
			// The rows are retired; what could not be checked here comes out at
			// this node's next reconcile pass.
			deps.Logger.Warn("authored bundle retired, but its runtime entries could not all be checked",
				"bundleId", bundleId, "error", err)
		}
	}
	emitAuthoredAudit(work, deps, AuthoredAuditEvent{
		Action:      AuditActionBundleRetired,
		OwnerUserId: owner,
		BundleId:    bundleId,
		Detail:      map[string]any{"constructCount": len(constructs)},
		OccurredAt:  time.Now().UTC(),
	})
	return nil
}

// constructKey is a construct's runtime identity within one owner -- kind and
// name, the key the authored registry stores it under. Version is data on the
// entry, not part of the key, which is why two versions of a bundle collide.
func constructKey(kind, name string) string {
	return kind + "\x00" + name
}

// registeredKeys is the constructKey of every construct the plan registers:
// what a superseded version's retirement must leave in place.
func (p BundleActivationPlan) registeredKeys() map[string]bool {
	keys := make(map[string]bool, len(p.Register))
	for _, c := range p.Register {
		keys[constructKey(c.Kind, c.Name)] = true
	}
	return keys
}

// RetireActiveBundle is the explicit retirement entry point (a user removing a
// capability). It flips the bundle to retired, unregisters its constructs, and
// audits. owner must be the bundle owner.
func (e *MemQLEngine) RetireActiveBundle(ctx context.Context, owner, bundleId string, deps AuthoredRuntimeDeps) error {
	return e.retireActiveBundleWithStore(ctx, &engineActivationStore{engine: e}, owner, bundleId, deps)
}

// retireActiveBundleWithStore is RetireActiveBundle over an injected store. Once
// the retire has succeeded it broadcasts authoring.disarm, so every OTHER
// replica takes the bundle out of its own authored runtime (memql#6022, F1):
// a retire used to stop the bundle on this node only, and every replica that
// had armed it at boot kept firing it.
func (e *MemQLEngine) retireActiveBundleWithStore(ctx context.Context, store ActivationStore, owner, bundleId string, deps AuthoredRuntimeDeps) error {
	// A STORED JOB IS MANAGED FROM MEMQL OS (work_stored_jobs.go), and turning
	// one off is managing it: an automation armed in MemQL OS is MemQL OS
	// work, which a call acting in a deployable does not switch. Asked first,
	// as activation asks it: no read, no lock, nothing torn down.
	if err := StoredJobRefusal(ctx); err != nil {
		return err
	}
	// The same lock as activation and every peer broadcast.
	e.arming.applying.Lock()
	defer e.arming.applying.Unlock()
	bundle, err := store.LoadBundle(ctx, bundleId)
	if err != nil {
		return fmt.Errorf("authoring: load bundle %q: %w", bundleId, err)
	}
	if bundle.Id == "" {
		return fmt.Errorf("authoring: bundle %q not found", bundleId)
	}
	// People, not spellings: the comparison activation's gate makes.
	if BareShortId(bundle.OwnerUserId) != BareShortId(owner) {
		return fmt.Errorf("authoring: actor %q cannot retire bundle owned by %q", owner, bundle.OwnerUserId)
	}
	if err := retireBundleRuntime(ctx, store, bundleId, bundle.OwnerUserId, deps, nil); err != nil {
		return err
	}
	e.publishAuthoringDisarm(bundleId, bundle.OwnerUserId)
	return nil
}

// emitAuthoredAudit sends an audit event to the sink when one is wired.
func emitAuthoredAudit(ctx context.Context, deps AuthoredRuntimeDeps, ev AuthoredAuditEvent) {
	if deps.Audit != nil {
		deps.Audit.EmitAuthoredAudit(ctx, ev)
	}
}

// engineActivationStore is the production ActivationStore over a live engine.
type engineActivationStore struct {
	engine *MemQLEngine
}

func (s *engineActivationStore) LoadBundle(ctx context.Context, bundleId string) (AuthoringBundleRow, error) {
	q := fmt.Sprintf(`query authoringBundleById(bundleId:%s)`, langparser.QuoteString(bundleId))
	res, err := s.engine.Execute(ctx, q)
	if err != nil {
		return AuthoringBundleRow{}, err
	}
	if res == nil || res.Bundle == nil || len(res.Bundle.Nodes) == 0 {
		return AuthoringBundleRow{}, nil
	}
	node := res.Bundle.Nodes[0]
	payload, err := nodePayloadJSON(node)
	if err != nil {
		return AuthoringBundleRow{}, err
	}
	row, err := parseBundleRow(node.GetId(), payload)
	if err != nil {
		return AuthoringBundleRow{}, err
	}
	if at := node.GetCreatedAt(); at != nil && at.IsValid() {
		row.CreatedAt = at.AsTime()
	}
	return row, nil
}

func (s *engineActivationStore) LoadConstructs(ctx context.Context, bundleId string) ([]AuthoringConstructRow, error) {
	q := fmt.Sprintf(`query authoringConstructsForBundle(bundleId:%s)`, langparser.QuoteString(bundleId))
	res, err := s.engine.Execute(ctx, q)
	if err != nil {
		return nil, err
	}
	if res == nil || res.Bundle == nil {
		return nil, nil
	}
	out := make([]AuthoringConstructRow, 0, len(res.Bundle.Nodes))
	for _, node := range res.Bundle.Nodes {
		payload, err := nodePayloadJSON(node)
		if err != nil {
			return nil, err
		}
		row, err := parseConstructRow(node.GetId(), payload)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, nil
}

// SetBundleActive is the gated activation's commit write. activateAuthoringBundle
// is @serverOnly, and the write guard refuses any other way to make a bundle
// read active (authoring_bundle_activation_write_guard.go), so it stamps
// internal origin, inline: this is the one call the gates stand in front of.
func (s *engineActivationStore) SetBundleActive(ctx context.Context, bundleId string) error {
	_, err := s.engine.Execute(auth.ContextWithInternalOrigin(ctx), fmt.Sprintf(`mutation activateAuthoringBundle(bundleId:%s)`, langparser.QuoteString(bundleId)))
	return err
}

func (s *engineActivationStore) SetBundleRetired(ctx context.Context, bundleId string) error {
	_, err := s.engine.Execute(ctx, fmt.Sprintf(`mutation retireAuthoringBundle(bundleId:%s)`, langparser.QuoteString(bundleId)))
	return err
}

// SetConstructStatus renders the named-argument form, as the promote path's
// write of the same mutation does. It used to hand the engine
// `setConstructStatus({...})` -- a marshalled map in the parens, the
// object-literal form the parser has refused since memql#2335 -- so every
// activation that reached this step failed at parse, and the fake store the
// orchestrator's tests drive never rendered anything to parse.
func (s *engineActivationStore) SetConstructStatus(ctx context.Context, constructId, status string) error {
	_, err := s.engine.Execute(ctx, mutationCall("setConstructStatus",
		[2]string{"constructId", constructId},
		[2]string{"status", status},
	))
	return err
}

// nodePayloadJSON renders a query result node's structpb payload as JSON bytes
// so it can decode into the typed row structs. An empty payload returns nil.
func nodePayloadJSON(node *memqlv1.MemoryNode) ([]byte, error) {
	if node == nil || node.GetPayload() == nil {
		return nil, nil
	}
	b, err := node.GetPayload().MarshalJSON()
	if err != nil {
		return nil, fmt.Errorf("authoring: marshal node payload: %w", err)
	}
	return b, nil
}
