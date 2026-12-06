package dslspec

import (
	"github.com/znasllc-io/memql/component/language/functions"
	"github.com/znasllc-io/memql/component/language/parser"
)

// lexicon.go holds the non-construct vocabulary: control-flow / clause /
// reserved keywords, the operator set (projected from the operator table since
// memql#5365), and the field type names. These tables are the SoT for the
// corresponding sense surfaces (which previously hard-coded a stale set that
// still carried `has` and `array`).

// keywords returns reserved words that are not top-level constructs:
// control-flow words used inside logic/automation bodies, the body clause
// keywords (derived from the parser's clause table, bodyClauseKeywords), the
// reserved engine identifiers, and `use`.
func keywords() []Keyword {
	out := controlKeywords()
	out = append(out, bodyClauseKeywords()...)
	return append(out, reservedKeywords()...)
}

// bodyClauseKeywords returns one clause keyword per body clause any
// construct accepts, in the order the constructs list them, DERIVED from
// parser.BodyClauses (memql#5359) -- the hand list this replaced lacked sort,
// paginate, asOf, count and precondition. The doc of each is
// clauseDocs'; a clause without one fails the drift test.
func bodyClauseKeywords() []Keyword {
	seen := map[string]bool{}
	var out []Keyword
	for _, kw := range constructKeywords() {
		for _, clause := range parser.BodyClauses(kw) {
			if seen[clause] {
				continue
			}
			seen[clause] = true
			out = append(out, Keyword{
				Name:    clause,
				Doc:     clauseDocs[clause],
				Kind:    "clause",
				Grammar: clauseGrammar[clause],
			})
		}
	}
	return out
}

// clauseDocs is the one-line doc of each body clause.
var clauseDocs = map[string]string{
	"args":         "Input-schema block: declares caller-passed args read as args.X in the body.",
	"filter":       "Query clause: `filter row => <predicate>`, the boolean predicate over the row, pushed down to SQL. A line clause -- it takes the rest of its line and the lines after it that open with an operator; no block.",
	"refine":       "Query clause: `refine row => <predicate>`, a predicate the database cannot run, applied in process to each page `paginate` reads, so a page may come back short. Requires paginate; never with count.",
	"shape":        "Query clause: names the projection shape for the result -- `shape <name>`. (Also the `shape` construct keyword and the `<expr> with shape(...)` expression.)",
	"sort":         "Query clause: order the result -- `sort \"row.createdAt\", \"desc\"`. Payload keys are bare; row intrinsics take the row. namespace.",
	"paginate":     "Query clause: bound the result to a window -- `paginate 25`. A list-returning query carries paginate, sort, count or @unbounded(\"reason\") (memql#1965).",
	"asOf":         "Query clause: read the stream as of a moment -- `asOf latest`, or `asOf args.at ?? latest`. Query-only (core-builtins ADR 2.3).",
	"count":        "Query clause: aggregate the matching set to {count: N, atLeast: B} -- a bare `count`. The count reads up to the engine's window: past it, N is the window and atLeast is true. Mutually exclusive with shape, sort and paginate.",
	"insert":       "Mutation block: the row to create. Exactly one insert OR update per mutation.",
	"update":       "Mutation block: partial read-merge-write of an existing row (keyed by id).",
	"accept":       "Write-block sugar: `accept { name, ... }` lists the public fields the mutation accepts -- each auto-binds to its same-named arg (`name` -> `name: args.name`). Every name must be a declared arg. Nested inside insert{}/update{} (or top-level, which means insert). Never mixed with loose fields.",
	"stamp":        "Write-block sugar: `stamp { key: value, ... }` carries the server-set fields beside an accept{} list. Nested inside insert{}/update{} (or top-level with accept, which means insert).",
	"precondition": "Automation block: `precondition <name> { check: <expr> }`, a deterministic check that must hold before the statements run (Epic 4, memql#2139). Its body is `key: value` entries, NOT statements: three keys -- `check:` the boolean expression, required; `literal:` the machine-specific literal it asserts, for the repair loop; `description:` the context the miss signal carries. A block with no `check:` is refused at load.",
	"params":       "Provider block: the model parameters this provider is called with -- context window, completion cap and the per-million input and output costs the router bills against. Written `params { contextWindow 128000 ... }`, one `key value` pair per line.",
	"auth":         "Provider block: vendor auth (e.g. apiKey env(\"...\")).",
}

