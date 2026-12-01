package emailrules

// integration.go -- the three DSL-callable operations, and how this package
// gets the two things a plug-in context cannot give it.
//
// `PluginContext` carries the ENGINE INTERFACE, which is enough for reads and
// writes and not enough for activation: `ActivateApprovedBundle` is a method on
// the concrete *MemQLEngine, and `AuthoredRuntimeDeps` is assembled from the
// live App's registry, scheduler hooks, catalog promoter and audit sink. So the
// plug-in registers itself the ordinary way and the App hands it those two
// through `Bind`, once, during the same phase that stands the authored runtime
// up.
//
// Until Bind has happened, `activate` and `retire` REFUSE with a sentence
// naming the reason rather than nil-panicking or silently doing nothing. A node
// type that does not run the authored runtime is a legitimate place for that
// refusal to be the permanent answer.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/automations"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
)

// IntegrationName is the DSL-visible namespace: integration.emailrules.*
const IntegrationName = "emailrules"

var (
	bindMu     sync.RWMutex
	boundEng   ActivationEngine
	boundDeps  func() memql.AuthoredRuntimeDeps
	boundSince time.Time
)

// Bind hands this package the concrete engine and the authored-runtime deps.
// Called once from the App during the engine phase, right after the authored
// runtime exists. Idempotent; a second call replaces the first, which is what a
// test that stands two engines up needs.
//
// The same handoff registers, on an engine that takes one, the listener that
// marks a rule paused when this node records its breaker's pause
// (breaker_pause.go). It is registered by name, so binding again replaces it.
//
// And, on an engine that reads a row's account and takes the authored
// automations' account resolvers (accountResolverEngine), the answer to which
// account a rule's generated automation acts for (ruleBundleAccount): the
// engine's trigger gate hands a judged author's automation a client's row only
// when the author may read it or it is the automation's own account's, and a
// rule's bundle records its author's account, not the rule's. Registered by
// name too. An engine that does not implement both (this package's unit-test
// engines) registers nothing.
func Bind(engine ActivationEngine, deps func() memql.AuthoredRuntimeDeps) {
	bindMu.Lock()
	boundEng, boundDeps, boundSince = engine, deps, time.Now().UTC()
	bindMu.Unlock()
	if r, ok := engine.(pauseListenerEngine); ok {
		r.SetAuthoredPauseListener(IntegrationName, func(ctx context.Context, owner, bundleID string) error {
			return recordBreakerPause(ctx, engine, owner, bundleID)
		})
	}
	if r, ok := engine.(accountResolverEngine); ok {
		r.SetAuthoredAccountResolver(IntegrationName, func(ctx context.Context, owner, bundleID string) (string, bool) {
			return ruleBundleAccount(ctx, engine, r, owner, bundleID)
		})
	}
}

// ruleAccountReader is an engine that reads the account a row records itself,
// never as the caller (memql's RecordedAccountOfRow). The live engine does,
// directly as the plug-in context's engine and through EngineAdapter.
type ruleAccountReader interface {
	RecordedAccountOfRow(ctx context.Context, concept, id string) (account string, found bool, err error)
}

// accountResolverEngine is an engine that also takes the authored automations'
// account resolvers. The live engine does, through EngineAdapter.
type accountResolverEngine interface {
	ruleAccountReader
	SetAuthoredAccountResolver(name string, resolver memql.AuthoredAccountResolver)
}

// RecordedAccountOfRow reads the account a row records on the live engine.
func (a EngineAdapter) RecordedAccountOfRow(ctx context.Context, concept, id string) (string, bool, error) {
	return a.Engine.RecordedAccountOfRow(ctx, concept, id)
}

// SetAuthoredAccountResolver hands the live engine an account resolver.
func (a EngineAdapter) SetAuthoredAccountResolver(name string, resolver memql.AuthoredAccountResolver) {
	a.Engine.SetAuthoredAccountResolver(name, resolver)
}

