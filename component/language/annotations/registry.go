// Package annotations is the one registry of the MemQL annotation surface:
// every place an annotation can be written (a Receiver), every annotation
// each place accepts (a Placement), the argument forms and keyword keys it
// takes, an example of it, and the check every parser runs (Check, CheckAll).
//
// It is a leaf package -- it imports nothing inside the repo -- so the
// parser, the concept translator in component/database, the editor surface
// (component/memql/sense) and the DSL spec (component/language/dslspec) all
// derive from it without an import cycle.
//
// # One gate
//
// Every construct parser and every field list in component/language/parser
// converts the annotations it read into Uses (parser.AnnotationUse) and calls
// CheckAll at PARSE time; the concept translator does the same for a concept,
// its body (@relationship) and its fields. The per-construct parsers keep the
// argument SEMANTICS (what a value means, whether it is well-formed); which
// names, forms and keys are legal is decided here and nowhere else. Before
// this registry the answer lived in eleven places -- a load-time text scan,
// inline switches in the tool / provider / seed / action parsers, duplicate
// lists in four converters and the concept loader's own switch -- and they
// disagreed (memql#5359).
package annotations

import "sort"

// ArgSpec is one keyword key an annotation accepts inside @name(...). A bare
// flag key -- `clusterOwner` in `@rowAuthz(owner="x", clusterOwner)` -- has
// Type "flag".
type ArgSpec struct {
	Name string // keyword-arg name, e.g. "event"
	Type string // "string", "int", "flag", ...
	Doc  string // one-line completion/hover doc
}

// Placement is one annotation on one receiver: the argument forms it takes,
// its keyword keys, whether it may be written more than once, the canonical
// example, and a receiver-specific doc when the name means something
// different here than elsewhere.
type Placement struct {
	Receiver   Receiver
	Name       string
	Forms      Form
	Keys       []ArgSpec // closed key set for FormKeywords; a bare flag key has Type "flag"
	Repeatable bool
	Example    string // canonical use on this receiver, e.g. `@cache(300)`
	Doc        string // receiver-specific doc; empty falls back to Docs[Name]
}

// Placements returns every placement, in receiver order (Receivers) and then
// by name. The result is a fresh slice the caller may keep.
func Placements() []Placement {
	return append([]Placement(nil), placements...)
}

// Lookup returns the placement of name on r, and whether r accepts name.
func Lookup(r Receiver, name string) (Placement, bool) {
	p, ok := placementIndex[r][name]
	return p, ok
}

// ByReceiver maps each receiver's name to the annotation names it accepts,
// sorted. It is DERIVED from the placements and kept for the consumers that
// only need names (completion, the dslspec projection); the check reads the
// placements themselves. The concept's key is "Concept" (it was "" before
// memql#5359).
var ByReceiver = func() map[string][]string {
	out := map[string][]string{}
	for _, p := range placements {
		out[string(p.Receiver)] = append(out[string(p.Receiver)], p.Name)
	}
	return out
}()

// KeywordArgs maps an annotation name to the keyword keys its parenthesised
// form accepts. It is the editor's view (completion inside @name(...), hover
// on a key), DERIVED from the placements: for a name whose keyword form sits
// on more than one receiver, the first placement in receiver order speaks for
// it.
var KeywordArgs = func() map[string][]ArgSpec {
	out := map[string][]ArgSpec{}
	for _, p := range placements {
		if len(p.Keys) == 0 {
			continue
		}
		if _, seen := out[p.Name]; !seen {
			out[p.Name] = p.Keys
		}
	}
	return out
}()

// KeywordArgsFor returns the keyword keys an annotation accepts inside its
// @name(...) form, or nil when it takes none.
func KeywordArgsFor(name string) []ArgSpec {
	return KeywordArgs[name]
}

// docFor returns the doc a placement shows: its own, or the name's.
func docFor(p Placement) string {
	if p.Doc != "" {
		return p.Doc
	}
	return Docs[p.Name]
}

// placementsNamed returns every placement of name, in registry order.
func placementsNamed(name string) []Placement {
	var out []Placement
	for _, p := range placements {
		if p.Name == name {
			out = append(out, p)
		}
	}
	return out
}

// placements is the registry, sorted into Placements order at init.
var placements = func() []Placement {
	out := append([]Placement(nil), placementTable...)
	sort.SliceStable(out, func(i, j int) bool {
		ri, rj := receiverIndex[out[i].Receiver], receiverIndex[out[j].Receiver]
		if ri != rj {
			return ri < rj
		}
		return out[i].Name < out[j].Name
	})
	return out
}()

// placementIndex is receiver -> name -> placement.
var placementIndex = func() map[Receiver]map[string]Placement {
	out := map[Receiver]map[string]Placement{}
	for _, p := range placements {
		if out[p.Receiver] == nil {
			out[p.Receiver] = map[string]Placement{}
		}
		out[p.Receiver][p.Name] = p
	}
	return out
}()

// lifecycle returns the three annotations almost every construct takes:
// @description, @enabled, @disabled. Every @disabled placement carries the
// same docDisabled, which says what disabling does to each kind of construct.
func lifecycle(r Receiver, description string) []Placement {
	return []Placement{
		{Receiver: r, Name: "description", Forms: FormString, Example: `@description("` + description + `")`},
		{Receiver: r, Name: "disabled", Forms: FormFlag, Example: "@disabled", Doc: docDisabled},
	}
}

// Receiver-specific docs, for the names that mean something different on
// different receivers.
const (
	docRetention       = "Expire versions older than ttl, measured from their stored createdAt. Keep the newest version by default, including tombstones. Require a verified archive unless archive=\"none\" explicitly marks disposable history. Undeclared concepts retain their current behavior. The logLine store requires whole days, keepLatest=false and archive=\"required\"."
	docActorOnFunction = "Declares that the body reads the authenticated actor (actor.userId, actor.role, actor.identityId, actor.isClusterOwner, actor.primaryEmail, actor.now). The actor-binding load rule refuses a body that reads actor.* without it (memql#2621)."
	docActorOnShape    = "Shape kind marker: the shape projects the authenticated actor's envelope (actor.userId / actor.role / ...), and carries no signature concept."
	// docRequiresRankOnTool is @requiresRank on a tool, which differs from the
	// function placements in WHOSE rank it reads and in also deciding what is
	// listed (memql#5438).
	docRequiresRankOnTool = "The person-rank FLOOR on a tool: a call is admitted only when the person it is for -- the authenticated user over UTCP, or the user an agent acts for in its tool loop -- holds this role or one ranked above it, and a tool above the caller's rank is not listed to them either. VALIDATED AT LOAD against the role ladder in dsl/rbac exactly as on a query, mutation or logic, and resolved at call time through the same ladder, so a custom role is admitted by its rank. It judges the PERSON and never the agent -- @requiresAgentRole is that gate -- and it replaces the person half of the deprecated @allowedRoles."
)

