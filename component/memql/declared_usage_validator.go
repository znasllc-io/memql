package memql

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/znasllc-io/memql/component/language/compiler"
	"github.com/znasllc-io/memql/component/language/dslclause"
	languageParser "github.com/znasllc-io/memql/component/language/parser"
)

// validateDeclaredUsage walks a function definition's `@use*(...)`
// annotations and args-block fields and asserts each one is exercised
// somewhere in the body. Returns a load-time error naming the first
// stale declaration found. Mirrors Go's "imported and not used" /
// "declared but not used" discipline. (Phase G.3.g pt 4.)
//
// The validator runs on the RAW source (pre-path-translation) so
// `@use*` targets and args fields pass through unchanged.
//
// Inert cases:
//
//   - Unused-trait shapes / traits (concept-agnostic predicates) are
//     out of scope -- their body forms differ from function bodies
//     and they're already enforced by the kind validator.
//   - `@row` / `@actor` kind annotations on shapes are not checked
//     here. That is validateShapeBody's job (shape_body_validator.go):
//     it verifies the declared kind is honoured AND used -- every path
//     matches a declared kind, and every declared kind has at least one
//     matching path. This comment claimed as much for a long time
//     before any such validator existed (memql#3621), which is how a
//     kind-less shape, and an @row-only shape projecting actor.userId,
//     both loaded.
func validateDeclaredUsage(rawSource string, funcDef *languageParser.FunctionDef) error {
	if funcDef == nil {
		return nil
	}
	// Body slice from the raw source: everything inside the outermost
	// `{ ... }` of the construct. The receiver-style header is what
	// the rewriters emit (`func (Query) name(_ any) { ... }` / etc.),
	// so the outermost `{` is reliable.
	body := extractFunctionBody(rawSource)
	if body == "" {
		// No body to validate against (parsed AST without body text);
		// skip rather than guess.
		return nil
	}

	// Skip every annotation whose target appears INSIDE the
	// annotation's own argument list -- we want body references, not
	// the declaration itself. The annotation lines are stripped here
	// before the body-reference scan.
	bodyNoAnnotations := stripAttrLines(body)

	for _, attr := range funcDef.Attributes {
		if attr == nil {
			continue
		}
		switch attr.Name {
		case languageParser.AttrUseQuery,
			languageParser.AttrUseMutation,
			languageParser.AttrUseAutomation,
			languageParser.AttrUseBuiltin:
			// Call-style use: `name(...)` somewhere in the body.
			for _, name := range attr.UseTargets() {
				if !referencedAsCall(bodyNoAnnotations, name) {
					return fmt.Errorf("function %q: @%s(%s) declared but %s is never called in the body", funcDef.Name, attr.Name, name, name)
				}
			}
		case languageParser.AttrUseSpec,
			languageParser.AttrUseTrait,
			languageParser.AttrUseTool,
			languageParser.AttrUsePrompt,
			languageParser.AttrUseProvider,
			languageParser.AttrUseLogic:
			// Bare-name reference: `name` appears as a whole word
			// somewhere in the body.
			for _, name := range attr.UseTargets() {
				if !referencedAsBareName(bodyNoAnnotations, name) {
					return fmt.Errorf("function %q: @%s(%s) declared but %s is never referenced in the body", funcDef.Name, attr.Name, name, name)
				}
			}
		}
	}

	// args fields: each declared field must be referenced as `args.X`
	// or `ctx.X` (the legacy envelope alias the rewriter emits).
	//
	// Logic functions are exempt: they're called from automation steps
	// that always pass the triggering `event` payload (`logic name {
	// event: event }`). A cron-fired automation has nothing meaningful
	// in event, so the corresponding logic body legitimately ignores
	// it. Reflecting that as a validation pass keeps the convention
	// uniform across event-driven and cron-driven logics.
	if funcDef.ArgsSchema != nil && funcDef.Type != languageParser.FunctionTypeLogic {
		for _, field := range funcDef.ArgsSchema.Fields {
			if field == nil || field.Name == "" {
				continue
			}
			if !referencedAsArgsField(bodyNoAnnotations, field.Name) {
				return fmt.Errorf("function %q: args field %q declared but never referenced as args.%s in the body", funcDef.Name, field.Name, field.Name)
			}
		}
	}

	// ...and the symmetric direction: every `args.X` the body READS must be
	// declared (memql#3626).
	return validateArgsReferencesAreDeclared(body, funcDef)
}

