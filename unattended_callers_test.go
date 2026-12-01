package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// unattendedMark is the function this gate watches,
// auth.ContextWithUnattendedAccount (component/auth/unattended.go).
const unattendedMark = "ContextWithUnattendedAccount"

// unattendedCaller is one file that marks work as unattended, as the gate lists
// it.
type unattendedCaller struct {
	// file is the file's path from the repository root.
	file string
	// helper is the component's ONE BORROW: the one function in file that
	// marks, making the borrow of a row's owner and its mark together (the email
	// rules' only marks, because a firing's context already carries the rule's
	// author). Every call of the mark in file sits inside it. "" for a file that
	// calls the mark directly, and for the definition.
	helper string
	// calls is the number of call sites of helper in file's directory, outside
	// tests, counted by name: a function, or a method on any receiver. With no
	// helper it is the number of calls of the mark in file itself: one for a
	// direct caller, none for the definition, which must declare the mark.
	calls int
	// why is the reason the work is the server's own for the row's account,
	// with nobody reading, and not a person's wish. It is what the owner is told.
	why string
}

// unattendedCallers is every file that calls the mark, one entry per file.
// Every entry is the owner's decision. He approved the two server handlers
// with the design record
// (docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// "Unattended work is marked, not inferred"); the controller of the client
// approval build made the others for him (Tasks B4, B9 and B10 of
// docs/superpowers/plans/2026-11-28-client-approval-step-1.md) and reports them
// to him. A new one is his to make.
var unattendedCallers = []unattendedCaller{
	{
		file: "component/auth/unattended.go",
		why:  "The definition. Package auth never marks a context itself; every mark is made by one of the files below.",
	},

	// Each of these calls the mark once, and the gate counts that call in the
	// file itself.
	{
		file:  "component/server/shopper_handler.go",
		calls: 1,
		why: "A shopper's form or declared read on a deployable, for the account of the site the request arrived on, read from " +
			"the site row (the call sits in shopperContext, which the form and the read both use): a member of the public is on the " +
			"other end, and a storefront an operator owns for a client must not refuse every shopper because the client never " +
			"admitted that operator.",
	},
	{
		file:  "component/server/access_handler.go",
		calls: 1,
		why: "A gated call by the holder of a deployable's access code, for the account of the site the code opened, read from the " +
			"site row: the visitor is nobody to MemQL and the owner is not reading, so an operator who owns a client's deployable " +
			"must not have every code holder refused.",
	},
	{
		file:  "integrations/library/share.go",
		calls: 1,
		why: "Each recipient's notice of a share, for the account the engine reads off the shared file's index row: the server's " +
			"bookkeeping in the recipient's name, for a person the client boundary has just found able to read the file, so that a " +
			"Viewer the account gave no right to file rows there does not leave the share half written.",
	},

	// One borrow per component. Its doc comment names every caller, the row
	// each acts for and where its account comes from.
	{
		file:   "component/pipelinerun/store_dsl.go",
		helper: "ownerContext",
		calls:  14,
		why: "A pipeline's own work in its owner's name, for the pipeline's or the run's account: opening, concluding, recovering " +
			"and cancelling a run, the poll's heads, the driver's secrets, channel, reports, repository changes and maintenance goal, " +
			"a qualification's source fence, and retention, whose account the engine reads off the run. Unmarked, a run whose owner " +
			"is outside its account could never be concluded and would stay open for good. Connecting a pipeline and making or " +
			"saving a channel pass \"\": a person's wish, judged as that person.",
	},
	{
		file:   "component/packages/store.go",
		helper: "ownerContext",
		calls:  2,
		why: "A package's own deploys in its owner's name, for the package's account: the feed's automatic deploy (startAutoRun) " +
			"and a deployment's opening record (openDeployment). Unmarked, automatic deploys would stop, and a deploy a person in " +
			"the account starts could not open its record.",
	},
	{
		file:   "component/campaigns/worker.go",
		helper: "ownerActorContext",
		calls:  18,
		why: "The email domain's own work in its owner's name, for the account of the row each borrow acts for: a campaign's send " +
			"job (which names the campaign's owner, whoever pressed Send), a series, a journey, a storefront's welcome, an open or a " +
			"click, the links in mail already sent, a provider's verdict and the record of its bounce, and the deferred mail of a " +
			"rule or a pack's row. A single send made by hand passes \"\": a person's wish. The count takes every call of the name, " +
			"so it is the 17 borrows, through the method or through its package-level twin in unsubscribe.go, plus the twin's own " +
			"call of the method.",
	},
	{
		file:   "component/emailrules/fire.go",
		helper: "ruleContext",
		calls:  2,
		why: "An email rule's own firing (authorsFiring, only when the call is not a person's own session and its actor is the " +
			"rule's owner) and the record of its breaker's pause (recordBreakerPause), for the account the engine reads off the " +
			"rule's row. Unmarked, a rule whose author is outside its account would answer on every firing that it is gone.",
	},
	{
		file:   "app/transport_site_owner.go",
		helper: "readSiteAsOwner",
		calls:  3,
		why: "The read of a deployable by its three public surfaces (a shopper's form, an access code's call, a call), marked for " +
			"the account the engine reads off the site only when the plain read as the stamped owner came back empty, and then held " +
			"to that owner: a site whose owner its account does not count must still answer its public.",
	},
	{
		file:   "integrations/siteaccess/store.go",
		helper: "asOwner",
		calls:  2,
		why: "A deployable's access code and the session it opens (createCode, CreateSession), records of their site filed in the " +
			"site's account: a session is opened for a visitor who is nobody to MemQL, and a code is minted by a person the mint has " +
			"judged under their own actor.",
	},
	{
		file:   "integrations/calls/store.go",
		helper: "ownerContext",
		calls:  1,
		why: "Every calls row of a deployable, for the site's account: somebody holding a key, a call's link or a media token is on " +
			"the other end, and is nobody to MemQL. Its one caller is asOwner, through which every read and write of a site's calls " +
			"rows as its owner goes; asOwner's own call sites are not counted here, and ownerContext's comment says how each reaches it.",
	},
	{
		file:   "packs/wholesalepack/entitlement.go",
		helper: "merchantContext",
		calls:  4,
		why: "The wholesale pack's own work for a store's row in its merchant's name, for the account of the application or the " +
			"site: an application's entitlement, links, email record and acceptance (asMerchant), the store's sends " +
			"(asStoreMerchant), a document version and an added buyer. A buyer or the store's own people are on the other end. The " +
			"backfill borrows without it: a tool one person runs, and a stated limit.",
	},
	{
		file:   "packs/reviewspack/request.go",
		helper: "merchantContext",
		calls:  3,
		why: "The reviews pack's own work on a buyer's link in its merchant's name, for the account of the site or the link: the " +
			"daily ask (askLine), a link issued by hand (issueRequest) and a reviewer's erasure (eraseReviewer). A buyer or the " +
			"store's own people are on the other end.",
	},
}

