package agents

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/core/repowalk"
)

// memql#3068: `v1:agents:agentRole.tier` documented safety behaviour that was
// never implemented -- a Tier-B disclaimer injected into the agent's system
// prompt at materialization time, and a Tier-C create-flow warning. Neither
// exists. The field's only consumer is roleCatalogForPrompt, which passes it to
// the agent-factory prompts as advisory text.
//
// # Why this is gated rather than just corrected
//
// A wrong description is cheap to fix and expensive to leave, because things
// read it as a contract. That is not hypothetical here: memql#3061 nearly kept
// `tier` writable on a locked predefined row ON THE STRENGTH OF THIS DOC,
// reasoning it was an operator-tunable knob. That was safe only because the
// documented behaviour did not exist -- had the disclaimer injection been real,
// the carve-out would have been a safety-control downgrade, editable by a
// non-system caller, guarded by no test.
//
// So correcting the sentence is necessary and not sufficient. The two ways it
// goes stale again are symmetrical, and this file pins both:
//
//   - someone IMPLEMENTS tier-keyed behaviour and leaves the description saying
//     it is advisory (TestAgentRoleTierIsPromptAdvisoryOnly), or
//   - someone reverts the description to the old claim while the code stays
//     advisory (TestAgentRoleTierDescriptionSaysAdvisory).
//
// Either way the failure names the other half, so whoever trips it knows what
// to change rather than deleting the assertion.