// argsFieldReference matches the first segment of an `args.X` / `ctx.X` path.
// `ctx.` is the legacy envelope alias the struct-form rewriter emits and
// resolves to the same caller-arg AST node, which is why the reverse check
// accepts either spelling too.
var argsFieldReference = regexp.MustCompile(`\b(?:args|ctx)\.([A-Za-z_][A-Za-z0-9_]*)`)

// validateArgsReferencesAreDeclared refuses a body that reads an `args.X`
// absent from the construct's `args { }` block (memql#3626).
//
// # Why this direction was the one that mattered
//
// Only the other direction existed -- "declared but never referenced", above.
// An UNDECLARED read was silent, and silence covered two different failures:
//
//   - An author typo (`args.userld` for `args.userId`) produced a field that
//     is simply ABSENT from the written payload. Nothing logged, nothing
//     failed; the row was just missing a value. That is the memql#3605
//     outcome reached by another route.
//   - A caller who supplied the undeclared name got it BOUND AND WRITTEN
//     while bypassing every check the declared schema exists to run --
//     @required, type, @enum, @pattern -- because validateFunctionArgs
//     iterates DECLARED fields, and rejectUnknownArgs (the check that would
//     have caught it) is gated behind strictUnknownArgs, i.e. the UTCP
//     boundary only. An internal caller walked straight past a documented
//     validation surface.
//
// # Scope
//
// Uniform across every function kind, automations included: since the
// event-payload-binding work (memql#2352), an automation's `args` IS its
// declared block -- the trigger payload is bound INTO that contract and
// validated against it -- while the triggering event rides its own `event`
// envelope. So there is no ambient `args.topic` / `args.payload` an
// automation reads without declaring, and no exemption to carve.
//
// One case is DEFERRED rather than exempt -- a Logic reading an undeclared
// `event`, which validateLogicEventBinding (memql#1706) already refuses with a
// message written for exactly that mistake. It stays refused; see the skip
// below.
//
// Comments and string literals are blanked before the scan, so prose
// mentioning an `args.X` (or a query string embedding one) cannot fail a
// load.
func validateArgsReferencesAreDeclared(body string, funcDef *languageParser.FunctionDef) error {
	if body == "" || funcDef == nil {
		return nil
	}
	declared := map[string]bool{}
	if funcDef.ArgsSchema != nil {
		for _, field := range funcDef.ArgsSchema.Fields {
			if field != nil && field.Name != "" {
				declared[field.Name] = true
			}
		}
	}

	// Blank comments + strings FIRST (so a multi-line literal cannot desync
	// the scan), then drop annotation lines, then the reads of a lambda
	// parameter named `args`.
	scanned := blankShadowedArgs(stripAttrLines(languageParser.BlankCommentsAndStrings(body)))
	for _, match := range argsFieldReference.FindAllStringSubmatch(scanned, -1) {
		name := match[1]
		if declared[name] {
			continue
		}
		// A Logic reading an undeclared `event` is the SAME defect with a
		// better diagnosis already written: validateLogicEventBinding
		// (memql#1706) refuses it a few lines later in the loader and names
		// the runner-threading reason plus the exact args line to add. Leave
		// that case to its owner rather than pre-empting it with a generic
		// message. It stays refused either way; only the wording differs.
		if name == "event" && funcDef.Type == languageParser.FunctionTypeLogic {
			continue
		}
		if len(declared) == 0 {
			return fmt.Errorf("function %q: body reads args.%s but the construct declares no args block -- an undeclared arg is silently absent when the caller omits it, and bypasses @required / type / @enum / @pattern when the caller supplies it; add `args { %s <type> }` [%s]", funcDef.Name, name, name, compiler.CodeArgsUndeclared)
		}
		// The rule id is the automation compiler's for the same read (memql#5426):
		// one rule, one code, whichever construct makes the read.
		return fmt.Errorf("function %q: body reads args.%s, which is not declared in the args block (declared: %s) -- an undeclared arg is silently absent when the caller omits it, and bypasses @required / type / @enum / @pattern when the caller supplies it [%s]", funcDef.Name, name, strings.Join(sortedDeclaredArgsNames(declared), ", "), compiler.CodeArgsUndeclared)
	}
	return nil
}

