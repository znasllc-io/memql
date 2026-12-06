package accounts

// The accounts plug-in: the two reads behind the Accounts app's inventory part
// (account row ownership, design record 2026-11-12, section H), the account
// export's calls (account export, design record 2026-11-12, sections F and H),
// the move calls, client approval, the cluster owner's one-time action
// (client approval design 2026-11-28, step 1; approval.go), and the people in
// no account, whom the cluster's owner places (step 4; placement.go).
//
// Registered on EVERY node type, for the reason groups is: the builtins are
// reached from whichever node serves the OS shell's stream, and gating the
// registration by build tag would make a panel's answer depend on which
// replica a browser landed on. The export RUNNER is the one agent-only part,
// started by app/accounts_export_agent.go over this same provider.

import (
	"context"
	"errors"
	"log/slog"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/env"
	"github.com/znasllc-io/memql/integrations/azureblob"
	"github.com/znasllc-io/memql/integrations/email"
)

// IntegrationName is the plug-in's registered name, for the code that looks the
// provider up. The registration below spells the same word as a literal: the
// gate that classifies every plug-in (module_taxonomy_test.go) reads the name
// off the call and cannot follow a constant.
const IntegrationName = "accounts"

func init() {
	memql.RegisterPlugin("accounts", func(pctx memql.PluginContext) (memql.IntegrationProvider, error) {
		// The same reading AccountOwnershipRunner takes (component/memql/
		// account_ownership_runner.go), which already refuses the boot on a
		// value that is not a boolean. Read here rather than asked of the
		// runner because the plug-in sees only PluginContext, and "held" is a
		// fact about this process's environment, captured once at start the
		// way the runner captures it.
		activate, err := env.NewEnvReader("MEMQL_ACCOUNT_STAMPING").OptionalBool("ACTIVATE")
		if err != nil {
			return nil, err
		}
		inv := New(pctx.BunDB, memorynodes.List, activate != nil && !*activate, pctx.Logger)
		// Whose account a bulk tool may open is the engine's rule
		// (boundary.go). All three halves share inv, so they ask the one hook;
		// with no concrete engine there is no hook, and every account is
		// refused.
		if e, ok := pctx.Engine.(*memql.MemQLEngine); ok && e != nil {
			inv.accountAccess = e.AccountBulkAccess
			// And which accounts a conflict row may name (boundary.go,
			// conflictView); with no engine, none.
			inv.conflictAccounts = e.ConflictAccountsShown
		}
		return &Provider{Integration: inv, Exports: wireExports(inv, pctx), Moves: wireMoves(inv, pctx), Approval: wireApproval(pctx), Notices: wireNotices(pctx), Placement: wirePlacement(pctx)}, nil
	})
}

// New builds the integration. db is resolved on every call because the
// database connects (and reconnects) after plug-ins are built; concepts is the
// concept registry's lister, a parameter so a test can name the concepts that
// declare an account form without loading the whole tree.
func New(db func() *bun.DB, concepts func() []*memorynodes.Concept, held bool, logger *slog.Logger) *Integration {
	if logger == nil {
		logger = slog.Default()
	}
	return &Integration{
		db: db, concepts: concepts, held: held, logger: logger,
		inventoryDeadline: inventoryDeadline, totalsDeadline: totalsDeadline,
	}
}

// Provider is what the plug-in registers: the inventory's Integration and the
// export half under the one name, so every `integration.accounts.<name>`
// executor reaches its handler. The download route and the agent's runner find
// it with engine.IntegrationByName(IntegrationName) and use its Exports.
type Provider struct {
	*Integration
	*Exports
	*Moves    // the move calls (move_builtins.go)
	*Approval // client approval, the cluster owner's one-time action (approval.go)
	// The pass that sends the account notices (notices.go), and the preview
	// of an owner change, which words them (owner_change_preview.go).
	*Notices
	*Placement // the people in no account, placed by the cluster's owner (placement.go)
}

