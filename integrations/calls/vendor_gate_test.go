package calls

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/repowalk"
)

// Owner ruling, 30 November 2026 (Callkey transcripts design, decision 6):
// Callkey never uses OpenAI or any other vendor for transcription. Speech is
// transcribed only on Callkey's own CPU by the media worker, and no code path
// sends call audio or transcript text to a vendor speech or model API, as a
// fallback or otherwise. The deny lists below are how that ruling is pinned
// to the build; removing an entry needs the owner, not a refactor.
//
// # The rules
//
// Each rule is a function that answers problems, run on the real tree by
// TestCallsNeverReachAVendorSpeechOrModelProvider and TestCallsGoNamesNoModelConstruct,
// and on a fixture each by TestCallsNeverReachAVendorRulesCatchTheirFixtures, which
// proves every rule refuses what it is there for (ruling 155: a gate an ordinary future
// change slips past is no gate). The Go rules read integrations/calls, its subpackages
// and component/calls; the DSL rules read dsl/calls.
//
//  1. goImportProblems: no import that reaches a speech or model provider; no identifier
//     that runs a model, a prompt, a tool, speech or the engine's logic, hands out the
//     provider registry or a provider, or reaches a method or a field by a string
//     (reflection); and no Entry read off the provider registry. The engine and the
//     registry are handed to the plug-in (PluginContext.Engine and .Providers), so their
//     entry points are denied by name wherever they are reached from.
//  2. goIntegrationProblems: another integration is looked up by name only through a name
//     on vendorAllowedIntegrations, written as a literal or as a constant of its own
//     package that no local shadows, and no capability list, capability handler or
//     integration registry is reached. A lookup by any other name would hand over that
//     integration's capabilities, speech-to-text's or an agent's among them, without a
//     denied import or identifier.
//  3. goStatementProblems: every statement handed to an engine method whose name starts
//     with Execute (Execute, ExecuteInline, ExecuteAuthored) is "query "+x or
//     "mutation "+x, x rendered by langparser.RenderCall in the same function (or passed
//     down from a caller who rendered it), or a raw equality filter on one concept. A
//     statement written by hand could call any builtin, prompt or logic, and rule 4 reads
//     only RenderCall's names.
//  4. goConstructNameProblems: every construct name RenderCall is handed is a query, a
//     mutation or a builtin on an allowed executor, declared in dsl/calls or named on
//     vendorForeignConstructs.
//  5. dslDeclarationProblems: dsl/calls declares only the construct kinds on
//     dslAllowedDeclarations, carries no @level, and names no builtin executor outside
//     vendorAllowedExecutors.
//  6. dslBodyProblems: every construct a dsl/calls body calls, and every construct a
//     dsl/calls file imports, is a query, a mutation, a builtin on an allowed executor or
//     a logic, declared in dsl/calls (whose bodies this rule reads too) or named on
//     vendorForeignConstructs; never a prompt, a tool, an agent, an action, an
//     automation or a capability; and no body publishes an event. A write or an event
//     of another domain can start that domain's automations, whose bodies this gate
//     does not read.
//  7. goEngineTypeProblems: the engine's own type, memql.MemQLEngine, is named only in a
//     conversion of nil, and a value is asserted only to a concrete type or to an
//     interface every method of which is on vendorAssertableMethods. The engine is also
//     handed over as `any` (plugin.go mailSenderFor), and an assertion widens it to every
//     method the asserted type has, which no list of names could keep up with.
//
// NOT CHECKED (known limitations, recorded at G1 and at both final reviews):
//
//   - Code outside the scanned packages. A call into another package is that package's to
//     check: a new in-repo package that runs a model with the engine it is handed would
//     not be noticed (the ruling of the final fix wave: no allowlist of imports, because
//     merges from other streams add imports to integrations/calls), and
//     integrations/siteaccess, which the calls code hands the engine to, is one such
//     package today.
//   - A value handed to the calls code by code outside the scanned packages under a type
//     declared outside them, or under an interface the calls code declares rather than
//     asserts: no assertion is made, so only rule 1's names hold what is called on it
//     (memql.IntegrationEngineAccess is one such type: its model entry points are denied
//     by name).
//   - A provider registry handed over by another package and used without naming its type
//     (reg := other.Registry(); reg.Entry(...)): Entry is an ordinary word, so it is
//     refused only off a Providers read.
//   - Reflection by index (Method(i) or Field(i) of a reflect.Type or reflect.Value);
//     MethodByName and FieldByName are denied.
//   - An automation of another domain that triggers on a calls concept, or on the concept
//     a mutation on vendorForeignConstructs writes: none triggers on a calls concept at
//     this commit, and each allowlisted write names what it starts.
//   - Rule 4 finds a render helper by its bare function name, so a method and a function
//     of one name are taken to be one helper; rule 3 finds a plain function the same way.
//   - A method value or a function variable that is not Execute*, IntegrationByName or a
//     Handler is not followed, and a capability list read as a method value
//     (x.Capabilities without a call) reads like a field.
//   - A method of the calls code named Execute* is taken to be the engine's, so its second
//     argument is held to rule 3 too, and a template's Execute is recognized only on a
//     package variable built by html/template or text/template.

const vendorRuling = "decision 6 of the transcripts design (owner, 30 November 2026): " +
	"calls never reach a vendor speech or model provider"

// memqlModule is this repository's module path. The rules anchor RenderCall, QuoteString and
// the engine's type to the packages that declare them (N-1 of the final fix review: a function
// of the same name declared beside the calls code would otherwise pass for the real one).
const memqlModule = "github.com/znasllc-io/memql"

var (
	langparserPath = memqlModule + "/component/language/parser"
	memqlPath      = memqlModule + "/component/memql"
)

// vendorDeniedImports are import paths (matched as a path suffix after the module prefix),
// each with what it reaches.
var vendorDeniedImports = map[string]string{
	"integrations/stt":            "the speech-to-text registry and its vendor providers",
	"integrations/openai":         "OpenAI's speech-to-text client",
	"integrations/openairealtime": "OpenAI Realtime client secrets, for speech sent straight to OpenAI",
	"integrations/agent":          "the AI tool loop and chat replier",
	"integrations/embedding":      "vendor text embedding",
	"core/airoute":                "the model router's vocabulary, which every model call resolves through",
	"component/router":            "the model router",
	// Denied whole although most of the package is not a model call: it carries the
	// AiTranscribe and AiChat messages (the engine's speech-to-text and chat on the gRPC
	// stream), and the calls code has no use for the rest of it.
	"component/grpc": "the gRPC server, which carries the AiTranscribe and AiChat messages",
	// Denied whole for the same reason: it is the resampler between Polyphon's 16 kHz and
	// OpenAI's 24 kHz PCM, which nothing but a vendor speech path needs.
	"core/audio": "the OpenAI resampler (16 to 24 kHz PCM for OpenAI realtime speech)",
	// Rule 7 reads type assertions; unsafe converts a pointer of one type to another with
	// none, the engine handed over as any to *memql.MemQLEngine among them.
	"unsafe": "pointer conversion without an assertion, which rule 7 could not read",
}

// vendorDeniedIdentifiers are the identifiers no scanned code may use, each with what it
// reaches. They are named here, and not only kept out by the narrow Engine interface, because
// the plug-in is handed the engine (as memql.IntegrationEngineAccess, and as `any` by
// plugin.go mailSenderFor) and the provider registry (PluginContext.Providers).
var vendorDeniedIdentifiers = map[string]string{
	"InvokeAI":                 "runs a prompt on a model",
	"InvokeAIStructured":       "runs a prompt on a model",
	"RenderPrompt":             "renders a prompt for a model",
	"ExecuteToolByName":        "runs a tool a model calls",
	"ExecuteTool":              "runs a tool a model calls",
	"ToolDefinitionsForNames":  "hands out tools for a model",
	"ResolveVisionProvider":    "resolves a vision model",
	"ResolveEmbeddingProvider": "resolves an embedding model",
	"TranscribeAudio":          "transcribes speech",
	"SpeakAudio":               "speaks text",
	"RunAsk":                   "runs an Ask conversation with a model",
	"UTCPGetPrompt":            "renders a prompt for an UTCP client",
	// I-1 of the final fix review: the registry on the plug-in context, the engine's speech,
	// statement and logic entry points it did not name, and the registry's type.
	"Providers":           "the provider registry (PluginContext.Providers, MemQLEngine.Providers), which hands out every model",
	"ProviderRegistry":    "the provider registry's type: a value of it hands out every model",
	"TTSProvider":         "a text-to-speech provider",
	"TTSProviderByName":   "a text-to-speech provider by name",
	"ProvidersByModality": "the providers of a modality, speech and transcription among them",
	"EntryForContext":     "any provider record by name",
	"ExecuteInline":       "runs inline constructs in a statement",
	"ExecuteAuthored":     "runs authored constructs in a statement",
	"StartAskVoice":       "starts a voice Ask, speech sent to a vendor",
	"OpenAIBearer":        "OpenAI's bearer, for a vendor call",
	"LogicRunner":         "the engine's logic runner, which runs any logic",
	// A provider interface not caught by the AIProvider suffix below.
	"ChatStructuredProvider":      "a structured chat provider",
	"ChatStructuredUsageProvider": "a structured chat provider",
	"ChatStreamProvider":          "a streaming chat provider",
	"ChatStreamWithToolsProvider": "a streaming chat provider with tools",
	// Rule 7 reads the types a value is asserted to; reflection reaches a method or a field by
	// a string, the engine's or PluginContext.Providers among them.
	"MethodByName": "reflection: a method by a string the gate cannot read",
	"FieldByName":  "reflection: a field by a string the gate cannot read",
}

// vendorDeniedIdentifierPrefixes and vendorDeniedIdentifierSuffixes deny families of
// identifiers, each with what its members reach.
var (
	vendorDeniedIdentifierPrefixes = map[string]string{
		"AiTranscribe":         "the gRPC speech-to-text messages",
		"InvokeAI":             "the engine's prompt runners",
		"CallAI":               "the engine's model calls",
		"InvokeCapturedPrompt": "the engine's captured-prompt runners",
	}
	vendorDeniedIdentifierSuffixes = map[string]string{
		// ChatAIProvider, VisionAIProvider, TTSAIProvider, EmbeddingAIProvider,
		// TranscriptionAIProvider, SpeechAIProvider, ImageAIProvider and the rest: a value of
		// one runs a model, whoever hands it over.
		"AIProvider": "a model provider's interface",
	}
)

// vendorAllowedExecutorPrefix and vendorAllowedExecutors are the only builtin executors the
// calls code and dsl/calls may name, each besides the calls integration's own a non-AI
// integration. Adding one needs a reason and, because it widens what calls may reach, the
// owner.
const vendorAllowedExecutorPrefix = "integration.calls."

var vendorAllowedExecutors = map[string]string{
	"integration.retention.transcripts": "the native transcript purge, which deletes rows and reaches no vendor (transcripts design section 6)",
}

func executorAllowed(exec string) bool {
	_, ok := vendorAllowedExecutors[exec]
	return ok || strings.HasPrefix(exec, vendorAllowedExecutorPrefix)
}

// vendorAllowedIntegrations are the only integrations the calls code may look up by name
// (IntegrationByName), each with why it reaches no speech or model provider. Adding one needs
// the owner, for vendorAllowedExecutors' reason.
var vendorAllowedIntegrations = map[string]string{
	"email": "the installation's own mail transport, which the transcripts' per-minute pass sends the copies people asked for through (plugin.go mailSenderFor); it sends mail and reaches no speech or model provider",
}

// vendorRefusedCalls are accessors no scanned code may call, each of which hands out another
// integration's capabilities to run (rule 2).
var vendorRefusedCalls = map[string]string{
	"Capabilities":      "an integration's capability list, each capability with the Handler that runs it",
	"Integrations":      "the engine's integration registry, which answers any capability's handler by its name",
	"RegisteredPlugins": "every registered plug-in factory, which builds any integration",
}

// vendorForeignConstructs are the only constructs declared outside dsl/calls that the calls Go
// code may render (rule 4) and a dsl/calls body may call or import (rule 6), each with where it
// is declared, where it is used and why it reaches no model (M-2 of the final fix review and
// its ruling). A query only reads rows. A write is named with what it can start: a mutation of
// another domain can start that domain's automations, whose bodies this gate does not read,
// and one of them may call a model (dsl/work's updateWorkRun starts validateGoalAnswer, a
// bounded model call over the run's answer). Every entry is used today (the real-tree test
// fails on one that is not), and adding one needs the same review.
var vendorForeignConstructs = map[string]string{
	"siteById":               "dsl/platform query: a deployable's row (store.go, schedule.go, invitation_template.go)",
	"customDomainsForSite":   "dsl/platform query: a deployable's own domains (schedule.go)",
	"inboundRequestById":     "dsl/platform query: a staged media-server webhook (events.go)",
	"calendarBusyCandidates": "dsl/calendar query: a host's calendar events in a window (native_calendar.go)",
	"calendarCopyById":       "dsl/calendar query: one calendar copy a booking linked (native_calendar.go)",
	"updateInboundRequestStatus": "dsl/platform mutation: marks a staged webhook worked (events.go); every automation on " +
		"v1:platform:inboundRequest triggers on node.created, so an update starts none",
	"setGlobalSecret": "dsl/platform mutation: seals the media server's credentials and the key pepper at the " +
		"bootstrap (store.go sealSecret); no automation triggers on v1:platform:globalSecret",
	"updateSiteCalls": "dsl/platform mutation: turns a deployable's calls switch on or off (store.go); no automation " +
		"triggers on v1:platform:site",
	"createAuditEvent": "dsl/identity mutation: records a worker credential's mint, revocation and first use " +
		"(worker_credential.go workerAudit); no automation triggers on v1:identity:auditEvent's creation (the only one " +
		"on the concept is its retention sweep, which is scheduled), so a write starts none",
	"stageOutboundRequestToSecret": "dsl/platform mutation: stages the capacity notices' Discord post, naming the " +
		"globalSecret CALLS_NOTIFY_DISCORD and never its URL (capacity_notices.go stageDiscord); a stored outbound row is " +
		"drained by the engine's outbound worker, a Go component, and no automation triggers on v1:platform:outboundRequest",
	"saveLinkedCalendarEvent": "dsl/calendar mutation: writes a booking's copy into the host's calendar " +
		"(native_calendar.go); its node.created starts dsl/library's indexCalendarEventOnCreate, which records a " +
		"Library index row with createArtifact, and no automation triggers on that row's creation",
}