// blankShadowedArgs blanks every `args` a lambda parameter of that name binds
// in view -- a comment- and string-blanked body -- so the scan above reads only
// the construct's own arguments (memql#5426 review).
//
// A bare name resolves to a lambda parameter in scope before a reserved root,
// so inside `items.where(args => args.active)` the read is the element's, not
// an argument of the construct. The automation compiler has always answered
// that way (its walk treats a lambda's parameters as locals), while this scan,
// which reads text, refused `args.active` as undeclared in a query or a logic
// -- one spelling, two verdicts, depending on the construct it sat in.
//
// A lambda's body runs as far as it can (`=>` binds loosest): to the bracket
// that encloses the lambda, a comma that ends its argument, or, outside any
// bracket, the end of its clause (dslclause.ContinuesClause).
func blankShadowedArgs(view string) string {
	var out []byte
	for arrow := strings.Index(view, "=>"); arrow >= 0; {
		if lambdaParamsName(view, arrow, "args") {
			if out == nil {
				out = []byte(view)
			}
			end := lambdaBodyEnd(view, arrow+2)
			for i := arrow + 2; i+4 <= end; i++ {
				if view[i:i+4] == "args" && !identByteAt(view, i-1) && !identByteAt(view, i+4) {
					copy(out[i:i+4], "    ")
				}
			}
		}
		next := strings.Index(view[arrow+2:], "=>")
		if next < 0 {
			break
		}
		arrow += 2 + next
	}
	if out == nil {
		return view
	}
	return string(out)
}

// lambdaParamsName reports whether the lambda whose `=>` is at arrow names
// name among its parameters: `name =>` or `(a, name) =>`.
func lambdaParamsName(view string, arrow int, name string) bool {
	j := arrow - 1
	for j >= 0 && (view[j] == ' ' || view[j] == '\t' || view[j] == '\n' || view[j] == '\r') {
		j--
	}
	if j < 0 {
		return false
	}
	if view[j] == ')' {
		open := strings.LastIndexByte(view[:j], '(')
		if open < 0 {
			return false
		}
		for _, param := range strings.Split(view[open+1:j], ",") {
			if strings.TrimSpace(param) == name {
				return true
			}
		}
		return false
	}
	k := j
	for k >= 0 && identByteAt(view, k) {
		k--
	}
	return view[k+1:j+1] == name
}

// lambdaBodyEnd is the offset one past the last byte of the lambda body that
// starts at start.
func lambdaBodyEnd(view string, start int) int {
	depth := 0
	for i := start; i < len(view); i++ {
		switch view[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth == 0 {
				return i
			}
			depth--
		case ',':
			if depth == 0 {
				return i
			}
		case '\n':
			if depth > 0 {
				continue
			}
			lineStart := strings.LastIndexByte(view[:i], '\n') + 1
			rest := view[i+1:]
			next := ""
			for _, line := range strings.Split(rest, "\n") {
				if next = strings.TrimSpace(line); next != "" {
					break
				}
			}
			if !dslclause.ContinuesClause(strings.TrimSpace(view[lineStart:i]), next) {
				return i
			}
		}
	}
	return len(view)
}