// TestOnlyTheServersOwnEntryPointsMarkUnattendedWork: every file that calls the
// unattended mark (component/auth/unattended.go) is on the list above, with the
// one function it marks in and the number of that function's call sites, and a
// new caller is a decision for the owner, not a refactor.
//
// The mark says "the server is doing this for one account's row and nobody is
// reading". The client boundary gives the person whose authority the work
// borrows the marked account for as long as they are the actor. That makes
// every caller a way for primary staff's borrowed authority to reach a client
// account's rows without that account having admitted anyone, which is the one
// thing the boundary exists to stop. So the list is flat and it counts: a
// component marks in ONE function (three files make one direct call each), and
// a new call of that function changes its count, so whoever adds one decides
// whether it is the row's own work or a person's wish (which passes "" and
// marks nothing), says which in the function's doc comment and changes the
// count in the same commit. Each entry is reported to the owner.
//
// It fails when:
//   - a file not on the list calls the mark;
//   - a helper's call sites in its file's directory, outside tests, are not its
//     entry's count;
//   - a listed file calls the mark outside the helper its entry names, or a
//     direct caller's calls of the mark are not its count;
//   - a listed file no longer marks (or, for the definition, no longer declares
//     the mark): a stale entry would admit the next caller placed there without
//     anybody deciding it;
//   - a file is listed twice, or an entry gives no reason.
//
// IT READS THE SYNTAX TREE (go/parser), not lines of text. The line filter it
// replaces skipped any line with a "//" before the call, so a call that came
// after a URL in a string on the same line was missed; a call in a comment or
// a string is not a call here, and a call spread over several lines is one.
// The mark is matched by name under any package name, so an import alias does
// not hide it.
//
// WHAT IT DOES NOT SEE: a function taken as a value and not called where it is
// named. The mark or a helper assigned to a variable, passed as an argument or
// taken as a method value is called later under another name, and the call
// counts nowhere. A count is by name, so a call of a different function of the
// same name in the directory adds to it. Nor does it see a file git does not
// track: the walk is `git ls-files`, this repository's convention for a gate,
// so a new file must be `git add`ed before the gate can see it. Test files are
// skipped, because a test of the mark calls it by necessity and runs nowhere a
// client's rows live.
//
// It lives in the root package for the reason dsl_call_quoting_test.go gives: a
// `git ls-files` sweep reads files the Go test cache cannot know it depends on,
// and the root package runs uncached.
//
// Its negative controls run first, over sources written here, through the same
// check.
func TestOnlyTheServersOwnEntryPointsMarkUnattendedWork(t *testing.T) {
	for _, c := range unattendedGateControls {
		t.Run("negative control: "+c.name, func(t *testing.T) {
			files := map[string][]byte{}
			for p, src := range c.files {
				files[p] = []byte(src)
			}
			problems := unattendedProblems(files, c.list)
			if c.want == "" {
				if len(problems) != 0 {
					t.Fatalf("the gate found problems where there are none:\n  %s", strings.Join(problems, "\n  "))
				}
				return
			}
			for _, p := range problems {
				if strings.Contains(p, c.want) {
					return
				}
			}
			t.Fatalf("the gate did not report %q; it reported:\n  %s", c.want, strings.Join(problems, "\n  "))
		})
	}

	problems := unattendedProblems(unattendedGateInputs(t, unattendedCallers), unattendedCallers)
	if len(problems) == 0 {
		return
	}
	var b strings.Builder
	b.WriteString("The callers of auth.ContextWithUnattendedAccount do not match their list in unattended_callers_test.go.\n\n")
	b.WriteString("The mark tells the client boundary that nobody is reading, so the boundary gives the person whose authority " +
		"the work borrows the marked account. A new caller is therefore a new way around the client boundary: primary staff's " +
		"borrowed authority would reach a client account's rows without that account admitting them. That needs the owner's " +
		"decision, not a code review. If the owner agrees, a new call of a component's one function says in that function's doc " +
		"comment whether it is the row's own work or a person's wish (a wish passes \"\" and marks nothing), and changes the " +
		"entry's count in the same commit; a file that marks for the first time gets an entry {file, helper, calls, why} and a " +
		"line in ContextWithUnattendedAccount's doc comment. Otherwise remove the call.\n\n")
	for _, p := range problems {
		b.WriteString("  " + p + "\n")
	}
	t.Fatal(b.String())
}