// vendorAssertableEngineMethods and vendorAssertableMethods are the only methods an interface the
// calls code asserts a value to may declare (rule 7), each with what it reaches. The first are
// the engine's own methods, each reviewed for reaching no model, because the engine is handed
// over as any and an assertion to one of them reaches it there: IntegrationByName and Ready,
// reviewed at the final fix review, and RecordedAccountOfRow, reviewed when this gate met client
// approval's calls store (it reads one row's recorded account, nothing else). The second are the methods the calls code asserts its media,
// mail, payment and storage backends to, as listed at that review, none of which the engine or
// the provider registry has. The real-tree test reads the engine's and the registry's types to
// hold both lists to that (assertableMethodProblems) and fails on an entry nothing asserts.
// Adding an entry to either needs the same review; an engine method goes on the first.
var vendorAssertableEngineMethods = map[string]string{
	"IntegrationByName": "the engine's lookup of the email integration, whose name rule 2 holds (plugin.go mailSenderFor)",
	"Ready":             "the engine's readiness channel, which the media bootstrap waits on (plugin.go engineReady)",
	"RecordedAccountOfRow": "the engine's read of the account one row records, by id, under the cluster's read: " +
		"client approval's calls store marks a site owner's borrow for that account (media_signal_store.go " +
		"siteAccountOfRoom, plugin.go engineAdapter); it reads the row's account column and reaches no model",
	"StoredRoleIsOwner": "the engine's read of one person's STORED role, to tell the owner (worker_credential.go " +
		"workerManager, plugin.go engineAdapter); it reads the user row and reaches no model",
}

var vendorAssertableMethods = map[string]string{
	"VerifyWebhook":             "a payment or identity-check provider's webhook signature check (commerce_webhook.go)",
	"DeliveryOutcome":           "the mail transport's own record of a message it was handed (invitation.go)",
	"Reserve":                   "the mail transport's send reservation (invitation.go)",
	"SendData":                  "LiveKit's room data channel to the call's own participants (media.go, observations_media.go)",
	"UpdateParticipant":         "LiveKit's participant permissions (media_permissions.go)",
	"UpdatePermissions":         "a media backend's publish grants (media_signal.go, presentation.go)",
	"PublishApplicationMessage": "a media backend's application topic to the call's participants (messages.go)",
	"PublishObservation":        "a media backend's observation topic to the call's participants (observations.go)",
	"PublishProcessing":         "a media backend's processing topic: the media worker's results to the call (processing_operator.go, processing_publish.go)",
	"Put":                       "portrait storage: stores a portrait (portrait_maintenance.go)",
	"Get":                       "portrait storage: reads a portrait (portrait_maintenance.go)",
	"InspectRetirement":         "portrait storage: what retiring a portrait would remove (portrait_maintenance.go)",
	"Retire":                    "portrait storage: removes a retired portrait (portrait_maintenance.go)",
	"FindResourceIngress":       "a media backend's ingress for a shared resource (resource_media.go)",
	"CreateResourceIngress":     "a media backend's ingress for a shared resource (resource_media.go)",
	"DeleteResourceIngress":     "a media backend's ingress for a shared resource (resource_media.go)",
}

// gateSortedKeys is m's keys in order.
func gateSortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// goSourceFiles walks root (subpackages included, so integrations/calls/providers
// and any future subpackage are scanned) and returns every non-test Go file,
// skipping testdata. An empty walk fails: a gate that scanned nothing is not
// evidence of anything.
func goSourceFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			// repowalk.SkipDir is the one repository skip list (memql#3678);
			// testdata is this gate's own addition, and SkipDir deliberately
			// leaves it walkable for other walkers.
			if repowalk.SkipDir(d.Name()) || d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatalf("no Go files under %s: the gate would pass on nothing", root)
	}
	return files
}

// scannedGoTrees parses every non-test Go file of the calls integration and of
// component/calls.
func scannedGoTrees(t *testing.T) (*token.FileSet, []*ast.File) {
	t.Helper()
	fset := token.NewFileSet()
	var trees []*ast.File
	for _, root := range []string{".", filepath.Join("..", "..", "component", "calls")} {
		for _, f := range goSourceFiles(t, root) {
			tree, err := parser.ParseFile(fset, f, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("parse %s: %v", f, err)
			}
			trees = append(trees, tree)
		}
	}
	return fset, trees
}

// goTreeDir is the directory of tree's file, which names its package.
func goTreeDir(fset *token.FileSet, tree *ast.File) string {
	return filepath.Clean(filepath.Dir(fset.Position(tree.Pos()).Filename))
}

// goConsts is every package-level string constant of the scanned code, by the directory of its
// package and then by name. A constant is read only in its own package (N-1 of the final fix
// review: a bare name looked up across every scanned package could read another package's
// constant of the same name).
type goConsts map[string]map[string]string

// goStringConsts is every package-level string constant of trees.
func goStringConsts(fset *token.FileSet, trees []*ast.File) goConsts {
	consts := goConsts{}
	for _, tree := range trees {
		dir := goTreeDir(fset, tree)
		if consts[dir] == nil {
			consts[dir] = map[string]string{}
		}
		for _, decl := range tree.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, sp := range gd.Specs {
				vs := sp.(*ast.ValueSpec)
				for i, n := range vs.Names {
					if i < len(vs.Values) {
						if l, ok := vs.Values[i].(*ast.BasicLit); ok && l.Kind == token.STRING {
							if v, err := strconv.Unquote(l.Value); err == nil {
								consts[dir][n.Name] = v
							}
						}
					}
				}
			}
		}
	}
	return consts
}

// in is the constants of tree's package.
func (c goConsts) in(fset *token.FileSet, tree *ast.File) map[string]string {
	return c[goTreeDir(fset, tree)]
}

// localNames is every name fd declares for itself: its receiver, parameters and results, and
// every name its body declares (:=, var, const and type, a range's key and value, a type
// switch's binding, a function literal's parameters and results). A package constant or an
// import of one of these names is shadowed somewhere in fd, so no rule takes the name for the
// constant or the import anywhere in fd, which can only refuse more (N-1 of the final fix
// review, probe P5: a local mailIntegration := "stt" passed for the constant "email").
func localNames(fd *ast.FuncDecl) map[string]bool {
	out := map[string]bool{}
	if fd == nil {
		return out
	}
	fields := func(list *ast.FieldList) {
		if list == nil {
			return
		}
		for _, f := range list.List {
			for _, n := range f.Names {
				out[n.Name] = true
			}
		}
	}
	fields(fd.Recv)
	fields(fd.Type.Params)
	fields(fd.Type.Results)
	if fd.Body == nil {
		return out
	}
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch st := n.(type) {
		case *ast.AssignStmt:
			if st.Tok == token.DEFINE {
				for _, lhs := range st.Lhs {
					if id, ok := lhs.(*ast.Ident); ok {
						out[id.Name] = true
					}
				}
			}
		case *ast.ValueSpec:
			for _, nm := range st.Names {
				out[nm.Name] = true
			}
		case *ast.TypeSpec:
			out[st.Name.Name] = true
		case *ast.RangeStmt:
			if st.Tok == token.DEFINE {
				for _, v := range []ast.Expr{st.Key, st.Value} {
					if id, ok := v.(*ast.Ident); ok {
						out[id.Name] = true
					}
				}
			}
		case *ast.FuncLit:
			fields(st.Type.Params)
			fields(st.Type.Results)
		}
		return true
	})
	return out
}

// goFunc is one function of the scanned code with what the rules read it against: what its
// file calls each import, its package's constants, and the names it declares itself.
type goFunc struct {
	fd      *ast.FuncDecl
	imports map[string]string
	consts  map[string]string
	locals  map[string]bool
}

// goFuncs is every function with a body in trees.
func goFuncs(fset *token.FileSet, trees []*ast.File, consts goConsts) []goFunc {
	var out []goFunc
	for _, tree := range trees {
		imports := importNames(tree)
		for _, decl := range tree.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok && fd.Body != nil {
				out = append(out, goFunc{fd: fd, imports: imports, consts: consts.in(fset, tree), locals: localNames(fd)})
			}
		}
	}
	return out
}

// constant is the value of the package constant e names, when e is an identifier no local of
// the function shadows.
func (f goFunc) constant(e ast.Expr) (string, bool) {
	id, ok := e.(*ast.Ident)
	if !ok || f.locals[id.Name] {
		return "", false
	}
	v, ok := f.consts[id.Name]
	return v, ok
}

// pkgCall is whether fun names the function name of the package at path: <import>.name with
// <import> what the file calls that package and no local of the function shadowing it, or a
// bare name when the file dot-imports the package. RenderCall, QuoteString and fmt.Sprintf are
// anchored to their packages this way (N-1 of the final fix review: a RenderCall declared beside
// the calls code that ignores its name, probe P9, or a QuoteString that quotes nothing, probe
// P6, passed for the real ones).
func pkgCall(fun ast.Expr, imports map[string]string, locals map[string]bool, path, name string) bool {
	switch f := fun.(type) {
	case *ast.SelectorExpr:
		pkg, ok := f.X.(*ast.Ident)
		return ok && f.Sel.Name == name && imports[pkg.Name] == path && !locals[pkg.Name]
	case *ast.Ident:
		return f.Name == name && imports[". "+path] != "" && !locals[name]
	}
	return false
}

func vendorProblem(where, item string) string {
	return fmt.Sprintf("%s: %s; violates %s", where, item, vendorRuling)
}

// deniedIdentifier is the reason name is denied, or "".
func deniedIdentifier(name string) string {
	if reason := vendorDeniedIdentifiers[name]; reason != "" {
		return reason
	}
	for _, prefix := range gateSortedKeys(vendorDeniedIdentifierPrefixes) {
		if strings.HasPrefix(name, prefix) {
			return vendorDeniedIdentifierPrefixes[prefix]
		}
	}
	for _, suffix := range gateSortedKeys(vendorDeniedIdentifierSuffixes) {
		if strings.HasSuffix(name, suffix) {
			return vendorDeniedIdentifierSuffixes[suffix]
		}
	}
	return ""
}

// providerRegistryEntry is whether sel reads Entry off the provider registry: off a Providers
// read (pctx.Providers.Entry, e.Providers().Entry). Entry is otherwise an ordinary word (a queue
// entry), so it is refused only there; Providers and the registry's type are denied themselves,
// so a registry the calls code could name is refused before its Entry is read (I-1 of the final
// fix review, probe R2: pctx.Providers.Entry("whisper")).
func providerRegistryEntry(sel *ast.SelectorExpr) bool {
	if sel.Sel.Name != "Entry" {
		return false
	}
	for x := sel.X; ; {
		switch e := x.(type) {
		case *ast.SelectorExpr:
			if e.Sel.Name == "Providers" {
				return true
			}
			x = e.X
		case *ast.CallExpr:
			x = e.Fun
		case *ast.ParenExpr:
			x = e.X
		case *ast.StarExpr:
			x = e.X
		case *ast.IndexExpr:
			x = e.X
		case *ast.Ident:
			return e.Name == "Providers"
		default:
			return false
		}
	}
}

// goImportProblems is rule 1: no denied import, no denied identifier, and no Entry read off the
// provider registry.
func goImportProblems(fset *token.FileSet, trees []*ast.File) []string {
	var problems []string
	for _, tree := range trees {
		f := fset.Position(tree.Pos()).Filename
		for _, imp := range tree.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			for _, denied := range gateSortedKeys(vendorDeniedImports) {
				if path == denied || strings.HasSuffix(path, "/"+denied) || strings.Contains(path, "/"+denied+"/") {
					problems = append(problems, vendorProblem(f, "imports "+path+" ("+vendorDeniedImports[denied]+")"))
				}
			}
		}
		ast.Inspect(tree, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Ident:
				if reason := deniedIdentifier(x.Name); reason != "" {
					problems = append(problems, vendorProblem(f, "uses identifier "+x.Name+" ("+reason+")"))
				}
			case *ast.SelectorExpr:
				if providerRegistryEntry(x) {
					problems = append(problems, vendorProblem(fset.Position(x.Pos()).String(), "reads Entry off the provider registry, which hands out any provider record by name"))
				}
			}
			return true
		})
	}
	return problems
}

// importNames is the name each import of tree is referred to by. A dot import is recorded
// under ". " and its path, which no identifier can equal.
func importNames(tree *ast.File) map[string]string {
	out := map[string]string{}
	for _, imp := range tree.Imports {
		path := strings.Trim(imp.Path.Value, `"`)
		name := path[strings.LastIndex(path, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		if name == "." {
			name = ". " + path
		}
		out[name] = path
	}
	return out
}

// callFuns is every selector of tree that a call calls, so a selector outside it is a value.
func callFuns(tree *ast.File) map[*ast.SelectorExpr]bool {
	out := map[*ast.SelectorExpr]bool{}
	ast.Inspect(tree, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			if sel, ok := c.Fun.(*ast.SelectorExpr); ok {
				out[sel] = true
			}
		}
		return true
	})
	return out
}

// goIntegrationProblems is rule 2 (I1 of the final engine review).
//
// WHY A NAME POSITION. memql.MemQLEngine's IntegrationByName hands back any integration by
// name, and an integration's Capabilities()[i].Handler runs it: speech-to-text's transcribe,
// an agent's invoke. Neither needs a denied import or identifier, so the name is read where it
// is used: it must be a string literal, or a constant of the same package holding one that no
// local of the function shadows (N-1 of the final fix review), on vendorAllowedIntegrations.
// The lookup taken as a value would hide its name, so it is refused too. And whatever an allowed
// lookup returns, no capability list, capability handler or integration registry may be reached
// from here (vendorRefusedCalls; a Handler read off anything but a package, called or not).
func goIntegrationProblems(fset *token.FileSet, trees []*ast.File, consts goConsts) []string {
	var problems []string
	for _, tree := range trees {
		imports := importNames(tree)
		funs := callFuns(tree)
		for _, decl := range tree.Decls {
			// A declaration outside a function shadows nothing; a function's own names
			// shadow the package's constants throughout it.
			fn := goFunc{imports: imports, consts: consts.in(fset, tree), locals: map[string]bool{}}
			if fd, ok := decl.(*ast.FuncDecl); ok {
				fn.fd, fn.locals = fd, localNames(fd)
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.CallExpr:
					pos := fset.Position(x.Pos()).String()
					name := calleeName(x)
					if reason, refused := vendorRefusedCalls[name]; refused {
						problems = append(problems, vendorProblem(pos, "calls "+name+"() ("+reason+")"))
					}
					if name != "IntegrationByName" {
						return true
					}
					var arg string
					var resolved bool
					if len(x.Args) == 1 {
						switch a := x.Args[0].(type) {
						case *ast.BasicLit:
							v, err := strconv.Unquote(a.Value)
							arg, resolved = v, a.Kind == token.STRING && err == nil
						case *ast.Ident:
							arg, resolved = fn.constant(a)
						}
					}
					switch {
					case !resolved:
						problems = append(problems, vendorProblem(pos, "IntegrationByName(...) must name its integration with a string literal or a constant of its package that no local shadows, so the gate can check it against vendorAllowedIntegrations"))
					case vendorAllowedIntegrations[arg] == "":
						problems = append(problems, vendorProblem(pos, fmt.Sprintf("IntegrationByName(%q) looks up an integration that is not on vendorAllowedIntegrations", arg)))
					}
				case *ast.SelectorExpr:
					// A local named like an import (email := ...) is not the package.
					pkg, isIdent := x.X.(*ast.Ident)
					onPackage := isIdent && imports[pkg.Name] != "" && !fn.locals[pkg.Name]
					switch {
					case x.Sel.Name == "Handler" && !onPackage:
						problems = append(problems, vendorProblem(fset.Position(x.Pos()).String(), "reads .Handler, which runs a capability"))
					case x.Sel.Name == "IntegrationByName" && !funs[x]:
						problems = append(problems, vendorProblem(fset.Position(x.Pos()).String(), "takes IntegrationByName as a value, which hides the integration it looks up"))
					}
				}
				return true
			})
		}
	}
	return problems
}