// Capabilities implements memql.IntegrationProvider: every half's, each behind
// inMemQLOSOnly. The guard is put on HERE, over the finished list, so a call a
// half adds later is behind it without anybody remembering to ask.
func (p *Provider) Capabilities() []memql.IntegrationCapability {
	all := append(append(append(append(append(append(p.Integration.Capabilities(), p.Exports.exportCapabilities()...), p.Moves.moveCapabilities()...), p.Approval.approvalCapabilities()...), p.Notices.noticeCapabilities()...), p.Notices.ownerChangeCapabilities()...), p.Placement.placementCapabilities()...)
	for i := range all {
		all[i].Handler = inMemQLOSOnly(all[i].Handler)
	}
	return all
}

// errAccountsInMemQLOS is what a call acting in a deployable is told by every
// call of this plug-in.
var errAccountsInMemQLOS = errors.New("Accounts are administered from MemQL OS, and this session is for a deployable. Open MemQL OS to do this.")

// accountsHandler is the shape of a capability's handler.
type accountsHandler = func(context.Context, map[string]any, int) ([]memorynodes.MemoryNode, error)

// inMemQLOSOnly refuses a call acting in a deployable's Work destination
// before its handler runs.
//
// WHY THE WHOLE PLUG-IN, READS INCLUDED. Work is kept apart by destination:
// MemQL OS, and each installed deployable. These tools administer an account's
// rows in bulk and read and write them directly, with the part and the account
// as their wall and no per-row admission (move_builtins.go, export_run.go), so
// they reach an account's work in EVERY destination: the Data tab lists a
// goal's display fields wherever it is kept, an export carries all of it, and
// a move changes the account of a row kept anywhere. That is what
// administering an account means, and it is a MemQL OS act. From a session
// for a deployable the same reads would show that page another destination's
// work, which is the one thing destinations exist to prevent.
//
// The acts that write are a person's decision and ask
// auth.RequirePersonSession, which refuses a deployable's session too; this
// guard is what covers the reads and the previews, which ask only for the
// part, and it holds for a call added later.
//
// It reads where the ACTOR stands. The cluster acting for itself (the pass
// that sends the account notices) stands in no deployable and is not refused.
//
// WHAT IS DECIDED, NOT OVERLOOKED: from MemQL OS these tools do cover a
// deployable's work. An export is everything the account holds, with each
// row's destination stamp kept in its payload, and a move changes whose a row
// is and never where it is kept (pinned in export_run_db_test.go and
// component/memql account_move_db_test.go).
func inMemQLOSOnly(h accountsHandler) accountsHandler {
	return func(ctx context.Context, args map[string]any, limit int) ([]memorynodes.MemoryNode, error) {
		if ac, ok := auth.AccessFromContext(ctx); ok && ac != nil && ac.WorkScope != "" {
			return nil, errAccountsInMemQLOS
		}
		return h(ctx, args, limit)
	}
}

// engineWithIntegrations is the concrete engine's registry accessor, which the
// email sender is resolved through at send time.
type engineWithIntegrations interface {
	Integrations() *memql.IntegrationRegistry
}

// wireExports connects the export half to the engine. Every seam it cannot
// fill stays nil, and readiness reads a nil seam as a condition not met.
func wireExports(inv *Integration, pctx memql.PluginContext) *Exports {
	var engine Executor
	if pctx.Engine != nil {
		engine = pctx.Engine
	}
	x := NewExports(inv, engine, pctx.Logger)
	if e, ok := pctx.Engine.(*memql.MemQLEngine); ok && e != nil {
		x.assignmentStates = e.AccountAssignmentStates
	}
	x.followPending = memql.AccountFollowPending
	x.undeclared = memql.UndeclaredAccountConcepts
	x.blobs = lazyBlobs(func() (ExportBlobs, error) {
		u, err := azureblob.New(context.Background())
		if err != nil {
			return nil, err
		}
		return u.AccountExports(), nil
	})
	var registry engineWithIntegrations
	if r, ok := pctx.Engine.(engineWithIntegrations); ok {
		registry = r
	}
	x.notifyOwners = newOwnerNotice(activeOwnerEmails(engine), func() email.Sender {
		if registry == nil || registry.Integrations() == nil {
			return nil
		}
		emailInt, _ := registry.Integrations().Provider("email").(*email.Integration)
		if emailInt == nil {
			return nil
		}
		return emailInt.SenderAccess()
	}, x.logger)
	x.SetExportWork(newExportWork(x, pctx).Work())
	return x
}
