package accounts

// approval.go -- client approval, the cluster owner's one-time action (client
// approval design,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 1): the two calls behind Accounts > Client approval.
// clientApprovalPreview answers what a run made now would do;
// clientApprovalRun runs it, once per installation, and answers what it did.
// The pass itself, its rules and its locks, is the engine's
// (component/memql/client_boundary_pass.go); this file is who may call it.
//
// # Who may call
//
// Both builtins declare @requiresCapability("execute", "app:accounts/approval")
// (dsl/accounts/builtins.memql), seeded on the owner role alone, and the engine
// refuses every other caller before a handler here runs. Each handler then
// asks two more things itself, FIRST, before anything is read:
//
//   - auth.RequirePersonSession: the owner deciding, in their own signed-in
//     session. Never inside a run, from an app session or under a badge, with
//     a personal access token, as the operator credential or the no-auth
//     shim: a run changes client accounts' owners and memberships across the
//     installation, and none of those is a person deciding that.
//   - the caller's STORED role is owner. The part is a grant, and a cluster
//     can give it to a role it authored; the role on the context is what a
//     stream or a token said, which a demotion since then does not change.
//     Neither is the cluster owner, and the row is the one that knows.
//
// The preview asks both as well, although it writes nothing: it names the
// people of every client account who would be placed, made to count or told,
// which is the cluster owner's to read before deciding.
//
// clientApprovalRun also takes confirm, which must be exactly the word run,
// so a call made by accident does nothing.
//
// # What they answer
//
// One row, {kind: "clientApproval", done, completedAt, blocked, accounts,
// inNoAccount}: the engine's plan in the words the panel reads
// (clients/os/src/apps/accounts/approvalPlan.ts). Every key is present
// whatever the plan holds, so the panel never reads an absent key as a fact.
// A person is {id, name, email}, a place that starts to count adds its role,
// an owner change that does not happen is two nulls, and completedAt is
// RFC 3339 once done and "" before.
//
// A run that found another node running it is refused in words
// (client_approval_busy), not answered as a plan: it did nothing, and a plan
// that says nothing would read as "nothing needed to change".
//
// Tests: approval_db_test.go.

import (
	"context"
	"fmt"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
)

const (
	// approvalPart is the part both builtins require, seeded on the owner role
	// alone (dsl/rbac/seeds.memql).
	approvalPart = "app:accounts/approval"
	// approvalConfirm is the one word clientApprovalRun runs on.
	approvalConfirm = "run"

	codeClientApprovalOwnerOnly   = "client_approval_owner_only"
	codeClientApprovalUnconfirmed = "client_approval_unconfirmed"
	codeClientApprovalBusy        = "client_approval_busy"
	codeClientApprovalUnavailable = "client_approval_unavailable"
)

var (
	errClientApprovalOwnerOnly   = fmt.Errorf("%s: only the cluster owner runs client approval, and your role is not the owner's", codeClientApprovalOwnerOnly)
	errClientApprovalUnconfirmed = fmt.Errorf("%s: client approval runs only when confirm is the word %s; nothing was done", codeClientApprovalUnconfirmed, approvalConfirm)
	errClientApprovalBusy        = fmt.Errorf("%s: another node is running client approval right now; nothing was done here, so look again in a moment", codeClientApprovalBusy)
)

// ClientBoundaryPass is the engine's pass, as the two builtins need it
// (memql.MemQLEngine).
type ClientBoundaryPass interface {
	PreviewClientBoundaryPass(ctx context.Context) (memql.ClientBoundaryPlan, error)
	RunClientBoundaryPass(ctx context.Context) (memql.ClientBoundaryPlan, bool, error)
	StoredRoleIsOwner(ctx context.Context, userID string) (bool, error)
}

// Approval is the client approval half of the accounts plug-in. Its field is
// named apart from the other halves' because Provider embeds them all.
type Approval struct {
	approvalPass ClientBoundaryPass
}

// NewApproval builds the half over the engine's pass. A nil pass is a node
// with no engine to run it on, and both calls say so.
func NewApproval(pass ClientBoundaryPass) *Approval {
	return &Approval{approvalPass: pass}
}

// wireApproval connects the half to the engine the plug-in was handed. A typed
// nil engine is kept out of the interface, where it would read as a pass.
func wireApproval(pctx memql.PluginContext) *Approval {
	if e, ok := pctx.Engine.(*memql.MemQLEngine); ok && e != nil {
		return NewApproval(e)
	}
	return NewApproval(nil)
}