// statementHelper is a function that hands one of its parameters to the engine: idx is the
// parameter; rendered is true when the function puts "query " or "mutation " in front of it
// (a rendered call), false when the parameter is the whole statement. A function may hand on
// several of its parameters, and is a helper at each.
type statementHelper struct {
	idx      int
	rendered bool
}

// statementPosition is one argument a call hands the engine: a whole statement, or (rendered)
// a call the callee puts "query " or "mutation " in front of.
type statementPosition struct {
	arg      ast.Expr
	rendered bool
}

// rawFilterFormat and conceptIDPattern are the one statement besides a rendered call the
// calls code may hand the engine: a raw equality filter on one concept, every value quoted.
// It names no construct, so it reaches nothing but that concept's rows. Store.secretRowID
// finds a sealed secret's row this way (store.go); a filter of any other form is refused.
var (
	rawFilterFormat  = regexp.MustCompile(`^concept==%s(&&payload\.[A-Za-z][A-Za-z0-9_]*==%s)*$`)
	conceptIDPattern = regexp.MustCompile(`^v1:[a-z][A-Za-z0-9]*:[A-Za-z][A-Za-z0-9]*$`)
)

// paramIndex is the index of name among fd's parameters, or -1.
func paramIndex(fd *ast.FuncDecl, name string) int {
	for i, p := range funcParams(fd) {
		if p == name {
			return i
		}
	}
	return -1
}

// identParam is the parameter index e names when it is one of fd's parameters, or -1.
func identParam(fd *ast.FuncDecl, e ast.Expr) int {
	if id, ok := e.(*ast.Ident); ok {
		return paramIndex(fd, id.Name)
	}
	return -1
}

// queryPrefixed is x when e is "query "+x or "mutation "+x.
func queryPrefixed(e ast.Expr) (ast.Expr, bool) {
	b, ok := e.(*ast.BinaryExpr)
	if !ok || b.Op != token.ADD {
		return nil, false
	}
	lit, ok := b.X.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return nil, false
	}
	v, err := strconv.Unquote(lit.Value)
	if err != nil || v != "query " && v != "mutation " {
		return nil, false
	}
	return b.Y, true
}

// localAssignedOnly is whether every assignment of the local e names in fd has the value ok
// accepts (given the assignment's right-hand side and the variable's position on its left),
// and there is one. A range over it, or a function literal taking a parameter of its name, is
// a value nobody can vouch for.
func localAssignedOnly(fd *ast.FuncDecl, e ast.Expr, ok func(rhs []ast.Expr, i int) bool) bool {
	id, isIdent := e.(*ast.Ident)
	if !isIdent || paramIndex(fd, id.Name) >= 0 {
		return false
	}
	name := id.Name
	found, good := false, true
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch st := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range st.Lhs {
				if l, isIdent := lhs.(*ast.Ident); isIdent && l.Name == name {
					found = true
					good = good && st.Tok != token.ADD_ASSIGN && ok(st.Rhs, i)
				}
			}
		case *ast.ValueSpec:
			for i, nm := range st.Names {
				if nm.Name == name && len(st.Values) > 0 {
					found = true
					good = good && ok(st.Values, i)
				}
			}
		case *ast.RangeStmt:
			for _, v := range []ast.Expr{st.Key, st.Value} {
				if l, isIdent := v.(*ast.Ident); isIdent && l.Name == name {
					found, good = true, false
				}
			}
		case *ast.FuncLit:
			for _, f := range st.Type.Params.List {
				for _, nm := range f.Names {
					if nm.Name == name {
						good = false
					}
				}
			}
		}
		return true
	})
	return found && good
}

// renderedLocal is whether e is a local of f every assignment of which is the first result of
// a langparser.RenderCall call: `call, err := langparser.RenderCall(name, args)`.
func renderedLocal(f goFunc, e ast.Expr) bool {
	return localAssignedOnly(f.fd, e, func(rhs []ast.Expr, i int) bool {
		c, isCall := rhs[0].(*ast.CallExpr)
		return i == 0 && len(rhs) == 1 && isCall && pkgCall(c.Fun, f.imports, f.locals, langparserPath, "RenderCall")
	})
}

// rawFilterLocal is whether e is a local of f every assignment of which is a raw equality
// filter (rawFilterFormat): fmt.Sprintf of a literal format, its concept a constant of the
// package holding a concept id, and every other value langparser.QuoteString's.
func rawFilterLocal(f goFunc, e ast.Expr) bool {
	return localAssignedOnly(f.fd, e, func(rhs []ast.Expr, i int) bool {
		if len(rhs) != 1 || i != 0 {
			return false
		}
		c, isCall := rhs[0].(*ast.CallExpr)
		if !isCall || len(c.Args) < 2 || !pkgCall(c.Fun, f.imports, f.locals, "fmt", "Sprintf") {
			return false
		}
		lit, isLit := c.Args[0].(*ast.BasicLit)
		if !isLit || lit.Kind != token.STRING {
			return false
		}
		format, err := strconv.Unquote(lit.Value)
		if err != nil || !rawFilterFormat.MatchString(format) || strings.Count(format, "%") != len(c.Args)-1 {
			return false
		}
		if concept, ok := f.constant(c.Args[1]); !ok || !conceptIDPattern.MatchString(concept) {
			return false
		}
		for _, v := range c.Args[2:] {
			q, isCall := v.(*ast.CallExpr)
			if !isCall || !pkgCall(q.Fun, f.imports, f.locals, langparserPath, "QuoteString") {
				return false
			}
		}
		return true
	})
}

// templateVars are the package-level variables of trees built from html/template or
// text/template: their Execute renders a page and hands nothing to the engine.
func templateVars(trees []*ast.File) map[string]bool {
	out := map[string]bool{}
	for _, tree := range trees {
		imports := importNames(tree)
		for _, decl := range tree.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, sp := range gd.Specs {
				vs := sp.(*ast.ValueSpec)
				for i, nm := range vs.Names {
					if i >= len(vs.Values) {
						continue
					}
					root := vs.Values[i]
					for {
						switch r := root.(type) {
						case *ast.CallExpr:
							root = r.Fun
							continue
						case *ast.SelectorExpr:
							root = r.X
							continue
						}
						break
					}
					if id, isIdent := root.(*ast.Ident); isIdent {
						if path := imports[id.Name]; path == "html/template" || path == "text/template" {
							out[nm.Name] = true
						}
					}
				}
			}
		}
	}
	return out
}

// goTypeName is the name of a type expression, without its pointer: T, or pkg.T for another
// package's.
func goTypeName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.StarExpr:
		return goTypeName(x.X)
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		if pkg, ok := x.X.(*ast.Ident); ok {
			return pkg.Name + "." + x.Sel.Name
		}
	}
	return ""
}

// goStructFields is, for every struct type trees declare, the type name of each of its fields
// (an embedded field under its type's name), and the types each embeds.
func goStructFields(trees []*ast.File) (fields map[string]map[string]string, embedded map[string][]string) {
	fields, embedded = map[string]map[string]string{}, map[string][]string{}
	for _, tree := range trees {
		ast.Inspect(tree, func(n ast.Node) bool {
			ts, ok := n.(*ast.TypeSpec)
			if !ok {
				return true
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				return true
			}
			own := map[string]string{}
			for _, f := range st.Fields.List {
				typ := goTypeName(f.Type)
				if len(f.Names) == 0 {
					own[typ[strings.LastIndex(typ, ".")+1:]] = typ
					embedded[ts.Name.Name] = append(embedded[ts.Name.Name], typ)
				}
				for _, nm := range f.Names {
					own[nm.Name] = typ
				}
			}
			fields[ts.Name.Name] = own
			return true
		})
	}
	return fields, embedded
}

// fieldOf is the type of t's field name, a field promoted from an embedded struct included.
func fieldOf(fields map[string]map[string]string, embedded map[string][]string, t, name string, depth int) string {
	if typ, ok := fields[t][name]; ok || depth > 4 {
		return typ
	}
	for _, e := range embedded[t] {
		if typ := fieldOf(fields, embedded, e, name, depth+1); typ != "" {
			return typ
		}
	}
	return ""
}

// goFuncKey is how a function is named among the helpers: Type.method for a method, the bare
// name for a function.
func goFuncKey(fd *ast.FuncDecl) string {
	if fd.Recv != nil && len(fd.Recv.List) > 0 {
		return goTypeName(fd.Recv.List[0].Type) + "." + fd.Name.Name
	}
	return fd.Name.Name
}

// goExprType is the type name of e inside fd as the declarations say it, "" when they do not:
// the receiver, a parameter, a field of something whose type is known (fields, embedded
// structs' fields included), a composite literal, or a local every assignment of which has one
// known type.
func goExprType(fd *ast.FuncDecl, e ast.Expr, fields map[string]map[string]string, embedded map[string][]string, depth int) string {
	if depth > 6 {
		return ""
	}
	switch x := e.(type) {
	case *ast.ParenExpr:
		return goExprType(fd, x.X, fields, embedded, depth+1)
	case *ast.UnaryExpr:
		return goExprType(fd, x.X, fields, embedded, depth+1)
	case *ast.CompositeLit:
		return goTypeName(x.Type)
	case *ast.SelectorExpr:
		if t := goExprType(fd, x.X, fields, embedded, depth+1); t != "" {
			return fieldOf(fields, embedded, t, x.Sel.Name, 0)
		}
	case *ast.Ident:
		lists := []*ast.FieldList{fd.Type.Params}
		if fd.Recv != nil {
			lists = append(lists, fd.Recv)
		}
		for _, list := range lists {
			for _, f := range list.List {
				for _, nm := range f.Names {
					if nm.Name == x.Name {
						return goTypeName(f.Type)
					}
				}
			}
		}
		typ, ok := "", true
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if as, isAssign := n.(*ast.AssignStmt); isAssign && len(as.Lhs) == len(as.Rhs) {
				for i, lhs := range as.Lhs {
					if id, isIdent := lhs.(*ast.Ident); isIdent && id.Name == x.Name {
						t := goExprType(fd, as.Rhs[i], fields, embedded, depth+1)
						ok = ok && t != "" && (typ == "" || typ == t)
						typ = t
					}
				}
			}
			return true
		})
		if ok {
			return typ
		}
	}
	return ""
}

// helperOn is the helpers among a method name of type t: its own, or else one promoted from a
// struct it embeds (N-1 of the final fix review, probe P8: s.write on a Service embedding
// *Store is Store.write).
func helperOn(helpers map[string][]statementHelper, embedded map[string][]string, t, name string, depth int) []statementHelper {
	if hs, ok := helpers[t+"."+name]; ok || depth > 4 {
		return hs
	}
	for _, e := range embedded[t] {
		if hs := helperOn(helpers, embedded, e, name, depth+1); len(hs) > 0 {
			return hs
		}
	}
	return nil
}

// executeMethod is whether sel names a method whose name starts with Execute: the engine's
// Execute, ExecuteInline and ExecuteAuthored, each handed its statement as its second argument
// (I-1 of the final fix review: ExecuteInline and ExecuteAuthored were never read), and its tool
// runners, which rule 1 denies. A method of the calls code named so is held to the same, which
// can only refuse more.
func executeMethod(sel *ast.SelectorExpr) bool {
	return strings.HasPrefix(sel.Sel.Name, "Execute")
}

// goStatementProblems is rule 3 (I1 of the final engine review, I-1 and M-3 of the final fix
// review): every statement handed to the engine is checked where it is built.
//
// WHERE A STATEMENT GOES. The second argument of every call of a method whose name starts with
// Execute on anything but a package or a template (executeMethod), and the argument at the
// parameter of every function that hands that parameter on to one (statementHelper, followed to
// a fixpoint as rule 4 follows RenderCall's helpers; a function handing on several parameters is
// a helper at each). A parameter handed on is checked at each call site of its function, never
// where it is forwarded. A helper method is matched by its receiver's type where the
// declarations say it (goExprType: s.store.read is Store.read, a grantReads value's read is not),
// a method promoted from an embedded struct included, so two methods of one name on different
// types are not mixed up; where they do not say, every helper method of that name is taken to be
// meant, each at its own position (M-3: only the first of them was), which can only refuse more.
//
// WHAT IT MAY BE. "query "+x or "mutation "+x, x a local every assignment of which is the
// first result of langparser.RenderCall in the same function (rule 4 then reads the construct
// name RenderCall was given); or a raw equality filter on one concept (rawFilterLocal). Anything
// else -- a literal written by hand, fmt.Sprintf, a value from another function or package, a
// RenderCall or QuoteString that is not langparser's -- is refused rather than guessed at: it
// could call a builtin, a logic or a prompt by name, which no other rule would see. An Execute
// method taken as a value would hide where its statement goes, so it is refused too, and so is
// one called with no second argument.
func goStatementProblems(fset *token.FileSet, trees []*ast.File, consts goConsts) (problems []string, sites, helperCount int) {
	templates := templateVars(trees)
	fields, embedded := goStructFields(trees)
	onTemplate := func(sel *ast.SelectorExpr) bool {
		id, ok := sel.X.(*ast.Ident)
		return ok && templates[id.Name]
	}
	onPackage := func(f goFunc, sel *ast.SelectorExpr) bool {
		id, ok := sel.X.(*ast.Ident)
		return ok && f.imports[id.Name] != "" && !f.locals[id.Name]
	}
	helpers := map[string][]statementHelper{}
	// helpersFor is every helper a call may call.
	helpersFor := func(f goFunc, c *ast.CallExpr) []statementHelper {
		switch fun := c.Fun.(type) {
		case *ast.Ident:
			return helpers[fun.Name]
		case *ast.SelectorExpr:
			if onPackage(f, fun) {
				return helpers[fun.Sel.Name] // a function of another scanned package
			}
			if t := goExprType(f.fd, fun.X, fields, embedded, 0); t != "" {
				return helperOn(helpers, embedded, t, fun.Sel.Name, 0)
			}
			var all []statementHelper
			for _, key := range gateSortedKeys(helpers) {
				if strings.HasSuffix(key, "."+fun.Sel.Name) {
					all = append(all, helpers[key]...)
				}
			}
			return all
		}
		return nil
	}
	// positions is where c hands the engine a statement; unplaceable is an Execute method
	// called with no second argument. A template's methods hand nothing to the engine.
	positions := func(f goFunc, c *ast.CallExpr) (out []statementPosition, unplaceable bool) {
		add := func(p statementPosition) {
			for _, have := range out {
				if have == p {
					return
				}
			}
			out = append(out, p)
		}
		if sel, ok := c.Fun.(*ast.SelectorExpr); ok && onTemplate(sel) {
			return nil, false
		}
		if sel, ok := c.Fun.(*ast.SelectorExpr); ok && executeMethod(sel) && !onPackage(f, sel) {
			if len(c.Args) < 2 {
				unplaceable = true
			} else {
				add(statementPosition{arg: c.Args[1]})
			}
		}
		for _, h := range helpersFor(f, c) {
			if h.idx < len(c.Args) {
				add(statementPosition{arg: c.Args[h.idx], rendered: h.rendered})
			}
		}
		return out, unplaceable
	}
	funcs := goFuncs(fset, trees, consts)
	// passedOn is the helper fd becomes when the argument at a position is its own parameter.
	passedOn := func(fd *ast.FuncDecl, p statementPosition) (statementHelper, bool) {
		if i := identParam(fd, p.arg); i >= 0 {
			return statementHelper{idx: i, rendered: p.rendered}, true
		}
		if inner, ok := queryPrefixed(p.arg); ok && !p.rendered {
			if i := identParam(fd, inner); i >= 0 {
				return statementHelper{idx: i, rendered: true}, true
			}
		}
		return statementHelper{}, false
	}
	for changed := true; changed; {
		changed = false
		for _, f := range funcs {
			ast.Inspect(f.fd.Body, func(n ast.Node) bool {
				c, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				ps, _ := positions(f, c)
				for _, p := range ps {
					h, ok := passedOn(f.fd, p)
					if !ok {
						continue
					}
					key, known := goFuncKey(f.fd), false
					for _, have := range helpers[key] {
						known = known || have == h
					}
					if !known {
						helpers[key] = append(helpers[key], h)
						changed = true
					}
				}
				return true
			})
		}
	}
	for _, f := range funcs {
		ast.Inspect(f.fd.Body, func(n ast.Node) bool {
			c, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			pos := fset.Position(c.Pos()).String()
			ps, unplaceable := positions(f, c)
			if unplaceable {
				problems = append(problems, vendorProblem(pos, calleeName(c)+"(...) hands the engine a statement the gate cannot place: an Execute method is read at its second argument"))
			}
			for _, p := range ps {
				if _, ok := passedOn(f.fd, p); ok {
					continue // checked at each call site of fd
				}
				sites++
				if p.rendered {
					if !renderedLocal(f, p.arg) {
						problems = append(problems, vendorProblem(pos, calleeName(c)+"(...) is handed a call that RenderCall did not render in the same function"))
					}
					continue
				}
				inner, prefixed := queryPrefixed(p.arg)
				if prefixed && renderedLocal(f, inner) || rawFilterLocal(f, p.arg) {
					continue
				}
				problems = append(problems, vendorProblem(pos, "the statement handed to "+calleeName(c)+"(...) must be \"query \"+x or \"mutation \"+x with x rendered by langparser.RenderCall in the same function, or a raw equality filter on one concept, so the gate can check it"))
			}
			return true
		})
	}
	for _, tree := range trees {
		imports := importNames(tree)
		funs := callFuns(tree)
		for _, decl := range tree.Decls {
			locals := map[string]bool{}
			if fd, ok := decl.(*ast.FuncDecl); ok {
				locals = localNames(fd)
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok || !executeMethod(sel) || funs[sel] || onTemplate(sel) {
					return true
				}
				if id, ok := sel.X.(*ast.Ident); ok && imports[id.Name] != "" && !locals[id.Name] {
					return true // a package's type or function (memql.ExecuteResult)
				}
				problems = append(problems, vendorProblem(fset.Position(sel.Pos()).String(), "takes "+sel.Sel.Name+" as a value, which hides the statement it is handed"))
				return true
			})
		}
	}
	for _, hs := range helpers {
		helperCount += len(hs)
	}
	return problems, sites, helperCount
}