// identByteAt reports whether view[i] is an identifier byte; false out of
// range.
func identByteAt(view string, i int) bool {
	if i < 0 || i >= len(view) {
		return false
	}
	c := view[i]
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// sortedDeclaredArgsNames returns a declared-args set's names in a stable
// order so a load error reads the same on every replica.
func sortedDeclaredArgsNames(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// extractFunctionBody returns the text of a construct's body, or the empty
// string when it finds none -- which every caller (declared-usage,
// actor-binding, logic event-field and event-binding validators) reads as
// "no body" and skips its check on. So a header it does not know is four
// validators failing open at once, and there are exactly two headers:
//
//   - the receiver form the rewriter emits for every construct it rewrites,
//     `func (Receiver) name(...) { ... }` (extractReceiverBody);
//   - a statement-body logic, `logic <name> { ... }`, which the rewriter
//     leaves as written for the statement parser (epic memql#5370;
//     extractStatementLogicBody). Before the statement parser every logic
//     reached here in the receiver form, and a statement body found no
//     header at all: a logic that read the actor without `@actor`, an
//     undeclared `args.x` or an event field outside its `@eventField` loaded.
func extractFunctionBody(source string) string {
	if body := extractReceiverBody(source); body != "" {
		return body
	}
	return extractStatementLogicBody(source)
}

// statementLogicHeader is a statement-body logic's header line, and
// statementArgsBlock the `args { ... }` block that opens its body.
var (
	statementLogicHeader = regexp.MustCompile(`(?m)^[ \t]*logic[ \t]+[A-Za-z_][A-Za-z0-9_]*[ \t]*\{`)
	statementArgsBlock   = regexp.MustCompile(`\A\s*args[ \t]*\{`)
)

// extractStatementLogicBody returns a statement-body logic's statements: the
// text inside `logic <name> { ... }` after its `args { }` block, which
// declares what the body reads and is not itself a read. Braces are matched
// on a copy with comments and strings blanked (parser.BlankCommentsAndStrings,
// which keeps every offset), and the body is cut from the original.
func extractStatementLogicBody(source string) string {
	view := languageParser.BlankCommentsAndStrings(source)
	loc := statementLogicHeader.FindStringIndex(view)
	if loc == nil {
		return ""
	}
	open := loc[1] - 1
	end := findMatchingCloseBraceRune(view, open)
	if end < 0 {
		return ""
	}
	start := open + 1
	if m := statementArgsBlock.FindStringIndex(view[start:end]); m != nil {
		argsEnd := findMatchingCloseBraceRune(view, start+m[1]-1)
		if argsEnd < 0 || argsEnd > end {
			return ""
		}
		start = argsEnd + 1
	}
	return source[start:end]
}

// extractReceiverBody returns the contents between the first
// `func (Receiver) name(...) {` opening brace and its matching closing
// brace, the receiver form the rewriter emits. Returns the empty string
// when there is none. The body lives inside the first top-level `{ ... }`.
//
// # String state is TRACKED, not inferred from the preceding byte
//
// This scan used to decide whether a `"` closed the literal with a
// ONE-BYTE LOOKBACK (`source[i-1] != '\\'`), which cannot tell an
// ESCAPED quote (`\"`) from a quote that follows a COMPLETED `\\`
// escape (memql#3190). A body containing a literal ending in a
// backslash pair therefore never left string state: the braces after
// it stopped being counted, depth never returned to zero, and this
// returned "" -- which every caller (declared-usage, actor-binding,
// logic event-field and event-binding validators) reads as "no body"
// and skips its check on. One mis-scanned literal, four validators
// failing open at once.
//
// # Why this is local and does not delegate
//
// It returns a slice of the ORIGINAL source, so the caller's offsets
// have to be offsets into the original. The shared scrubbers
// (baseparser.BlankComments, parser.BlankCommentsAndStrings) return a
// BLANKED COPY: scanning one would find the right brace positions,
// but the body would then have to be spliced back out of the original
// anyway, and the body-opener heuristic below inspects the real
// preceding text, not a blanked view of it. Same conclusion, for the
// same reason, as memql#3102's scanSegments.
//
// To be explicit about the state of the tree rather than only about
// the correct implementations in it: correct scanners existed here
// before this change AND so did nine buggy ones, this being one of
// them. memql#3190 enumerated and converted all nine; the gate in
// core/baseparser (TestNoOneByteLookbackQuoteScan) is what stops a
// tenth.
func extractReceiverBody(source string) string {
	open := -1
	depth := 0
	inString := false
	escaped := false
	for i := 0; i < len(source); i++ {
		c := source[i]
		if inString {
			switch {
			case escaped:
				// This byte was escaped by the backslash before it; the
				// escape is now spent. A `\\` pair therefore leaves
				// escaped false, so the NEXT quote closes the literal.
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
			escaped = false
		case '{':
			if open < 0 {
				// Heuristic: only count `{` AFTER a `func ` / `query ` /
				// `mutation ` / `automation ` keyword to avoid the
				// annotation-call form `@enum("a", "b")` and the
				// args-block `args { ... }`. Easier: pick the LAST
				// `{` that's preceded by a `)` (the function-arg-
				// list close) or by the construct's body-opener.
				if precededByBodyOpener(source[:i]) {
					open = i
					depth = 1
				}
			} else {
				depth++
			}
		case '}':
			if open < 0 {
				continue
			}
			depth--
			if depth == 0 {
				return source[open+1 : i]
			}
		}
	}
	return ""
}

// precededByBodyOpener reports whether the text immediately preceding
// position p is the header line of a function definition.
//
// There is exactly ONE recognised header here -- the parser-emitted form
// after the struct rewriters run:
//
//   - `func (Receiver) name(<args>) <returns> {`
//
// The author-facing struct-form headers of the constructs the rewriter
// rewrites (`query NAME {` / `mutation NAME {` -- parser.StructFormKeywords)
// cannot reach here: the snapshot every caller of extractFunctionBody is fed
// (`rawSourceForUsage` in function_loader.go) is taken AFTER NormaliseAll,
// which has already rewritten each of those keywords into the
// `func (Receiver)` shape above. A statement-body logic is the one struct
// form NormaliseAll leaves as written (the statement parser reads it, epic
// memql#5370), and extractStatementLogicBody finds it, not this arm. The
// native keywords the rewriter leaves alone (`spec` / `trait` / `action`)
// parse to SpecDef / ActionDef, never a *FunctionDef, so they never reach
// this validator either. A struct-form keyword arm here would be dead by
// construction, and a stale one silently invited a fail-open (a header miss
// makes extractFunctionBody return "" and every caller skip its check), so
// it is deliberately absent -- memql#3194.
//
// The check looks at the last logical line ending at `prefix`; the
// header keyword must open that line (the rest of the header, up to
// and including `<retType>`, may follow it).
func precededByBodyOpener(prefix string) bool {
	trimmed := strings.TrimRight(prefix, " \t\r\n")
	if trimmed == "" {
		return false
	}
	nl := strings.LastIndexByte(trimmed, '\n')
	if nl < 0 {
		nl = 0
	} else {
		nl++
	}
	line := strings.TrimSpace(trimmed[nl:])
	return strings.HasPrefix(line, "func ") || strings.HasPrefix(line, "func\t")
}

// stripAttrLines removes lines that contain `@<word>(...)` annotation
// declarations so the body-reference scan doesn't count the
// declaration itself as a use.
//
// Conservative: only drops lines whose first non-whitespace character
// is `@`. Multi-line annotations are rare in MemQL DSL and not used
// in the @use* family.
func stripAttrLines(body string) string {
	var b strings.Builder
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmed, "@") {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

func referencedAsCall(body, name string) bool {
	re := regexp.MustCompile(`\b` + regexp.QuoteMeta(name) + `\s*\(`)
	return re.MatchString(body)
}

func referencedAsBareName(body, name string) bool {
	re := regexp.MustCompile(`\b` + regexp.QuoteMeta(name) + `\b`)
	return re.MatchString(body)
}

func referencedAsArgsField(body, fieldName string) bool {
	// Authors write `args.<field>`; the struct-form rewriter emits
	// the legacy `ctx.<field>` shape but also leaves any directly-
	// authored `args.<field>` references intact. Accept either.
	argsRe := regexp.MustCompile(`\bargs\.` + regexp.QuoteMeta(fieldName) + `\b`)
	if argsRe.MatchString(body) {
		return true
	}
	ctxRe := regexp.MustCompile(`\bctx\.` + regexp.QuoteMeta(fieldName) + `\b`)
	return ctxRe.MatchString(body)
}