// ruleBundleAccount is the account an email rule's generated automation acts
// for: the account its rule's row records, for the automation armed from
// bundleID and run as owner. ok is false for a bundle that is not a rule's,
// and for a rule that cannot be traced or read, so the engine falls back to
// the account the bundle records, which is its author's: a read that fails
// never opens a client's rows to the automation.
//
// The bundle is read as its owner, whose own row it is, and is traced to its
// rule by the dry-run report only an activation by the rule's owner writes
// (Store.RuleOfBundle). The rule's account is the engine's own read
// (RecordedAccountOfRow), because the owner may be outside the account the
// rule belongs to, and is the server's own word for it. "" with ok true is a
// rule that records no account, or no longer exists: its automation belongs to
// no account, and is handed only what its author may read.
func ruleBundleAccount(ctx context.Context, engine Engine, accounts ruleAccountReader, owner, bundleID string) (string, bool) {
	if !strings.HasPrefix(memql.BareShortId(bundleID), ruleBundlePrefix) || strings.TrimSpace(owner) == "" {
		return "", false
	}
	ruleID, _, ok, err := NewStore(engine).RuleOfBundle(memql.ContextWithFreshRead(auth.ContextWithUserActor(ctx, owner)), bundleID)
	if err != nil || !ok {
		return "", false
	}
	account, _, err := accounts.RecordedAccountOfRow(ctx, RuleConcept, ruleID)
	if err != nil {
		return "", false
	}
	return account, true
}

func bound() (ActivationEngine, func() memql.AuthoredRuntimeDeps, bool) {
	bindMu.RLock()
	defer bindMu.RUnlock()
	return boundEng, boundDeps, boundEng != nil && boundDeps != nil
}

func init() {
	memql.RegisterPlugin(IntegrationName, func(pctx memql.PluginContext) (memql.IntegrationProvider, error) {
		i := &Integration{
			engine: pluginEngine{pctx.Engine},
			logger: pctx.Logger,
			gate:   newFiringGate(firingGateDB(pctx), pctx.Logger),
		}
		i.members = newMembershipGate(pctx.GateDB)
		i.claim, i.release = newFirstFireClaims(pctx.BunDB, pctx.Logger)
		// The node's engine reads a rule's account for its firing's mark
		// (fire.go). An engine that cannot leaves the firing unmarked.
		if reader, ok := pctx.Engine.(ruleAccountReader); ok {
			i.accounts = reader
		}
		return i, nil
	})
}

// firingGateDB resolves the handle the firing gate locks on: the DIRECT
// endpoint, so a wait for a rule's lock queues on a connection the bulk traffic
// does not use, and the main pool on a node that has no direct endpoint. The
// lock is transaction-scoped, so it holds behind a transaction pooler too.
func firingGateDB(pctx memql.PluginContext) func() *bun.DB {
	if pctx.DirectBunDB != nil {
		return pctx.DirectBunDB
	}
	return pctx.BunDB
}

// firstFireClaimName namespaces a created rule's claims in the execution-claim
// table; the row's id is the dedup key.
const firstFireClaimName = "emailrules.firstFire:"

// newFirstFireClaim is a created rule's once-per-row claim: a row in
// automation_execution_claims, the table the automation cluster guard makes
// event-triggered automations exactly-once with. Its primary key is the
// serialisation point -- one insert wins, on any replica, with no local state
// -- and the STRICT claimer refuses rather than fails open when the database
// cannot record it: a created rule that cannot prove it is first does not
// send.
//
// The guard prunes claims after its retention window, and that is enough:
// once the row exists, no later write is its first version, so the trigger
// never fires for it again. The claim only has to outlive the race between two
// writes creating the same row.
func newFirstFireClaims(db func() *bun.DB, logger *slog.Logger) (FirstFireClaim, FirstFireRelease) {
	if db == nil {
		return nil, nil
	}
	var guardLogger automations.Logger
	if logger != nil {
		guardLogger = logger
	}
	claimer := automations.NewClusterExecutionGuard(db, guardLogger).StrictClaimer()
	claim := func(ctx context.Context, ruleID, rowID string) bool {
		return claimer.ClaimWithTTL(ctx, firstFireClaimName+ruleID, rowID, 0)
	}
	// Given back only for a firing that attempted nothing (the cluster's lock was
	// busy): the row's claim must outlive every firing that began a send.
	release := func(ctx context.Context, ruleID, rowID string) {
		claimer.Release(ctx, firstFireClaimName+ruleID, rowID)
	}
	return claim, release
}