// unattendedGateControl is one negative control: sources, a list, and the
// problem the check must report ("" for none).
type unattendedGateControl struct {
	name  string
	files map[string]string
	list  []unattendedCaller
	want  string
}

// unattendedBorrow is a component's one borrow, as the controls write it.
const unattendedBorrow = `package p

func borrow(ctx context.Context, owner, account string) context.Context {
	return auth.ContextWithUnattendedAccount(auth.ContextWithUserActor(ctx, owner), account)
}
`

// unattendedBorrowCallers holds two calls of the borrow, and four mentions of
// it that are not calls: a comment, a string, a function value and a test.
var unattendedBorrowCallers = map[string]string{
	"p/borrow.go": unattendedBorrow,
	"p/work.go": `package p

func work(ctx context.Context) {
	_ = borrow(ctx, "a", "b")
	_ = borrow(
		ctx, "c", "d")
	// borrow(ctx, "e", "f") in a comment is not a call
	_ = "borrow(ctx) in a string is not a call"
	f := borrow // taken as a value: the gate does not see it, and says so
	_ = f
}
`,
	"p/work_test.go": `package p

func TestWork(t *testing.T) { _ = borrow(context.Background(), "a", "b") }
`,
}

// unattendedGateControls are the gate's negative controls. The first three are
// the ones its brief names (Task B9, "The gate keeps a flat list, and counts");
// each other one holds a rule of unattendedProblems the real tree cannot break
// on its own.
var unattendedGateControls = []unattendedGateControl{
	{
		name: "a file that calls the mark and is not listed",
		files: map[string]string{
			"q/new.go": `package q

func g(ctx context.Context) context.Context {
	return memqlauth.ContextWithUnattendedAccount(ctx, "acme")
}
`,
		},
		want: "q/new.go:4 calls auth.ContextWithUnattendedAccount and is not on the list",
	},
	{
		name:  "a listed file whose helper has one call more than its entry",
		files: unattendedBorrowCallers,
		list:  []unattendedCaller{{file: "p/borrow.go", helper: "borrow", calls: 1, why: "a control"}},
		want:  "borrow (p/borrow.go) has 2 call sites in p outside tests; its entry on the list says 1",
	},
	{
		name: "a call after a // inside a string on the same line",
		files: map[string]string{
			"u/url.go": `package u

func h(ctx context.Context) { _ = fetch("https://example.test/a"); _ = auth.ContextWithUnattendedAccount(ctx, "acme") }
`,
		},
		want: "u/url.go:3 calls auth.ContextWithUnattendedAccount and is not on the list",
	},
	{
		name:  "the same helper counted right, and what does not count",
		files: unattendedBorrowCallers,
		list:  []unattendedCaller{{file: "p/borrow.go", helper: "borrow", calls: 2, why: "a control"}},
	},
	{
		name: "a mark named in a comment or a string is not a call",
		files: map[string]string{
			"c/prose.go": `package c

// auth.ContextWithUnattendedAccount(ctx, account) is described here.
var note = "auth.ContextWithUnattendedAccount(ctx, account)"
`,
		},
	},
	{
		name: "a listed file that marks outside the helper its entry names",
		files: map[string]string{
			"p/borrow.go": unattendedBorrow + `
func another(ctx context.Context) context.Context {
	return auth.ContextWithUnattendedAccount(ctx, "acme")
}
`,
		},
		list: []unattendedCaller{{file: "p/borrow.go", helper: "borrow", calls: 0, why: "a control"}},
		want: "p/borrow.go:8 calls auth.ContextWithUnattendedAccount in another, not in borrow",
	},
	{
		name: "a direct caller with one call more than its entry",
		files: map[string]string{
			"d/direct.go": `package d

func one(ctx context.Context) context.Context { return auth.ContextWithUnattendedAccount(ctx, "a") }

func two(ctx context.Context) context.Context { return auth.ContextWithUnattendedAccount(ctx, "b") }
`,
		},
		list: []unattendedCaller{{file: "d/direct.go", calls: 1, why: "a control"}},
		want: "d/direct.go calls auth.ContextWithUnattendedAccount 2 times; its entry on the list says 1",
	},
	{
		name: "a listed file that no longer marks",
		files: map[string]string{
			"p/borrow.go": `package p

func borrow(ctx context.Context, owner, account string) context.Context {
	return auth.ContextWithUserActor(ctx, owner)
}
`,
		},
		list: []unattendedCaller{{file: "p/borrow.go", helper: "borrow", calls: 0, why: "a control"}},
		want: "p/borrow.go does not call auth.ContextWithUnattendedAccount",
	},
	{
		name: "the definition, declared and never called",
		files: map[string]string{
			"auth/mark.go": `package auth

func ContextWithUnattendedAccount(ctx context.Context, accountId string) context.Context { return ctx }
`,
		},
		list: []unattendedCaller{{file: "auth/mark.go", why: "a control"}},
	},
	{
		name:  "a definition entry whose file no longer declares the mark",
		files: map[string]string{"auth/mark.go": "package auth\n"},
		list:  []unattendedCaller{{file: "auth/mark.go", why: "a control"}},
		want:  "auth/mark.go is listed as the definition of auth.ContextWithUnattendedAccount but does not declare it",
	},
	{
		name:  "an entry with no reason",
		files: unattendedBorrowCallers,
		list:  []unattendedCaller{{file: "p/borrow.go", helper: "borrow", calls: 2}},
		want:  "p/borrow.go: its entry on the list gives no reason",
	},
	{
		name:  "a file listed twice",
		files: unattendedBorrowCallers,
		list: []unattendedCaller{
			{file: "p/borrow.go", helper: "borrow", calls: 2, why: "a control"},
			{file: "p/borrow.go", helper: "borrow", calls: 2, why: "a control"},
		},
		want: "p/borrow.go is on the list twice",
	},
}