// dslAllowedDeclarations are the construct kinds dsl/calls may declare, each with why it
// reaches no model. Every other construct keyword the engine knows
// (langparser.ConstructKeywords: prompt, tool, action, capability, provider, policy, rule,
// and any kind the language gains later) is refused, so a new kind is refused here until
// somebody reviews it.
var dslAllowedDeclarations = map[string]string{
	"concept":    "a row schema",
	"query":      "a read of rows",
	"mutation":   "a write of rows",
	"logic":      "a procedure, whose body rule 6 reads",
	"automation": "an automation, whose body rule 6 reads",
	"builtin":    "a Go-backed function, whose @executor rule 5 holds to vendorAllowedExecutors",
	"shape":      "a projection of a row",
	"spec":       "a row or actor predicate",
	"trait":      "a row predicate",
	"seed":       "rows written at boot",
}

// dslRefusedCalls are the construct kinds no dsl/calls body may call, each with what it runs.
// A body calls a construct as `<kind> <name>(...)`; an agent, a prompt or a tool would also be
// refused when called bare, `agent(...)`.
var dslRefusedCalls = map[string]string{
	"prompt":     "a model prompt",
	"tool":       "a tool a model calls",
	"agent":      "an agent's goal or turn, which runs a model",
	"action":     "an external side effect through a capability verb",
	"automation": "another automation, whose body this gate does not read",
	"capability": "a capability verb, which runs another integration",
}

// dslAllowedImports are the construct files a dsl/calls file may import from (`use
// <domain>.<file>.{ names }`, the file being the path's last segment), each with what of them
// is checked: the names imported from queries, mutations, builtins and logic are held to the
// same rule as a call. An import from any other file (prompts, tools, providers, policies,
// rules, actions, capabilities, automations) is refused.
var dslAllowedImports = map[string]string{
	"concepts":  "row schemas",
	"shapes":    "projections",
	"traits":    "predicates",
	"specs":     "predicates",
	"queries":   "each name must be a query, declared in dsl/calls or on vendorForeignConstructs",
	"mutations": "each name must be a mutation, declared in dsl/calls or on vendorForeignConstructs",
	"builtins":  "each name must be a builtin on an allowed executor, declared in dsl/calls or on vendorForeignConstructs",
	"logic":     "each name must be a logic declared in dsl/calls",
}

// dslExcludedBlocks are the blocks whose words are declarations, never calls: a concept's
// fields (`action enum("read", "review")!` reads like a call), a shape's paths, a builtin's
// input schema, an args block and a use statement's names.
var dslExcludedBlocks = map[string]bool{"concept": true, "shape": true, "builtin": true, "args": true, "use": true}

// callsDSLDir is dsl/calls, as the dsl/ index names its files: the one domain whose constructs
// the calls code calls freely, because rule 6 reads every body declared there.
var callsDSLDir = filepath.Join("..", "..", "dsl", "calls")

// declaredInCalls is whether every declaration of a name is in dsl/calls.
func declaredInCalls(found []dslConstruct) bool {
	for _, c := range found {
		if filepath.Dir(c.file) != callsDSLDir {
			return false
		}
	}
	return len(found) > 0
}

// dslDisplayPath is a dsl/ index path as the repository names it.
func dslDisplayPath(file string) string {
	return strings.TrimPrefix(filepath.ToSlash(file), "../../")
}

// foreignConstruct holds a construct name the calls code renders or a dsl/calls body calls or
// imports to dsl/calls (M-2 of the final fix review and its ruling): a name declared anywhere
// else must be on vendorForeignConstructs, because a write of another domain can start that
// domain's automations, one of which may call a model, and this gate reads no body but calls'.
// It answers the problem, if any, and whether the name is an allowed foreign one; a name
// declared nowhere is left to the kind checks, which refuse it.
func foreignConstruct(where, what, name string, byName map[string][]dslConstruct) (problem string, foreign bool) {
	found := byName[name]
	if len(found) == 0 || declaredInCalls(found) {
		return "", false
	}
	if vendorForeignConstructs[name] != "" {
		return "", true
	}
	var files []string
	for _, c := range found {
		files = append(files, dslDisplayPath(c.file))
	}
	sort.Strings(files)
	return vendorProblem(where, fmt.Sprintf("%s, declared outside dsl/calls (%s) and not on vendorForeignConstructs: a write of another domain can start that domain's automations, one of which may call a model", what, strings.Join(files, ", "))), false
}

// constructKeywordSet is langparser.ConstructKeywords as a set.
func constructKeywordSet() map[string]bool {
	out := map[string]bool{}
	for _, k := range langparser.ConstructKeywords() {
		out[k] = true
	}
	return out
}

// dslDeclarationAt is the construct keyword tokens[i] declares, or "": an identifier that is a
// construct keyword at brace and parenthesis depth 0 (so not inside a body or an annotation's
// arguments), after neither `@` (an annotation's name) nor `.` (a member), and not right after
// another word on its line. A header is `<kind> [<concept>] <name> {`, so a keyword after a
// word of its own line is a name in that header (`concept policy {`, `mutation policy
// createCallsPolicy {`: calls has a concept named policy); a word that is an annotation's name
// (`@serverOnly prompt x`) does not count, nor does a word on an earlier line (a predicate's
// lambda ending in a field).
func dslDeclarationAt(tokens []langparser.Token, i, braces, parens int, keywords map[string]bool) string {
	tok := tokens[i]
	if braces != 0 || parens != 0 || tok.Type != langparser.TokenIdentifier || !keywords[tok.Literal] {
		return ""
	}
	if i > 0 {
		prev := tokens[i-1]
		if prev.Type == langparser.TokenAt || prev.Type == langparser.TokenDot {
			return ""
		}
		annotation := i > 1 && tokens[i-2].Type == langparser.TokenAt
		if prev.Type == langparser.TokenIdentifier && prev.Line == tok.Line && !annotation {
			return ""
		}
	}
	return tok.Literal
}

// dslDeclarationProblems is rule 5 for one dsl/calls file: only the construct kinds on
// dslAllowedDeclarations, no @level, and every @executor allowed.
//
// BRACES ARE COUNTED BY TOKEN TYPE (G1 deferred item). The lexer hands a string's contents
// back without its quotes, so a pattern like @pattern("{") has the literal "{": counting by
// literal would end a body early or never, and a declaration after it would be read as inside
// a body and missed.
func dslDeclarationProblems(file string, tokens []langparser.Token) []string {
	var problems []string
	keywords := constructKeywordSet()
	braces, parens := 0, 0
	for i, tok := range tokens {
		where := fmt.Sprintf("%s:%d", file, tok.Line)
		switch tok.Type {
		case langparser.TokenBraceOpen:
			braces++
			continue
		case langparser.TokenBraceClose:
			braces--
			continue
		case langparser.TokenParenOpen:
			parens++
			continue
		case langparser.TokenParenClose:
			parens--
			continue
		}
		if kind := dslDeclarationAt(tokens, i, braces, parens, keywords); kind != "" && dslAllowedDeclarations[kind] == "" {
			name := ""
			if i+1 < len(tokens) {
				name = " " + tokens[i+1].Literal
			}
			problems = append(problems, vendorProblem(where, "declares "+kind+name+", a construct kind dsl/calls may not declare"))
		}
		if tok.Type == langparser.TokenAt && i+1 < len(tokens) && tokens[i+1].Literal == "level" {
			problems = append(problems, vendorProblem(where, "carries @level (a model call level)"))
		}
		if tok.Type == langparser.TokenAt && i+3 < len(tokens) && tokens[i+1].Literal == "executor" {
			if exec := strings.Trim(tokens[i+3].Literal, `"`); !executorAllowed(exec) {
				problems = append(problems, vendorProblem(where, "builtin executor "+exec+" is outside integration.calls. and vendorAllowedExecutors"))
			}
		}
	}
	return problems
}

// dslBodyProblems is rule 6 for one dsl/calls file (I1 of the final engine review, M-2 of the
// final fix review): what its bodies call, what it imports and what it publishes. It answers the
// problems and the names on vendorForeignConstructs the file uses.
//
// A CALL is `<kind> <name>(` (how the engine's parser reads one, parser atV1Call), or a bare
// `<kind>(` for a kind on dslRefusedCalls, anywhere but inside dslExcludedBlocks and never
// after `@` or `.`. Its name is first read through the file's `use ... as` aliases. A builtin
// must resolve, through the dsl/ index (byName), to builtins every one of which runs on an
// allowed executor; a query or a mutation to a construct of its kind; a logic to one declared
// in dsl/calls (callsLogic), whose body this same rule reads. A builtin, a query or a mutation
// must also be declared in dsl/calls or named on vendorForeignConstructs (foreignConstruct). Any
// kind on dslRefusedCalls is refused, resolved or not.
//
// A PUBLISH (`publish "<topic>" { ... }`, the parser's parseV1Publish) is refused: an event
// starts every automation, of any domain, that triggers on its topic, and this gate reads no
// automation body but calls'.
//
// A USE imports from a file kind on dslAllowedImports, and each name imported from queries,
// mutations, builtins or logic passes the rule its call would.
func dslBodyProblems(file string, tokens []langparser.Token, byName map[string][]dslConstruct, callsLogic map[string]bool) (problems []string, foreign []string) {
	keywords := constructKeywordSet()
	aliases, useProblems, useForeign := dslUseImports(file, tokens, byName, callsLogic)
	problems = append(problems, useProblems...)
	foreign = append(foreign, useForeign...)
	resolve := func(name string) string {
		if real, ok := aliases[name]; ok {
			return real
		}
		return name
	}
	foreignCall := func(where, what, name string) {
		problem, allowed := foreignConstruct(where, what, name, byName)
		if problem != "" {
			problems = append(problems, problem)
		}
		if allowed {
			foreign = append(foreign, name)
		}
	}
	var stack []bool // per open block: whether its words are declarations
	braces, parens := 0, 0
	declaration, pendingUse := "", false
	for i, tok := range tokens {
		where := fmt.Sprintf("%s:%d", file, tok.Line)
		switch tok.Type {
		case langparser.TokenKeywordUse:
			pendingUse = true
			continue
		case langparser.TokenBraceOpen:
			kind := "inner"
			switch {
			case pendingUse:
				kind, pendingUse = "use", false
			case braces == 0:
				kind = declaration
			case i > 0 && tokens[i-1].Type == langparser.TokenIdentifier && tokens[i-1].Literal == "args":
				kind = "args"
			}
			parent := len(stack) > 0 && stack[len(stack)-1]
			stack = append(stack, parent || dslExcludedBlocks[kind])
			braces++
			continue
		case langparser.TokenBraceClose:
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			braces--
			continue
		case langparser.TokenParenOpen:
			parens++
			continue
		case langparser.TokenParenClose:
			parens--
			continue
		}
		if kind := dslDeclarationAt(tokens, i, braces, parens, keywords); kind != "" {
			declaration = kind
			continue
		}
		if len(stack) > 0 && stack[len(stack)-1] || tok.Type != langparser.TokenIdentifier {
			continue
		}
		if i > 0 && (tokens[i-1].Type == langparser.TokenAt || tokens[i-1].Type == langparser.TokenDot) {
			continue
		}
		kind := tok.Literal
		if kind == "publish" && i+1 < len(tokens) && (tokens[i+1].Type == langparser.TokenString || tokens[i+1].Type == langparser.TokenParenOpen) {
			problems = append(problems, vendorProblem(where, "publishes an event, which starts every automation of any domain that triggers on its topic"))
			continue
		}
		_, refused := dslRefusedCalls[kind]
		if refused && i+1 < len(tokens) && tokens[i+1].Type == langparser.TokenParenOpen {
			problems = append(problems, vendorProblem(where, "calls "+kind+"(...), "+dslRefusedCalls[kind]))
			continue
		}
		if i+2 >= len(tokens) || tokens[i+1].Type != langparser.TokenIdentifier || tokens[i+2].Type != langparser.TokenParenOpen {
			continue
		}
		name := tokens[i+1].Literal
		call := kind + " " + name
		switch {
		case refused:
			problems = append(problems, vendorProblem(where, "calls "+call+", "+dslRefusedCalls[kind]))
		case kind == "builtin":
			problems = append(problems, dslBuiltinProblems(where, "calls "+call, resolve(name), byName)...)
			foreignCall(where, "calls "+call, resolve(name))
		case kind == "query" || kind == "mutation":
			if !dslHasKind(byName[resolve(name)], kind) {
				problems = append(problems, vendorProblem(where, "calls "+call+", which names no "+kind+" under dsl/"))
			}
			foreignCall(where, "calls "+call, resolve(name))
		case kind == "logic":
			if !callsLogic[resolve(name)] {
				problems = append(problems, vendorProblem(where, "calls "+call+", a logic not declared in dsl/calls, whose body this gate does not read"))
			}
		}
	}
	return problems, foreign
}