// pluginEngine adapts the plug-in surface to the Execute shape this package
// reads through. The two differ only in the concrete result type -- the
// plug-in context hands back *memql.ExecuteResult while the concrete engine
// hands back `any` -- and MaterializeRows takes either. One adapter here beats
// two spellings of every read.
type pluginEngine struct{ inner memql.IntegrationEngineAccess }

func (p pluginEngine) Execute(ctx context.Context, query string) (any, error) {
	return p.inner.Execute(ctx, query)
}

// Integration is the provider the engine registers.
type Integration struct {
	engine  Engine
	logger  *slog.Logger
	claim   FirstFireClaim
	release FirstFireRelease
	gate    FiringGate
	members MembershipGate
	// accounts reads a rule's account as the engine, for the mark on its
	// firing (fire.go); nil marks nothing.
	accounts ruleAccountReader
}

// firer is the Firer this node's fire builtin runs: the created rule's
// once-per-row claim and the firing gate, both wired from the node's database,
// and the engine's own read of the rule's account (ruleAccount), which marks
// the rule's own firing as work for that account.
func (i *Integration) firer() *Firer {
	return NewFirer(i.engine).WithFirstFireClaim(i.claim).WithFirstFireRelease(i.release).WithFiringGate(i.gate).WithMembershipGate(i.members).WithRuleAccount(i.ruleAccount())
}

// ruleAccount is the Firer's reader of a rule's account: one row per firing,
// read by the engine and never as the firing's actor (RecordedAccountOfRow).
// nil when the node's engine cannot read it. A read that failed is said at
// Warn here, and the firing goes on unmarked, as before the client boundary.
func (i *Integration) ruleAccount() RuleAccount {
	if i.accounts == nil {
		return nil
	}
	return func(ctx context.Context, ruleID string) (string, error) {
		account, _, err := i.accounts.RecordedAccountOfRow(ctx, RuleConcept, ruleID)
		if err != nil && i.logger != nil {
			i.logger.Warn("email rule fires unmarked: its account could not be read, so it fires as its author alone and an author outside the rule's account reads it as gone",
				"rule", ruleID, "error", err)
		}
		return account, err
	}
}

func (i *Integration) IntegrationName() string { return IntegrationName }

func (i *Integration) Capabilities() []memql.IntegrationCapability {
	return []memql.IntegrationCapability{
		{
			Name: "activate",
			Description: "Generate an event-email rule's automation construct and arm it immediately. " +
				"Owner or developer only: it authors an automation that sends mail on this cluster's behalf.",
			Handler: i.handleActivate,
			ArgsSchema: map[string]string{
				"emailRuleId": "string (required) - the rule to generate and arm",
			},
		},
		{
			Name: "retire",
			Description: "Retire an event-email rule's generated construct. The rule row survives with its history; " +
				"only the automation stops firing.",
			Handler: i.handleRetire,
			ArgsSchema: map[string]string{
				"emailRuleId": "string (required) - the rule whose construct should be retired",
			},
		},
		{
			Name: "fire",
			Description: "Run one event-email rule against one triggering row. The generated automation's only step; " +
				"not a client-callable operation.",
			Handler: i.handleFire,
			ArgsSchema: map[string]string{
				"emailRuleId": "string (required) - the rule that fired",
				"nodeId":      "string - the triggering row's id",
				"event":       "object - the triggering event envelope",
			},
		},
	}
}

func (i *Integration) handleActivate(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	engine, deps, ok := bound()
	if !ok {
		return nil, fmt.Errorf("emailrules.activate: the authored runtime is not wired on this node, so a rule cannot be armed here")
	}
	ruleID := strings.TrimSpace(argString(args, "emailRuleId"))
	if ruleID == "" {
		return nil, fmt.Errorf("emailrules.activate: emailRuleId is required")
	}
	owner := callerUserID(ctx)
	res, err := NewActivator(engine, deps).Activate(ctx, owner, ruleID)
	if err != nil {
		return nil, err
	}
	return resultNode("emailRuleActivated", map[string]any{
		"emailRuleId":   res.RuleID,
		"status":        res.Status,
		"bundleId":      res.BundleID,
		"constructName": res.ConstructName,
		"lane":          res.Lane,
	})
}

