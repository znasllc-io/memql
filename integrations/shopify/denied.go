package shopify

import (
	"context"
	"errors"
	"fmt"
	"strings"

	memqlsync "github.com/znasllc-io/memql/component/memql/sync"
	"github.com/znasllc-io/memql/integrations/shopify/generated"
)

// denied.go -- asking only for what the grant covers.
//
// A store's OAuth grant is narrower than the mirror's selection whenever an
// operator connected it with fewer scopes than the runbook lists, and
// Shopify answers a field the grant does not cover with ACCESS_DENIED. That
// would be survivable if it only nulled the field, but many such fields are
// non-null in the schema (a variant's availablePublicationsCount), and
// GraphQL's null propagation then blanks the node, the list, and the page:
// one uncovered count on a variant left every variant unmirrored.
//
// Nothing in the introspected schema says which scope a field needs -- the
// recorded 2026-07 schema carries no access-scope descriptions -- so the
// runtime learns it the only way it can: from the refusal. The field is
// recorded for the store and domain, removed from that store's copy of the
// document, and the request is made again. The rows land without the field,
// the store's health names what was left out (fieldsDenied), and the next
// sweep and the next webhook fetch start from the pruned document.

// maxDeniedPrunes bounds how many times one call re-asks after learning a
// denial. Shopify truncates a long error list, so a page can teach its
// denials a few fields at a time.
const maxDeniedPrunes = 4

// callWithGrant runs an operation from the generated document, minus the
// selections this store's grant has already refused, and learns new ones.
//
// The three ways out: a clean answer; a not-granted, when the denial is the
// root connection itself (the domain, not a field of it) or the fetched node
// (the record, as Shopify refuses protected customer data on node(id:)); or,
// when nothing new can be removed, the partial answer the origin did return,
// with its errors -- and a permanent failure when it returned none.
func (c *Connector) callWithGrant(ctx context.Context, store Store, spec *generated.TypeSpec, operation string, vars map[string]any) (*AdminResponse, error) {
	for prunes := 0; ; prunes++ {
		document, err := c.documentFor(store, spec, operation)
		if err != nil {
			return nil, err
		}
		resp, err := c.adminCall(ctx, store, document, operation, vars)
		if err == nil {
			return resp, nil
		}
		var ae *AdminError
		if !errors.As(err, &ae) || !ae.DeniedOnly() {
			return nil, err
		}
		fields := ae.DeniedFields()
		if deniesRoot(fields, spec) || ae.DeniesNode() {
			return nil, fmt.Errorf("%w: %v", memqlsync.ErrNotGranted, ae)
		}
		learned := c.noteDeniedFields(store, spec, fields)
		if deniedChildPage(spec, operation, fields) != "" {
			// This page's only connection was refused. Keep that knowledge
			// for later parent reads, but never retry an empty page operation
			// or interpret its null parent as a deleted/completed record.
			return nil, fmt.Errorf("%w: %v", memqlsync.ErrNotGranted, ae)
		}
		if learned && prunes < maxDeniedPrunes {
			continue
		}
		if len(ae.Data) > 0 {
			// The partial answer carries its errors, so a caller that finds
			// no object in it knows that was a refusal, not an absence.
			return &AdminResponse{Data: ae.Data, Errors: ae.Errors, StatusCode: ae.StatusCode}, nil
		}
		return nil, memqlsync.Permanent(err)
	}
}

// deniesRoot reports whether the denial is of the domain's own root: the
// list connection or the singleton field. That is the grant not covering
// the domain, which no pruning changes.
func deniesRoot(fields []string, spec *generated.TypeSpec) bool {
	for _, f := range fields {
		if (spec.ListQuery != "" && f == spec.ListQuery) || (spec.Singleton != "" && f == spec.Singleton) {
			return true
		}
	}
	return false
}

// documentFor leaves a store's generated document unchanged until a denial
// is learned. Before pruning, select only the operation being requested:
// removing returns from the complete Order document also emptied its unused
// returns-page operation, invalidating every order read. Keeping a dummy field
// there would still leave that page's $after variable unused. The selected
// operation keeps its own root and variables; a denied child-page root is a
// typed refusal instead of a malformed query.
func (c *Connector) documentFor(store Store, spec *generated.TypeSpec, operation string) (string, error) {
	denied := c.FieldsDenied(store.ID)[generated.ConceptID(spec.Concept)]
	if field := deniedChildPage(spec, operation, denied); field != "" {
		return "", fmt.Errorf("%w: shopify: the grant does not cover the %s page of %s", memqlsync.ErrNotGranted, field, spec.Concept)
	}
	document, err := operationBody(spec.FetchDocument, operation)
	if err != nil {
		return "", memqlsync.Permanent(err)
	}
	if len(denied) == 0 {
		return spec.FetchDocument, nil
	}
	return pruneSelections(document, denied), nil
}

