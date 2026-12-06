package memql

import (
	"strings"
	"testing"

	memoryNodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	languageParser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql/baseloader"
)

// undeclared_args_3626_test.go -- memql#3626.
//
// declared_usage_validator.go refused "args field declared but never
// referenced" and nothing else. The opposite direction -- a body READING an
// `args.X` that the args block never declared -- loaded clean, and covered two
// different failures with the same silence:
//
//   - the author typo (`args.userld`), whose field is simply ABSENT from the
//     written payload;
//   - the caller-supplied undeclared name, which is BOUND AND WRITTEN while
//     bypassing @required / type / @enum / @pattern, because
//     validateFunctionArgs iterates DECLARED fields and rejectUnknownArgs is
//     gated behind the UTCP boundary.

func undeclaredArgsRegistry() memoryNodes.Registry {
	return newMemoryRegistry(map[string]*memoryNodes.Concept{
		"v1:identity:user": {Name: "v1:identity:user"},
	})
}

// The issue's fixture, verbatim in shape: one declared arg, one that is not.
func TestUndeclaredArgsReferenceIsRefusedAtLoad(t *testing.T) {
	src := `use identity.concepts.{ user }

@description("probe")
mutation user zzargProbeUndecl {
  args {
    userId string!
  }
  insert {
    id: args.userId
    name: args.neverDeclared
    active: true
  }
}`
	_, err := tryParseNewFunctionSyntax("zzargProbeUndecl", "mutation", src, "identity.mutations.memql", undeclaredArgsRegistry())
	if err == nil {
		t.Fatal("the mutation loaded clean. Called with {userId}, `name` is silently absent; " +
			"called with an extra `neverDeclared`, the value is BOUND AND WRITTEN having " +
			"passed no declared-schema check at all (memql#3626).")
	}
	if !strings.Contains(err.Error(), "neverDeclared") {
		t.Errorf("the error must name the undeclared reference; got: %v", err)
	}
	if !strings.Contains(err.Error(), "userId") {
		t.Errorf("the error should list what IS declared, so a typo is visible side by side; got: %v", err)
	}
}

// The author-typo route to the same outcome, which is what makes this worth
// refusing rather than merely warning.
func TestTypodArgsReferenceIsRefusedAtLoad(t *testing.T) {
	src := `use identity.concepts.{ user }

@description("probe")
mutation user zzargProbeTypo {
  args {
    userId string!
  }
  insert {
    id: args.userId
    name: args.userld
    active: true
  }
}`
	_, err := tryParseNewFunctionSyntax("zzargProbeTypo", "mutation", src, "identity.mutations.memql", undeclaredArgsRegistry())
	if err == nil {
		t.Fatal("`args.userld` (lowercase L for I) loaded clean and writes nothing -- the " +
			"memql#3605 outcome reached by a different route")
	}
	if !strings.Contains(err.Error(), "userld") {
		t.Errorf("got: %v", err)
	}
}

// A construct with NO args block at all reading `args.X` is the same defect
// with a different starting point, and gets its own message because the fix is
// different (add a block, not a field).
func TestArgsReferenceWithNoArgsBlockIsRefused(t *testing.T) {
	src := `use identity.concepts.{ user }

@description("probe")
mutation user zzargProbeNoBlock {
  insert {
    id: args.userId
    active: true
  }
}`
	_, err := tryParseNewFunctionSyntax("zzargProbeNoBlock", "mutation", src, "identity.mutations.memql", undeclaredArgsRegistry())
	if err == nil {
		t.Fatal("a body reading args.userId with no args block loaded clean")
	}
	if !strings.Contains(err.Error(), "declares no args block") {
		t.Errorf("the error must say the block is missing entirely; got: %v", err)
	}
}

// The direction that keeps the change honest: a fully-declared construct still
// loads, and the reverse rule (declared-but-unused) still fires, so the two
// checks together describe a contract rather than one of them swallowing the
// other.
func TestFullyDeclaredArgsStillLoad(t *testing.T) {
	src := `use identity.concepts.{ user }

@description("probe")
mutation user zzargProbeOk {
  args {
    userId string!
    name   string
  }
  insert {
    id: args.userId
    name: args.name
    active: true
  }
}`
	if _, err := tryParseNewFunctionSyntax("zzargProbeOk", "mutation", src, "identity.mutations.memql", undeclaredArgsRegistry()); err != nil {
		t.Fatalf("a fully-declared mutation must still load: %v", err)
	}
}

func TestDeclaredButUnusedArgIsStillRefused(t *testing.T) {
	src := `use identity.concepts.{ user }

@description("probe")
mutation user zzargProbeUnused {
  args {
    userId string!
    unused string
  }
  insert {
    id: args.userId
    active: true
  }
}`
	_, err := tryParseNewFunctionSyntax("zzargProbeUnused", "mutation", src, "identity.mutations.memql", undeclaredArgsRegistry())
	if err == nil {
		t.Fatal("the pre-existing declared-but-unused rule must still fire -- the new direction " +
			"is additive, not a replacement")
	}
	if !strings.Contains(err.Error(), "declared but never referenced") {
		t.Errorf("got: %v", err)
	}
}