// unattendedGateInputs reads what the check needs from the tree: every tracked
// non-test Go file that names the mark, and every one in a helper's directory
// that names that helper. A file that names neither cannot call either, so the
// check is the same as over every file, without parsing three thousand.
func unattendedGateInputs(t *testing.T, list []unattendedCaller) map[string][]byte {
	t.Helper()
	helpersIn := map[string][]string{}
	for _, c := range list {
		if c.helper != "" {
			dir := path.Dir(c.file)
			helpersIn[dir] = append(helpersIn[dir], c.helper)
		}
	}
	files := map[string][]byte{}
	for _, rel := range trackedGoFiles(t) {
		rel = filepath.ToSlash(rel)
		if strings.HasSuffix(rel, "_test.go") || skipUnattendedGatePath(rel) {
			continue
		}
		src, err := os.ReadFile(rel)
		if err != nil {
			// A path git knows about that cannot be read is a broken checkout,
			// not a passing gate.
			t.Fatalf("read %s: %v", rel, err)
		}
		keep := bytes.Contains(src, []byte(unattendedMark))
		for _, helper := range helpersIn[path.Dir(rel)] {
			keep = keep || bytes.Contains(src, []byte(helper))
		}
		if keep {
			files[rel] = src
		}
	}
	return files
}

