package packages

import (
	"encoding/json"
	"sort"
	"strings"
)

// The analysis report (design section E).
//
// It is FIRST-CLASS DATA, not a log: it lands on packageDeployment.report, it
// is what the OS renders at the always-present confirm gate (D12), and it is
// the record of what a past deploy decided. So every field is JSON-tagged for
// the row, and the shape is written for a reader who is about to answer "yes,
// deploy this" rather than for a debugger.

// Report is what an analysis pass learned about one package source.
type Report struct {
	Manifest *Manifest `json:"manifest,omitempty"`
	// Name is the manifest's name. Empty when the manifest could not be read
	// at all -- which is a report worth keeping, because it carries the
	// problem that explains why.
	Name string `json:"name,omitempty"`
	// FormatVersion echoes the manifest's declared version.
	FormatVersion int `json:"formatVersion,omitempty"`
	// SourceVersion is the commit SHA or content hash this snapshot is.
	SourceVersion string `json:"sourceVersion,omitempty"`
	// UpstreamBaseline preserves the observation associated with this fetch,
	// so later confirmation/retry can distinguish an old poll from a new head.
	// Pointer distinguishes an observed empty baseline from an old report with none.
	UpstreamBaseline *string `json:"upstreamBaseline,omitempty"`

	// Deployables is every declared web surface and what deploying it would
	// do. Present even for a deployable that carries a problem, because
	// "storefront: path missing" is more useful beside the others than
	// instead of them.
	Deployables []DeployableReport `json:"deployables"`

	// DslDomains is every DISCOVERED dsl/<domain>/, with construct counts.
	DslDomains []DslDomainReport `json:"dslDomains"`

	// DslChanges says whether deploying this plan would change the cluster's
	// ACTIVE DSL set (memql#5601): true when some domain's tree differs from
	// what the pointer names -- so the run would stage and roll every node
	// that reads DSL -- false when every domain is already active or the plan
	// ships none. ABSENT WHEN UNKNOWN, and a consumer must read it so: a node
	// with no stager, or one that could not read the pointer, does not know,
	// and false there would offer what the confirm then refuses.
	//
	// Computed when the run is analysed, before the confirm gate, from the
	// stager's own answer (Stager.PrefixFor against the pointer) -- the answer
	// the candidate refusal acts on. That refusal asks again at confirm,
	// because the pointer can move in between; this is what lets MemQL OS
	// offer "Deploy as candidate" only where the engine would take it.
	DslChanges *bool `json:"dslChanges,omitempty"`

	// GoPacks is every bff/ with a go.mod (D3): reported so nobody wonders
	// where their Go went, and deferred so the rest of the package deploys.
	GoPacks []GoPackReport `json:"goPacks,omitempty"`

	// Email is what the package's email/ folder holds (email as code,
	// docs/superpowers/specs/2026-11-05-email-as-code-design.md): the templates
	// and the brand kit the seeding_email stage writes into the package's
	// organization, and each file it will skip. ABSENT when the package has no
	// email/ folder -- every package before email as code -- and such a package
	// deploys exactly as it did: no seed stage runs and its plan fingerprint is
	// unchanged.
	Email *EmailReport `json:"email,omitempty"`

	// Problems is every problem found, fatal or not, in the order the
	// analysis reached them.
	Problems []Problem `json:"problems"`

	// OK reports whether this package can deploy: no FATAL problem. It is
	// stored rather than derived at read time so a report rendered from an
	// old row cannot disagree with the decision that row recorded.
	OK bool `json:"ok"`
}

// DeployableReport is one declared surface's analysis.
// DeclaredDeployable is the CATALOGUE entry for one manifest deployable, as
// recorded on the package row (`v1:platform:package.declares`).
//
// Deliberately two fields where DeployableReport has eight. This answers one
// question -- "what can still be deployed from this source" -- and every other
// field on the report is about a particular RUN: its build plan, its output
// path, the problem that analysis found. Copying those here would put a
// run-shaped fact on a row that outlives every run, where nothing would ever
// correct it.
//
// NO ADDRESS. A skipped app is not asked where it should live until somebody
// deploys it, so there is no placement to keep; a site row is what carries a
// hostname, and a site row means deployed.
type DeclaredDeployable struct {
	DisplayName string `json:"displayName,omitempty"`
	Name        string `json:"name"`
	Kind        string `json:"kind"`
}

// declaredFrom projects the analysis report onto the catalogue.
//
// A nil report yields an EMPTY list rather than nil: "this source declares
// nothing we could read" is a true statement, and the store's writer refuses
// to render nil as null. An entry with no name is dropped -- it could never be
// matched against a site's packageDeployableName, so it would be a row nobody
// could act on.
func declaredFrom(rep *Report) []DeclaredDeployable {
	out := []DeclaredDeployable{}
	if rep == nil {
		return out
	}
	for _, d := range rep.Deployables {
		if strings.TrimSpace(d.Name) == "" {
			continue
		}
		out = append(out, DeclaredDeployable{Name: d.Name, Kind: d.Kind, DisplayName: d.DisplayName})
	}
	return out
}

