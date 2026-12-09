package memql

// `@requiresCapability("<verb>", "<resource>")` -- THE SIBLING OF
// `@requiresRank` (epic memql#5166, decision D11).
//
// A RANK IS A FLOOR AND A CAPABILITY IS A GRANT, and the distinction is the
// whole reason this exists beside requires_rank.go rather than inside it.
// "developer and above" is a statement about the ladder and stays true however
// the cluster's roles are edited; "holds update on principal" is a statement
// about what a role was given, and a cluster may hold one without the other --
// developer ranks 300 above admin's 200 and holds strictly fewer principal
// verbs, so the two questions have opposite answers on the pair that matters
// most.
//
// WHAT IT REPLACES, and why the replacement is not a rename. The migrated
// constructs were gated by `requiresAdmin`, `requiresOwnerOrAdmin` and
// `requiresDeveloperOrAbove` -- specs comparing the actor's role STRING against
// one or three literals. Three problems, each of which this annotation removes:
//
//   - a slug comparison cannot see a custom role at all. `role == "admin"` is
//     false for a rank-250 role holding every principal verb, so every custom
//     role was refused every surface those specs gated, whatever it held.
//   - the names went stale silently. `requiresDeveloperOrAbove` reads as a
//     floor and IS a three-value set; its own comment says the name "predates
//     the ladder flip and reads a rung too high".
//   - a misspelled spec name is a missing conjunct nothing notices, while a
//     misspelled resource here refuses BOOT. That is the O2 argument
//     @requiresRank already made, applied to the other half of the model.
//
// IT GATES WHO MAY CALL, NEVER WHICH ROWS COME BACK. @rowAuthz keeps that job,
// exactly as it does beside @requiresRank.

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
)

// CodeCapabilityNotHeld is the STABLE CODE a capability refusal carries, and
// it leads the refusal's sentence as `<code>: <detail>` -- the same shape
// component/packages' Refusal.Error() writes, and the one the MemQL OS reads
// a code out of (clients/os/src/apps/deployables/packages/actions.ts,
// `describe`). The OS hides a control whose part the effective set does not
// hold; a call that reaches the engine anyway -- a stale shell, a grant
// revoked mid-session, a deep link -- is refused here, and the code is what
// lets the shell print its copy beside the control rather than the neutral
// "something refused this" heading (epic memql#5289, task memql#5305). The
// detail after the code is unchanged: it names the requirement and the
// caller's role and nothing else, for the reasons the refusal below states.
const CodeCapabilityNotHeld = "capability_not_held"

// CapabilityRequirement is one (verb, resource) pair a construct requires.
//
// The zero value means "no requirement", which is what nearly every construct
// carries -- so the emptiness test is `Verb == "" && Resource == ""` and a
// HALF-filled value is a load error rather than a weaker requirement. The
// parser stores @requiresCapability's arguments as a list, so a one-argument
// form is exactly what a typo produces, and reading it as half a requirement
// would gate on nothing while still looking like a gate.
type CapabilityRequirement struct {
	Verb     string
	Resource string
}

// declared reports whether a requirement was stated at all.
func (r CapabilityRequirement) declared() bool {
	return strings.TrimSpace(r.Verb) != "" || strings.TrimSpace(r.Resource) != ""
}

// complete reports whether both halves are present.
func (r CapabilityRequirement) complete() bool {
	return strings.TrimSpace(r.Verb) != "" && strings.TrimSpace(r.Resource) != ""
}

func (r CapabilityRequirement) String() string {
	return r.Verb + " on " + r.Resource
}