// clauseGrammar is the EBNF right-hand side of each body clause's production,
// read by the generated grammar (memql#5388). It sits beside clauseDocs for
// the same reason clauseDocs sits here: parser.BodyClauses says WHICH clauses
// a body accepts and IsLineClause says whether one opens a block, but neither
// can say what a clause's own contents are -- `sort` takes two strings,
// `paginate` a number, `count` nothing at all.
//
// A clause the parser gains with no entry here fails the drift test
// (TestClauseKeywordsCarryAGrammar), so the generated page cannot list a
// clause it cannot spell.
var clauseGrammar = map[string]string{
	"args":   `"args" "{" <field>* "}"`,
	"filter": `"filter" <lambda>`,
	"refine": `"refine" <lambda>`,
	"shape":  `"shape" <name>`,
	// A sort clause takes the rest of its line and hands it to the `sort`
	// directive whole, so it carries as many keys and directions as the
	// author writes -- `sort "priority", "desc", "row.createdAt", "desc"` is
	// one clause, and `[ "," <string> ]` could derive only the first pair.
	"sort":     `"sort" <string> { "," <string> }`,
	"paginate": `"paginate" <number>`,
	"asOf":     `"asOf" ( "latest" | <expression> )`,
	"count":    `"count"`,
	// A write block separates its entries by a NEWLINE **or** a comma, and
	// drops a trailing one (parser.splitInsertFields). The grammar has no
	// newline terminal, so the comma is optional -- `{ "," <entry> }` said
	// the comma was required and no shipped mutation writes one.
	"insert": `"insert" "{" ( <write-entry> [ "," ] )* "}"`,
	"update": `"update" "{" ( <write-entry> [ "," ] )* "}"`,
	"accept": `"accept" "{" ( <name> [ "," ] )* "}"`,
	"stamp":  `"stamp" "{" ( <map-entry> [ "," ] )* "}"`,
	// A precondition body is NOT statements. The statement parser only
	// brace-matches the block (parser.skipV1PreconditionBlock) and the
	// automations loader reads its `key: value` lines with a regex
	// (automations.parsePreconditionBody), over a CLOSED key set, with
	// `check:` required. Publishing `<statement>*` here was the worst shape
	// this grammar could take: a decoder held to it emits statements, the
	// parser brace-skips them without complaint, `check` comes out empty, and
	// the automation is refused at load with "a `check:` boolean expression
	// is required" -- a refusal the grammar caused and does not mention.
	"precondition": `"precondition" <name> "{" <precondition-entry>* "}"`,
	// A provider's two blocks are NOT map entries and never were: their
	// parsers (parseProviderParamsBlock, parseProviderAuthBlock) read
	// `<key> <literal>` with NO COLON, and auth reads one more form, the
	// `env("VAR")` placeholder the loader substitutes at startup. The
	// `<map-entry>*` these used to carry required a colon the language does
	// not write and admitted an arbitrary expression it does not read -- and
	// the params doc above had spelled `params { contextWindow 128000 ... }`
	// correctly all along, in the same table entry.
	"params": `"params" "{" <param-entry>* "}"`,
	"auth":   `"auth" "{" <auth-entry>* "}"`,
}