// unattendedSite is one call of the mark.
type unattendedSite struct {
	line int
	// in is the name of the function or method the call sits in; "" at package
	// level.
	in string
}

// unattendedFacts is what the check reads from one file.
type unattendedFacts struct {
	marks []unattendedSite
	// definesMark is true when the file declares the mark itself.
	definesMark bool
	// calls counts the file's call sites by the name of the function called.
	calls map[string]int
}

// unattendedProblems is the check: every way files break list, one sentence
// each. files maps a repository path to its source; test files in it are
// skipped. A listed file that is not in files is read as a file that names
// nothing, which is how a deleted, untracked or emptied file reads.
func unattendedProblems(files map[string][]byte, list []unattendedCaller) []string {
	var problems []string
	paths := make([]string, 0, len(files))
	for p := range files {
		if !strings.HasSuffix(p, "_test.go") {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)

	fset := token.NewFileSet()
	facts := map[string]*unattendedFacts{}
	for _, p := range paths {
		f, err := parser.ParseFile(fset, p, files[p], parser.SkipObjectResolution)
		if err != nil {
			// It names the mark or a helper, so it cannot be skipped as clean.
			problems = append(problems, fmt.Sprintf("%s does not parse, so this gate cannot say whether it marks work as unattended: %v", p, err))
			continue
		}
		facts[p] = readUnattendedFacts(fset, f)
	}

	listed := map[string]bool{}
	for _, c := range list {
		if listed[c.file] {
			problems = append(problems, fmt.Sprintf("%s is on the list twice: one entry per file", c.file))
		}
		listed[c.file] = true
		if strings.TrimSpace(c.why) == "" {
			problems = append(problems, fmt.Sprintf("%s: its entry on the list gives no reason, and the reason is what the owner is told", c.file))
		}
	}

	for _, p := range paths {
		if facts[p] == nil || listed[p] {
			continue
		}
		for _, m := range facts[p].marks {
			problems = append(problems, fmt.Sprintf("%s:%d calls auth.%s and is not on the list", p, m.line, unattendedMark))
		}
	}

	for _, c := range list {
		got := facts[c.file]
		if got == nil {
			got = &unattendedFacts{}
		}
		switch {
		case c.helper == "" && c.calls == 0:
			if !got.definesMark {
				problems = append(problems, fmt.Sprintf("%s is listed as the definition of auth.%s but does not declare it: "+
					"move the entry to the file that does", c.file, unattendedMark))
			}
			if len(got.marks) != 0 {
				problems = append(problems, fmt.Sprintf("%s calls auth.%s %d times; the definition's entry says it never does",
					c.file, unattendedMark, len(got.marks)))
			}
		case c.helper == "":
			if len(got.marks) != c.calls {
				problems = append(problems, fmt.Sprintf("%s calls auth.%s %d times; its entry on the list says %d",
					c.file, unattendedMark, len(got.marks), c.calls))
			}
		default:
			if len(got.marks) == 0 {
				problems = append(problems, fmt.Sprintf("%s does not call auth.%s: remove its entry from the list",
					c.file, unattendedMark))
			}
			for _, m := range got.marks {
				if m.in != c.helper {
					in := m.in
					if in == "" {
						in = "a package-level declaration"
					}
					problems = append(problems, fmt.Sprintf("%s:%d calls auth.%s in %s, not in %s, the one borrow its entry on the list names",
						c.file, m.line, unattendedMark, in, c.helper))
				}
			}
			dir, n := path.Dir(c.file), 0
			for _, p := range paths {
				if path.Dir(p) == dir && facts[p] != nil {
					n += facts[p].calls[c.helper]
				}
			}
			if n != c.calls {
				problems = append(problems, fmt.Sprintf("%s (%s) has %d call sites in %s outside tests; its entry on the list says %d",
					c.helper, c.file, n, dir, c.calls))
			}
		}
	}
	return problems
}

// readUnattendedFacts walks one parsed file: its calls of the mark, with the
// function each sits in, whether it declares the mark, and its call sites by
// name.
func readUnattendedFacts(fset *token.FileSet, f *ast.File) *unattendedFacts {
	facts := &unattendedFacts{calls: map[string]int{}}
	visit := func(in string, root ast.Node) {
		ast.Inspect(root, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			name := calledFunctionName(call.Fun)
			if name == "" {
				return true
			}
			facts.calls[name]++
			if name == unattendedMark {
				facts.marks = append(facts.marks, unattendedSite{line: fset.Position(call.Pos()).Line, in: in})
			}
			return true
		})
	}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			visit("", decl)
			continue
		}
		if fn.Recv == nil && fn.Name.Name == unattendedMark {
			facts.definesMark = true
		}
		if fn.Body != nil {
			visit(fn.Name.Name, fn.Body)
		}
	}
	return facts
}

// calledFunctionName is the name of the function a call calls: f in f(x),
// pkg.f(x) and recv.f(x), through parentheses and type arguments. "" for a
// call with no name to it, such as a function literal's. Without types a value
// indexed out of a map or a slice reads as the container's name, which matters
// only for a container named like the mark or a helper.
func calledFunctionName(fun ast.Expr) string {
	for {
		switch e := fun.(type) {
		case *ast.ParenExpr:
			fun = e.X
		case *ast.IndexExpr:
			fun = e.X
		case *ast.IndexListExpr:
			fun = e.X
		case *ast.Ident:
			return e.Name
		case *ast.SelectorExpr:
			return e.Sel.Name
		default:
			return ""
		}
	}
}

// skipUnattendedGatePath leaves out code that is not this repository's own:
// vendored trees, node_modules, Claude Code state and any worktree checked in
// by accident.
func skipUnattendedGatePath(rel string) bool {
	for _, part := range strings.Split(rel, "/") {
		switch part {
		case "vendor", "node_modules", ".claude", "worktrees":
			return true
		}
	}
	return false
}