// refuseBelowRequiredCapability enforces a construct's `@requiresCapability`.
//
// FAILS CLOSED IN BOTH UNRESOLVABLE DIRECTIONS, exactly as its rank sibling
// does. A caller whose role holds nothing is refused; a requirement that is
// half-declared is refused for EVERYONE rather than treated as no requirement,
// which would be a gate that admits the whole cluster. The load-time check
// below is what makes the second case unreachable in a booted engine -- this is
// its runtime backstop, not a duplicate of it.
func (e *MemQLEngine) refuseBelowRequiredCapability(ctx context.Context, fn *Function, name string, arguments ...map[string]any) error {
	// A speech worker's credential is judged by its own pin BEFORE anything a person's role
	// could answer (calls_worker_pin.go): off its three constructs it is refused even where
	// the construct declares no requirement at all, and on them it is admitted here and
	// judged by the handler. Ahead of the internal-origin pass below, because a worker is
	// no trusted server code and the handlers' own internal-origin reads must not widen it.
	if admitted, err := refuseCallsWorkerOffSurface(ctx, fn, name); err != nil {
		return err
	} else if admitted {
		return nil
	}
	if fn == nil {
		return nil
	}
	required := fn.RequiresCapability
	if !required.declared() {
		return nil
	}
	// INTERNAL ORIGIN passes, for the reason it passes the rank gate and the
	// @serverOnly gate: trusted server-side Go stamped for one call is not a
	// principal, and these rules govern principals. An automation that must
	// call a gated construct on a user's behalf stamps origin exactly as it
	// does for @serverOnly.
	if auth.OriginFromContext(ctx).IsInternal() {
		return nil
	}
	if !required.complete() {
		return fmt.Errorf(
			"%q declares @requiresCapability(%q, %q), which is half a requirement. "+
				"Refusing the call rather than treating an incomplete grant as no grant, "+
				"which would admit every caller (epic memql#5166)",
			name, required.Verb, required.Resource)
	}
	if e != nil && e.functions != nil {
		actual, _ := e.functions.Get(name)
		if personalSourceBuiltin(actual) || personalSourceQuery(actual) {
			verb, resource := personalSourceRequirement(actual.Name)
			if required.Verb == verb && required.Resource == resource {
				if e.personalSourceCapable(ctx, verb, resource) {
					return nil
				}
				return fmt.Errorf("%s: %q is not available for the caller's personal sources", CodeCapabilityNotHeld, name)
			}
		}
	}
	if len(arguments) != 0 {
		if handled, err := e.refuseOrganizationActionCapability(ctx, fn, arguments[0]); handled {
			return err
		}
	}
	// THE ACTOR-SHAPED QUESTION (epic memql#5296): the subject is the verified
	// caller plus their memoised memberships, and CapableFor overlays the
	// actor's group and user grants on the role catalog's answer. A person
	// handed an app their role lacks is admitted here; a person barred from
	// one their role holds is refused here.
	subject, ok := e.subjectFor(ctx)
	if !ok {
		return fmt.Errorf(
			"%q requires the %s capability and this call carries no caller identity",
			name, required)
	}
	if auth.CapableFor(ctx, subject, required.Verb, required.Resource) {
		return nil
	}
	// The refusal names the requirement and the caller's own role, because the
	// person reading it is usually an operator wondering why a screen is empty.
	// It does NOT name who could do it: that is a directory disclosure on a
	// refusal path, and the rank sibling follows the same rule. Nor does it say
	// which level refused -- a deny is a decision about a person, and naming it
	// on the refusal path would tell them somebody singled them out.
	return fmt.Errorf(
		"%s: %q requires the %s capability; the caller (role %q) does not hold it",
		CodeCapabilityNotHeld, name, required, string(subject.Role))
}

// refusePlanBelowRequiredCapability enforces every requirement a plan
// collected.
//
// BOTH HALVES, NOT ONE. A requirement enforced only on the direct call is
// bypassed by a query that EXPANDS the gated construct, which is the hole
// refusePlanBelowRequiredRank exists to close for ranks. Sorted, so a query
// expanding two gated constructs names the same one in its refusal every time.
func (e *MemQLEngine) refusePlanBelowRequiredCapability(ctx context.Context, plan *QueryPlan) error {
	if plan == nil || len(plan.RequiredCapabilities) == 0 {
		return nil
	}
	names := make([]string, 0, len(plan.RequiredCapabilities))
	for name := range plan.RequiredCapabilities {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fn := &Function{RequiresCapability: plan.RequiredCapabilities[name]}
		// A target-bound builtin enforces this declaration again at execution,
		// where its evaluated arguments identify the authoritative target.
		if e != nil && e.functions != nil {
			actual, _ := e.functions.Get(name)
			if actual != nil && actual.FunctionKind == "builtin" {
				if concept, _ := organizationCapabilityTarget(actual); concept != "" {
					continue
				}
			}
		}
		if err := e.refuseBelowRequiredCapability(ctx, fn, name); err != nil {
			return err
		}
	}
	return nil
}

// refuseBuiltinBelowRequiredCapability is the builtin entry point's half of
// refuseBelowRequiredCapability: resolve the construct the call will run and
// enforce what IT declares.
//
// FAILS CLOSED ON A NAME IT CANNOT RESOLVE. The construct judged is the one the
// call resolved to (expr.Construct, its registry key) or, for a call that was
// not resolved through the registry, the one construct its name resolves to
// (exactly, or through a builtin's @alias). A name that resolves to nothing, or
// to more than one construct, is refused: requirements belong to a construct,
// and a gate that cannot say which construct runs cannot say whose
// requirements apply. So is a construct whose executor is not the one the call
// dispatches to -- the requirements judged must be those of what runs. The
// engine's own introspection builtins (`concepts`, `functions`, `help`) are
// registered constructs and resolve like any other.
//
// @serverOnly is judged here too: this is the one seam every builtin execution
// crosses, including a top-level call parsed without the function validator.
func (e *MemQLEngine) refuseBuiltinBelowRequiredCapability(ctx context.Context, expr *BuiltinFunctionExpression) error {
	if expr == nil {
		return fmt.Errorf("builtin call is nil")
	}
	fn, key, err := e.resolveBuiltinConstruct(expr)
	if err != nil {
		return err
	}
	if fn.ServerOnly && !auth.OriginFromContext(ctx).IsInternal() {
		return fmt.Errorf("function %q is server-only and cannot be called by a client", key)
	}
	return e.refuseBelowRequiredCapability(ctx, fn, key, expr.Args)
}