// controlKeywords are the control-flow words of logic / automation bodies.
func controlKeywords() []Keyword {
	return []Keyword{
		// Statements (logic / automation bodies, edition 2026, epic memql#5370).
		// One statement per line, run in the order written; a name is bound once
		// and read by the statements after it. Their trailing clauses (retry,
		// wait, on) are control words too: "clause" is a body clause of the
		// parser's clause tables (bodyClauseKeywords).
		{Name: "if", Doc: "Conditional statement: `if <cond> { ... } else if <cond> { ... } else { ... }`. A name bound in a branch is readable after the chain -- absent if the branch that binds it did not run -- and the branches of one chain may bind the same name. For a conditional VALUE write the expression `p ? a : b`.", Kind: "control", Grammar: `"if" <expression> "{" <statement>* "}" { "else" "if" <expression> "{" <statement>* "}" } [ "else" "{" <statement>* "}" ]`, Heads: "statement"},
		{Name: "else", Doc: "Alternative branch of an if statement, on the closing brace's line: `} else {`.", Kind: "control"},
		{Name: "for", Doc: "Loop statement: `for item in <source> [if <cond>] [parallel(N)] { ... }` -- the loop variable and every name bound in the body exist in each iteration only. The optional parallel limit is a literal 2..64; its iterations cannot return. Without it, a return ends the enclosing body. Trailing clause: `on error continue`.", Kind: "control", Grammar: `"for" <name> "in" <expression> [ "if" <expression> ] [ "parallel" "(" <number> ")" ] "{" <statement>* "}" [ <trailing-clause> ]`, Heads: "statement"},
		{Name: "switch", Doc: "Switch statement: `switch <value> { case <literal>[, <literal>] { ... } default { ... } }` -- the first case whose label equals the value runs, else the default. Its names share the switch's scope, as an if chain's do.", Kind: "control", Grammar: `"switch" <expression> "{" { "case" <literal> { "," <literal> } "{" <statement>* "}" } [ "default" "{" <statement>* "}" ] "}"`, Heads: "statement"},
		{Name: "case", Doc: "A switch branch: `case <literal>[, <literal>] { ... }`. A label is a literal, written once per switch.", Kind: "control"},
		{Name: "default", Doc: "The switch branch that runs when no case matches.", Kind: "control"},
		{Name: "parallel", Doc: "Parallel statement: `parallel { branch <label> { ... } ... } [wait any]`. A named form, `results := parallel { ... }`, waits for every branch and captures its return value as `results.<label>`. Other branch names remain private. A failed branch stops the others unless its failed call uses `on error continue`. An unbound branch cannot return. Trailing clause: `on error continue`.", Kind: "control", Grammar: `[ <name> ":=" ] "parallel" "{" { "branch" <name> "{" <statement>* "}" } "}" [ "wait" "any" ] [ <trailing-clause> ]`, Heads: "statement"},
		{Name: "branch", Doc: "One list of a parallel statement: `branch <label> { ... }`.", Kind: "control"},
		{Name: "publish", Doc: "Publish statement, in an automation: `publish \"<topic>\" { key: value, ... }` puts an event on the bus. A logic may not publish (D14): publish from the automation that calls it.", Kind: "control", Grammar: `"publish" <string> "{" <map-entry> { "," <map-entry> } "}"`, Heads: "statement"},
		{Name: "return", Doc: "End the body: `return <expr>`, or `return <call>` for what the call returns. The VALUE IS OPTIONAL -- a bare `return` ends the body with none, which is what an automation writes to leave early out of an `if` branch. A logic's last statement is its return; an automation's return is its run's outcome.", Kind: "control", Grammar: `"return" [ <construct-call> | <expression> ]`, Heads: "statement"},
		{Name: "retry", Doc: "Trailing clause of a construct call: `<call> retry(n)` runs a failed call up to n more times. Written after `on surface(...)` and before `on error continue`.", Kind: "control", Grammar: `"retry" "(" <number> ")"`, Heads: "trailing"},
		{Name: "wait", Doc: "Trailing clause of a parallel: `wait any` ends it when one branch ends. `wait all` is the default and is not written.", Kind: "control", Grammar: `"wait" ( "any" | "all" )`, Heads: "trailing"},
		{Name: "on", Doc: "Trailing clauses: `on surface(\"<name>\")` names where an action runs; `on error continue` records a failed call, for or parallel and goes on, its name left absent (`on error stop` is the default and is not written).", Kind: "control", Grammar: `"on" "surface" "(" <string> ")" | "on" "error" ( "continue" | "stop" )`, Heads: "trailing"},
		{Name: "in", Doc: "Membership test: `args.tag in row.tags`, or `row.kind in [\"a\", \"b\"]`. The single membership operator (`has` and the `.contains(v)` collection method are retired).", Kind: "control"},
		{Name: "startsWith", Doc: "String-prefix test: `row.name startsWith \"lit\"`, a list of prefixes (ANY of), or an arg. An empty list and a blank prefix match nothing (memql#4208).", Kind: "control"},
	}
}

// reservedKeywords are the reserved engine identifiers and `use`.
func reservedKeywords() []Keyword {
	return []Keyword{
		// Reserved engine identifiers (bare top-level names, not args).
		{Name: "now", Doc: "Reserved: RFC3339 timestamp captured at eval start.", Kind: "reserved"},
		{Name: "actor", Doc: "Reserved: the auth envelope. Closed member set (#2623): userId, role, workScope, identityId, isClusterOwner, primaryEmail, now, plus the legacy isOwner alias. Reading it requires @actor in the construct preamble (#2621).", Kind: "reserved", Properties: []KeywordProperty{
			{Name: "userId", Doc: "The acting user's id."},
			{Name: "role", Doc: "Cluster role: owner / admin / developer / writer / reader."},
			{Name: "workScope", Doc: "Authenticated product environment for Work; empty for the OS journal."},
			{Name: "identityId", Doc: "The credential row (token, magic-link, PAT)."},
			{Name: "isClusterOwner", Doc: "Bool short-circuit; bypasses the per-partition ACL."},
			{Name: "primaryEmail", Doc: "The acting user's primary email address."},
			{Name: "now", Doc: "RFC3339 timestamp at evaluation start (the shape-body spelling of the reserved `now`)."},
			{Name: "isOwner", Doc: "Legacy alias of isClusterOwner.", AliasOf: "isClusterOwner"},
		}},
		{Name: "partition", Doc: "Reserved: the active partition for this call.", Kind: "reserved"},
		{Name: "config", Doc: "Reserved namespace for the allow-listed configuration values a body may read, as `config.<key>`. The allow-list is component/config/policy_exposable.go; a key outside it is not readable from the DSL at all, so configuration cannot leak into a construct by accident.", Kind: "reserved"},
		{Name: "trace", Doc: "Reserved engine identifier for the current call's trace context. It is reserved so an args field or a local cannot take the name and shadow it; no construct in the tree reads it today.", Kind: "reserved"},
		{Name: "args", Doc: "Reserved namespace for caller-passed inputs (args.X).", Kind: "reserved"},
		{Name: "payload", Doc: "Reserved: bound-concept row payload (payload.X) -- valid in query filter/shape only (SQL pushdown).", Kind: "reserved"},

		// Import.
		{Name: "use", Doc: "File-top import: use <domain>.<construct>.{ names }.", Kind: "import"},
	}
}