func deniedChildPage(spec *generated.TypeSpec, operation string, fields []string) string {
	for _, child := range spec.Children {
		if child.PageOp == "" || child.PageOp != operation {
			continue
		}
		for _, field := range fields {
			if field == child.Connection {
				return field
			}
		}
	}
	return ""
}

// reservedSelections are the names a document needs to be a document at
// all; a denial naming one of them is never a field to remove.
var reservedSelections = map[string]bool{
	"id": true, "nodes": true, "edges": true, "node": true, "pageInfo": true,
	"hasNextPage": true, "endCursor": true, "__typename": true, "query": true,
}

// pruneSelections removes every selection of the named fields from a
// generated document.
//
// It works on the generator's own shape rather than on GraphQL in general:
// one selection per line, a nested object either on the same line with its
// braces balanced or opened by a trailing brace and closed by a lone brace
// at the opening indentation. The operation header, the root connection and
// the paging fields are never candidates (reservedSelections, and the root
// is handled before this is reached).
//
// INSIDE A ONE-LINE OBJECT TOO (2026-11-29). A line's own name was the only
// thing it matched, so a refused field nested in a one-line object --
// `primaryDomain { host id ... marketWebPresence { id } ... }` -- stayed in the
// document. The origin refused it again on every retry, nothing new was
// learned, and the read gave up on a null answer: fylo-sandbox's shop was
// refused marketWebPresence and features.usingShopifyBalance on every boot of
// every node, so it never got its shop row (no currencyCode, no ianaTimezone).
// A balanced one-line object is now pruned inside (pruneInline), and an object
// left with no selection goes with it, since `x { }` is not GraphQL.
// Tests: denied_inline_test.go.
func pruneSelections(document string, fields []string) string {
	drop := map[string]bool{}
	for _, f := range fields {
		if f = strings.TrimSpace(f); f != "" && !reservedSelections[f] {
			drop[f] = true
		}
	}
	if len(drop) == 0 {
		return document
	}
	lines := strings.Split(document, "\n")
	out := make([]string, 0, len(lines))
	skipIndent := -1
	for _, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		indent := len(line) - len(trimmed)
		if skipIndent >= 0 {
			if trimmed == "}" && indent == skipIndent {
				skipIndent = -1
			}
			continue
		}
		if drop[selectionName(trimmed)] {
			if strings.HasSuffix(trimmed, "{") && strings.Count(trimmed, "{") > strings.Count(trimmed, "}") {
				skipIndent = indent
			}
			continue
		}
		pruned, keep := pruneInline(line, drop)
		if !keep {
			continue
		}
		out = append(out, pruned)
	}
	return strings.Join(out, "\n")
}

// selection is one item of a one-line selection set: `name`, `name(args)`,
// an alias, or an inline fragment `... on Type`, with its own set when it has
// one.
type selection struct {
	head   string // as written: "name", "metafields(first: 50)", "... on Type"
	name   string // the field a denial names; empty for an inline fragment
	set    []selection
	hasSet bool
}

// pruneInline removes the dropped fields from a line whose nested object is
// written on that one line, and reports whether anything is left of it. A
// line whose braces do not balance (a multi-line opener), or that does not
// parse as the generator's shape, is returned as it was.
func pruneInline(line string, drop map[string]bool) (string, bool) {
	open := strings.IndexByte(line, '{')
	if open < 0 || strings.Count(line, "{") != strings.Count(line, "}") {
		return line, true
	}
	set, rest, ok := parseSelectionSet(line[open:])
	if !ok || strings.TrimSpace(rest) != "" {
		return line, true
	}
	kept, changed := pruneSet(set, drop)
	if !changed {
		return line, true
	}
	if len(kept) == 0 {
		return "", false
	}
	return line[:open] + renderSet(kept), true
}

// pruneSet drops the named fields, and any object left without a selection.
func pruneSet(set []selection, drop map[string]bool) ([]selection, bool) {
	out := make([]selection, 0, len(set))
	changed := false
	for _, s := range set {
		if s.name != "" && drop[s.name] {
			changed = true
			continue
		}
		if s.hasSet {
			var inner bool
			s.set, inner = pruneSet(s.set, drop)
			changed = changed || inner
			if len(s.set) == 0 {
				continue
			}
		}
		out = append(out, s)
	}
	return out, changed
}