// Keyword key sets, shared by the placement and its docs.
var (
	triggerKeys = []ArgSpec{
		{Name: "node", Type: "string", Doc: "Run this scheduled automation only on an elected replica of this node type. Requires schedule=."},
		{Name: "lease", Type: "string", Doc: "Stable cluster lease scope for a placed schedule. Requires node=; defaults to schedule:<automation-name>."},
		{Name: "before", Type: "string", Doc: "Adjust the incoming row before create, update, or write; requires concept."},
		{Name: "event", Type: "string", Doc: "Event pattern, e.g. \"node.created\" (with concept=) or a raw topic such as \"system.startup\"."},
		{Name: "concept", Type: "string", Doc: "Concept id the triggering event targets; required by the structured node.* event kinds."},
		{Name: "schedule", Type: "string", Doc: "Cron schedule with a leading seconds field, e.g. \"0 0 * * * *\"."},
		{Name: "filter", Type: "expression", Doc: "The trigger filter as a keyword: a lambda of one parameter over the triggering row, filter=row => <predicate>. The standalone @filter(...) annotation is the usual spelling and sets the same filter."},
		{Name: "on", Type: "string", Doc: "A synonym for event=: on=<concept>.<created|updated|deleted>, with the concept named through the file's `use` import, folds to the same graph.node.<action>.<concept> pattern event= names (resolved by the automation loader and the concept resolver). A later epic retires the synonyms (D15/D17)."},
	}
	shopperFormExtensionKeys = []ArgSpec{
		{Name: "pack", Type: "string", Doc: "The pack whose declared shopper form this mutation extends, e.g. \"wholesale\"."},
		{Name: "form", Type: "string", Doc: "The form's route name on that pack, e.g. \"application\"."},
	}
	accessGateKeys = []ArgSpec{
		{Name: "deployable", Type: "string", Doc: "The deployable this gate belongs to, as its package names it: lowercase letters, digits and hyphens, e.g. \"client-desk\"."},
		{Name: "gate", Type: "string", Doc: "The part of that deployable's app an access code opens: lowercase letters, digits and hyphens, starting with a letter, e.g. \"dashboard\"."},
	}
	loopKeys = []ArgSpec{
		{Name: "maxDepth", Type: "int", Doc: "The most runs of this automation one causal chain may hold. An integer from 1 to the depth cap (MEMQL_AUTOMATION_MAX_CHAIN_DEPTH, default 16)."},
		{Name: "until", Type: "expression", Doc: "The convergence predicate: a lambda of one parameter over the triggering row, until=row => row.status == \"done\". The automation's @filter must hold its negation as a top-level conjunct, which is what stops the loop."},
	}
	modeKeys = []ArgSpec{
		{Name: "single", Type: "flag", Doc: "One run at a time in this process; a fire while one runs is refused with a warning."},
		{Name: "queued", Type: "flag", Doc: "Fires wait their turn in order; more than max waiting are refused."},
		{Name: "restart", Type: "flag", Doc: "A fire cancels the run in flight and starts again."},
		{Name: "parallel", Type: "flag", Doc: "Runs concurrently; more than max at once are refused. The default when no @mode is written, with no max."},
		{Name: "max", Type: "int", Doc: "With queued, the most fires that may wait (default 10); with parallel, the most runs at once."},
	}
	handlerKeys = []ArgSpec{
		{Name: "type", Type: "string", Doc: "Handler type: \"function\", \"query\", \"webhook\" or \"delegate\". Required."},
		{Name: "name", Type: "string", Doc: "Function or builtin name (with type=\"function\")."},
		{Name: "query", Type: "string", Doc: "MemQL query or mutation call (with type=\"query\")."},
		{Name: "url", Type: "string", Doc: "Webhook URL (with type=\"webhook\")."},
		{Name: "method", Type: "string", Doc: "HTTP method for a webhook handler, e.g. \"POST\"."},
	}
	cacheKeys = []ArgSpec{
		{Name: "ttl", Type: "string", Doc: "Cache TTL in whole seconds. Positional preferred (#2618): @cache(300); keyword ttl=\"300\" keeps parsing."},
	}
	whenKeys = []ArgSpec{
		{Name: "level", Type: "string", Doc: "The level the call declared: fast, strong, reasoning or embeddings."},
		{Name: "modality", Type: "string", Doc: "The modality derived from the call site: chat, streamingChat, tools, streamingTools, structured, vision, embedding, speech, transcribe."},
		{Name: "prompt", Type: "string", Doc: "The DSL prompt this call renders. Empty matches a Go call site with no prompt."},
		{Name: "role", Type: "string", Doc: "The AGENT's role slug. Distinct from actorRole: this is what is acting."},
		{Name: "actorRole", Type: "string", Doc: "The calling human's cluster role. Distinct from role: this is who is watching."},
		{Name: "tag", Type: "string", Doc: "A call tag, e.g. \"background\" or \"backgroundEscalation\"."},
		{Name: "touches", Type: "string", Doc: "A concept id PREFIX the call's footprint matches (startsWith semantics)."},
	}
	builtinArgsKeys = []ArgSpec{
		{Name: "profile", Type: "string", Doc: "The argument profile: none, object, optionalObject, stringOrObject, optionalString or optionalStringOrObject. Inferred from the body when absent."},
		{Name: "stringKey", Type: "string", Doc: "The key a bare string argument binds to, for the profiles that accept one."},
		{Name: "additionalProperties", Type: "string", Doc: "Whether an object argument may carry keys the body does not declare (default false)."},
		// `when` and `excludes` described the arguments of routingRuleActivate,
		// retired on 2026-11-08. They stay ACCEPTED because the language
		// surface is frozen: dropping a key narrows @args' recorded form, which
		// memqlbreaking reports as a meaning break the reservation ledger
		// cannot clear (it reserves whole names, not keys). No builtin writes
		// them and nothing reads them.
		{Name: "when", Type: "string", Doc: "Inert, and written by no builtin. Accepted so the frozen @args form does not narrow; no loader reads it."},
		{Name: "excludes", Type: "string", Doc: "Inert, and written by no builtin. Accepted so the frozen @args form does not narrow; no loader reads it."},
	}
	relationshipKeys = []ArgSpec{
		{Name: "type", Type: "string", Doc: "STRUCTURAL type -- what the engine does with the edge. Closed set: parent, owns, createdBy, alias, equals, contains, references."},
		{Name: "field", Type: "string", Doc: "Local field holding the foreign key; a dotted path reaches into a nested object block."},
		{Name: "fieldSource", Type: "string", Doc: "Where the foreign key lives: \"payload\" (the default) or \"table\" (the edge table)."},
		{Name: "target", Type: "string", Doc: "Target concept: a bare concept name resolved through a file-top `use` import."},
		{Name: "direction", Type: "string", Doc: "\"outgoing\" or \"incoming\"."},
		{Name: "as", Type: "string", Doc: "DOMAIN label -- what the edge means, e.g. as=\"assignedTo\". Optional. Any lowerCamelCase identifier; validated for form only and never checked against a list, so a new verb never needs an engine release (memql#3652)."},
	}
	rowAuthzKeys = []ArgSpec{
		{Name: "public", Type: "flag", Doc: "The public tier: globally readable by intent."},
		{Name: "clusterOwner", Type: "flag", Doc: "The administrative tier; beside owner=, the composite -- the owner, or a cluster owner (memql#4312)."},
		{Name: "owner", Type: "string", Doc: "The owned tier: the payload field compared against actor.userId, or \"id\" for a self-owned concept (memql#3029)."},
		{Name: "via", Type: "string", Doc: "The granted tier: the relationship spec that grants visibility."},
		{Name: "account", Type: "string", Doc: "Beside owner=: also admits anyone whose group ties them to the row's account field (epic memql#5165)."},
		{Name: "rankVisible", Type: "flag", Doc: "Beside owner=: reads widen to anyone at or above the owner's rank (epic memql#4832)."},
		{Name: "rankStrict", Type: "flag", Doc: "Beside owner= and rankVisible: writes widen to rows owned strictly below the caller's rank, and the cluster-owner write escape is withdrawn."},
		{Name: "unowned", Type: "string", Doc: "Beside owner= and rankVisible: the actor rank from which a row with an empty owner is readable."},
		{Name: "requiresIdentity", Type: "flag", Doc: "Beside public: readable by authenticated callers only (memql#4809)."},
		{Name: "rankFloor", Type: "string", Doc: "Beside clusterOwner or owner=: relaxes the READ to a rank floor; writes are unchanged (memql#5216; owner tier: design record 2026-11-24)."},
	}
	belongsToKeys = []ArgSpec{
		{Name: "account", Type: "flag", Doc: "The concept's rows belong to an account, recorded in the `accountId` field."},
		{Name: "cluster", Type: "flag", Doc: "The concept is cluster-wide: its rows are never inside an account."},
		{Name: "shared", Type: "flag", Doc: "Beside account: a row with no account is provided by the cluster to every account."},
		{Name: "stated", Type: "flag", Doc: "Beside account: the concept's own writers state the account; the engine never fills it in or refuses a change to it."},
		{Name: "via", Type: "string", Doc: "Beside account: the payload field naming the parent row whose account this row takes."},
		{Name: "parent", Type: "string", Doc: "Beside via: the concept id the field names, when the field carries no @relationship."},
		{Name: "stays", Type: "string", Doc: "Beside account: the rows never leave this cluster, for one of three reasons -- signin, transit or machine. An account export counts them and carries none."},
	}
	displayCardKeys = []ArgSpec{
		{Name: "primary", Type: "string", Doc: "The field shown as the row's title. Required."},
		{Name: "secondary", Type: "string", Doc: "The field shown under the title."},
		{Name: "tertiary", Type: "string", Doc: "A third field shown in the row's detail line."},
		{Name: "status", Type: "string", Doc: "The field shown as the row's status."},
	}
	retentionKeys = []ArgSpec{
		{Name: "ttl", Type: "string", Doc: "Version lifetime, e.g. 30d or 24h. Required; 1 second to 36500 days."},
		{Name: "keepLatest", Type: "bool", Doc: "Preserve the newest version of each record, including a tombstone. Default true."},
		{Name: "archive", Type: "string", Doc: "required (default): verify a recoverable archive before deletion; none: explicitly disposable history."},
	}
	composableKeys = []ArgSpec{
		{Name: "as", Type: "string", Doc: "The label a composed file names the row kind by, e.g. \"invoice\"."},
		{Name: "fields", Type: "string", Doc: "Comma-separated fields to compose from, e.g. \"number,issuedAt,total\"; each must be a field the concept declares or a row intrinsic."},
		{Name: "list", Type: "string", Doc: "The bare name of the query that lists the rows to compose from."},
	}
	bytesKeys = []ArgSpec{
		{Name: "tree", Type: "flag", Doc: "The field names a prefix, and the bytes are every object under it (a site's bundle), not one object."},
		{Name: "counted", Type: "flag", Doc: "An account export counts the bytes in the file's report and never carries them."},
		{Name: "under", Type: "string", Doc: "Required: the place the row's own bytes live in, as path segments -- {id} for the row's id, {<owner>} for the field @rowAuthz(owner=...) names, anything else literal; a counted field may also name a literal place or any top-level string field. A key outside it is not the row's and is never read."},
	}
	variantKeys = []ArgSpec{
		{Name: "discriminator", Type: "string", Doc: "The field whose value picks the branch."},
	}
)