// operators returns the v1 expression operators, projected row for row from
// the one operator table (component/language/functions, Operators) -- symbol,
// prose, absence rule and precedence -- so no operator is described in two
// places (memql#5365). The retired `;`-AND / `,`-OR separators and the `has`
// membership operator are not in that table; the drift test asserts they never
// reappear here.
//
// `!` is a working operator everywhere in v1: the evaluators give it the
// record's two-valued meaning (every predicate answers true or false, absent
// included). Its old Doc warned that it was refused at load (memql#3630), which
// was true of the pre-v1 converters and is exactly what this epic changes.
func operators() []Operator {
	table := functions.Operators()
	out := make([]Operator, 0, len(table))
	for _, op := range table {
		out = append(out, Operator{
			Symbol: op.Symbol, Doc: op.Doc, Name: op.Name, Kind: op.Kind,
			Form: op.Form, Absence: op.Absence, Level: op.Level,
		})
	}
	return out
}

// fieldTypes returns the type names valid in a concept field, args field, or
// declarative-construct body field. `array` is retained as a deprecated
// spelling that the grammar still accepts but flags (migrate to []T).
//
// The table is what the generated grammar ENUMERATES, so a word missing from
// it is a word the grammar refuses and a model is taught not to write. `any`,
// `boolean`, `integer` and `number` are here because the engine reads them
// everywhere a type word is read -- expr_lower.go's argTypeWord,
// function_validator.go's type check and function_tools.go's schema converter
// all answer to each -- and because this engine's own DSL tree writes them 196
// times between them. Leaving them out is the one mistake this table can make
// that nothing downstream can correct.
func fieldTypes() []FieldType {
	return []FieldType{
		{Name: "string", Doc: "UTF-8 text of any length. It is the type an enum, a pattern and a length bound narrow, and the one an absent value reads as the empty string in."},
		{Name: "int", Doc: "A whole number, positive or negative. Bound it with @minimum and @maximum, which are inclusive; a discrete numeric set has no annotation, because @enum takes string literals only."},
		{Name: "float", Doc: "A number with a fractional part, carried as a JSON number. @minimum and @maximum bound it inclusively, and a value that arrives as an integer is accepted."},
		{Name: "bool", Doc: "True or false, and nothing else. There is no truthiness in the language, so a bool field is the only thing a condition may read directly; `false` is a value and is never coalesced away by `??`."},
		{Name: "datetime", Doc: "An RFC 3339 timestamp, carried as a string. Strings order by byte, so an RFC 3339 field orders by time under `<` and `>`, and `addDuration` and `daysBetween` take and return this type."},
		{Name: "object", Doc: "A nested object -- a JSON map of further fields, declared as a block. Read a leaf through the optional-member operator (`row.?lineage.planId`) wherever the object itself may be absent, which the load requires."},
		{Name: "enum", Doc: "Restricted value set. First-class parameterized form (#2618): `status enum(\"open\", \"closed\")` -- self-contained, same representation as the legacy `string @enum(...)` pair (which keeps parsing)."},
		{Name: "any", Doc: "No declared type: the field takes whatever the caller sends, and nothing checks it. It is what an automation's args block writes for the fields of a trigger payload, where the concept the event came from has already declared their types. Write it only there: `any` is the one spelling that buys no validation, and a named type is what makes a wrong value a refusal instead of a surprise further down."},
		{Name: "boolean", Doc: "True or false: the second spelling of `bool`, and the same type everywhere. The args validator, the schema a tool advertises and the expression lowering all answer to either word, so which to write is house style -- and `bool` is the one the rest of this table is written in."},
		{Name: "integer", Doc: "A whole number: the second spelling of `int`, and the same type everywhere. The args validator accepts a JSON number under either word only when it is whole, and the tool schema emits `\"integer\"` for both."},
		{Name: "number", Doc: "A JSON number, whole or fractional. Broader than `int`, which refuses a fraction, and the word a tool's or a prompt's schema emits for `float` -- so a field that must take both is `number` or `float`, never `int`."},
		{Name: "array", Doc: "Deprecated list spelling.", Deprecated: true, ReplacedBy: "[]T"},
	}
}