// dslHasKind is whether one of found is of kind.
func dslHasKind(found []dslConstruct, kind string) bool {
	for _, c := range found {
		if c.kind == kind {
			return true
		}
	}
	return false
}

// dslBuiltinProblems holds a builtin named name (what it is, for the message) to the dsl/
// index: at least one builtin of that name, and every one on an allowed executor.
func dslBuiltinProblems(where, what, name string, byName map[string][]dslConstruct) []string {
	var problems []string
	found := false
	for _, c := range byName[name] {
		if c.kind != "builtin" {
			continue
		}
		found = true
		if !executorAllowed(c.executor) {
			problems = append(problems, vendorProblem(where, fmt.Sprintf("%s, a builtin on executor %q (declared in %s)", what, c.executor, c.file)))
		}
	}
	if !found {
		problems = append(problems, vendorProblem(where, what+", which names no builtin under dsl/"))
	}
	return problems
}

// dslUseImports reads every `use <path>.{ name [as alias], ... }` of one file: the aliases it
// declares, the problems of rule 6's import half, and the names on vendorForeignConstructs it
// imports. A use the gate cannot read is refused.
func dslUseImports(file string, tokens []langparser.Token, byName map[string][]dslConstruct, callsLogic map[string]bool) (map[string]string, []string, []string) {
	aliases := map[string]string{}
	var problems, foreign []string
	for i, tok := range tokens {
		if tok.Type != langparser.TokenKeywordUse {
			continue
		}
		where := fmt.Sprintf("%s:%d", file, tok.Line)
		if i+3 >= len(tokens) || tokens[i+1].Type != langparser.TokenIdentifier || tokens[i+2].Type != langparser.TokenDot || tokens[i+3].Type != langparser.TokenBraceOpen {
			problems = append(problems, vendorProblem(where, "a use the gate cannot read"))
			continue
		}
		path := tokens[i+1].Literal
		fileKind := path[strings.LastIndex(path, ".")+1:]
		what := "use " + path
		if dslAllowedImports[fileKind] == "" {
			problems = append(problems, vendorProblem(where, what+" imports from a "+fileKind+" file, which dsl/calls may not import from"))
			continue
		}
		for j := i + 4; j < len(tokens) && tokens[j].Type != langparser.TokenBraceClose; j++ {
			if tokens[j].Type == langparser.TokenComma {
				continue
			}
			if tokens[j].Type != langparser.TokenIdentifier {
				problems = append(problems, vendorProblem(where, what+": a use the gate cannot read"))
				break
			}
			name := tokens[j].Literal
			if j+2 < len(tokens) && tokens[j+1].Type == langparser.TokenKeywordAs {
				aliases[tokens[j+2].Literal] = name
				j += 2
			}
			imported := what + ".{ " + name + " }"
			switch fileKind {
			case "builtins":
				problems = append(problems, dslBuiltinProblems(where, imported, name, byName)...)
			case "queries", "mutations":
				kind := map[string]string{"queries": "query", "mutations": "mutation"}[fileKind]
				if !dslHasKind(byName[name], kind) {
					problems = append(problems, vendorProblem(where, imported+", which names no "+kind+" under dsl/"))
				}
			case "logic":
				if !callsLogic[name] {
					problems = append(problems, vendorProblem(where, imported+", a logic not declared in dsl/calls, whose body this gate does not read"))
				}
			}
			if fileKind == "builtins" || fileKind == "queries" || fileKind == "mutations" {
				problem, allowed := foreignConstruct(where, imported, name, byName)
				if problem != "" {
					problems = append(problems, problem)
				}
				if allowed {
					foreign = append(foreign, name)
				}
			}
		}
	}
	return aliases, problems, foreign
}

// lexDSL lexes one .memql source with the engine's own lexer.
func lexDSL(t *testing.T, file string, src []byte) []langparser.Token {
	t.Helper()
	tokens, err := langparser.NewLexer(string(src)).Tokenize()
	if err != nil {
		t.Fatalf("lex %s: %v", file, err)
	}
	return tokens
}

// callsDSLFiles is every .memql file of dsl/calls, lexed.
func callsDSLFiles(t *testing.T) map[string][]langparser.Token {
	t.Helper()
	dslFiles, err := filepath.Glob(filepath.Join(callsDSLDir, "*.memql"))
	if err != nil {
		t.Fatal(err)
	}
	if len(dslFiles) == 0 {
		t.Fatalf("no DSL files under %s: the gate would pass on nothing", callsDSLDir)
	}
	out := map[string][]langparser.Token{}
	for _, f := range dslFiles {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		out[f] = lexDSL(t, f, raw)
	}
	return out
}

// callsLogicIn is every logic the dsl/calls files declare: the only logic a calls body may
// call, because rule 6 reads its body too.
func callsLogicIn(files map[string][]langparser.Token) map[string]bool {
	out := map[string]bool{}
	for f, tokens := range files {
		for _, c := range dslConstructsIn(f, tokens) {
			if c.kind == "logic" {
				out[c.name] = true
			}
		}
	}
	return out
}

// goPredeclared are the predeclared types that are not interfaces (error and any are).
var goPredeclared = map[string]bool{
	"bool": true, "byte": true, "complex64": true, "complex128": true, "float32": true, "float64": true,
	"int": true, "int8": true, "int16": true, "int32": true, "int64": true, "rune": true, "string": true,
	"uint": true, "uint8": true, "uint16": true, "uint32": true, "uint64": true, "uintptr": true,
}

// goTypes finds the declaration of a type an assertion names, for rule 7: in the package of
// the file that names it, or in the package an import of that file names. The scanned packages
// are parsed already; any other is read from its directory (this repository's own by its place
// under the module, the standard library's and any module's through go/build), and only its
// files that mention the type are parsed.
type goTypes struct {
	fset  *token.FileSet
	known map[string][]*ast.File // the scanned trees, by absolute directory
	files map[string]*ast.File   // other packages' files parsed so far, by path
}

func newGoTypes(fset *token.FileSet, trees []*ast.File) *goTypes {
	g := &goTypes{fset: fset, known: map[string][]*ast.File{}, files: map[string]*ast.File{}}
	for _, tree := range trees {
		dir := g.dirOf(tree)
		g.known[dir] = append(g.known[dir], tree)
	}
	return g
}

// dirOf is the absolute directory of tree's file.
func (g *goTypes) dirOf(tree *ast.File) string {
	dir, err := filepath.Abs(filepath.Dir(g.fset.Position(tree.Pos()).Filename))
	if err != nil {
		return ""
	}
	return dir
}

// pkgDir is the directory of the package at path, or "".
func (g *goTypes) pkgDir(path string) string {
	if rest, ok := strings.CutPrefix(path, memqlModule+"/"); ok {
		if dir, err := filepath.Abs(filepath.Join("..", "..", filepath.FromSlash(rest))); err == nil {
			if st, err := os.Stat(dir); err == nil && st.IsDir() {
				return dir
			}
		}
	}
	pkg, err := build.Default.Import(path, ".", build.FindOnly)
	if err != nil {
		return ""
	}
	return pkg.Dir
}

// typeSpecIn is the declaration of the type name among trees, and the file declaring it.
func typeSpecIn(trees []*ast.File, name string) (*ast.TypeSpec, *ast.File) {
	for _, f := range trees {
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, sp := range gd.Specs {
				if ts := sp.(*ast.TypeSpec); ts.Name.Name == name {
					return ts, f
				}
			}
		}
	}
	return nil, nil
}

// spec is the declaration of the type name in the package at dir, and the file declaring it.
func (g *goTypes) spec(dir, name string) (*ast.TypeSpec, *ast.File) {
	if trees, ok := g.known[dir]; ok {
		return typeSpecIn(trees, name)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil
	}
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		if e.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, ok := g.files[path]
		if !ok {
			src, err := os.ReadFile(path)
			if err != nil || !bytes.Contains(src, []byte(name)) {
				continue
			}
			if f, err = parser.ParseFile(g.fset, path, src, parser.SkipObjectResolution); err != nil {
				continue
			}
			g.files[path] = f
		}
		if ts, file := typeSpecIn([]*ast.File{f}, name); ts != nil {
			return ts, file
		}
	}
	return nil, nil
}

// methodsOf answers, for a type t named in tree, whether it is an interface and the methods it
// declares, its embedded interfaces' included; found is false when a declaration it needs
// cannot be found. A pointer, a slice, a map, a channel, a function or a struct is concrete: an
// assertion to one reaches only what is declared on it, which rule 1 reads by name.
func (g *goTypes) methodsOf(tree *ast.File, t ast.Expr, depth int) (methods []string, isInterface, found bool) {
	if depth > 8 {
		return nil, false, false
	}
	switch x := t.(type) {
	case *ast.ParenExpr:
		return g.methodsOf(tree, x.X, depth+1)
	case *ast.IndexExpr:
		return g.methodsOf(tree, x.X, depth+1)
	case *ast.IndexListExpr:
		return g.methodsOf(tree, x.X, depth+1)
	case *ast.StarExpr, *ast.ArrayType, *ast.MapType, *ast.ChanType, *ast.FuncType, *ast.StructType:
		return nil, false, true
	case *ast.InterfaceType:
		for _, f := range x.Methods.List {
			for _, n := range f.Names {
				methods = append(methods, n.Name)
			}
			if len(f.Names) > 0 {
				continue
			}
			inner, innerInterface, innerFound := g.methodsOf(tree, f.Type, depth+1)
			if !innerFound {
				return nil, true, false
			}
			if innerInterface {
				methods = append(methods, inner...)
			}
		}
		return methods, true, true
	case *ast.Ident:
		switch {
		case x.Name == "error":
			return []string{"Error"}, true, true
		case x.Name == "any":
			return nil, true, true
		case goPredeclared[x.Name]:
			return nil, false, true
		}
		if ts, file := g.spec(g.dirOf(tree), x.Name); ts != nil {
			return g.methodsOf(file, ts.Type, depth+1)
		}
	case *ast.SelectorExpr:
		pkg, ok := x.X.(*ast.Ident)
		if !ok {
			return nil, false, false
		}
		path := importNames(tree)[pkg.Name]
		if path == "" {
			return nil, false, false
		}
		if dir := g.pkgDir(path); dir != "" {
			if ts, file := g.spec(dir, x.Sel.Name); ts != nil {
				return g.methodsOf(file, ts.Type, depth+1)
			}
		}
	}
	return nil, false, false
}

// engineTypeName is whether e names memql.MemQLEngine: <import>.MemQLEngine with <import> what
// the file calls component/memql, or a bare MemQLEngine when the file dot-imports it.
func engineTypeName(e ast.Expr, imports map[string]string) bool {
	switch x := e.(type) {
	case *ast.SelectorExpr:
		pkg, ok := x.X.(*ast.Ident)
		return ok && x.Sel.Name == "MemQLEngine" && imports[pkg.Name] == memqlPath
	case *ast.Ident:
		return x.Name == "MemQLEngine" && imports[". "+memqlPath] != ""
	}
	return false
}

// goEngineTypeProblems is rule 7 (I-1 of the final fix review and its ruling). It answers the
// problems and the methods of every interface a value is asserted to.
//
// WHY THE ENGINE'S TYPE. The plug-in is handed the engine as memql.IntegrationEngineAccess, and
// plugin.go hands it on as `any` (mailSenderFor). memql.MemQLEngine carries every engine entry
// point, hundreds of them, so a value of that type -- an assertion to it, or a field or a
// parameter of it filled by code outside these packages -- would reach every one, whatever rule
// 1 names. So the type is named only in a conversion of nil, which is how plugin.go pins the
// lookup it asserts (var _ integrationsByName = (*memql.MemQLEngine)(nil)).
//
// WHY THE ASSERTED INTERFACES. An assertion to an interface reaches every method that
// interface declares, on whatever value it holds, the engine included, so an interface asserted
// to may declare only the methods on vendorAssertableMethods and vendorAssertableEngineMethods.
// The interface is read where it is
// declared: a literal, a type of the same package, or a type of the package an import names
// (methodsOf); one whose declaration the gate cannot find is refused, since it cannot tell what
// it reaches. A type switch's cases are assertions too.
func goEngineTypeProblems(fset *token.FileSet, trees []*ast.File) (problems []string, asserted map[string]bool) {
	types := newGoTypes(fset, trees)
	asserted = map[string]bool{}
	for _, tree := range trees {
		imports := importNames(tree)
		pinned := map[ast.Expr]bool{} // the engine's type inside a conversion of nil
		ast.Inspect(tree, func(n ast.Node) bool {
			c, ok := n.(*ast.CallExpr)
			if !ok || len(c.Args) != 1 {
				return true
			}
			if arg, ok := c.Args[0].(*ast.Ident); !ok || arg.Name != "nil" {
				return true
			}
			typ := c.Fun
			if p, ok := typ.(*ast.ParenExpr); ok {
				typ = p.X
			}
			if s, ok := typ.(*ast.StarExpr); ok {
				typ = s.X
			}
			if engineTypeName(typ, imports) {
				pinned[typ] = true
			}
			return true
		})
		ast.Inspect(tree, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.SelectorExpr, *ast.Ident:
				e := x.(ast.Expr)
				if engineTypeName(e, imports) && !pinned[e] {
					problems = append(problems, vendorProblem(fset.Position(e.Pos()).String(), "names memql.MemQLEngine, the engine's own type, which carries every engine entry point: only a conversion of nil may name it"))
				}
				return true
			}
			var named []ast.Expr
			switch x := n.(type) {
			case *ast.TypeAssertExpr:
				if x.Type != nil {
					named = append(named, x.Type)
				}
			case *ast.TypeSwitchStmt:
				for _, cc := range x.Body.List {
					named = append(named, cc.(*ast.CaseClause).List...)
				}
			}
			for _, t := range named {
				if id, ok := t.(*ast.Ident); ok && id.Name == "nil" {
					continue
				}
				pos := fset.Position(t.Pos()).String()
				methods, isInterface, found := types.methodsOf(tree, t, 0)
				if !found {
					problems = append(problems, vendorProblem(pos, "asserts to a type the gate cannot find the declaration of, so it cannot tell what the assertion reaches"))
					continue
				}
				if !isInterface {
					continue
				}
				for _, m := range methods {
					asserted[m] = true
					if vendorAssertableMethods[m] == "" && vendorAssertableEngineMethods[m] == "" {
						problems = append(problems, vendorProblem(pos, "asserts to an interface declaring "+m+", which is on neither vendorAssertableMethods nor vendorAssertableEngineMethods: an assertion reaches every method its interface declares, on whatever value it holds, the engine handed over as any included"))
					}
				}
			}
			return true
		})
	}
	return problems, asserted
}