func (i *Integration) handleRetire(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	engine, deps, ok := bound()
	if !ok {
		return nil, fmt.Errorf("emailrules.retire: the authored runtime is not wired on this node, so a rule cannot be retired here")
	}
	ruleID := strings.TrimSpace(argString(args, "emailRuleId"))
	if ruleID == "" {
		return nil, fmt.Errorf("emailrules.retire: emailRuleId is required")
	}
	res, err := NewActivator(engine, deps).Retire(ctx, callerUserID(ctx), ruleID)
	if err != nil {
		return nil, err
	}
	return resultNode("emailRuleRetired", map[string]any{
		"emailRuleId": res.RuleID,
		"status":      res.Status,
	})
}

func (i *Integration) handleFire(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	ruleID := strings.TrimSpace(argString(args, "emailRuleId"))
	if ruleID == "" {
		return nil, fmt.Errorf("emailrules.fire: emailRuleId is required")
	}
	event, _ := args["event"].(map[string]any)
	out, err := i.firer().Fire(ctx, ruleID, strings.TrimSpace(argString(args, "nodeId")), event)
	if err != nil {
		return nil, err
	}
	if i.logger != nil && len(out.Refusals) > 0 {
		i.logger.Warn("email rule fired with refusals",
			"rule", out.RuleID, "lane", out.Lane, "sent", out.Sent, "busy", out.Busy, "refusals", out.Refusals)
	}
	return resultNode("emailRuleFired", map[string]any{
		"emailRuleId": out.RuleID,
		"lane":        out.Lane,
		"recipients":  out.Recipients,
		"sent":        out.Sent,
		"skipped":     out.Skipped,
		"refusals":    out.Refusals,
		"duplicate":   out.Duplicate,
		"busy":        out.Busy,
	})
}

func argString(args map[string]any, key string) string {
	if v, ok := args[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
		if v != nil {
			return fmt.Sprint(v)
		}
	}
	return ""
}

func callerUserID(ctx context.Context) string {
	if ac, ok := auth.AccessFromContext(ctx); ok && ac != nil {
		return strings.TrimSpace(ac.UserId)
	}
	return ""
}

// resultNode wraps a reply as the synthetic node the builtin surface returns.
// The concept id is deliberately outside the v{major}:{domain}:{entity} grammar
// -- it is a reply, not a row, and giving it a row-shaped id would put it in
// reach of things that walk concepts.
func resultNode(kind string, payload map[string]any) ([]memorynodes.MemoryNode, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("emailrules: marshal result: %w", err)
	}
	return []memorynodes.MemoryNode{{
		ID:        kind,
		Concept:   "integration:emailrules:" + kind,
		Type:      memorynodes.NodeTypeObject,
		CreatedAt: time.Now().UTC(),
		Payload:   body,
	}}, nil
}

var _ = boundSince

// membershipLockPrefix is campaigns' newsletterLock("audience", id): the key the
// operator's add, the signup form and the import hold while they add a person, so
// an enrolment made here cannot race one of them into two rows for one address.
const membershipLockPrefix = "campaign-newsletter:audience:"

// newMembershipGate is nil when the node has no write-gate pool.
func newMembershipGate(database func() *sql.DB) MembershipGate {
	if database == nil {
		return nil
	}
	return func(ctx context.Context, audienceID string) (func(), error) {
		db, err := memql.ResolveWriteGatePool(database, "email rule enrolment", "pass PluginContext.GateDB")
		if err != nil {
			return nil, err
		}
		hold, err := memql.AcquireGateHold(context.WithoutCancel(ctx), db, 0, membershipLockPrefix+memql.BareShortId(audienceID))
		if err != nil {
			return nil, err
		}
		return hold.Release, nil
	}
}