// resolveBuiltinConstruct answers the one construct a builtin call runs, and
// the registry key it is held under, or the refusal that says why there is no
// one construct.
func (e *MemQLEngine) resolveBuiltinConstruct(expr *BuiltinFunctionExpression) (*Function, string, error) {
	name := strings.TrimSpace(expr.Name)
	if e == nil || e.functions == nil {
		return nil, "", fmt.Errorf("builtin %q cannot be checked: no function registry is loaded, so the construct it runs is unknown", name)
	}
	var fn *Function
	if key := strings.TrimSpace(expr.Construct); key != "" {
		found, ok := e.functions.Lookup(key)
		if !ok || found == nil || BuiltinConstructKey(found) != key {
			return nil, "", fmt.Errorf("builtin %q resolved to %q, which is not a registered construct; refusing a call whose requirements cannot be read", name, key)
		}
		fn = found
	} else {
		if name == "" {
			return nil, "", fmt.Errorf("builtin call names no construct")
		}
		if held := namespacesDeclaring(e.functions, name); len(held) > 1 {
			return nil, "", fmt.Errorf("refusing builtin %q: the name is declared in %d namespaces (%s), so the construct this call runs is not one construct -- name it as <namespace>.%s",
				name, len(held), strings.Join(held, ", "), name)
		}
		found, ok := e.lookupBuiltinFunction(name)
		if !ok || found == nil {
			return nil, "", fmt.Errorf("builtin %q is not a registered construct; refusing a call whose requirements cannot be read", name)
		}
		fn = found
	}
	if !fn.IsBuiltin() {
		return nil, "", fmt.Errorf("%q is not a builtin", BuiltinConstructKey(fn))
	}
	if exec := strings.TrimSpace(expr.Executor); exec != "" && !strings.EqualFold(exec, strings.TrimSpace(fn.Executor)) {
		return nil, "", fmt.Errorf("builtin %q dispatches to executor %q, but the construct it resolved to (%s) binds %q; refusing a call whose requirements are not those of what runs",
			name, exec, BuiltinConstructKey(fn), fn.Executor)
	}
	return fn, BuiltinConstructKey(fn), nil
}

// namespacesDeclaring lists the registry keys holding the bare name, sorted.
func namespacesDeclaring(fns *FunctionRegistry, bare string) []string {
	if fns == nil || strings.Contains(bare, constructKeySeparator) {
		return nil
	}
	var out []string
	for _, key := range fns.Names() {
		if _, name := SplitConstructKey(key); name == bare {
			out = append(out, key)
		}
	}
	return out
}

