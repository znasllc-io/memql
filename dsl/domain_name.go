package dsl

import (
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"
)

// A RUNTIME DOMAIN'S NAME IS EXACTLY A DOMAIN NAME.
//
// A runtime domain -- a package's staged DSL, mounted from MEMQL_DSL_PATH --
// names itself by its directory, and that directory's name becomes a namespace
// every construct in it is keyed under. So the name is checked as a name before
// anything is mounted: lower-case ASCII letters and digits, optionally joined
// by single underscores, starting with a letter -- the shape a concept's
// namespace takes. Nothing that only
// looks like a domain is mounted: not one with surrounding space, not a
// case-variant, and not one that is an engine domain's or a compiled pack's
// name once case and separators are set aside.
//
// The package analysis refuses such a name (component/packages,
// dsl_domain_name_invalid) and the runtime mount leaves the directory out and
// says so, so a name that cannot be mounted never stops a node from starting.

// runtimeDomainName is the shape of a runtime domain's directory name.
var runtimeDomainName = regexp.MustCompile(`^[a-z][a-z0-9]*(?:_[a-z0-9]+)*$`)

// ValidateRuntimeDomainName reports why name cannot be a runtime domain's
// directory name, or nil.
//
// A name that IS an engine domain's is a different refusal (the engine owns
// it, IsCoreDomain); this answers nil for it so the caller can tell the two
// apart, and refuses every name that only resembles one.
func ValidateRuntimeDomainName(name string) error {
	if IsCoreDomain(name) {
		return nil
	}
	if !runtimeDomainName.MatchString(name) {
		return fmt.Errorf("%q is not a domain name: a domain directory is named with lower-case letters and digits, optionally joined by single underscores, starting with a letter, and nothing around it", name)
	}
	folded := foldDomainName(name)
	for _, owned := range ownedDomainNames() {
		if owned != name && foldDomainName(owned) == folded {
			return fmt.Errorf("%q is too like %q, a domain the engine or a compiled pack owns: a domain name may not differ from one of theirs only by case or separators", name, owned)
		}
	}
	return nil
}

// foldDomainName is name with case and separators set aside.
func foldDomainName(name string) string {
	return strings.NewReplacer("-", "", "_", "", " ", "").Replace(strings.ToLower(strings.TrimSpace(name)))
}

// ownedDomainNames is every engine domain and every compiled pack domain.
func ownedDomainNames() []string {
	out := coreDomains()
	pluginTreesMu.RLock()
	for domain := range pluginTrees {
		if !runtimeTrees[domain] {
			out = append(out, domain)
		}
	}
	pluginTreesMu.RUnlock()
	sort.Strings(out)
	return out
}

// DomainNameProblem is one top-level directory of a candidate DSL root whose
// name cannot be a runtime domain's.
type DomainNameProblem struct {
	Name string
	Err  error
}

// InvalidDomainNames lists the top-level directories of root that hold DSL and
// whose names ValidateRuntimeDomainName refuses. CandidateTree and the runtime
// mount leave each of them out.
func InvalidDomainNames(root fs.FS) []DomainNameProblem {
	entries, err := fs.ReadDir(root, ".")
	if err != nil {
		return nil
	}
	var out []DomainNameProblem
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".") {
			continue
		}
		if err := ValidateRuntimeDomainName(name); err != nil {
			out = append(out, DomainNameProblem{Name: name, Err: err})
		}
	}
	return out
}