// approvalCapabilities are the half's builtins. Nil-safe, so a Provider built
// without this half (a test harness of another half) still registers both
// names, and a call reaches a handler that answers in words.
func (a *Approval) approvalCapabilities() []memql.IntegrationCapability {
	return []memql.IntegrationCapability{
		{Name: "clientApprovalPreview", Description: "What client approval would do if it ran now, or when it was run. Writes nothing.", Handler: a.handleClientApprovalPreview},
		{Name: "clientApprovalRun", Description: "Run client approval once per installation and answer what it did.", Handler: a.handleClientApprovalRun,
			ArgsSchema: map[string]string{"confirm": "string (required) -- the word run."}},
	}
}

func (a *Approval) handleClientApprovalPreview(ctx context.Context, _ map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	if err := a.mayApprove(ctx); err != nil {
		return nil, err
	}
	plan, err := a.approvalPass.PreviewClientBoundaryPass(ctx)
	if err != nil {
		return nil, err
	}
	return approvalAnswer(plan)
}

func (a *Approval) handleClientApprovalRun(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	if err := a.mayApprove(ctx); err != nil {
		return nil, err
	}
	// Exactly the word, untrimmed: a value that only resembles it was not
	// typed to confirm this.
	if confirm, _ := args["confirm"].(string); confirm != approvalConfirm {
		return nil, errClientApprovalUnconfirmed
	}
	plan, done, err := a.approvalPass.RunClientBoundaryPass(ctx)
	if err != nil {
		return nil, err
	}
	// Not done and not blocked is another node holding the pass's lock, and
	// nothing else (RunClientBoundaryPass's contract).
	if !done && plan.Blocked == "" {
		return nil, errClientApprovalBusy
	}
	return approvalAnswer(plan)
}

// mayApprove is the handlers' own two checks (the file header), in the order a
// refusal is most useful: who is at the keyboard before what they hold.
func (a *Approval) mayApprove(ctx context.Context) error {
	if a == nil || a.approvalPass == nil {
		return fmt.Errorf("%s: this node has no engine to run client approval on", codeClientApprovalUnavailable)
	}
	userID, err := auth.RequirePersonSession(ctx)
	if err != nil {
		return err
	}
	owner, err := a.approvalPass.StoredRoleIsOwner(ctx, userID)
	if err != nil {
		// A check that could not be made is said as that, never as "not the
		// owner": the cluster owner must not read that they lost their role.
		return fmt.Errorf("%s: whether you are the cluster owner could not be read: %w", codeClientApprovalUnavailable, err)
	}
	if !owner {
		return errClientApprovalOwnerOnly
	}
	return nil
}

// approvalAnswer is the plan as one answer row (the file header's shape).
func approvalAnswer(plan memql.ClientBoundaryPlan) ([]memorynodes.MemoryNode, error) {
	completedAt := ""
	if plan.Done && !plan.CompletedAt.IsZero() {
		completedAt = plan.CompletedAt.UTC().Format(time.RFC3339Nano)
	}
	accounts := make([]map[string]any, 0, len(plan.Accounts))
	for _, account := range plan.Accounts {
		counted := make([]map[string]any, 0, len(account.Counted))
		for _, place := range account.Counted {
			p := approvalPerson(place.Person)
			p["role"] = string(place.Role)
			counted = append(counted, p)
		}
		placed := make([]map[string]any, 0, len(account.Placed))
		for _, person := range account.Placed {
			placed = append(placed, approvalPerson(person))
		}
		accounts = append(accounts, map[string]any{
			"accountId": account.AccountID,
			"name":      account.Name,
			"ownerFrom": approvalPersonOrNull(account.OwnerFrom),
			"ownerTo":   approvalPersonOrNull(account.OwnerTo),
			"counted":   counted,
			"placed":    placed,
			"told":      approvalPersonOrNull(account.Told),
		})
	}
	inNoAccount := make([]map[string]any, 0, len(plan.InNoAccount))
	for _, person := range plan.InNoAccount {
		inNoAccount = append(inNoAccount, approvalPerson(person))
	}
	n, err := node("clientApproval", map[string]any{
		"kind":        "clientApproval",
		"done":        plan.Done,
		"completedAt": completedAt,
		"blocked":     plan.Blocked,
		"accounts":    accounts,
		"inNoAccount": inNoAccount,
	})
	if err != nil {
		return nil, err
	}
	return []memorynodes.MemoryNode{n}, nil
}

func approvalPerson(p memql.ClientBoundaryPerson) map[string]any {
	return map[string]any{"id": p.ID, "name": p.Name, "email": p.Email}
}

// approvalPersonOrNull is a person, or JSON null when there is none.
func approvalPersonOrNull(p *memql.ClientBoundaryPerson) any {
	if p == nil {
		return nil
	}
	return approvalPerson(*p)
}