// validateRequiresCapabilitySlugs is the LOAD-time half: every declared
// requirement must name one of the five verbs and a resource this cluster's
// catalog knows.
//
// THIS IS THE REASON D11 CHOSE THE ANNOTATION over a spec conjunct, and it is
// the same argument O2 made for @requiresRank. A misspelled spec name is a
// missing conjunct nothing notices; a misspelled resource here refuses boot,
// with the list in the message so the author does not have to grep the seeds
// for it.
//
// THE RESOURCE VOCABULARY IS OPEN BY DESIGN, which is why the known set is read
// from the CATALOG when one is readable and from the engine's own constants
// otherwise. v1:rbac:capability documents resourceType as "an open string (not
// a closed enum) so product layers can introduce their own resource kinds
// without an engine change" -- so a product bundle that seeds a `campaign`
// resource and gates a construct on it must load, and it does, as soon as its
// seeds are readable. On a FIRST boot, where the catalog is being seeded by the
// very startup this validates, the core constants answer -- which is exactly
// the shape validateRequiresRankSlugs already uses for the base ladder.
func (e *MemQLEngine) validateRequiresCapabilitySlugs(ctx context.Context, fns *FunctionRegistry) []error {
	if fns == nil {
		return nil
	}
	verbs := knownVerbs()
	resources := e.knownResources(ctx)

	var problems []error
	names := make([]string, 0)
	byName := map[string]*Function{}
	fns.Range(func(name string, fn *Function) bool {
		if fn != nil && fn.RequiresCapability.declared() {
			names = append(names, name)
			byName[name] = fn
		}
		return true
	})
	// Sorted so a boot failure names the same construct every time; map order
	// would make one broken declaration look like a flaky build.
	sort.Strings(names)
	for _, name := range names {
		required := byName[name].RequiresCapability
		if !required.complete() {
			problems = append(problems, fmt.Errorf(
				"%s declares @requiresCapability(%q, %q), which is half a requirement. "+
					"It takes exactly two arguments -- a verb and a resource -- and an "+
					"incomplete one would gate on nothing while still reading like a gate. "+
					"Verbs: %s. Resources: %s",
				name, required.Verb, required.Resource,
				strings.Join(verbs, ", "), strings.Join(resources, ", ")))
			continue
		}
		if !vocabularyHas(verbs, strings.TrimSpace(required.Verb)) {
			problems = append(problems, fmt.Errorf(
				"%s declares @requiresCapability(%q, ...), which is not one of the five verbs. "+
					"The verb set is CLOSED and uniform across every resource. Verbs: %s",
				name, required.Verb, strings.Join(verbs, ", ")))
			continue
		}
		if !vocabularyHas(resources, strings.TrimSpace(required.Resource)) {
			problems = append(problems, fmt.Errorf(
				"%s declares @requiresCapability(..., %q), which names no resource any role in "+
					"this cluster holds a grant on. A requirement no role can satisfy refuses "+
					"every caller, so this refuses to load rather than gating a surface into "+
					"silence. Resources: %s",
				name, required.Resource, strings.Join(resources, ", ")))
		}
	}
	return problems
}

// knownVerbs is the closed five, sorted for a stable diagnostic.
func knownVerbs() []string {
	out := []string{
		auth.VerbCreate, auth.VerbDelete, auth.VerbExecute, auth.VerbRead, auth.VerbUpdate,
	}
	sort.Strings(out)
	return out
}

// knownResources reads the resource kinds any role holds a grant on.
//
// THREE SOURCES, UNIONED. The seed DECLARATIONS the tree loads (e.seeds, read
// before this check runs at Init); the installed CATALOG, when one is; and
// the engine's core constants. The first is what makes "a part exists by
// being seeded on at least one role" (app access grants design, D7) true on
// a FIRST BOOT: the rows the catalog is built from are materialized by the
// very startup this validates, so a check reading only the catalog refused
// every `app:deployables/<part>` declaration on a fresh database -- 23
// constructs skipped, strict boot refused -- while passing on a database
// that had booted once (epic memql#5288). The declaration is the source of
// truth and it is readable with no database at all, which is also what lets
// a product bundle mounted at MEMQL_DSL_PATH gate on a resource kind its own
// seeds name. The catalog stays in the union for a resource a runtime-authored
// custom role holds that no seed declares.
func (e *MemQLEngine) knownResources(_ context.Context) []string {
	seen := map[string]bool{}
	if e != nil && e.seeds != nil {
		for _, def := range e.seeds.All() {
			if def == nil || def.UseConcept != "capability" {
				continue
			}
			if r := strings.TrimSpace(def.Body.fields["resourceType"].str); r != "" {
				seen[r] = true
			}
		}
	}
	if cat := auth.InstalledCapabilityCatalog(); cat != nil {
		if lister, ok := cat.(interface{ Slugs() []string }); ok {
			for _, slug := range lister.Slugs() {
				for _, vr := range cat.Grants(slug) {
					if r := strings.TrimSpace(vr.Resource); r != "" {
						seen[r] = true
					}
				}
			}
		}
	}
	// The core vocabulary is ALWAYS included, catalog or not. It is what the
	// engine's own constructs name, and a first boot -- where the catalog is
	// being seeded by this very startup -- would otherwise refuse every one of
	// them.
	for _, r := range []string{
		auth.ResourceAdmission, auth.ResourceAgent, auth.ResourceConstruct, auth.ResourceData,
		auth.ResourceDeployment, auth.ResourceGroup, auth.ResourcePrincipal, auth.ResourceRole,
	} {
		seen[r] = true
	}
	out := make([]string, 0, len(seen))
	for r := range seen {
		out = append(out, r)
	}
	sort.Strings(out)
	return out
}

// vocabularyHas is a membership test over a sorted diagnostic list. Named for
// what it tests rather than `contains`, which this package already uses for a
// different question in the UTCP read path.
func vocabularyHas(vocabulary []string, value string) bool {
	for _, s := range vocabulary {
		if s == value {
			return true
		}
	}
	return false
}