// placementTable is the registry, receiver by receiver.
var placementTable = concat(
	// ---- Query ----------------------------------------------------------
	lifecycle(Query, "List the caller's open tickets, newest first."),
	[]Placement{
		{Receiver: Query, Name: "accessGate", Forms: FormKeywords, Keys: accessGateKeys,
			Example: `@accessGate(deployable="client-desk", gate="dashboard")`},
		{Receiver: Query, Name: "actor", Forms: FormFlag, Example: "@actor", Doc: docActorOnFunction},
		{Receiver: Query, Name: "cache", Forms: FormNumber | FormKeywords, Keys: cacheKeys, Example: "@cache(300)"},
		{Receiver: Query, Name: "utcp", Forms: FormFlag, Example: "@utcp"},
		{Receiver: Query, Name: "public", Forms: FormFlag, Example: "@public"},
		{Receiver: Query, Name: "requiresCapability", Forms: FormString | FormStrings, Example: `@requiresCapability("read", "principal")`},
		{Receiver: Query, Name: "requiresRank", Forms: FormString, Example: `@requiresRank("developer")`},
		{Receiver: Query, Name: "serverOnly", Forms: FormFlag, Example: "@serverOnly"},
		{Receiver: Query, Name: "unbounded", Forms: FormString, Example: `@unbounded("a small catalog of fixed size")`},
	},

	// ---- Mutation -------------------------------------------------------
	lifecycle(Mutation, "Rename one of the caller's tickets."),
	[]Placement{
		{Receiver: Mutation, Name: "accessGate", Forms: FormKeywords, Keys: accessGateKeys,
			Example: `@accessGate(deployable="client-desk", gate="dashboard")`},
		{Receiver: Mutation, Name: "actor", Forms: FormFlag, Example: "@actor", Doc: docActorOnFunction},
		{Receiver: Mutation, Name: "addToSet", Forms: FormString | FormStrings, Example: `@addToSet("disabledDeployables")`, Doc: docAddToSet + "\n\n" + docSetMembershipRules},
		{Receiver: Mutation, Name: "appendFields", Forms: FormString | FormStrings, Example: `@appendFields("attachmentIds")`},
		{Receiver: Mutation, Name: "createOnly", Forms: FormString | FormStrings, Example: `@createOnly("status", "attempts")`},
		{Receiver: Mutation, Name: "utcp", Forms: FormFlag, Example: "@utcp"},
		{Receiver: Mutation, Name: "mergeFields", Forms: FormString | FormStrings, Example: `@mergeFields("preferences")`},
		{Receiver: Mutation, Name: "noUnset", Forms: FormString | FormStrings, Example: `@noUnset("bootstrappedAt")`, Doc: docNoUnset + "\n\n" + docNoUnsetEmpty},
		{Receiver: Mutation, Name: "public", Forms: FormFlag, Example: "@public"},
		{Receiver: Mutation, Name: "removeFromSet", Forms: FormString | FormStrings, Example: `@removeFromSet("disabledDeployables")`, Doc: docRemoveFromSet + "\n\n" + docSetMembershipRules},
		{Receiver: Mutation, Name: "requiresCapability", Forms: FormString | FormStrings, Example: `@requiresCapability("execute", "app:deployables/publish")`},
		{Receiver: Mutation, Name: "requiresRank", Forms: FormString, Example: `@requiresRank("admin")`},
		{Receiver: Mutation, Name: "scrubPii", Forms: FormFlag, Example: "@scrubPii"},
		{Receiver: Mutation, Name: "serverOnly", Forms: FormFlag, Example: "@serverOnly"},
		{Receiver: Mutation, Name: "shopperFormExtension", Forms: FormKeywords, Keys: shopperFormExtensionKeys,
			Example: `@shopperFormExtension(pack="wholesale", form="application")`},
	},

	// ---- Logic ----------------------------------------------------------
	lifecycle(Logic, "Close every ticket that has been idle for a week."),
	[]Placement{
		{Receiver: Logic, Name: "actor", Forms: FormFlag, Example: "@actor", Doc: docActorOnFunction},
		{Receiver: Logic, Name: "eventField", Forms: FormString | FormStrings, Example: `@eventField("id", "status")`},
		{Receiver: Logic, Name: "requiresCapability", Forms: FormString | FormStrings, Example: `@requiresCapability("execute", "app:deployables/deploy")`},
		{Receiver: Logic, Name: "requiresRank", Forms: FormString, Example: `@requiresRank("admin")`},
	},

	// ---- Automation -----------------------------------------------------
	lifecycle(Automation, "On a new ticket, notify its owner."),
	[]Placement{
		{Receiver: Automation, Name: "actor", Forms: FormFlag, Example: "@actor", Doc: docActorOnFunction},
		{Receiver: Automation, Name: "filter", Forms: FormExpression, Example: `@filter(row => row.status == "open")`},
		{Receiver: Automation, Name: "journalRequired", Forms: FormFlag, Example: "@journalRequired"},
		{Receiver: Automation, Name: "journalOnWrite", Forms: FormFlag, Example: "@journalOnWrite"},
		{Receiver: Automation, Name: "loop", Forms: FormKeywords, Keys: loopKeys, Example: `@loop(maxDepth=4, until=row => row.status == "done")`},
		{Receiver: Automation, Name: "utcp", Forms: FormFlag, Example: "@utcp"},
		{Receiver: Automation, Name: "mode", Forms: FormKeywords, Keys: modeKeys, Example: `@mode(queued, max=10)`},
		{Receiver: Automation, Name: "template", Forms: FormFlag, Example: "@template"},
		{Receiver: Automation, Name: "trigger", Forms: FormKeywords, Keys: triggerKeys, Example: `@trigger(event="node.created", concept="v1:cluster:node")`},
		{Receiver: Automation, Name: "usesDeployerFleet", Forms: FormFlag, Example: "@usesDeployerFleet"},
	},

	// ---- Action / Capability --------------------------------------------
	lifecycle(Action, "Tag a release in the repository."),
	lifecycle(Capability, "Create a git tag and a GitHub release for a version."),
	[]Placement{
		{Receiver: Capability, Name: "sideEffect", Forms: FormString, Example: `@sideEffect("write")`},
	},

	// ---- Spec (spec and trait) --------------------------------------------
	lifecycle(Spec, "Matches the rows that are still open."),

	// ---- Tool -----------------------------------------------------------
	lifecycle(Tool, "Create a to-do for the caller."),
	[]Placement{
		{Receiver: Tool, Name: "allowedRoles", Forms: FormString | FormStrings, Example: `@allowedRoles("assistant", "specialist")`},
		{Receiver: Tool, Name: "destructive", Forms: FormFlag, Example: "@destructive"},
		{Receiver: Tool, Name: "executionTime", Forms: FormString, Example: `@executionTime("fast")`},
		{Receiver: Tool, Name: "handler", Forms: FormKeywords, Keys: handlerKeys, Example: `@handler(type="function", name="createTodo")`},
		{Receiver: Tool, Name: "utcp", Forms: FormFlag, Example: "@utcp"},
		{Receiver: Tool, Name: "requiresAgentRole", Forms: FormString | FormStrings, Example: `@requiresAgentRole("assistant")`},
		{Receiver: Tool, Name: "requiresConfirmation", Forms: FormFlag, Example: "@requiresConfirmation"},
		{Receiver: Tool, Name: "requiresRank", Forms: FormString, Example: `@requiresRank("developer")`, Doc: docRequiresRankOnTool},
	},

	// ---- Builtin --------------------------------------------------------
	lifecycle(Builtin, "Preflight and start a campaign send."),
	[]Placement{
		{Receiver: Builtin, Name: "alias", Forms: FormString, Repeatable: true, Example: `@alias("memqlVersion")`},
		{Receiver: Builtin, Name: "args", Forms: FormKeywords, Keys: builtinArgsKeys, Example: `@args(profile="object")`},
		{Receiver: Builtin, Name: "executor", Forms: FormString, Example: `@executor("integration.campaigns.startSend")`},
		{Receiver: Builtin, Name: "requiresCapability", Forms: FormString | FormStrings, Example: `@requiresCapability("execute", "app:deployables/deploy")`},
		{Receiver: Builtin, Name: "sdk", Forms: FormFlag, Example: "@sdk"},
	},

	// ---- Prompt ---------------------------------------------------------
	lifecycle(Prompt, "Distil a cluster of episodes into one memory."),
	[]Placement{
		{Receiver: Prompt, Name: "defaultProvider", Forms: FormString, Example: `@defaultProvider("fleet")`},
		{Receiver: Prompt, Name: "level", Forms: FormString, Example: `@level("fast")`, Doc: "How much intelligence the call needs: fast, strong, reasoning or embeddings. The router's rules branch on it, so a prompt never names a model (epic memql#5127). Required on every prompt: one without it is refused at load (`prompt_level_missing`), a @disabled prompt included."},
		{Receiver: Prompt, Name: "templateFile", Forms: FormString, Example: `@templateFile("prompts/consolidateMemory.tmpl")`, Doc: "The prompt's template: a .tmpl file beside the prompt, rendered with the input fields."},
	},

	// ---- Provider -------------------------------------------------------
	lifecycle(Provider, "OpenAI GPT-5.4 Mini -- balanced cost and latency."),
	[]Placement{
		{Receiver: Provider, Name: "base", Forms: FormFlag, Example: "@base"},
		{Receiver: Provider, Name: "default", Forms: FormFlag, Example: "@default", Doc: "Mark this provider as the default for its modality."},
		{Receiver: Provider, Name: "extends", Forms: FormString, Example: `@extends("openai")`},
		{Receiver: Provider, Name: "modality", Forms: FormString, Example: `@modality("embedding")`},
		{Receiver: Provider, Name: "model", Forms: FormString, Example: `@model("gpt-5.4-mini")`},
		{Receiver: Provider, Name: "vendor", Forms: FormString, Example: `@vendor("OpenAI")`, Doc: docProviderVendor},
	},

	// ---- Shape ----------------------------------------------------------
	[]Placement{
		{Receiver: Shape, Name: "actor", Forms: FormFlag, Example: "@actor", Doc: docActorOnShape},
		{Receiver: Shape, Name: "description", Forms: FormString, Example: `@description("Ticket summary card.")`},
		{Receiver: Shape, Name: "row", Forms: FormFlag, Example: "@row"},
	},

	// ---- Policy ---------------------------------------------------------
	[]Placement{
		{Receiver: Policy, Name: "description", Forms: FormString, Example: `@description("Local strongest, then an app, then the cheapest federated model.")`},
		{Receiver: Policy, Name: "fallback", Forms: FormString, Repeatable: true, Example: `@fallback("app:*")`},
		{Receiver: Policy, Name: "primary", Forms: FormString, Example: `@primary("fleet:strongest")`},
	},

	// ---- Rule -----------------------------------------------------------
	lifecycle(Rule, "Operator turns reason locally first."),
	[]Placement{
		{Receiver: Rule, Name: "exclude", Forms: FormString | FormStrings, Repeatable: true, Example: `@exclude("fleet:qwen3.5:7b")`},
		{Receiver: Rule, Name: "level", Forms: FormString, Example: `@level("strong")`, Doc: "The level to resolve the call at: fast, strong, reasoning or embeddings, OVERRIDING what the call declared."},
		{Receiver: Rule, Name: "locked", Forms: FormFlag, Example: "@locked"},
		{Receiver: Rule, Name: "onUnavailable", Forms: FormString, Example: `@onUnavailable("degrade")`},
		{Receiver: Rule, Name: "policy", Forms: FormString, Example: `@policy("localFirst")`},
		{Receiver: Rule, Name: "precedence", Forms: FormNumber, Example: "@precedence(60)"},
		{Receiver: Rule, Name: "when", Forms: FormEmpty | FormKeywords, Keys: whenKeys, Example: `@when(level="fast")`},
	},

	// ---- Seed -----------------------------------------------------------
	lifecycle(Seed, "Knowledge baseline for every professional role."),
	[]Placement{
		{Receiver: Seed, Name: "scope", Forms: FormString, Example: `@scope("perUser")`, Doc: "Seed scope: \"global\" seeds once for the cluster, \"perUser\" once for every user."},
		{Receiver: Seed, Name: "templateFile", Forms: FormString, Example: `@templateFile("templates/assistant.tmpl")`, Doc: "A template file whose rendered text is the seeded row's content."},
		{Receiver: Seed, Name: "version", Forms: FormString, Example: `@version("1.0.0")`, Doc: "Version tag for the seed."},
	},

	// ---- Concept --------------------------------------------------------
	[]Placement{
		{Receiver: Concept, Name: "belongsTo", Forms: FormKeywords, Keys: belongsToKeys, Example: `@belongsTo(cluster)`},
		{Receiver: Concept, Name: "composable", Forms: FormFlag | FormKeywords, Keys: composableKeys, Example: `@composable(as="ticket", fields="title,status", list="openTickets")`},
		{Receiver: Concept, Name: "description", Forms: FormString, Example: `@description("A support ticket raised by a customer.")`},
		{Receiver: Concept, Name: "displayCard", Forms: FormKeywords, Keys: displayCardKeys, Example: `@displayCard(primary="title", secondary="status")`},
		{Receiver: Concept, Name: "mirroredTo", Forms: FormString | FormStrings, Example: `@mirroredTo("shopify")`},
		{Receiver: Concept, Name: "origin", Forms: FormString, Example: `@origin("memql")`},
		{Receiver: Concept, Name: "retention", Forms: FormKeywords, Keys: retentionKeys, Example: `@retention(ttl="30d", keepLatest=true, archive="required")`, Doc: docRetention},
		{Receiver: Concept, Name: "rowAuthz", Forms: FormKeywords, Keys: rowAuthzKeys, Example: `@rowAuthz(owner="ownerUserId", clusterOwner)`},
		{Receiver: Concept, Name: "serverWritten", Forms: FormFlag, Example: "@serverWritten"},
		{Receiver: Concept, Name: "type", Forms: FormString, Example: `@type("collection")`, Doc: "The concept's row kind: \"object\" (the default), \"collection\" or \"reference\"."},
		{Receiver: Concept, Name: "version", Forms: FormString, Example: `@version("1.0.0")`, Doc: docVersionConcept},
	},

	// ---- ConceptBody ----------------------------------------------------
	[]Placement{
		{Receiver: ConceptBody, Name: "relationship", Forms: FormKeywords, Keys: relationshipKeys, Repeatable: true, Example: `@relationship(type="parent", field="ownerUserId", target=user, direction="outgoing")`},
	},

	// ---- ConceptField ---------------------------------------------------
	[]Placement{
		{Receiver: ConceptField, Name: "bytes", Forms: FormFlag | FormKeywords, Keys: bytesKeys, Example: `@bytes(tree, under="sites/{id}")`},
		{Receiver: ConceptField, Name: "description", Forms: FormString, Example: `@description("The ticket's one-line title.")`, Doc: "The field's description, emitted into the concept schema."},
		{Receiver: ConceptField, Name: "internal", Forms: FormFlag, Example: "@internal"},
		{Receiver: ConceptField, Name: "maxLength", Forms: FormNumber, Example: "@maxLength(120)"},
		{Receiver: ConceptField, Name: "maximum", Forms: FormNumber, Example: "@maximum(100)"},
		{Receiver: ConceptField, Name: "minLength", Forms: FormNumber, Example: "@minLength(1)"},
		{Receiver: ConceptField, Name: "minimum", Forms: FormNumber, Example: "@minimum(0)"},
		{Receiver: ConceptField, Name: "open", Forms: FormFlag, Example: "@open"},
		{Receiver: ConceptField, Name: "pattern", Forms: FormString, Example: `@pattern("^[a-z][a-z0-9-]*$")`},
		{Receiver: ConceptField, Name: "pii", Forms: FormFlag, Example: "@pii"},
		{Receiver: ConceptField, Name: "required", Forms: FormFlag, Example: "@required"},
		{Receiver: ConceptField, Name: "secret", Forms: FormFlag, Example: "@secret", Doc: docSecretField},
		{Receiver: ConceptField, Name: "secretName", Forms: FormFlag, Example: "@secretName"},
		{Receiver: ConceptField, Name: "serverSet", Forms: FormFlag, Example: "@serverSet"},
		{Receiver: ConceptField, Name: "variant", Forms: FormKeywords, Keys: variantKeys, Example: `@variant(discriminator="kind")`},
	},

	// ---- ArgsField ------------------------------------------------------
	[]Placement{
		{Receiver: ArgsField, Name: "enum", Forms: FormString | FormStrings, Example: `@enum("open", "closed")`},
		{Receiver: ArgsField, Name: "maxLength", Forms: FormNumber, Example: "@maxLength(120)", Doc: "The most characters a string argument may carry (a rune count, enforced on strings)."},
		{Receiver: ArgsField, Name: "maximum", Forms: FormNumber, Example: "@maximum(60)", Doc: "The INCLUSIVE upper bound on a numeric argument (memql#4522)."},
		{Receiver: ArgsField, Name: "minimum", Forms: FormNumber, Example: "@minimum(30)", Doc: "The INCLUSIVE lower bound on a numeric argument (memql#4522)."},
		{Receiver: ArgsField, Name: "pattern", Forms: FormString, Example: `@pattern("^[A-Za-z]{2,3}$")`, Doc: "A regular expression a string argument must match, compiled once at load."},
		{Receiver: ArgsField, Name: "required", Forms: FormFlag, Example: "@required", Doc: "The caller must pass the argument. The `!` sigil after the type is the same thing."},
	},

	// ---- ToolField ------------------------------------------------------
	[]Placement{
		{Receiver: ToolField, Name: "autoInjected", Forms: FormFlag, Example: "@autoInjected"},
		{Receiver: ToolField, Name: "default", Forms: FormString, Example: `@default("5")`, Doc: "The default the tool's input schema advertises to the model, written quoted: its text converts to the field's type as a call's default always has -- `@default(\"5\")` on an integer field, `@default(\"true\")` on a boolean, one of the values of an enum field -- or the load refuses it (tool_default_type, memql#5430)."},
		{Receiver: ToolField, Name: "description", Forms: FormString, Example: `@description("Max results to return.")`, Doc: "The field's description, shown to the model in the tool's input schema."},
		{Receiver: ToolField, Name: "enum", Forms: FormString | FormStrings, Example: `@enum("exec", "fs_read")`},
		{Receiver: ToolField, Name: "required", Forms: FormFlag, Example: "@required"},
	},

	// ---- PromptField ----------------------------------------------------
	[]Placement{
		{Receiver: PromptField, Name: "default", Forms: FormString | FormNumber, Example: `@default("en")`, Doc: "The default the prompt's input schema declares for the field: its text -- quoted, or an unquoted number as written -- converts to the field's type by the rule a tool field's does, or the load refuses it (prompt_default_type, memql#5430)."},
		{Receiver: PromptField, Name: "description", Forms: FormString, Example: `@description("The episodes to distil.")`, Doc: "The field's description, carried into the prompt's input schema."},
		{Receiver: PromptField, Name: "enum", Forms: FormString | FormStrings, Example: `@enum("short", "long")`},
		{Receiver: PromptField, Name: "required", Forms: FormFlag, Example: "@required"},
	},

	// ---- BuiltinField ---------------------------------------------------
	[]Placement{
		{Receiver: BuiltinField, Name: "description", Forms: FormString, Example: `@description("The campaign to send.")`, Doc: "The field's description, read into the generated SDKs' docs."},
		// epic memql#5375 (D16): a builtin field's body IS the input schema,
		// and every annotation but @required used to be dropped without a
		// word -- so a declared enum reached no schema and constrained
		// nothing. @default is deliberately NOT here: an args field does not
		// carry one either (it is retired there, never applied on insert).
		{Receiver: BuiltinField, Name: "enum", Forms: FormString | FormStrings, Example: `@enum("patch", "minor")`},
		{Receiver: BuiltinField, Name: "required", Forms: FormFlag, Example: "@required"},
		{Receiver: BuiltinField, Name: "secret", Forms: FormFlag, Example: "@secret", Doc: "The native input carries a credential or private settings: redact its diagnostic values and exclude the callable from general agent capability discovery. This does not replace authorization at execution."},
	},
)