func renderSet(set []selection) string {
	parts := make([]string, 0, len(set))
	for _, s := range set {
		if s.hasSet {
			parts = append(parts, s.head+" "+renderSet(s.set))
			continue
		}
		parts = append(parts, s.head)
	}
	return "{ " + strings.Join(parts, " ") + " }"
}

// parseSelectionSet reads `{ ... }` at the start of s and returns its items
// and what follows the closing brace.
func parseSelectionSet(s string) ([]selection, string, bool) {
	if !strings.HasPrefix(s, "{") {
		return nil, s, false
	}
	s = s[1:]
	var out []selection
	for {
		s = strings.TrimLeft(s, " \t")
		switch {
		case s == "":
			return nil, s, false
		case s[0] == '}':
			return out, s[1:], true
		}
		var item selection
		if strings.HasPrefix(s, "...") {
			rest := strings.TrimLeft(s[3:], " \t")
			head := "..."
			if strings.HasPrefix(rest, "on ") {
				rest = strings.TrimLeft(rest[3:], " \t")
				typ := selectionName(rest)
				if typ == "" {
					return nil, s, false
				}
				head, rest = "... on "+typ, rest[len(typ):]
			}
			item.head, s = head, rest
		} else {
			name := selectionName(s)
			if name == "" {
				return nil, s, false
			}
			s = s[len(name):]
			item.head, item.name = name, name
			if t := strings.TrimLeft(s, " \t"); strings.HasPrefix(t, ":") {
				// An alias: the field the origin resolves is the next name.
				t = strings.TrimLeft(t[1:], " \t")
				field := selectionName(t)
				if field == "" {
					return nil, s, false
				}
				item.head, item.name, s = name+": "+field, field, t[len(field):]
			}
			if strings.HasPrefix(s, "(") {
				end := matchingParen(s)
				if end < 0 {
					return nil, s, false
				}
				item.head += s[:end+1]
				s = s[end+1:]
			}
		}
		if t := strings.TrimLeft(s, " \t"); strings.HasPrefix(t, "{") {
			set, rest, ok := parseSelectionSet(t)
			if !ok {
				return nil, s, false
			}
			item.set, item.hasSet, s = set, true, rest
		}
		out = append(out, item)
	}
}

// matchingParen is the index of the `)` closing the `(` at s[0], skipping
// string literals, or -1.
func matchingParen(s string) int {
	depth, inStr := 0, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if c == '\\' {
				i++
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// selectionName is the field a selection line starts with: the identifier
// before its arguments, alias colon or nested braces.
func selectionName(line string) string {
	end := 0
	for end < len(line) {
		ch := line[end]
		if ch == '_' || (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (end > 0 && ch >= '0' && ch <= '9') {
			end++
			continue
		}
		break
	}
	return line[:end]
}

// noteDeniedFields records, per store and domain, the fields the grant does
// not cover. Reports whether anything NEW was learned, which is what decides
// a retry; says so in the log once per change rather than on every page of
// every sweep. The store's health reads it back (FieldsDenied).
func (c *Connector) noteDeniedFields(store Store, spec *generated.TypeSpec, fields []string) bool {
	if len(fields) == 0 {
		return false
	}
	c.deniedMu.Lock()
	defer c.deniedMu.Unlock()
	if c.denied == nil {
		c.denied = map[string]map[string][]string{}
	}
	perStore := c.denied[store.ID]
	if perStore == nil {
		perStore = map[string][]string{}
		c.denied[store.ID] = perStore
	}
	concept := generated.ConceptID(spec.Concept)
	before := strings.Join(perStore[concept], ",")
	after := uniqueSorted(append(append([]string(nil), perStore[concept]...), fields...))
	perStore[concept] = after
	learned := strings.Join(after, ",") != before
	if learned && c.logger != nil {
		c.logger.Info("shopify: the store's grant does not cover part of a domain; mirrored without those fields",
			"store", store.ID, "concept", concept, "fields", after)
	}
	return learned
}

// FieldsDenied is what the grant has refused so far, per domain, for one
// store: process-local, learned from the origin's answers since start.
func (c *Connector) FieldsDenied(storeID string) map[string][]string {
	c.deniedMu.Lock()
	defer c.deniedMu.Unlock()
	out := map[string][]string{}
	for concept, fields := range c.denied[storeID] {
		out[concept] = append([]string(nil), fields...)
	}
	return out
}