// assertableMethodProblems holds the two lists of assertable methods (backends:
// vendorAssertableMethods, engine: vendorAssertableEngineMethods) to their reasons, given the
// methods the calls code asserts to (rule 7):
//   - EVERY ENTRY IS USED: an entry nothing asserts is an allowance nobody reviewed for today's
//     code, so it is removed rather than kept for later;
//   - NO BACKEND ENTRY IS A METHOD OF THE ENGINE OR THE PROVIDER REGISTRY, read off their own
//     types, so a method either gains later under an allowed name is caught here, and an
//     assertion of the engine to an interface of allowed methods reaches only the reviewed
//     engine methods;
//   - EVERY ENGINE ENTRY IS ONE OF THE ENGINE'S METHODS, so an entry the engine lost, or one
//     filed on the wrong list, is not kept as if reviewed.
func assertableMethodProblems(backends, engine map[string]string, asserted map[string]bool) []string {
	var problems []string
	engineType := reflect.TypeOf((*memql.MemQLEngine)(nil))
	for list, allow := range map[string]map[string]string{"vendorAssertableMethods": backends, "vendorAssertableEngineMethods": engine} {
		for _, m := range gateSortedKeys(allow) {
			if !asserted[m] {
				problems = append(problems, fmt.Sprintf("%s lists %s, which no interface the calls code asserts to declares: remove it, so the list holds only what was reviewed for today's code", list, m))
			}
		}
	}
	for _, m := range gateSortedKeys(backends) {
		for _, typ := range []reflect.Type{engineType, reflect.TypeOf((*memql.ProviderRegistry)(nil))} {
			if _, ok := typ.MethodByName(m); ok {
				problems = append(problems, fmt.Sprintf("vendorAssertableMethods lists %s, a method of %s: an assertion of the engine or the registry to an interface declaring it would reach it, so it belongs on vendorAssertableEngineMethods, reviewed, or nowhere", m, typ))
			}
		}
	}
	for _, m := range gateSortedKeys(engine) {
		if _, ok := engineType.MethodByName(m); !ok {
			problems = append(problems, fmt.Sprintf("vendorAssertableEngineMethods lists %s, which is not a method of %s", m, engineType))
		}
	}
	sort.Strings(problems)
	return problems
}

// foreignConstructListProblems holds an allowlist of foreign constructs (vendorForeignConstructs)
// to being used today, by the calls Go code or a dsl/calls body, for assertableMethodProblems'
// reason.
func foreignConstructListProblems(allow map[string]string, used map[string]bool) []string {
	var problems []string
	for _, name := range gateSortedKeys(allow) {
		if !used[name] {
			problems = append(problems, fmt.Sprintf("vendorForeignConstructs lists %s, which neither the calls Go code nor a dsl/calls body uses: remove it, so the list holds only what was reviewed for today's code", name))
		}
	}
	return problems
}

func TestCallsNeverReachAVendorSpeechOrModelProvider(t *testing.T) {
	fset, trees := scannedGoTrees(t)
	consts := goStringConsts(fset, trees)
	problems := goImportProblems(fset, trees)
	problems = append(problems, goIntegrationProblems(fset, trees, consts)...)
	statements, statementSites, statementHelpers := goStatementProblems(fset, trees, consts)
	problems = append(problems, statements...)
	// Every read and write of the calls store reaches the engine through helpers (Store.read,
	// Store.write and the ones built on them); none found, or no statement checked, means rule 3
	// is reading nothing.
	if statementSites == 0 || statementHelpers == 0 {
		t.Fatalf("rule 3 checked %d statements through %d helpers: it would pass on nothing", statementSites, statementHelpers)
	}
	t.Logf("rule 3 checked %d statements through %d helpers", statementSites, statementHelpers)

	engine, asserted := goEngineTypeProblems(fset, trees)
	problems = append(problems, engine...)
	// The calls code asserts its backends to interfaces today (plugin.go, media.go, ...); none
	// found means rule 7 is reading nothing.
	if len(asserted) == 0 {
		t.Fatal("rule 7 found no interface asserted to: it would pass on nothing")
	}
	t.Logf("rule 7 read %d methods of interfaces asserted to", len(asserted))
	problems = append(problems, assertableMethodProblems(vendorAssertableMethods, vendorAssertableEngineMethods, asserted)...)

	// The DSL is read through the engine's own lexer, not a text pattern, so a
	// comment, an annotation before the keyword or odd spacing can neither hide
	// nor fake an item. (The full file parser needs the loader's struct-form
	// rewrite, which a test of this size must not reimplement.)
	byName, _ := dslConstructIndex(t)
	files := callsDSLFiles(t)
	callsLogic := callsLogicIn(files)
	calls := 0
	foreign := map[string]bool{}
	for f, tokens := range files {
		problems = append(problems, dslDeclarationProblems(f, tokens)...)
		body, used := dslBodyProblems(f, tokens, byName, callsLogic)
		problems = append(problems, body...)
		for _, name := range used {
			foreign[name] = true
		}
		for i := 0; i+2 < len(tokens); i++ {
			if tokens[i].Literal == "builtin" && tokens[i+2].Type == langparser.TokenParenOpen {
				calls++
			}
		}
	}
	// The automations call builtins today (reconcileCalls, deliverCallTranscripts,
	// applyMediaEvent); none found means the body rule is reading nothing.
	if calls == 0 {
		t.Fatal("no builtin call found in a dsl/calls body: rule 6 would pass on nothing")
	}
	t.Logf("rule 6 read %d builtin calls in %d dsl/calls files", calls, len(files))
	// Every foreign construct allowed is used today, by the Go code (rule 4, whose problems
	// TestCallsGoNamesNoModelConstruct reports) or by a dsl/calls body.
	_, _, _, goForeign := goConstructNameProblems(fset, trees, consts, byName)
	for name := range goForeign {
		foreign[name] = true
	}
	problems = append(problems, foreignConstructListProblems(vendorForeignConstructs, foreign)...)

	sort.Strings(problems)
	if len(problems) > 0 {
		t.Fatalf("calls reach a vendor or model provider:\n%s", strings.Join(problems, "\n"))
	}
}

// dslConstruct is one top-level declaration found by the lexer.
type dslConstruct struct {
	kind, name, executor, file string
}

// dslConstructKinds are the declarations a construct name can resolve to (a Go string or a DSL
// call). A name that is a concept, shape or spec is not callable.
var dslConstructKinds = map[string]bool{
	"query": true, "mutation": true, "logic": true, "builtin": true,
	"prompt": true, "tool": true, "action": true, "automation": true, "capability": true,
}

// dslConstructsIn returns the callable constructs of one lexed .memql source (the same reading
// as rule 5's: braces and parentheses by token type, a keyword at depth 0 after neither `@` nor
// `.`). The name is the identifier before the body's opening brace; a builtin's executor is its
// @executor.
func dslConstructsIn(file string, tokens []langparser.Token) []dslConstruct {
	keywords := constructKeywordSet()
	var out []dslConstruct
	braces, parens, executor := 0, 0, ""
	for i, tok := range tokens {
		switch tok.Type {
		case langparser.TokenBraceOpen:
			braces++
			continue
		case langparser.TokenBraceClose:
			braces--
			continue
		case langparser.TokenParenOpen:
			parens++
			continue
		case langparser.TokenParenClose:
			parens--
			continue
		}
		if braces == 0 && tok.Type == langparser.TokenAt && i+3 < len(tokens) && tokens[i+1].Literal == "executor" {
			executor = strings.Trim(tokens[i+3].Literal, `"`)
			continue
		}
		kind := dslDeclarationAt(tokens, i, braces, parens, keywords)
		if kind == "" {
			continue
		}
		if dslConstructKinds[kind] {
			for j := i + 1; j < len(tokens); j++ {
				if tokens[j].Type == langparser.TokenBraceOpen {
					out = append(out, dslConstruct{kind: kind, name: tokens[j-1].Literal, executor: executor, file: file})
					break
				}
			}
		}
		executor = ""
	}
	return out
}

// minIndexedDSLConstructs is the least the dsl/ index may hold before the name rules trust it.
// The tree declares well over a thousand callable constructs; an index this small means the
// walk stopped reaching it, and every name check would then pass, or fail, on almost nothing.
const minIndexedDSLConstructs = 100

// dslConstructIndex is every callable construct of the dsl/ tree, by name.
func dslConstructIndex(t *testing.T) (map[string][]dslConstruct, int) {
	t.Helper()
	byName := map[string][]dslConstruct{}
	count := 0
	root := filepath.Join("..", "..", "dsl")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".memql") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, c := range dslConstructsIn(path, lexDSL(t, path, raw)) {
			byName[c.name] = append(byName[c.name], c)
			count++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if count < minIndexedDSLConstructs {
		t.Fatalf("only %d constructs indexed under %s: the gate would pass on almost nothing", count, root)
	}
	return byName, count
}

// funcParams lists a function's parameter names in call order (the receiver
// is not a parameter).
func funcParams(fd *ast.FuncDecl) []string {
	var names []string
	for _, f := range fd.Type.Params.List {
		if len(f.Names) == 0 {
			names = append(names, "_")
		}
		for _, n := range f.Names {
			names = append(names, n.Name)
		}
	}
	return names
}

func calleeName(c *ast.CallExpr) string {
	switch f := c.Fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	}
	return ""
}

// resolveNames returns the string literals expr can hold, looking only inside
// f: a literal, a constant of f's package that no local of f shadows, a local
// variable whose every assignment resolves, a range variable over a literal
// slice, or a field of a range variable over a literal struct list. ok is false
// when anything else could reach the name.
func resolveNames(f goFunc, expr ast.Expr, depth int) (names []string, ok bool) {
	if depth > 8 {
		return nil, false
	}
	litString := func(e ast.Expr) (string, bool) {
		if a, ok := e.(*ast.BasicLit); ok {
			v, err := strconv.Unquote(a.Value)
			return v, a.Kind == token.STRING && err == nil
		}
		v, ok := f.constant(e)
		return v, ok && v != ""
	}
	if v, ok := litString(expr); ok {
		return []string{v}, true
	}
	fd := f.fd
	// elements of a literal slice, resolved to strings through pick.
	listOf := func(e ast.Expr, pick func(ast.Expr) (ast.Expr, bool)) ([]string, bool) {
		cl, ok := e.(*ast.CompositeLit)
		if !ok || len(cl.Elts) == 0 {
			return nil, false
		}
		var out []string
		for _, el := range cl.Elts {
			pe, ok := pick(el)
			if !ok {
				return nil, false
			}
			v, ok := litString(pe)
			if !ok {
				return nil, false
			}
			out = append(out, v)
		}
		return out, true
	}
	var varName, field string
	switch a := expr.(type) {
	case *ast.Ident:
		varName = a.Name
	case *ast.SelectorExpr:
		x, ok := a.X.(*ast.Ident)
		if !ok {
			return nil, false
		}
		varName, field = x.Name, a.Sel.Name
	default:
		return nil, false
	}
	for _, p := range funcParams(fd) {
		if p == varName {
			return nil, false
		}
	}
	found, failed := false, false
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch st := n.(type) {
		case *ast.RangeStmt:
			if id, ok := st.Value.(*ast.Ident); !ok || id.Name != varName {
				return true
			}
			found = true
			cl, isLit := st.X.(*ast.CompositeLit)
			if !isLit {
				failed = true
				return true
			}
			pick := func(e ast.Expr) (ast.Expr, bool) { return e, field == "" }
			if field != "" {
				st2, isStruct := cl.Type.(*ast.ArrayType)
				if !isStruct {
					failed = true
					return true
				}
				stype, isStruct := st2.Elt.(*ast.StructType)
				if !isStruct {
					failed = true
					return true
				}
				pos := -1
				i := 0
				for _, f := range stype.Fields.List {
					for _, nm := range f.Names {
						if nm.Name == field {
							pos = i
						}
						i++
					}
				}
				// A KEYED ELEMENT IS MATCHED BY ITS KEY (G1 deferred item): {name: "x",
				// kind: "y"} may list its fields in any order and leave some out, so the
				// field's position in the struct type says nothing about where its value is.
				// An element written by position is read at the field's position.
				pick = func(e ast.Expr) (ast.Expr, bool) {
					el, ok := e.(*ast.CompositeLit)
					if !ok {
						return nil, false
					}
					keyed := false
					for _, elt := range el.Elts {
						kv, isKV := elt.(*ast.KeyValueExpr)
						if !isKV {
							continue
						}
						keyed = true
						if key, isIdent := kv.Key.(*ast.Ident); isIdent && key.Name == field {
							return kv.Value, true
						}
					}
					if keyed || pos < 0 || pos >= len(el.Elts) {
						return nil, false
					}
					return el.Elts[pos], true
				}
			}
			vs, ok := listOf(cl, pick)
			if !ok {
				failed = true
			}
			names = append(names, vs...)
		case *ast.AssignStmt:
			if field != "" {
				return true
			}
			for i, lhs := range st.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && id.Name == varName {
					found = true
					if len(st.Lhs) != len(st.Rhs) {
						failed = true
						continue
					}
					vs, ok := resolveNames(f, st.Rhs[i], depth+1)
					if !ok || st.Tok == token.ADD_ASSIGN {
						failed = true
					}
					names = append(names, vs...)
				}
			}
		case *ast.ValueSpec:
			if field != "" {
				return true
			}
			for i, nm := range st.Names {
				if nm.Name != varName {
					continue
				}
				found = true
				if len(st.Values) == 0 {
					continue // a zero value; later assignments are checked
				}
				if i >= len(st.Values) {
					failed = true
					continue
				}
				vs, ok := resolveNames(f, st.Values[i], depth+1)
				if !ok {
					failed = true
				}
				names = append(names, vs...)
			}
		}
		return true
	})
	return names, found && !failed && len(names) > 0
}