// dslDomainsFrom projects a run's report onto the list a package records of the
// DSL domains it ships (`v1:platform:package.dslDomains`). A deploy writes it
// from its own report once its DSL is staged and its roll requested, which does
// not wait for a node to run it, and a rollback from the report of the
// deployment it returns to; an analysis states it and records nothing.
//
// SPELLED AS A CONCEPT ID SPELLS A DOMAIN, not as the repository names a
// directory: an access gate records the domain of the concept its construct is
// bound to (memql.AccessGateEntry.Domain), the bff compares that with this list
// on every call, and the two only meet if they are the same string. A
// namespace.pin is the case that tells them apart, and it fails in the
// direction nobody sees -- the gate is simply never opened.
//
// A domain the engine owns is left out. Analysis refuses one
// (dsl_domain_reserved), so a recorded list never holds it; this filter is the
// second line, because a name the engine owns is not the package's to open
// anything in.
//
// Sorted and unique, and ALWAYS AN ARRAY, never nil, for the reason declaredFrom
// states: a typed nil slice marshals to the word null, which the concept's
// []string refuses, and a refused write leaves the package claiming whatever the
// LAST analysis found.
func dslDomainsFrom(rep *Report) []string {
	out := []string{}
	if rep == nil {
		return out
	}
	seen := map[string]struct{}{}
	for _, d := range rep.DslDomains {
		if d.Reserved {
			continue
		}
		for _, name := range d.Namespaces {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

type DeployableReport struct {
	DisplayName string              `json:"displayName,omitempty"`
	Deployment  *ManifestDeployment `json:"deployment,omitempty"`
	Name        string              `json:"name"`
	Kind        string              `json:"kind"`
	Path        string              `json:"path"`
	Assets      []ManifestAsset     `json:"assets,omitempty"`

	// BuildPlan is the sentence the confirm gate shows. Either the command
	// that will run, or the D4 fast-path's own answer -- "prebuilt output
	// found -- build skipped".
	BuildPlan string `json:"buildPlan"`
	// Command and Output are the machine-readable half of the same fact; the
	// build stage reads these, the person reads BuildPlan.
	Command string `json:"command,omitempty"`
	Output  string `json:"output"`
	// Prebuilt is the D4 fast-path: the output directory already carries a
	// built tree in the snapshot, so the build stage skips this deployable.
	Prebuilt bool `json:"prebuilt"`

	// Binding is the storefront's connection, carried through so the confirm
	// gate can show which store this deploys against. It names a secret; it
	// never carries one.
	Binding *ManifestBinding `json:"binding,omitempty"`
	Testing *ManifestTesting `json:"testing,omitempty"`

	// ResolutionTail is the manifest's choice of what a path matching no file
	// answers, carried through to EnsureSite. Empty means the kind decides.
	ResolutionTail string `json:"resolutionTail,omitempty"`

	// Problem, when set, is this deployable's own refusal. The package as a
	// whole is refused too -- a declared deployable that cannot deploy is not
	// a partial success -- but the problem is recorded here as well so the OS
	// can render it against the row it is about.
	Problem *Problem `json:"problem,omitempty"`
}

// DslDomainReport is one discovered DSL domain and what it holds.
type DslDomainReport struct {
	Domain string `json:"domain"`
	// Constructs counts by construct kind (concept, query, mutation, ...),
	// which is the answer to "what does deploying this actually add" that a
	// file count is not.
	Constructs map[string]int `json:"constructs"`
	// Files is how many .memql files carry them.
	Files int `json:"files"`
	// Reserved marks a domain that collides with a core engine namespace.
	// Its constructs are NOT counted -- nothing read them -- and its problem
	// is dsl_domain_reserved.
	Reserved bool `json:"reserved,omitempty"`
	// Namespaces are the domain names an access gate bound to one of this
	// domain's concepts records (design record 2026-10-29, D5), sorted: the
	// first segment of the namespace in the id of each concept the load produced
	// from this directory's files. A namespace.pin shows as the pin, a nested
	// directory that pins its own adds it, and a name with no concept behind it
	// -- a pin on a directory that declares none, a domain that declares none --
	// is not here. Read by the engine from the load, never guessed from the
	// directory name or a pin file. Empty for a reserved domain, which ships
	// nothing.
	Namespaces []string `json:"namespaces,omitempty"`
	// FleetWorkflows names this domain's automations declaring @usesDeployerFleet,
	// sorted: what the deploy review tells whoever presses Deploy will use their
	// machines (docs/superpowers/specs/2026-10-31-deployer-fleet-design.md, D13).
	FleetWorkflows []string `json:"fleetWorkflows,omitempty"`
}

// EmailReport is a package's email/ folder, read as the seed stage reads it
// (emaildoc.ReadPackageEmail).
//
// Its problems are NEVER FATAL and are not the report's Problems: a broken
// email file is skipped by the seed with its sentence and must not block a
// storefront fix, and the report's non-fatal notes are about the deploy
// itself. The confirm gate shows them under the emails.
type EmailReport struct {
	// Templates is how many template files the seed will sync.
	Templates int `json:"templates"`
	// Kit is whether brand.json is one the seed will sync.
	Kit bool `json:"kit"`
	// Problems is each file the seed will skip, by its path in the package.
	// Always an array, so a client reads "nothing skipped" as such.
	Problems []EmailProblem `json:"problems"`

	// What the seeding_email stage did (email_seed.go), recorded on the run's
	// report once the stage has run, so a run's page says what happened to its
	// emails: ABSENT on an analysis, and on a run the stage left alone.
	//
	// Synced is whether the stage looked at the organization at all; Unchanged
	// counts the files whose hash it already held, which were not sent and are
	// not listed; Seeded is the seed's line for each file it was sent, in the
	// seed's order (the kit, then the templates by path), a refusal included.
	Synced    bool            `json:"synced,omitempty"`
	Unchanged int             `json:"unchanged,omitempty"`
	Seeded    []EmailSeedLine `json:"seeded,omitempty"`
	// Note is why the stage seeded nothing a person could otherwise expect it
	// to: the package belongs to no organization, or its email/ folder could
	// not be read again.
	Note string `json:"note,omitempty"`
}

// EmailSeedLine is one file as the seed answered it: its path in email/, the
// outcome (created, updated, waiting, unchanged, archived, writing, failed;
// component/campaigns/package_seed.go) and the sentence.
type EmailSeedLine struct {
	Path    string `json:"path"`
	Outcome string `json:"outcome"`
	Message string `json:"message"`
}

// EmailProblem is one skipped file: its path in the package (email/...) and
// the sentence emaildoc gave.
type EmailProblem struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

// GoPackReport is a detected, deferred Go pack (D3).
type GoPackReport struct {
	Path   string `json:"path"`
	Module string `json:"module,omitempty"`
	// Note is the sentence the report shows: what this is and where Go
	// delivery actually happens today.
	Note string `json:"note"`
}

// Problem is one thing the analysis found.
type Problem struct {
	// Code is a catalogued refusal code (refusal.go). Stable and
	// machine-readable; the OS keys its own sentence on it.
	Code string `json:"code"`
	// Message is the server's sentence, which the OS renders VERBATIM when it
	// has no copy of its own for the code.
	Message string `json:"message"`
	// Scope names the half this is about -- a deployable name, a DSL domain,
	// a path -- and is empty for a package-wide problem.
	Scope string `json:"scope,omitempty"`
	// Fatal reports whether this problem blocks the deploy. A Go pack is the
	// designed non-fatal case (D3): it is reported, the rest deploys.
	Fatal bool `json:"fatal"`
}

// problemFrom lifts a Refusal into a report Problem.
func problemFrom(r *Refusal, fatal bool) Problem {
	return Problem{Code: r.Code, Message: r.Detail, Scope: r.Scope, Fatal: fatal}
}

// add records a problem and keeps OK in step with it. Every problem goes
// through here so "OK" can never drift from the list it summarizes.
func (rep *Report) add(p Problem) {
	rep.Problems = append(rep.Problems, p)
	if p.Fatal {
		rep.OK = false
	}
}

// FirstFatal returns the first fatal problem, or nil. It is what the pipeline
// stamps as the deployment row's typed error.
func (rep *Report) FirstFatal() *Problem {
	for i := range rep.Problems {
		if rep.Problems[i].Fatal {
			return &rep.Problems[i]
		}
	}
	return nil
}

// reportFromRow reads a report back off a deployment row.
//
// The row's `report` is an OBJECT field, so the engine hands it back as a
// map -- not as this struct -- and the round trip is a re-marshal. Spelled out
// here rather than at the call site because getting it wrong is silent: a type
// assertion to *Report would answer nil for every row ever written, and a plan
// comparison against nil would refuse every auto-deploy while looking like the
// switch simply never fired.
func reportFromRow(row map[string]any) *Report {
	if row == nil {
		return nil
	}
	raw, ok := row["report"]
	if !ok || raw == nil {
		return nil
	}
	if rep, ok := raw.(*Report); ok {
		return rep
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var rep Report
	if err := json.Unmarshal(encoded, &rep); err != nil {
		return nil
	}
	return &rep
}