// Prose is not a reference. Comments and string literals are blanked before
// the scan, so a doc comment discussing an argument cannot fail a load -- the
// cheapest way for a used-requires-declared rule to become a nuisance.
func TestCommentAndStringMentionsAreNotReferences(t *testing.T) {
	src := `use identity.concepts.{ user }

@description("probe")
mutation user zzargProbeProse {
  args {
    userId string!
  }
  insert {
    // callers used to pass args.legacyName here; it is gone
    id: args.userId
    name: "see args.somethingElse in the runbook"
    active: true
  }
}`
	if _, err := tryParseNewFunctionSyntax("zzargProbeProse", "mutation", src, "identity.mutations.memql", undeclaredArgsRegistry()); err != nil {
		t.Fatalf("an args.X mentioned only in a comment or a string literal is not a reference: %v", err)
	}
}

// A Logic reading an undeclared `event` keeps its OWN diagnosis
// (validateLogicEventBinding, memql#1706), which names the runner-threading
// reason and the exact line to add. Pinned so the generic rule cannot quietly
// take that case over and make the message worse.
func TestLogicUndeclaredEventKeepsItsOwnDiagnosis(t *testing.T) {
	src := `@description("reads the event but never declares it")
logic zzargProbeLogicEvent {
  return builtin ensureDailySpaceForUser(userId: args.event.payload.id)
}`
	_, err := tryParseNewFunctionSyntax("zzargProbeLogicEvent", "logic", src, "test.memql", undeclaredArgsRegistry())
	if err == nil {
		t.Fatal("a logic reading an undeclared event must still be refused")
	}
	if !strings.Contains(err.Error(), "1706") {
		t.Errorf("the memql#1706 message is the better one for this case and must survive; got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// The corpus sweep -- the evidence that this stays clean
// ---------------------------------------------------------------------------

// TestCorpusHasNoUndeclaredArgsReferences walks every function-shaped slice in
// the tree the way LoadUnifiedFunctions does and asserts none reads an
// undeclared `args.X`. This is the issue's "engine corpus is clean (0
// constructs)" claim turned into a standing guard, so the hole cannot be
// re-opened by a construct that merely happens not to be exercised by a test.
func TestCorpusHasNoUndeclaredArgsReferences(t *testing.T) {
	var offenders []string
	seen := 0

	for _, raw := range baseloader.ReadAll(nil) {
		for _, slice := range ExtractFunctionSlices(raw.Content) {
			src := slice.Source
			if rewritten, rerr := languageParser.NormaliseAll(src); rerr == nil {
				src = rewritten
			}
			lexer := languageParser.NewLexer(src)
			tokens, lerr := lexer.Tokenize()
			if lerr != nil {
				continue
			}
			p := languageParser.NewParser(tokens)
			p.SetDocComments(lexer.DocComments())
			parsed, perr := p.Parse()
			if perr != nil {
				continue
			}
			file, ok := parsed.(*languageParser.File)
			if !ok {
				continue
			}
			for _, def := range file.Definitions {
				fd, ok := def.(*languageParser.FunctionDef)
				if !ok {
					continue
				}
				seen++
				if err := validateArgsReferencesAreDeclared(extractFunctionBody(src), fd); err != nil {
					offenders = append(offenders, raw.Path+": "+err.Error())
				}
			}
		}
	}

	if seen == 0 {
		t.Fatal("no function-shaped constructs walked -- the sweep would assert nothing")
	}
	if len(offenders) > 0 {
		t.Fatalf("%d construct(s) read an undeclared args.X:\n  %s", len(offenders), strings.Join(offenders, "\n  "))
	}
	t.Logf("swept %d function-shaped constructs; none reads an undeclared args.X", seen)
}

// TestALambdaParameterNamedArgsIsNotAnArgsRead (memql#5426 review): a bare
// name resolves to a lambda parameter in scope before a reserved root, so
// `args.active` inside `args => ...` in a statement reads the element, not an
// argument of the construct. The automation compiler has always answered that
// way; this text scan refused the same line in a logic as an undeclared
// argument. A read of the construct's own undeclared argument beside the
// lambda is still refused. In a query filter, where a lambda parameter may not
// hide a reserved name at all, the refusal is the lowering's, which names the
// parameter -- not an undeclared argument the author never wrote.
func TestALambdaParameterNamedArgsIsNotAnArgsRead(t *testing.T) {
	for _, tc := range []struct{ name, kind, src, refused, code string }{
		{name: "zzShadowLogic", kind: "logic", src: `logic zzShadowLogic {
  args {
    items  []object
  }
  return args.items.where(args => args.active == true)
}`},
		{name: "zzShadowLogicTwoParams", kind: "logic", src: `logic zzShadowLogicTwoParams {
  args {
    items  []object
  }
  return args.items.reduce(0, (acc, args) => acc + args.count)
}`},
		{name: "zzShadowLogicOutside", kind: "logic", refused: "args.missing", code: "args_undeclared", src: `logic zzShadowLogicOutside {
  args {
    items  []object
  }
  return args.items.where(args => args.active == true).count() + args.missing
}`},
		{name: "zzShadowQuery", kind: "query", refused: "`args` is a reserved name", code: "lower_refused", src: `use identity.concepts.{ user }

query user zzShadowQuery {
  filter args => args.active == true
  paginate 10
}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tryParseNewFunctionSyntax(tc.name, tc.kind, tc.src, "identity."+tc.kind+"s.memql", undeclaredArgsRegistry())
			if tc.refused == "" {
				if err != nil {
					t.Fatalf("a read of the lambda's own parameter was refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.refused) || !strings.HasSuffix(err.Error(), "["+tc.code+"]") {
				t.Fatalf("err = %v, want %s saying %q", err, tc.code, tc.refused)
			}
		})
	}
}