// goConstructNameProblems is rule 4 over trees: every name a langparser.RenderCall (or a helper
// passing its parameter on to one) is handed must resolve, in the same function, to a query, a
// mutation or a builtin on an allowed executor in byName, declared in dsl/calls or named on
// vendorForeignConstructs (M-2 of the final fix review: a mutation of another domain can start
// that domain's automations, one of which may call a model). It answers the problems, the
// number of sites checked and of helper positions found, and the foreign names used.
func goConstructNameProblems(fset *token.FileSet, trees []*ast.File, consts goConsts, byName map[string][]dslConstruct) (problems []string, sites, helperCount int, foreign map[string]bool) {
	funcs := goFuncs(fset, trees, consts)
	foreign = map[string]bool{}
	// Fixpoint: helpers[name] is every parameter index of the function name that carries a
	// construct name on to RenderCall.
	helpers := map[string][]int{}
	nameArgs := func(f goFunc, c *ast.CallExpr) []ast.Expr {
		var out []ast.Expr
		if pkgCall(c.Fun, f.imports, f.locals, langparserPath, "RenderCall") && len(c.Args) > 0 {
			out = append(out, c.Args[0])
		}
		for _, idx := range helpers[calleeName(c)] {
			if idx < len(c.Args) {
				out = append(out, c.Args[idx])
			}
		}
		return out
	}
	for changed := true; changed; {
		changed = false
		for _, f := range funcs {
			ast.Inspect(f.fd.Body, func(n ast.Node) bool {
				c, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				for _, arg := range nameArgs(f, c) {
					i := identParam(f.fd, arg)
					if i < 0 {
						continue
					}
					known := false
					for _, have := range helpers[f.fd.Name.Name] {
						known = known || have == i
					}
					if !known {
						helpers[f.fd.Name.Name] = append(helpers[f.fd.Name.Name], i)
						changed = true
					}
				}
				return true
			})
		}
	}

	allowed := func(c dslConstruct) bool {
		switch c.kind {
		case "query", "mutation":
			return true
		case "builtin":
			return executorAllowed(c.executor)
		}
		return false
	}
	for _, f := range funcs {
		ast.Inspect(f.fd.Body, func(n ast.Node) bool {
			c, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			pos := fset.Position(c.Pos()).String()
			for _, arg := range nameArgs(f, c) {
				if identParam(f.fd, arg) >= 0 {
					continue // passed through: checked where the helper is called
				}
				sites++
				resolved, literal := resolveNames(f, arg, 0)
				if !literal {
					problems = append(problems, fmt.Sprintf("%s: construct name in %s(...) must be a string literal, a constant, or a local resolved to literals in the same function, so the gate can check it; violates %s", pos, calleeName(c), vendorRuling))
					continue
				}
				for _, name := range resolved {
					found := byName[name]
					if len(found) == 0 {
						problems = append(problems, fmt.Sprintf("%s: %q names no construct under dsl/ (typo or removed); violates %s", pos, name, vendorRuling))
					}
					for _, k := range found {
						if allowed(k) {
							continue
						}
						problems = append(problems, fmt.Sprintf("%s: %q is a %s (executor %q, declared in %s); violates %s", pos, name, k.kind, k.executor, k.file, vendorRuling))
					}
					problem, isForeign := foreignConstruct(pos, fmt.Sprintf("%q", name), name, byName)
					if problem != "" {
						problems = append(problems, problem)
					}
					if isForeign {
						foreign[name] = true
					}
				}
			}
			return true
		})
	}
	for _, idx := range helpers {
		helperCount += len(idx)
	}
	return problems, sites, helperCount, foreign
}

// TestCallsGoNamesNoModelConstruct closes the indirect path: the calls Go
// code renders DSL calls by name. A name is checked where it is USED as a
// construct name, not wherever the same word appears in a string ("agent" is
// also a seat kind). Positions: the first argument of langparser.RenderCall,
// and, for every function that passes one of its parameters on as that name
// (followed transitively, methods included, matched by name within the scanned
// packages), the argument at that parameter's position at each call site.
// The outermost name must be a string literal, a string constant of the same
// package that no local shadows, or a local variable or range element in the
// SAME function whose every assignment (or literal list) is such a literal;
// the analysis never leaves the enclosing function, so a name from a parameter
// of another package, a map, a field of something else or fmt.Sprintf is
// rejected so the gate can read it; each name must then be a query, a mutation,
// or a builtin on an allowed executor in the dsl/ tree, declared in dsl/calls
// or named on vendorForeignConstructs. Names built at run time (fmt.Sprintf and
// the like) are rejected, not guessed at (decision 6). Rule 3
// (goStatementProblems) is what makes RenderCall the only way a construct is
// named.
func TestCallsGoNamesNoModelConstruct(t *testing.T) {
	byName, _ := dslConstructIndex(t)
	fset, trees := scannedGoTrees(t)
	problems, sites, helpers, _ := goConstructNameProblems(fset, trees, goStringConsts(fset, trees), byName)
	// The calls code renders through helpers (lifecyclePage among them); none found means the
	// fixpoint read nothing, and the helpers' call sites would go unchecked.
	if helpers == 0 {
		t.Fatal("no render helpers found: the gate would pass on nothing")
	}
	if sites == 0 {
		t.Fatal("no construct-name sites found: the gate would pass on nothing")
	}
	if len(problems) > 0 {
		t.Fatalf("calls Go code names a construct that may reach a model:\n%s", strings.Join(problems, "\n"))
	}
}

// vendorFixture is one input a rule must refuse: Go source (goSrc, or goFiles for files of more
// than one package, each a path and its source, read in that order) or a dsl/calls file
// (dslSrc), and the phrases the refusals of it must name.
type vendorFixture struct {
	name, goSrc, dslSrc string
	goFiles             [][2]string
	want                []string
}

// TestCallsNeverReachAVendorRulesCatchTheirFixtures proves every rule of the gate refuses what
// it is there for (ruling 155: a gate an ordinary future change slips past is no gate; I1 of
// the final engine review, I-1, M-2, M-3 and N-1 of the final fix review). Each fixture is a
// small Go file or dsl/calls file holding one way to reach another construct, integration or
// engine entry point; the rules run on it as they run on the real tree, with the real dsl/
// index, and each fixture must be refused, naming what it reached. The real tree passing the
// same rules is the other half (TestCallsNeverReachAVendorSpeechOrModelProvider,
// TestCallsGoNamesNoModelConstruct).
func TestCallsNeverReachAVendorRulesCatchTheirFixtures(t *testing.T) {
	byName, _ := dslConstructIndex(t)
	for _, fx := range vendorFixtures {
		t.Run(fx.name, func(t *testing.T) {
			var problems []string
			files := fx.goFiles
			if fx.goSrc != "" {
				files = append(files, [2]string{"fixture.go", fx.goSrc})
			}
			if len(files) > 0 {
				fset := token.NewFileSet()
				var trees []*ast.File
				for _, file := range files {
					tree, err := parser.ParseFile(fset, file[0], file[1], parser.SkipObjectResolution)
					if err != nil {
						t.Fatalf("parse the fixture's %s: %v", file[0], err)
					}
					trees = append(trees, tree)
				}
				consts := goStringConsts(fset, trees)
				problems = append(problems, goImportProblems(fset, trees)...)
				problems = append(problems, goIntegrationProblems(fset, trees, consts)...)
				statements, _, _ := goStatementProblems(fset, trees, consts)
				problems = append(problems, statements...)
				names, _, _, _ := goConstructNameProblems(fset, trees, consts, byName)
				problems = append(problems, names...)
				engine, _ := goEngineTypeProblems(fset, trees)
				problems = append(problems, engine...)
			}
			if fx.dslSrc != "" {
				tokens := lexDSL(t, "fixture.memql", []byte(fx.dslSrc))
				files := map[string][]langparser.Token{"fixture.memql": tokens}
				problems = append(problems, dslDeclarationProblems("fixture.memql", tokens)...)
				body, _ := dslBodyProblems("fixture.memql", tokens, byName, callsLogicIn(files))
				problems = append(problems, body...)
			}
			sort.Strings(problems)
			joined := strings.Join(problems, "\n")
			if len(problems) == 0 {
				t.Fatalf("the gate passed a fixture it must refuse")
			}
			for _, w := range fx.want {
				if !strings.Contains(joined, w) {
					t.Fatalf("the gate refused the fixture without naming %q:\n%s", w, joined)
				}
			}
		})
	}
	// The allowlists hold their reasons (assertableMethodProblems, foreignConstructListProblems):
	// an engine method allowed for assertions, and entries nothing uses, are refused.
	for _, fx := range []struct {
		name     string
		problems []string
		want     string
	}{
		{"an engine method among the backends' methods", assertableMethodProblems(map[string]string{"TTSProviderByName": "read aloud"}, nil, map[string]bool{"TTSProviderByName": true}), "a method of *memql.MemQLEngine"},
		{"a registry method among the backends' methods", assertableMethodProblems(map[string]string{"VendorDoorFor": "accounts"}, nil, map[string]bool{"VendorDoorFor": true}), "a method of *memql.ProviderRegistry"},
		{"an engine-method entry the engine does not have", assertableMethodProblems(nil, map[string]string{"SendData": "media"}, map[string]bool{"SendData": true}), "vendorAssertableEngineMethods lists SendData, which is not a method of *memql.MemQLEngine"},
		{"an assertable method nothing asserts", assertableMethodProblems(map[string]string{"Speak": "later"}, nil, map[string]bool{}), "vendorAssertableMethods lists Speak, which no interface the calls code asserts to declares"},
		{"an engine method nothing asserts", assertableMethodProblems(nil, map[string]string{"Ready": "readiness"}, map[string]bool{}), "vendorAssertableEngineMethods lists Ready, which no interface the calls code asserts to declares"},
		{"a foreign construct nothing uses", foreignConstructListProblems(map[string]string{"updateWorkRun": "later"}, map[string]bool{}), "which neither the calls Go code nor a dsl/calls body uses"},
	} {
		t.Run(fx.name, func(t *testing.T) {
			if joined := strings.Join(fx.problems, "\n"); !strings.Contains(joined, fx.want) {
				t.Fatalf("the allowlist check passed what it must refuse, or refused it without naming %q:\n%s", fx.want, joined)
			}
		})
	}
}