// TestAgentRoleTierIsPromptAdvisoryOnly pins that roleSnapshot.Tier is READ in
// exactly one place: the prompt catalog.
//
// It scans for `.Tier` field reads, which deliberately does NOT match the two
// non-read sites -- the struct field declaration (`Tier string`) and the
// composite-literal key that populates it (`Tier: stringField(...)`) -- because
// neither carries a selector dot. A new consumer is virtually always a read, so
// this is the shape that catches it.
func TestAgentRoleTierIsPromptAdvisoryOnly(t *testing.T) {
	// The paths a tier-keyed control would ACTUALLY land in, which is the point.
	//
	// The version this replaces scanned one directory, non-recursively -- the
	// package holding the field declaration. The documented-but-absent behaviour
	// was a disclaimer injected "at materialization time" and a create-flow
	// warning, and neither would be written here: the system prompt is assembled
	// in integrations/agent, and the server-side write validator that already
	// loads the role row lives in component/memql. Measured: a tier-keyed
	// create-flow REJECTION added to component/memql passed the old sweep, while
	// the concept description said no such thing existed. That is memql#3068
	// reappearing with its own guard green.
	roots := []string{".", "../agent", "../../component/memql"}

	// Known sites, as `<path-tail> | <trimmed line>`. Every entry is a read this
	// sweep has been shown NOT to be about agentRole.tier -- a different concept's
	// tier, a log field, or the two non-read sites on the field itself.
	//
	// A baseline rather than a cleverer pattern because the alternative is
	// guessing which `.Tier` belongs to which type from text, and a matcher that
	// guesses wrong either misfires (and gets deleted) or misses. An entry here
	// is a claim someone checked; a NEW line is a claim nobody has.
	known := map[string]string{
		"rowauthz_may_write.go | (decl.Tier != langparser.RowAuthzPublic && decl.Tier != langparser.RowAuthzClusterOwner) {": "RowAuthzDecl concept visibility tier used to refuse row-dependent authorization without a row; never agentRole.tier",
		// memql#5624 made the CREATE half of the cluster-owner tier real: a
		// create on any @rowAuthz(clusterOwner) concept admits only that tier's
		// audience, so the floor asks which tier the CONCEPT declares.
		"create_rank_floor.go | if decl == nil || decl.Tier != langparser.RowAuthzClusterOwner {": "RowAuthzDecl concept visibility tier selecting the concepts whose creates the cluster-owner floor judges; never agentRole.tier",
		// Client approval classifies the kinds an account's people share and
		// own (organizationKind), so its one-time pass can find who built
		// something in a client account. Its one read asks which tier the
		// CONCEPT declares about who may see its rows: the owned tier over a
		// named owner field.
		"account_built_kinds.go | if decl == nil || decl.Tier != langparser.RowAuthzOwned {": "RowAuthzDecl concept visibility tier selecting the kinds an account's people share and own (organizationKind); never agentRole.tier",
		// The client boundary decides which kinds it covers and which of them
		// are a person's own rows. Both reads ask which tier the CONCEPT
		// declares about who may see its rows: a kind that declares the public
		// tier is everybody's and is not behind the boundary
		// (accountContentConcept), and only a kind on the owned tier names an
		// owner whose own row passes it (ownRowField).
		"client_boundary.go | return decl == nil || decl.Tier != langparser.RowAuthzPublic": "RowAuthzDecl concept visibility tier excluding public kinds from the client boundary (accountContentConcept); never agentRole.tier",
		"client_boundary.go | if decl == nil || decl.Tier != langparser.RowAuthzOwned {":    "RowAuthzDecl concept visibility tier selecting the kinds whose owner's own row passes the client boundary (ownRowField); never agentRole.tier",
		// The client boundary's cluster-owner rule (review R2's hold and the
		// owner's Option A) asks which tier the CONCEPT declares, twice: a kind
		// with a declared tier that is not public carries the write escape and
		// possibly the read arm (clusterOwnerArmConcept), and a kind of the pure
		// cluster-owner tier is an operator record the owner role keeps
		// (operatorRecordConcept).
		"client_boundary_cluster_owner.go | return decl != nil && decl.Tier != langparser.RowAuthzPublic":                                          "RowAuthzDecl concept visibility tier selecting the kinds the cluster-owner arm and escape reach inside a client account (clusterOwnerArmConcept); never agentRole.tier",
		"client_boundary_cluster_owner.go | return decl != nil && decl.Tier == langparser.RowAuthzClusterOwner && clusterOwnerArmConcept(concept)": "RowAuthzDecl concept visibility tier selecting the pure cluster-owner kinds the owner role keeps inside client accounts (operatorRecordConcept, Option A); never agentRole.tier",
		// Step 3's rule for rows with no account leaves out a kind that declares
		// the public tier, whose rows are everybody's (unplacedRuleConcept).
		"unplaced_rows.go | if tier := rowAuthzDeclFor(c.Name); tier != nil && tier.Tier == langparser.RowAuthzPublic {": "RowAuthzDecl concept visibility tier leaving public kinds out of the rule for rows with no account (unplacedRuleConcept); never agentRole.tier",

		// The alignment changed when epic memql#5127 removed the longer
		// RecommendedPolicySlug field from this literal and gofmt re-aligned
		// what was left. Same line, same claim.
		"factory.go | Tier:              stringField(payload, \"tier\"),":                 "populates the field; not a read",
		"factory.go | \"tier\":              r.Tier,":                                     "THE consumer: roleCatalogForPrompt",
		"worker/dispatch.go | detail[\"tier\"] = cls.Tier.String()":                       "classifier tier, not agentRole",
		"nonstreaming.go | \"tier\", \"cheap\",":                                          "log field",
		"nonstreaming.go | \"tier\", \"escalation\",":                                     "log field",
		"healing_base_immutable_validation.go | merged := isBaseTier(payload[\"tier\"])":  "healing base tier",
		"executor_mutation.go | meta.priorBaseTier = isBaseTier(priorPayload[\"tier\"])":  "healing base tier",
		"skill_tier_validation.go | tier := readSeedStringField(def.Body, \"tier\")":      "skill/domain tier",
		"skill_tier_validation.go | skillTier := readSeedStringField(def.Body, \"tier\")": "skill tier",
		// memql#3616 added the skill catalog to the agentFactoryAnalyze
		// payload. Both lines read v1:skills:skill.tier off a skillSnapshot
		// -- a DIFFERENT concept's tier from agentRole.tier -- and both sit
		// on the same prompt-rendering path the role catalog does: one
		// populates the snapshot, one projects it into the prompt. Nothing
		// branches on either.
		"factory.go | Tier:        stringField(payload, \"tier\"),": "populates skillSnapshot.Tier; not a read",
		"factory.go | \"tier\":        s.Tier,":                     "skill catalog -> prompt, same advisory role as the role catalog",
		// memql#5388 added the memqlVocabulary builtin, which serves every
		// construct, annotation, builtin and function with what it means.
		// Both lines read dslspec.VocabularyEntry.Tier -- the EXPRESSION
		// tier a function carries in component/language/functions, `P` for
		// one that pushes down to SQL and `M` for one that evaluates in
		// process. It is a property of the language, not of any agent, and
		// the builtin only renders it into the reply so a reader can tell
		// which functions a query filter may use. Nothing branches on it.
		"executor_builtin.go | if entry.Tier != \"\" {":     "vocabulary entry's expression tier (P/M), not agentRole",
		"executor_builtin.go | item[\"tier\"] = entry.Tier": "renders the same into the reply; not a read of agentRole",
	}
	// The rowauthz_* files carry a whole rowAuthz decl.Tier surface --
	// `langparser.RowAuthzDecl.Tier`, the tier a CONCEPT declares about who may
	// see its rows, which has nothing to do with agentRole.tier. Enumerating
	// each line would make this baseline rot on every edit to those files for
	// no signal. (rowauthz_enforce.go joined the list in memql#3172, which
	// turned that surface from a measurement into read-path enforcement;
	// rowauthz_write_guard.go joined in memql#3174, which did the same for
	// update/delete; rowauthz_insert_stamp.go joined in memql#3175, which
	// stamps the declared owner on the raw insert() path. The reads
	// multiplied; the concept behind them did not change.)
	//
	// Every file below reads langparser.RowAuthzDecl.Tier -- checked at the
	// point each was added, not assumed. None reads agentRole.tier, so
	// dsl/agents/concepts.memql's "advisory, nothing branches on it"
	// description stays true. Keeping that distinction is the whole purpose of
	// this sweep: memql#3068 and memql#3061 record an authorization decision
	// very nearly being taken on a field whose description promised behaviour
	// that did not exist.
	skipFiles := map[string]bool{
		"rowauthz_shadow.go":       true,
		"rowauthz_enforce.go":      true,
		"rowauthz_write_guard.go":  true,
		"rowauthz_insert_stamp.go": true,
		// rowauthz_anonymous.go joined in memql#4544, which made the
		// `public` row-authz tier reachable by an unauthenticated caller.
		// Its one read is `decl.Tier == langparser.RowAuthzPublic` --
		// a CONCEPT's declaration about who may see its rows, checked at
		// the point of adding it, exactly like the four above. It does not
		// read agentRole.tier, so dsl/agents/concepts.memql's "advisory,
		// nothing branches on it" description stays true.
		"rowauthz_anonymous.go": true,
		// rowauthz_nonprincipal_owner.go joined in memql#4817 / epic
		// memql#4832, which made "a non-principal cannot own a row" real
		// rather than a claim three files reasoned from. Its one read is
		// `decl.Tier != langparser.RowAuthzOwned` -- the tier a CONCEPT
		// declares about who may see its rows, checked at the point of
		// adding it, exactly like the five above. It does not read
		// agentRole.tier.
		"rowauthz_nonprincipal_owner.go": true,
		// rowauthz_rank.go and requires_rank.go joined in the same epic and
		// read the same surface for the same reason: the rank modifiers are
		// ARGUMENTS of the rowAuthz owned tier, so every branch on them is a
		// branch on RowAuthzDecl, never on agentRole.tier.
		"rowauthz_rank.go": true,
		"requires_rank.go": true,
		// rowauthz_read_floor.go joined in memql#5216, which added
		// `rankFloor=` -- an argument of the rowAuthz CLUSTER-OWNER tier that
		// relaxes its read to a rank. Its two reads are
		// `decl.Tier != langparser.RowAuthzClusterOwner`, checked at the point
		// of adding it, exactly like the seven above: the tier a CONCEPT
		// declares about who may see its rows, never agentRole.tier. So
		// dsl/agents/concepts.memql's "advisory, nothing branches on it"
		// description stays true.
		"rowauthz_read_floor.go": true,
		// The two Sense files below joined with the DSL v1 expression
		// language (epic memql#5363). Their reads are `tiers.TierOf(position)`
		// and `functions.Function.Tier` -- whether an EXPRESSION position or
		// function pushes down to SQL (P) or runs in process (M), from the
		// tier manifest in component/language/tiers. That is a property of
		// the language, not of any concept, and they never read
		// agentRole.tier. File-level because the completion and hover code is
		// still growing, and a line list here would rot on every edit.
		"complete_expr.go": true,
		"hover_expr.go":    true,
	}

	var unknown []string
	var scanned int
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && repowalk.SkipDir(d.Name()) {
				return filepath.SkipDir
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			base := filepath.Base(path)
			if skipFiles[base] {
				return nil
			}
			data, readErr := os.ReadFile(filepath.Clean(path))
			if readErr != nil {
				return readErr
			}
			scanned++
			for i, line := range strings.Split(string(data), "\n") {
				if !strings.Contains(line, ".Tier") && !strings.Contains(line, `"tier"`) {
					continue
				}
				trimmed := strings.TrimSpace(line)
				key := shortKeyFor(path) + " | " + trimmed
				if _, ok := known[key]; ok {
					continue
				}
				unknown = append(unknown, fmt.Sprintf("%s:%d  %s", path, i+1, trimmed))
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}

	// A sweep that stops resolving files passes vacuously, which is the same
	// silent-disable shape the docs gates guard against.
	if scanned < 20 {
		t.Fatalf("only %d non-test .go file(s) scanned across %v -- the sweep is broken and would "+
			"pass vacuously", scanned, roots)
	}

	if len(unknown) > 0 {
		sort.Strings(unknown)
		t.Errorf("a tier read appeared that this sweep has not seen before:\n  %s\n\n"+
			"If it reads agentRole.tier, then dsl/agents/concepts.memql's description of that "+
			"field is now WRONG -- it says the field is advisory and that nothing branches on it. "+
			"Fix the code or fix the description; do not just add the line here. That description "+
			"once claimed a disclaimer injection that did not exist, and an authorization decision "+
			"was nearly taken on it (memql#3068, memql#3061).\n\n"+
			"If it reads some OTHER concept's tier, add it to `known` with the reason.",
			strings.Join(unknown, "\n  "))
	}
}

// shortKeyFor is the baseline key: enough path to disambiguate, not so much that
// moving a package rewrites every entry.
func shortKeyFor(path string) string {
	base := filepath.Base(path)
	if parent := filepath.Base(filepath.Dir(path)); parent == "worker" {
		return parent + "/" + base
	}
	return base
}

// TestAgentRoleTierDescriptionSaysAdvisory is the other direction: the concept
// description must keep stating the limit, so the sentence memql#3068 corrected
// cannot quietly come back while the code is still advisory.
//
// It asserts the load-bearing CLAIM rather than the whole paragraph, so the
// wording stays editable -- pinning prose verbatim makes a test that fails on
// every copy-edit and gets deleted.
func TestAgentRoleTierDescriptionSaysAdvisory(t *testing.T) {
	const rel = "../../dsl/agents/concepts.memql"
	data, err := os.ReadFile(rel)
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	src := string(data)

	if !strings.Contains(src, "ADVISORY ONLY on this concept (memql#3068)") {
		t.Errorf("the agentRole.tier description no longer states that the field is advisory " +
			"only. If tier-keyed behaviour has been implemented, say so there and widen " +
			"TestAgentRoleTierIsPromptAdvisoryOnly; if it has not, the limit has to stay written " +
			"down -- memql#3061 nearly took an authorization decision on the strength of the " +
			"version of this sentence that claimed behaviour which did not exist.")
	}

	// The specific false claims memql#3068 removed. They describe a control that
	// does not exist, and each is the sentence that misled a prior change.
	for _, gone := range []string{
		"disclaimer injected into their system prompt at materialization time",
		"the create-agent flow surfaces a stronger",
	} {
		if strings.Contains(src, gone) {
			t.Errorf("the agentRole.tier description has regained a claim memql#3068 removed as "+
				"untrue: %q\nNothing branches on agentRole.tier. The disclaimer machinery is keyed "+
				"on knowledgeDomain.tier (integrations/knowledge/seed_domain_content.go), not on "+
				"this field.", gone)
		}
	}
}

// itoa avoids pulling strconv in for one call site in a failure path.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