func concat(groups ...[]Placement) []Placement {
	var out []Placement
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

// Docs maps an annotation name to its one-line hover/completion doc. A
// placement whose name means something different on its receiver carries its
// own Placement.Doc; every other placement shows this one (enforced by
// TestEveryPlacementHasADoc).
var Docs = map[string]string{
	"retention":         docRetention,
	"journalRequired":   "Require confirmed work-journal writes before an automation starts work, advances beyond a step or reports completion. A failed write stops the run even inside retry or on error continue. Preview runs remain sandboxed. This does not guarantee exactly-once external effects; reconcile uncertain effects before resuming.",
	"journalOnWrite":    "For a background event firing, hold the journal until its first engine graph write, failure or human wait. Successful no-ops leave no run or step rows. Manual runs and adopted runs keep their journal. Do not use for external or raw SQL effects that do not report an engine write. Cannot be combined with journalRequired.",
	"usesDeployerFleet": "Run each `builtin ai` call in this workflow on the fleet of the person who staged its package's DSL, on the Local route: their machines, then machines lent to them, and never an app session or a vendor. Only the model call borrows; the rest of the run stays the cluster. A refusal is an ordinary ai error. Cannot be used on a before-write hook.",
	// Lifecycle / shared.
	"disabled":             "Disable this definition.",
	"description":          "Human-readable description of this definition. PREFER the /// doc-comment form (#2601): a /// block immediately above the declaration IS the description and wins over this annotation; @description remains the valid compatibility fallback -- the tree gate rejects the redundant long form (including a bare @description shadowed by a /// block). Aim for ~500 characters (editorial target).",
	"eventField":           "On an event-triggered logic: declare the allowed top-level event payload fields (e.g. @eventField(\"partitionId\", \"siParticipantId\")). Opt-in field-level validation -- every event.payload.<field> reference in the body is checked against this set at load time, rejecting typos / fields the (possibly synthetic, handler-assembled) triggering event cannot carry (memql#1743). Bare names or payload.-prefixed paths both normalize to the head segment.",
	"public":               "Per-row-authz marker: this query/mutation is intentionally callable without a caller-scope filter (concept catalogs, pre-auth login paths). See docs/public/operate/auth/per-row-authz-audit.md.",
	"requiresCapability":   "The CAPABILITY a caller must hold to invoke the construct -- @requiresCapability(\"read\", \"principal\") (epic memql#5166, D11). The sibling of @requiresRank, and the difference is the point: a RANK is a floor on the cluster's ladder, a CAPABILITY is a (verb x resource) grant a role was given, and a cluster can hold one without the other -- a role may rank above admin and hold fewer principal verbs. Declared together, BOTH must pass. VALIDATED AT LOAD against the five verbs and the resource kinds any role in this cluster holds a grant on, so a misspelling refuses boot rather than gating a surface into silence; ENFORCED at execution through the runtime capability catalog, on the direct call and on every plan that expands the construct. It replaces the slug-comparing specs (requiresAdmin, requiresOwnerOrAdmin, requiresDeveloperOrAbove), which could not see a custom role at all: `role == \"admin\"` is false for a rank-250 role holding every principal verb. It gates WHO MAY CALL; @rowAuthz still decides WHICH ROWS come back.",
	"requiresRank":         "The actor-rank FLOOR: only a caller holding this role, or one ranked above it, may invoke the construct -- @requiresRank(\"developer\") (epic memql#4832, D6). ENFORCED at execution and VALIDATED AT LOAD against the role ladder in dsl/rbac, so a typo refuses boot rather than gating on rank 0 and admitting everyone. This is the server-side counterpart to MemQL OS's per-surface role requirement: the shell keeps hiding what a caller cannot reach (hiding an action beats letting them click it and reading a refusal) and this makes the hidden surface a REFUSED one. Declared on the CONSTRUCT because a surface is a set of constructs and an app id from a browser is a claim, not a fact. It gates WHO MAY CALL; @rowAuthz still decides WHICH ROWS come back.",
	"serverOnly":           "Bars the construct from client-originated calls while leaving server-side Go free to call it (memql#2800). ENFORCED at execution against auth.CallOrigin -- unlike the retired @internal, which only hid a construct from discovery. Use only when caller-scoping is impossible: the auth path resolving `sub` -> user before an actor exists, or an automation acting on a user other than the actor. Callers must stamp auth.ContextWithInternalOrigin.",
	"actor":                "On a query / mutation / logic / automation: declares that the body reads the authenticated actor (actor.*). On a shape: kind marker -- projects the auth-context envelope (actor.userId / role / ...).",
	"mergeFields":          "On an update mutation: deep-merge the named object-typed payload fields into the stored object instead of replacing them wholesale, so sibling keys survive a single-key write. Format: @mergeFields(\"preferences\").",
	"appendFields":         "On an update mutation: append the named array-typed payload fields' elements to the stored array instead of replacing it wholesale, so a single-writer mutation can accumulate list items (e.g. attach one id). Format: @appendFields(\"attachmentIds\").",
	"addToSet":             docAddToSet,
	"removeFromSet":        docRemoveFromSet,
	"shopperFormExtension": "On a mutation: this construct is ONE CLIENT DOMAIN'S ADDITION to a shopper form a PACK declares -- the fields that client collects which the pack does not know about, and the concept they are stored on. It ADDS FIELDS TO AN EXISTING PUBLIC ROUTE and never opens one: putting an endpoint on a hosted site's origin stays the privilege of Go compiled into the engine. The field list is this mutation's own args block MINUS the server-stamped names (storeId, siteId, submissionId), which the body declares so it can write them. The bff validates the pack's fields and these together BEFORE anything is written, runs the pack's construct first so the pack's own gate decides, then this mutation with the same stamped submission id. Legal on a MUTATION alone -- a logic may call builtins, and a public form pointed at one would reach them under the site owner's borrowed authority. At most one extension per form. Format: @shopperFormExtension(pack=\"wholesale\", form=\"application\").",
	"accessGate":           "On a query or a mutation: a visitor holding a server-checked ACCESS CODE for this gate may call this construct from the deployable's own site -- @accessGate(deployable=\"client-desk\", gate=\"dashboard\"). The deployable is the name its package gives it and the gate is the part of that app a code opens; a code opens exactly one gate, so the annotation is how a product says which operations each part of its app may reach. It OPENS NO ENDPOINT: there is one engine-owned route family on the site's own origin, nothing runs without a live session minted from a code an operator created, and a deployable with no codes answers every call as it answers a stranger. The construct runs under the site owner's borrowed authority, never as internal origin, so it is refused beside @serverOnly (which bars the very call a visitor makes) and beside @requiresRank or @requiresCapability (a borrowed writer-role stand-in would make them mean something the author did not intend). Six argument names are RESERVED -- siteId, accessCodeId, accessGate, accessSubject, accessCodeLabel and accessGuest -- and are stamped by the handler, last, when the construct declares them; each must be a string except accessGuest, which must be a bool, and a caller that sends one is refused. The first four are how a product isolates data between codes: rows carry the stamped accessCodeId or match accessSubject, and the filter says so, because a gated construct that reads rows with neither opens them to everyone holding any code for that gate. accessCodeLabel is the operator's name for the code, so a product can tell the operator which code did something; only a mutation may declare it, because a mutation answers the visitor with its bare id and a query with what its shape selects. accessGuest is true when the caller is a guest on the deployable's guest pass and false for a code holder; a query may declare it too, for it tells the visitor nothing they do not know. Every other declared argument is the caller's, and is untrusted input. Written once, with both keys: deployable matches ^[a-z0-9][a-z0-9-]{0,62}$ and gate matches ^[a-z][a-z0-9-]{0,39}$. The construct is bound to the package that ships it through the DSL domain of the concept it is bound to: a code reaches it only for a site whose package ships that domain, so a same-named deployable in another product opens nothing here, and a construct bound to no concept is refused. Two gated constructs may not share a name under one deployable within one domain. The call is made by the construct's qualified name, namespace.name, so it lives in the top-level directory of its domain: a nested directory's namespace cannot be written in a call, and is refused. Format: @accessGate(deployable=\"client-desk\", gate=\"dashboard\")." + "\n\n" + docAccessGateAuthoring,
	"createOnly":           "On an insert (create-or-upsert) mutation: write the named payload fields ONLY when creating the row. If the target id already exists, the fields are dropped from the delta before the engine read-merge, so the stored value is preserved rather than clobbered -- making a deterministic-id re-stage idempotent for lifecycle fields another writer owns after creation (e.g. stageOutboundRequest seeds status but must not reset a row the outbound worker moved to sent). The inverse of @mergeFields/@appendFields: only valid on insert-kind mutations. Format: @createOnly(\"status\", \"attempts\"). See fylo#63.",
	"noUnset":              docNoUnset,
	"scrubPii":             "On an update mutation (the hard-delete / data-deletion path): after the partial payload merges, zero EVERY field the bound concept marks @pii. The field set is derived from the schema, so a newly-annotated PII field is scrubbed automatically with no change to the mutation. Bare flag, no arguments. See memql#1711.",
	// Automation.
	"trigger":  "Event trigger for automations. Format: @trigger(event=\"graph.node.created.*.v1:ns:concept\") or @trigger(schedule=\"0 0 * * * *\").",
	"filter":   "Filter for automation triggers: a lambda of one parameter over the triggering row, as in @filter(row => row.status == \"open\").",
	"template": "On an automation: this is a work-spine TEMPLATE, invoked by a v1:work:run that named it rather than fired by the graph (memql#5048). It is the third way an automation can be reachable, alongside an event trigger and a schedule. A @template automation must carry no @trigger -- the load-time gate refuses the combination, so \"called\" and \"triggered\" stay distinct.",
	"loop":     "On an automation that closes a deliberate cycle: permits the cycle the load would otherwise refuse, bounds it to maxDepth runs of this automation per causal chain, and names the predicate that ends it. The @filter must exclude the rows where until holds.",
	"mode":     "How concurrent fires of this automation behave in one process: single, queued, restart or parallel, with max for queued and parallel. Without it an automation runs every fire in parallel.",
	// Capability (memql#2218, behavioral-constructs ADR §2.3).
	"sideEffect": "On a capability: the coarse risk class @sideEffect(\"read\"|\"write\"|\"exec\"). It is the authoritative side-effect class: it lives on the capability, not on the action that calls it, and must equal the class of the Go capability the declaration names, so an authored or generated action cannot claim a lower one.",
	// Pagination opt-out (epic 5, memql#1965).
	"unbounded": "On a list-returning query: opt out of the pagination authoring rule and the implicit 50-row runtime cap. Format: @unbounded(\"reason\"). The reason string is REQUIRED -- it documents why this query is a legitimate full-set read (small bounded catalog, sweep job, etc.) and is enumerated by the pagination audit report. A query that paginates/sorts is already bounded and must NOT carry @unbounded; the engine clamps the realized window to MEMQL_MEMORY_ENGINE_MAX_WINDOW regardless. See docs/public/language/authoring-rules.md.",
	// Temporal-access visibility (core-builtins ADR §2.3, memql#2305).
	// UTCP promotion (epic memql#1529 Phase 4 #1534).
	"utcp": "Expose this construct on the UTCP connector surface. On a query/mutation/automation it promotes the construct into its own first-class UTCP tool (otherwise it stays reachable via the generic run_query / run_mutation / run_automation dispatchers). On a tool it opts the tool into the curated connector allowlist: once ANY tool carries @utcp, the UTCP discovery manual lists only @utcp tools (otherwise -- zero tagged -- the full tool surface is reflected, so the annotation is inert until the curated set is tagged).",
	// Tool.
	"handler":              "Tool handler configuration. Format: @handler(type=\"query\", query=\"...\") / @handler(type=\"function\", name=\"...\").",
	"executionTime":        "Expected execution time hint: \"fast\", \"medium\", or \"slow\".",
	"destructive":          "Mark a tool as destructive (mutates/deletes); the tool loop gates it behind a confirmation.",
	"requiresConfirmation": "Require explicit user confirmation before the tool executes.",
	"allowedRoles":         "DEPRECATED (rule deprecated_allowed_roles, memql#5438): write @requiresAgentRole for an agent kind and @requiresRank for a person's role -- `memqlmigrate --rewrite=allowed-roles` rewrites it. It compares ONE role string whose meaning depends on who is calling: the acting agent's role (assistant / specialist) in an agent's tool loop, and the person's cluster role over UTCP. Two axes in one list is why it is leaving: neither list can be read without knowing which path the call arrives by. Until its window closes it keeps that behaviour, on every path a tool is listed or called by -- read by component/memql/tool_gate.go through Tool.IsAllowedForRole (tool_types.go).",
	"requiresAgentRole":    "The AGENT-KIND gate on a tool: only an agent whose role is one of the values may be offered the tool or call it -- @requiresAgentRole(\"assistant\") (memql#5438). The values are the v1:agents:agent concept's own `role` enum (assistant, specialist), and the load VALIDATES them against that declaration, so a value no agent can hold refuses boot rather than admitting nobody. It is the axis @requiresRank and @requiresCapability cannot express: they judge the PERSON a call is for, this judges WHICH AGENT is calling. A person calling over UTCP is not an agent, so a tool carrying it is neither listed nor callable for them. It replaces the agent half of the deprecated @allowedRoles; a tool with neither gate is callable by every agent and by an authenticated person over UTCP.",
	// Builtin.
	"executor": "Go executor name for builtin functions (integration.X.Y).",
	"args":     "Parse-time argument contract for builtin functions.",
	"alias":    "Additional name the builtin is registered under. Repeatable.",
	"sdk":      "Generator marker (sdk/gen reads from source); no engine effect.",
	// Prompt.
	"defaultProvider": "Default AI provider for prompt execution: an explicit pin that wins over every routing rule.",
	"templateFile":    "A template file beside the construct: on a prompt, the .tmpl rendered with the input fields; on a seed, the text of the seeded row's content.",
	// Provider.
	"type":     "Provider vendor type (e.g., \"OpenAI\", \"Anthropic\"); on a concept, the row kind (\"object\"/\"collection\"/\"reference\").",
	"model":    "Model identifier (e.g., \"gpt-5.4-mini\", \"claude-sonnet-4-6\").",
	"modality": "Provider modality (e.g., \"chat\", \"audio\", \"image\", \"embedding\").",
	"default":  "Mark this provider as the default for its modality; on a field, the value used when the caller omits it.",
	"base":     "Mark a vendor-level base provider (auth + type only).",
	"extends":  "Inherit configuration from a base provider.",
	// Shape.
	"row": "Shape kind: projects a concept's payload + row intrinsics (concept bound via the `shape <Concept> <name>` signature).",
	// Policy (AI Router provider-selection records). @primary is required; @fallback is repeatable.
	// Every entry is held to the closed entry grammar: a bare provider name,
	// fleet:strongest / fleet:fastest / fleet:<modelId>, app:* / app:<id>,
	// federation:cheapest / federation:strongest / federation:<providerName>, or policy:<name>.
	"primary":  "Required on a policy: the first entry the AI Router resolves. A provider name, a fleet: / app: / federation: selector, or policy:<name>.",
	"fallback": "On a policy: an entry tried when the ones before it cannot serve the call. Repeatable (order preserved). Same closed grammar as @primary.",
	// Rule (the call-metadata -> policy mapping the router evaluates in precedence order).
	"when":          "On a rule: the condition set, as keyword arguments. Closed keys, every one optional, all present keys ANDed: level, modality, prompt, role, actorRole, tag, touches. @when() with no arguments matches every call.",
	"policy":        "Required on a rule: the policy this rule resolves the call through.",
	"level":         "On a prompt: how much intelligence the call needs -- fast, strong, reasoning or embeddings. On a rule: the level to resolve at, OVERRIDING what the call declared.",
	"precedence":    "On a rule: evaluation order, highest first. A tie between two rules of the same locked-ness is a load error.",
	"onUnavailable": "On a rule: what happens when the chain is exhausted at the level -- \"degrade\" walks down to the next level and records that it did, \"park\" returns the refusal with the door report. Empty reads as degrade.",
	"exclude":       "On a rule: remove one concrete entry from the chain's resolution, e.g. @exclude(\"fleet:qwen3.5:7b\"). Repeatable.",
	"locked":        "On a rule: evaluate before every unlocked rule regardless of precedence. Accepted only in the embedded tree -- the loader refuses it elsewhere.",
	// Concept.
	"vendor":      "The AI vendor whose client serves this provider. Renamed from @type in epic memql#5375 -- one spelling per meaning, and a concept's @type (the row kind) is a different annotation.",
	"version":     "Version tag for a concept or a seed: a semver string, @version(\"1.0.0\"). Metadata only -- canonical ids are not versioned by it (#2613).",
	"scope":       "On a seed: \"global\" seeds once for the cluster, \"perUser\" once for every user. (On a concept @scope is retired -- every concept lives in the default partition, #56.)",
	"cache":       "Override the result-cache TTL for the query. Preferred form (#2618): @cache(300) -- the single ttl arg makes position unambiguous. The keyword form @cache(ttl=\"300\") keeps parsing. Pure reads cache BY DEFAULT (a 60s backstop) without this annotation; @cache sets a different TTL, longer or shorter. @cache(0) is the explicit \"never cache\" opt-out -- @nocache was retired with it (epic memql#5375), and one annotation for the TTL is the whole reason. The engine keys the cache on the plan signature (query/sort/limit/depth/shape + the keyset cursor) and evicts on any write to the read concept via the cache.invalidate.* broadcast channel -- cross-node eviction needs no per-concept routing rule.",
	"displayCard": "Rendering hints for concept-agnostic clients (memql#160): the field shown as a row's title (primary=, required) and the fields for the secondary, tertiary and status slots. Each must be a displayable field the concept declares, checked once the property set is known. Read by clients/os (src/apps/concepts/displayCard.ts, consumed by RowsPanel.tsx); test/dslconformance's displaycard_inventory_test.go requires every concept to declare or decline one.",
	"composable":  "The Materializer's mark (epic memql#4977, D2): this concept's rows are worth composing a file FROM. Bare, it takes the defaults; as= names the row kind, fields= lists the fields to compose from and list= names the query that lists the rows. Read by clients/os (src/apps/materializer/useCompose.ts) through integration.compose.composableConcepts.",
	// Two independent axes: `type` is what the ENGINE DOES with the edge (a
	// closed set), `as` is what the edge MEANS (open, form-validated only).
	// The target is a BARE concept name resolved through a file-top `use`
	// import -- the quoted canonical-ID form this doc used to show was retired
	// by memql#1067, so the editor was teaching an author the one spelling the
	// conformance gate rejects (memql#3661).
	"relationship":  "Foreign-key relationship metadata. Format: @relationship(type=\"parent\", field=\"x\", target=concept, direction=\"outgoing\"), plus an optional as=\"domainVerb\" label.",
	"rowAuthz":      docRowAuthz,
	"belongsTo":     "Declares WHICH ACCOUNT this concept's rows belong to, or that they belong to none. @belongsTo(account): every row belongs to one account, recorded in its `accountId` field, which the engine fills in at write time. @belongsTo(account, via=\"<field>\"): the row takes the account of the row that field names, and parent=\"<concept id>\" says which concept that is when the field carries no @relationship. @belongsTo(account, shared): as the first, and a row with no account is provided by the cluster to every account (a seeded skill beside one a person wrote). @belongsTo(account, stated): the concept's own mutations state the account, so the engine never fills the field in and never refuses a change to it. stays=\"signin\" | \"transit\" | \"machine\", beside any account form: the rows are the account's all the same, but never leave this cluster -- an account export counts them, prints the reason, and carries none. @belongsTo(cluster): the concept is cluster-wide and never inside an account. It RECORDS and opens a row to nobody: sharing a row with an account's members is @rowAuthz(account=...). A concept in a mounted product bundle that declares nothing is reported at load, and its rows count as cluster-wide until it does; that form is deprecated in 0.32.0 and refused from 0.34 (concept_belongs_to_undeclared).",
	"serverWritten": "Requires internal call origin for every write to this concept, including raw inserts and updates through named mutations. Does not grant read access or bypass row authorization. Use for service-authored evidence and configuration whose public capability validates a request before writing.",
	// Data origins (epic memql#4378). Two declarations, three derived
	// states, no fourth.
	"origin":     "Declares WHERE CHANGES TO THIS CONCEPT ARE MADE -- the system that owns the data. @origin(\"memql\") (the default when the annotation is absent) means MemQL originates it; @origin(\"<connector>\") names an external system, which makes the concept a MIRROR. A mirror is READ-ONLY BY CONSTRUCTION: component/memql refuses every write to it -- mutation, tool handler, raw insert or staged write -- that does not come from the connector the origin names, so what the badge says is what a reader may assume. The name must be a registered connector or the engine REFUSES BOOT naming the concept: a mirror nobody fills is a lie. Pairs with @mirroredTo to derive dataState (mirror | origin | native), which the registry, both SDKs and client data-origin displays read. See docs/public/concepts/data-origins.md.",
	"mirroredTo": "Declares WHO ELSE HOLDS A COPY of this MemQL-origin concept: @mirroredTo(\"shopify\"), or several names in one annotation. Every write to the concept appends one v1:platform:outboxEntry per target, in the write's own transaction, which a per-connector drain worker delivers with an idempotency key, backoff, dead-lettering and audit. Only valid on a MemQL-origin concept -- @mirroredTo beside an external @origin is REFUSED at load, because re-mirroring somebody else's data onward is the origin's job and a mirror that also publishes is a second origin wearing the first one's badge. Each named connector must be registered or the engine refuses boot: a mirror target nobody drains is a silent drop. See docs/public/concepts/data-origins.md.",
	// Fields.
	"required":     "The field is required: a concept write without it fails the schema, and a caller must pass an args / tool / prompt / builtin field that carries it. The `!` sigil after the type is the same thing.",
	"enum":         "The closed set of string values the field accepts: @enum(\"a\", \"b\"). The `enum(\"a\", \"b\")` type is the same constraint in one statement.",
	"pattern":      "A regular expression a string value must match, in Go's RE2 syntax. It is compiled at load on a concept field and an args field alike, so an expression that does not compile is refused there (`pattern_invalid`) rather than at the first write or call.",
	"minLength":    "The fewest characters a string value may carry.",
	"maxLength":    "The most characters a string value may carry.",
	"minimum":      "The INCLUSIVE lower bound on a numeric value.",
	"maximum":      "The INCLUSIVE upper bound on a numeric value.",
	"secret":       "The field holds a secret: emitted as x-secret, and every validation surface that quotes a rejected value redacts it (memql#3036). Not a secrecy guarantee -- see Concept.SecretFields for the limits.",
	"bytes":        "The field points at bytes in blob storage: one object, or with tree every object under the prefix it names. under=\"<place>\" is required: the place the row's own bytes live in, {id} for the row's id and {<owner>} for the field @rowAuthz(owner=...) names; a counted field may also use a literal place or any top-level string field. A key outside it is never read. Emitted as x-bytes. An account export copies the bytes the newest version of each carried row points at into the file; with counted it only counts them in the file's report. On a string or a list of strings.",
	"secretName":   "The field holds the NAME of a secret, never its value: emitted as x-secret-name. An account export lists each name it finds as a connection to set up again on the target; the value never travels. On a string or a list of strings.",
	"pii":          "The field is personally identifying: emitted as x-pii, and the hard-delete scrub (@scrubPii, memql#1711) zeroes every such field generically.",
	"serverSet":    "The field is stamped server-side (createdAt, createdBy, status, ...): never accepted from a mutation's caller args, but projected like any other field. Emitted as x-serverSet (memql#2035).",
	"open":         "On a nested object block: the block accepts keys it does not declare, suppressing the closed-by-default additionalProperties: false (memql#3641). For a block whose keys are data rather than schema.",
	"variant":      "A discriminated union: @variant(discriminator=\"kind\") on an object field, followed by one block per branch; the discriminator field's value picks the branch.",
	"internal":     "On a concept field: server-only (memql#2035) -- never projected by a shape's default projection and never accepted from a mutation's caller args; emitted as x-internal. (On a construct, @internal is retired, #2708.)",
	"autoInjected": "The field is filled by the runtime rather than the model: it is kept out of the input schema the model sees and stamped server-side (the calling agent's id, for example).",
}