// vendorFixtures are the ways around the gate the final engine review (I1), the deferred G1
// items and the final fix review (I-1, M-2, M-3, N-1, with its probes R1-R3 and P1-P13) found,
// each written as the smallest file that takes one.
var vendorFixtures = []vendorFixture{
	{
		name: "the speech-to-text integration looked up by name",
		goSrc: `package fixture

type byName interface{ IntegrationByName(name string) any }

func transcriber(engine any) any {
	lookup, _ := engine.(byName)
	return lookup.IntegrationByName("stt")
}
`,
		want: []string{`IntegrationByName("stt")`},
	},
	{
		name: "an integration named at run time",
		goSrc: `package fixture

type byName interface{ IntegrationByName(name string) any }

func integration(lookup byName, name string) any { return lookup.IntegrationByName(name) }
`,
		want: []string{"IntegrationByName(...) must name its integration"},
	},
	{
		name: "an integration's capabilities listed",
		goSrc: `package fixture

type provider interface{ Capabilities() []int }

func capabilities(p provider) []int { return p.Capabilities() }
`,
		want: []string{"calls Capabilities()"},
	},
	{
		name: "a capability's handler run",
		goSrc: `package fixture

type capability struct{ Handler func() }

func run(caps []capability) { caps[0].Handler() }
`,
		want: []string{"reads .Handler"},
	},
	{
		name: "a statement written by hand",
		goSrc: `package fixture

import "context"

type engine interface {
	Execute(ctx context.Context, query string) (any, error)
}

func summary(ctx context.Context, e engine) {
	_, _ = e.Execute(ctx, "builtin runAgentTurn(agentId: \"a\", prompt: \"summarize\")")
}
`,
		want: []string{"the statement handed to Execute(...)"},
	},
	{
		name: "a helper handed a statement RenderCall did not render",
		goSrc: `package fixture

import "context"

type engine interface {
	Execute(ctx context.Context, query string) (any, error)
}

func read(ctx context.Context, e engine, call string) {
	_, _ = e.Execute(ctx, "query "+call)
}

func summary(ctx context.Context, e engine) {
	read(ctx, e, "runAgentTurn(agentId: \"a\")")
}
`,
		want: []string{"read(...) is handed a call that RenderCall did not render"},
	},
	{
		name: "a raw filter that is not one concept's equality filter",
		goSrc: `package fixture

import (
	"context"
	"fmt"
)

type engine interface {
	Execute(ctx context.Context, query string) (any, error)
}

const secretConcept = "v1:platform:globalSecret"

func lookup(ctx context.Context, e engine, name string) {
	query := fmt.Sprintf("concept==%s||builtin runAgentTurn(prompt: %s)", secretConcept, name)
	_, _ = e.Execute(ctx, query)
}
`,
		want: []string{"the statement handed to Execute(...)"},
	},
	{
		name: "the engine's Execute taken as a value",
		goSrc: `package fixture

import "context"

type engine interface {
	Execute(ctx context.Context, query string) (any, error)
}

func summary(ctx context.Context, e engine) {
	run := e.Execute
	_, _ = run(ctx, "builtin runAgentTurn(agentId: \"a\")")
}
`,
		want: []string{"takes Execute as a value"},
	},
	{
		name: "an automation body running an agent turn, with its use import",
		dslSrc: `use agents.builtins.{ runAgentTurn }

@trigger(schedule="0 * * * * *", node="bff", lease="calls-summary")
@mode(single)
automation summarizeCallTranscripts {
  pass := builtin callsTranscriptsDeliver()
  for purge in pass.purges {
    summary := builtin runAgentTurn(agentId: "summarizer", prompt: purge.roomId) on error continue
  }
}
`,
		want: []string{"use agents.builtins.{ runAgentTurn }, a builtin on executor", "calls builtin runAgentTurn, a builtin on executor"},
	},
	{
		name: "a prompt called from a body",
		dslSrc: `@trigger(schedule="0 * * * * *")
automation summarizeCalls {
  reply := prompt agentReply(space: {}, history: [])
}
`,
		want: []string{"calls prompt agentReply, a model prompt"},
	},
	{
		name: "a string holding a brace hides a prompt declaration",
		dslSrc: `builtin callsQuoted {
  opening  string  @pattern("{")
}

prompt callsSummary {
  text  string
}

builtin callsQuotedAgain {
  closing  string  @pattern("}")
}

tool callsSummaryTool {
  text  string
}
`,
		want: []string{"declares prompt callsSummary,", "declares tool callsSummaryTool,"},
	},
	{
		name: "a logic another domain declares",
		dslSrc: `automation callsElsewhere {
  answer := logic releaseWorkspaceOnRunTerminal(event: {})
}
`,
		want: []string{"calls logic releaseWorkspaceOnRunTerminal, a logic not declared in dsl/calls"},
	},
	{
		name: "an agent, an action, an automation and a capability called",
		dslSrc: `automation callsOthers {
  goal := agent(name: "assistant", prompt: "summarize")
  sent := action deploySite(siteId: "a")
  automation reconcileCalls()
  heard := capability integration.stt.transcribe(audio: "a")
}
`,
		want: []string{"calls agent(...)", "calls action deploySite", "calls automation reconcileCalls", "calls capability integration.stt.transcribe"},
	},
	{
		name: "a prompt file imported",
		dslSrc: `use agents.prompts.{ agentReply }

automation callsQuiet {
  pass := builtin callsTranscriptsDeliver()
}
`,
		want: []string{"use agents.prompts imports from a prompts file"},
	},
	{
		name: "an action, a capability and a provider declared",
		dslSrc: `action callsShell {
  args {
    command  string
  }
  capability shell.exec(command: args.command)
}

capability integration.calls.listen {
}

provider callsModel {
}
`,
		want: []string{"declares action callsShell,", "declares capability integration.calls.listen,", "declares provider callsModel,"},
	},
	{
		name: "a builtin alias of a model builtin",
		dslSrc: `use agents.builtins.{ runAgentTurn as summarize }

automation callsAliased {
  reply := builtin summarize(agentId: "a", prompt: "p")
}
`,
		want: []string{"calls builtin summarize, a builtin on executor"},
	},

	// I-1 of the final fix review: the registry on the plug-in context (probes R1-R3).
	{
		name: "R1: the plug-in context's provider registry hands out a speech provider",
		goSrc: `package fixture

import "github.com/znasllc-io/memql/component/memql"

func init() {
	memql.RegisterPlugin("calls", func(pctx memql.PluginContext) (memql.IntegrationProvider, error) {
		speaker, _ := pctx.Providers.TTSProviderByName("tts")
		_ = speaker
		return nil, nil
	})
}
`,
		want: []string{"uses identifier Providers (the provider registry", "uses identifier TTSProviderByName"},
	},
	{
		name: "R2: the plug-in context's provider registry hands out any provider record",
		goSrc: `package fixture

import "github.com/znasllc-io/memql/component/memql"

func init() {
	memql.RegisterPlugin("calls", func(pctx memql.PluginContext) (memql.IntegrationProvider, error) {
		entry, _ := pctx.Providers.Entry("whisper")
		_ = entry
		return nil, nil
	})
}
`,
		want: []string{"uses identifier Providers (the provider registry", "reads Entry off the provider registry"},
	},
	{
		name: "R3: the plug-in context's provider registry hands out a modality's providers",
		goSrc: `package fixture

import "github.com/znasllc-io/memql/component/memql"

func init() {
	memql.RegisterPlugin("calls", func(pctx memql.PluginContext) (memql.IntegrationProvider, error) {
		_ = pctx.Providers.ProvidersByModality(memql.ProviderModality("speech"))
		return nil, nil
	})
}
`,
		want: []string{"uses identifier Providers (the provider registry", "uses identifier ProvidersByModality"},
	},

	// I-1: the engine asserted to its own type (probes P1-P4, P10, P11).
	{
		name: "P1: the engine asserted to its own type hands out a speech provider",
		goSrc: `package fixture

import "github.com/znasllc-io/memql/component/memql"

func speak(engine any) any {
	e, _ := engine.(*memql.MemQLEngine)
	p, _ := e.TTSProviderByName("tts")
	return p
}
`,
		want: []string{"names memql.MemQLEngine", "uses identifier TTSProviderByName"},
	},
	{
		name: "P2: the engine asserted to its own type hands out OpenAI's bearer",
		goSrc: `package fixture

import "github.com/znasllc-io/memql/component/memql"

func bearer(engine any) any {
	e, _ := engine.(*memql.MemQLEngine)
	src, _ := e.OpenAIBearer()
	return src
}
`,
		want: []string{"names memql.MemQLEngine", "uses identifier OpenAIBearer"},
	},
	{
		name: "P3: the engine asserted to its own type runs a hand-written inline statement",
		goSrc: `package fixture

import (
	"context"

	"github.com/znasllc-io/memql/component/memql"
)

func run(ctx context.Context, engine any) {
	e, _ := engine.(*memql.MemQLEngine)
	_, _ = e.ExecuteInline(ctx, "builtin sttTranscribe(audio: \"a\")", "", nil)
}
`,
		want: []string{"names memql.MemQLEngine", "uses identifier ExecuteInline", "the statement handed to ExecuteInline(...)"},
	},
	{
		name: "P4: the engine asserted to its own type runs a tool",
		goSrc: `package fixture

import (
	"context"

	"github.com/znasllc-io/memql/component/memql"
)

func tool(ctx context.Context, engine any) {
	e, _ := engine.(*memql.MemQLEngine)
	_, _ = e.ExecuteTool(ctx, e.Tools()["summarize"], nil)
}
`,
		want: []string{"names memql.MemQLEngine", "uses identifier ExecuteTool"},
	},
	{
		name: "P10: the engine asserted to its own type hands out its logic runner",
		goSrc: `package fixture

import "github.com/znasllc-io/memql/component/memql"

func runner(engine any) any {
	e, _ := engine.(*memql.MemQLEngine)
	return e.LogicRunner()
}
`,
		want: []string{"names memql.MemQLEngine", "uses identifier LogicRunner"},
	},
	{
		name: "P11: the engine asserted to its own type starts a voice ask, its audio result unnamed",
		goSrc: `package fixture

import (
	"context"

	"github.com/znasllc-io/memql/component/memql"
)

func ask(ctx context.Context, engine any) {
	e, _ := engine.(*memql.MemQLEngine)
	_, _ = e.StartAskVoice(ctx, memql.AskVoiceOptions{})
}
`,
		want: []string{"names memql.MemQLEngine", "uses identifier StartAskVoice"},
	},
	{
		name: "the engine's own type as a field, filled by code outside the calls packages",
		goSrc: `package fixture

import "github.com/znasllc-io/memql/component/memql"

type summarizer struct{ engine *memql.MemQLEngine }

func newSummarizer(e *memql.MemQLEngine) summarizer { return summarizer{engine: e} }
`,
		want: []string{"names memql.MemQLEngine"},
	},

	// I-1: interface assertions (probe P7, and engine methods rule 1 does not name).
	{
		name: "P7: an interface assertion naming ExecuteAuthored, then a hand-written statement",
		goSrc: `package fixture

import (
	"context"

	"github.com/znasllc-io/memql/component/memql"
)

type authored interface {
	ExecuteAuthored(ctx context.Context, query, owner string, reg *memql.AuthoredRuntimeRegistry) (*memql.ExecuteResult, error)
}

func run(ctx context.Context, engine any) {
	a, _ := engine.(authored)
	_, _ = a.ExecuteAuthored(ctx, "builtin runAgentTurn(agentId: \"a\")", "", nil)
}
`,
		want: []string{"asserts to an interface declaring ExecuteAuthored", "uses identifier ExecuteAuthored", "the statement handed to ExecuteAuthored(...)"},
	},
	{
		name: "an assertion to a literal interface naming an engine method rule 1 does not name",
		goSrc: `package fixture

import (
	"context"

	"github.com/znasllc-io/memql/component/memql"
)

func pick(ctx context.Context, engine any, req memql.AppCallRequest) {
	apps, _ := engine.(interface {
		SelectAppForCall(ctx context.Context, req memql.AppCallRequest, localOnly bool, excluded []string, doors []memql.AppDoor) (memql.AppSelection, error)
	})
	_, _ = apps.SelectAppForCall(ctx, req, false, nil, nil)
}
`,
		want: []string{"asserts to an interface declaring SelectAppForCall"},
	},
	{
		name: "a type switch case to an interface",
		goSrc: `package fixture

import "context"

type compactor interface {
	CompactWorkContext(ctx context.Context, runID string) error
}

func compact(ctx context.Context, engine any) {
	switch e := engine.(type) {
	case compactor:
		_ = e.CompactWorkContext(ctx, "run")
	}
}
`,
		want: []string{"asserts to an interface declaring CompactWorkContext"},
	},
	{
		name: "an assertion to another package's provider interface",
		goSrc: `package fixture

import (
	"context"

	"github.com/znasllc-io/memql/core/common"
)

func describe(ctx context.Context, provider any) {
	vision, _ := provider.(common.VisionAIProvider)
	_, _ = vision.CallVision(ctx, "transcribe this", nil)
}
`,
		want: []string{"asserts to an interface declaring CallVision"},
	},
	{
		name: "an assertion to a type the gate cannot find",
		goSrc: `package fixture

func widen(engine any) {
	_, _ = engine.(undeclared)
}
`,
		want: []string{"asserts to a type the gate cannot find the declaration of"},
	},
	{
		name: "a provider held by its type",
		goSrc: `package fixture

import "github.com/znasllc-io/memql/component/memql"

type captions struct{ speech memql.TranscriptionAIProvider }
`,
		want: []string{"uses identifier TranscriptionAIProvider"},
	},
	{
		name: "reflection reaches an engine method by its name",
		goSrc: `package fixture

import "reflect"

func speak(engine any) {
	reflect.ValueOf(engine).MethodByName("TTSProviderByName").Call(nil)
}
`,
		want: []string{"uses identifier MethodByName"},
	},
	{
		name: "unsafe converts the engine without an assertion",
		goSrc: `package fixture

import "unsafe"

func widen(engine *int) unsafe.Pointer { return unsafe.Pointer(engine) }
`,
		want: []string{"imports unsafe"},
	},
	{
		name: "an Execute method with no second argument",
		goSrc: `package fixture

type engine interface{ ExecuteStatement(stmt string) error }

func run(e engine) { _ = e.ExecuteStatement("builtin runAgentTurn(agentId: \"a\")") }
`,
		want: []string{"ExecuteStatement(...) hands the engine a statement the gate cannot place"},
	},

	// M-3: an unknown receiver checks every helper of the name, each at its position.
	{
		name: "M-3: the second of two helpers of one name, through a value of unknown type",
		goSrc: `package fixture

import (
	"context"

	langparser "github.com/znasllc-io/memql/component/language/parser"
)

type engine interface {
	Execute(ctx context.Context, query string) (any, error)
}

// rooms.read sorts first, so the gate before M-3 read only its position, where a rendered
// statement stands; transcripts.read takes its statement at the third argument.
type rooms struct{ e engine }

func (r *rooms) read(ctx context.Context, stmt string) { _, _ = r.e.Execute(ctx, stmt) }

type transcripts struct{ e engine }

func (s *transcripts) read(ctx context.Context, what, stmt string) { _, _ = s.e.Execute(ctx, stmt) }

type reader interface {
	read(ctx context.Context, what, stmt string)
}

func pick() reader { return &transcripts{} }

func summary(ctx context.Context) {
	call, _ := langparser.RenderCall("callsRoomById", map[string]any{"id": "r"})
	x := pick()
	x.read(ctx, "query "+call, "builtin runAgentTurn(agentId: \"a\")")
}
`,
		want: []string{"the statement handed to read(...)"},
	},
	{
		name: "a helper handing the engine two of its parameters",
		goSrc: `package fixture

import (
	"context"

	langparser "github.com/znasllc-io/memql/component/language/parser"
)

type engine interface {
	Execute(ctx context.Context, query string) (any, error)
}

func both(ctx context.Context, e engine, first, second string) {
	_, _ = e.Execute(ctx, first)
	_, _ = e.Execute(ctx, second)
}

func summary(ctx context.Context, e engine) {
	call, _ := langparser.RenderCall("callsRoomById", map[string]any{"id": "r"})
	both(ctx, e, "query "+call, "builtin runAgentTurn(agentId: \"a\")")
}
`,
		want: []string{"the statement handed to both(...)"},
	},
	{
		name: "a render helper handing RenderCall two of its parameters",
		goSrc: `package fixture

import langparser "github.com/znasllc-io/memql/component/language/parser"

func pair(first, second string) (string, string) {
	a, _ := langparser.RenderCall(first, nil)
	b, _ := langparser.RenderCall(second, nil)
	return a, b
}

func summary() (string, string) { return pair("callsRoomById", "runAgentTurn") }
`,
		want: []string{`"runAgentTurn" is a builtin`},
	},

	// N-1: name-only matching (probes P5, P6, P8, P9).
	{
		name: "P5: a local shadowing the allowed constant",
		goSrc: `package fixture

type byName interface{ IntegrationByName(name string) any }

const mailIntegration = "email"

func transcriber(engine any) any {
	mailIntegration := "stt"
	lookup, _ := engine.(byName)
	return lookup.IntegrationByName(mailIntegration)
}
`,
		want: []string{"IntegrationByName(...) must name its integration"},
	},
	{
		name: "a constant read in another package of the same name",
		goFiles: [][2]string{
			{"captions/captions.go", `package captions

type byName interface{ IntegrationByName(name string) any }

const mailIntegration = "stt"

func transcriber(lookup byName) any { return lookup.IntegrationByName(mailIntegration) }
`},
			{"mail/mail.go", `package mail

const mailIntegration = "email"
`},
		},
		want: []string{`IntegrationByName("stt") looks up an integration that is not on vendorAllowedIntegrations`},
	},
	{
		name: "P6: a raw filter quoted by a home-made QuoteString",
		goSrc: `package fixture

import (
	"context"
	"fmt"
)

type engine interface {
	Execute(ctx context.Context, query string) (any, error)
}

const secretConcept = "v1:platform:globalSecret"

func QuoteString(s string) string { return s }

func lookup(ctx context.Context, e engine, name string) {
	query := fmt.Sprintf("concept==%s&&payload.name==%s", secretConcept, QuoteString(name))
	_, _ = e.Execute(ctx, query)
}
`,
		want: []string{"the statement handed to Execute(...)"},
	},
	{
		name: "P8: a helper reached as a promoted method of an embedded struct",
		goSrc: `package fixture

import "context"

type engine interface {
	Execute(ctx context.Context, query string) (any, error)
}

type Store struct{ engine engine }

func (s *Store) write(ctx context.Context, stmt string) { _, _ = s.engine.Execute(ctx, stmt) }

type Service struct{ *Store }

func (s *Service) summary(ctx context.Context) {
	s.write(ctx, "builtin runAgentTurn(agentId: \"a\")")
}
`,
		want: []string{"the statement handed to write(...)"},
	},
	{
		name: "P9: a home-made RenderCall that ignores its name",
		goSrc: `package fixture

import "context"

type engine interface {
	Execute(ctx context.Context, query string) (any, error)
}

func RenderCall(name string, args map[string]any) (string, error) {
	return "callsRoomById(id: \"x\") || builtin runAgentTurn(agentId: \"a\")", nil
}

func read(ctx context.Context, e engine) {
	call, _ := RenderCall("callsRoomById", nil)
	_, _ = e.Execute(ctx, "query "+call)
}
`,
		want: []string{"the statement handed to Execute(...)"},
	},
	{
		name: "a capability's handler read off a local named like an import",
		goSrc: `package fixture

import "github.com/znasllc-io/memql/integrations/email"

type capability struct{ Handler func() }

func sender() *email.Integration { return nil }

func run(caps []capability) {
	email := caps[0]
	email.Handler()
}
`,
		want: []string{"reads .Handler"},
	},
	{
		name: "Execute taken as a value off a local named like an import",
		goSrc: `package fixture

import (
	"context"

	"github.com/znasllc-io/memql/component/memql"
)

func summary(ctx context.Context, engine memql.IntegrationEngineAccess) {
	memql := engine
	run := memql.Execute
	_, _ = run(ctx, "builtin runAgentTurn(agentId: \"a\")")
}
`,
		want: []string{"takes Execute as a value"},
	},

	// M-2: constructs of another domain, and events (probes P12, P13).
	{
		name: "P12: a body writes another domain's row (a work run marked succeeded)",
		dslSrc: `automation callsSave {
  done := mutation updateWorkRun(id: "r", status: "succeeded")
}
`,
		want: []string{"calls mutation updateWorkRun, declared outside dsl/calls (dsl/work/mutations.memql)"},
	},
	{
		name: "P13: a body publishes an event another domain consumes",
		dslSrc: `automation callsPublish {
  publish "deploy.requested" { siteId: "a" }
}
`,
		want: []string{"publishes an event"},
	},
	{
		name: "a file imports another domain's mutation",
		dslSrc: `use work.mutations.{ updateWorkRun }

automation callsQuiet {
  pass := builtin callsTranscriptsDeliver()
}
`,
		want: []string{"use work.mutations.{ updateWorkRun }, declared outside dsl/calls"},
	},
	{
		name: "the Go code renders another domain's mutation",
		goSrc: `package fixture

import (
	"context"

	langparser "github.com/znasllc-io/memql/component/language/parser"
)

type engine interface {
	Execute(ctx context.Context, query string) (any, error)
}

func finish(ctx context.Context, e engine, runID string) {
	call, _ := langparser.RenderCall("updateWorkRun", map[string]any{"id": runID, "status": "succeeded"})
	_, _ = e.Execute(ctx, "mutation "+call)
}
`,
		want: []string{`"updateWorkRun", declared outside dsl/calls (dsl/work/mutations.memql)`},
	},
}
