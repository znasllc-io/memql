package recoverybundle

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
)

// The master key opens a bundle, so it must never travel inside one, in any
// spelling. This file finds it by VALUE (never by key name, which an operator
// can choose freely), withholds a Secret value that is the key itself, and
// stops the run when a copy sits anywhere a restore could not put it back
// exactly. Design record: docs/superpowers/specs/2026-11-25-recovery-bundle-design.md
// section 2, "The master key".

const (
	formHexLower = "hex-lower"
	formHexUpper = "hex-upper"
)

// EmbeddedKeyError says a key form appears where it cannot be withheld. Place
// names a location and never a value.
type EmbeddedKeyError struct {
	Place string
	// note adds a reason that holds no key material (mixed-case whole value).
	note string
}

func (e *EmbeddedKeyError) Error() string {
	m := "the master key appears inside " + e.Place + "; a bundle would carry it"
	if e.note != "" {
		m += "; " + e.note
	}
	return m
}

// KeyForms returns the exact spellings of the key: the raw 32 bytes, lower- and
// upper-case hex, base64 of the raw bytes in the four standard encodings, and
// base64 (StdEncoding) of the lower- and upper-case hex. It is the exported
// list of exact spellings, for callers and tests that need to plant or compare
// one; WithholdMasterKey does not use it (its whole-value check compares only
// the hex, and its substring scan uses alignment-stable cores, see keyScanner).
func KeyForms(masterKeyHex string) ([][]byte, error) {
	raw, err := ParseMasterKey(masterKeyHex)
	if err != nil {
		return nil, err
	}
	lower := hex.EncodeToString(raw)
	upper := strings.ToUpper(lower)
	return [][]byte{
		raw,
		[]byte(lower),
		[]byte(upper),
		[]byte(base64.StdEncoding.EncodeToString(raw)),
		[]byte(base64.RawStdEncoding.EncodeToString(raw)),
		[]byte(base64.URLEncoding.EncodeToString(raw)),
		[]byte(base64.RawURLEncoding.EncodeToString(raw)),
		[]byte(base64.StdEncoding.EncodeToString([]byte(lower))),
		[]byte(base64.StdEncoding.EncodeToString([]byte(upper))),
	}, nil
}

// keyScanner searches a haystack for the key in any spelling. Hex is matched
// case-insensitively (a mixed-case copy is still the key). Base64 is matched
// through alignment-stable cores, not exact encodings: base64 turns each 3
// bytes into 4 characters, so the encoding of the key depends on where it
// starts modulo 3 and on what follows it (a trailing newline or padding
// changes the last group). For each source (raw bytes, lower hex, upper hex)
// and each alignment a in {0,1,2}, the first (3-a)%3 bytes share a group with
// preceding text and are skipped, and the longest run whose length is a
// multiple of 3 is encoded without padding, in the standard and the URL
// alphabet. Any base64 text containing the key at that alignment contains
// that core, whatever surrounds it. Cores are case-sensitive and at least 40
// characters long.
//
// Wrapped copies are caught by searching two more copies of the haystack for
// the hex and the cores (in the second, their tails); the raw-bytes search
// stays on the original:
//   - The haystack without ASCII whitespace: line breaks (GNU base64 at 76
//     columns, PEM at 64, xxd -p at 60), CRLF, tabs and spaces.
//   - That copy without the escapes \n, \r and \t written as TEXT (a
//     backslash and a letter), and with \/ written as /: how a .env file, a
//     JSON string held inside a value or a double-quoted Helm values string
//     wraps a secret, and how some JSON encoders write a slash. A core holds no
//     backslash, so removing an escape can take only a core's first character,
//     when a literal backslash stands directly before a core that starts with
//     n, r or t. This copy is therefore searched for every core without its
//     first character (tails, at least 39 characters), which an intact core
//     contains too. Hex holds none of those letters and is searched whole.
//
// Accepted limits, not searched: nested encodings (base64 of base64, a
// percent-encoded base64, an escape of an escape such as \\n), other escapes
// (a \u escape, a YAML double-quoted line continuation), base64 of mixed-case
// hex, and hex split by anything but whitespace and those escapes (colon-
// separated hex, for one).
type keyScanner struct {
	lowerHex []byte
	raw      []byte
	cores    [][]byte
	tails    [][]byte
}

func newKeyScanner(masterKeyHex string) (*keyScanner, error) {
	raw, err := ParseMasterKey(masterKeyHex)
	if err != nil {
		return nil, err
	}
	lower := []byte(hex.EncodeToString(raw))
	upper := []byte(strings.ToUpper(string(lower)))
	s := &keyScanner{lowerHex: lower, raw: raw}
	for _, src := range [][]byte{raw, lower, upper} {
		for a := 0; a < 3; a++ {
			rest := src[(3-a)%3:]
			core := rest[:len(rest)/3*3]
			if len(core) == 0 {
				continue
			}
			for _, c := range []string{
				base64.RawStdEncoding.EncodeToString(core),
				base64.RawURLEncoding.EncodeToString(core),
			} {
				s.cores = append(s.cores, []byte(c))
				s.tails = append(s.tails, []byte(c[1:]))
			}
		}
	}
	return s, nil
}

// contains searches h, then the copy without whitespace, then that copy
// without text escapes (see keyScanner); each copy only when it differs from
// the one it was made from. Detection only: no copy is ever written anywhere.
func (s *keyScanner) contains(h []byte) bool {
	if len(h) == 0 {
		return false
	}
	if bytes.Contains(h, s.raw) || s.containsText(h, s.cores) {
		return true
	}
	stripped := withoutWhitespace(h)
	if len(stripped) != len(h) && s.containsText(stripped, s.cores) {
		return true
	}
	if bytes.IndexByte(stripped, '\\') < 0 {
		return false
	}
	unescaped := withoutTextEscapes(stripped)
	return len(unescaped) != len(stripped) && s.containsText(unescaped, s.tails)
}

// containsText searches h for the hex in either case and for each of cores.
func (s *keyScanner) containsText(h []byte, cores [][]byte) bool {
	if bytes.Contains(bytes.ToLower(h), s.lowerHex) {
		return true
	}
	for _, c := range cores {
		if bytes.Contains(h, c) {
			return true
		}
	}
	return false
}

// withoutWhitespace drops ASCII space, tab, CR and LF. A byte loop, not
// bytes.Map: Map rewrites every invalid UTF-8 byte as the 3-byte U+FFFD, which
// would corrupt non-UTF-8 data and make the length comparison unreliable.
func withoutWhitespace(h []byte) []byte {
	out := make([]byte, 0, len(h))
	for _, b := range h {
		switch b {
		case ' ', '\t', '\r', '\n':
		default:
			out = append(out, b)
		}
	}
	return out
}

// withoutTextEscapes drops every \n, \r and \t written as text and writes \/
// as /. It is one pass that never rescans its own output, so the only bytes it
// can drop besides an escape's backslash are the letters n, r and t directly
// after a backslash in its input.
func withoutTextEscapes(h []byte) []byte {
	out := make([]byte, 0, len(h))
	for i := 0; i < len(h); i++ {
		if h[i] == '\\' && i+1 < len(h) {
			switch h[i+1] {
			case 'n', 'r', 't':
				i++
				continue
			case '/':
				continue
			}
		}
		out = append(out, h[i])
	}
	return out
}

// maxTreeDepth bounds how many maps and lists deep containsTree follows an
// object (the object itself is level 1), so a tree that holds itself (code can
// build one, JSON cannot) or a hostile one ends the walk with an error instead
// of exhausting the stack and killing the process. Kubernetes objects nest a
// few dozen levels at most.
const maxTreeDepth = 1000

// The only errors containsTree returns. Both are fixed texts: a marshal or
// decode error can quote the value it failed on (an invalid json.Number is
// quoted whole), so such an error's text is never passed on.
var (
	errTreeTooDeep = fmt.Errorf("its maps and lists nest more than %d levels deep", maxTreeDepth)
	errTreeNoJSON  = errors.New("a value in it has no JSON form")
)

// containsTree scans a decoded object, v sitting at the given nesting level:
// every map key, string and json.Number text goes through the same scanner as
// a Data value, so no JSON escaping sits between the scanner and what the
// object holds. Map keys are visited in sorted order, so the same object
// always ends the walk the same way.
//
// A value of any other Go type (a typed slice or map, a []byte, a number, a
// struct) is first turned into this tree through its JSON, the form a bundle
// carries it in, numbers kept as json.Number, and walked at the same level.
// DecodeObject never produces such a value, so only code-built objects take
// that path. A value with no JSON form ends the walk with errTreeNoJSON, and a
// map or list past maxTreeDepth with errTreeTooDeep. WithholdMasterKey refuses
// the run on either (fail closed): a value it cannot scan may hold the key.
func (s *keyScanner) containsTree(v any, level int) (bool, error) {
	switch x := v.(type) {
	case nil, bool:
		return false, nil
	case string:
		return s.contains([]byte(x)), nil
	case json.Number:
		return s.contains([]byte(x)), nil
	case map[string]any:
		if level > maxTreeDepth {
			return false, errTreeTooDeep
		}
		for _, k := range slices.Sorted(maps.Keys(x)) {
			if s.contains([]byte(k)) {
				return true, nil
			}
			if hit, err := s.containsTree(x[k], level+1); hit || err != nil {
				return hit, err
			}
		}
		return false, nil
	case []any:
		if level > maxTreeDepth {
			return false, errTreeTooDeep
		}
		for _, e := range x {
			if hit, err := s.containsTree(e, level+1); hit || err != nil {
				return hit, err
			}
		}
		return false, nil
	default:
		// The decoder yields only the types above, so this recursion ends.
		b, err := json.Marshal(x)
		if err != nil {
			return false, errTreeNoJSON
		}
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.UseNumber()
		var tree any
		if err := dec.Decode(&tree); err != nil {
			return false, errTreeNoJSON
		}
		return s.containsTree(tree, level)
	}
}

const redacted = "<redacted: contains the master key>"

// red replaces a Place component that itself holds key material, so an error
// can never carry it.
func red(sc *keyScanner, c string) string {
	if sc.contains([]byte(c)) {
		return redacted
	}
	return c
}

type withheldRef struct {
	place WithheldPlace
	idx   int
}

// WithholdMasterKey removes, in place, every Data value that is the key in hex
// with only whitespace around it, and returns those places sorted by
// namespace, secret, key. Any other appearance (inside a longer value, a
// label, an annotation, a whole value in a non-hex form, or any key or string
// of an object's decoded tree) returns an *EmbeddedKeyError naming the first
// location, Secrets in the same order and objects in input order after them.
// Place shapes (a component that itself holds key material is replaced by
// "<redacted: contains the master key>"): <ns>/<secret> for a Secret's name,
// <ns>/<secret>/<key>, <ns>/<secret>/annotation:<name>,
// <ns>/<secret>/label:<name>, and object:<Kind>/<ns>/<name>.
//
// Names are scanned too (Secret, Data key, label and annotation keys, object
// kind, namespace and name), and every scan also searches the copies without
// whitespace and without text escapes, so wrapped encodings are caught (see
// keyScanner). An object that cannot be scanned (nested past maxTreeDepth, or
// holding a value with no JSON form) is refused with a fixed message naming
// its place. Two Secrets with one (namespace, name), a Secret with an empty
// namespace or name, or an empty Data key are refused, because
// ReinsertMasterKey could not restore such a place. It scans first and
// mutates last, so an error leaves every input unchanged.
func WithholdMasterKey(masterKeyHex string, secrets []SecretEntry, objects []ObjectEntry) ([]WithheldPlace, error) {
	sc, err := newKeyScanner(masterKeyHex)
	if err != nil {
		return nil, err
	}
	lower := string(sc.lowerHex)
	upper := strings.ToUpper(lower)

	// A pair of Secrets with one (namespace, name) would seal but could not be
	// opened back to a single file, so refuse before touching anything.
	seen := map[[2]string]bool{}
	for _, s := range secrets {
		if s.Namespace == "" || s.Name == "" {
			return nil, fmt.Errorf("a Secret has an empty namespace or name: %q/%q", red(sc, s.Namespace), red(sc, s.Name))
		}
		for k := range s.Data {
			if k == "" {
				return nil, fmt.Errorf("Secret %s/%s has an empty Data key", red(sc, s.Namespace), red(sc, s.Name))
			}
		}
		k := [2]string{s.Namespace, s.Name}
		if seen[k] {
			return nil, fmt.Errorf("two Secrets share the name %s/%s", red(sc, s.Namespace), red(sc, s.Name))
		}
		seen[k] = true
	}

	order := make([]int, len(secrets))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		x, y := secrets[order[a]], secrets[order[b]]
		if x.Namespace != y.Namespace {
			return x.Namespace < y.Namespace
		}
		return x.Name < y.Name
	})

	var found []withheldRef
	for _, i := range order {
		s := secrets[i]
		ns, nm := red(sc, s.Namespace), red(sc, s.Name)
		if ns != s.Namespace || nm != s.Name {
			return nil, &EmbeddedKeyError{Place: ns + "/" + nm}
		}
		base := ns + "/" + nm + "/"
		for _, k := range sortedKeys(s.Data) {
			v := s.Data[k]
			place := base + red(sc, k)
			if red(sc, k) != k {
				return nil, &EmbeddedKeyError{Place: place}
			}
			t := bytes.TrimSpace(v)
			if len(t) == hex.EncodedLen(32) && strings.EqualFold(string(t), lower) {
				form := ""
				switch string(t) {
				case lower:
					form = formHexLower
				case upper:
					form = formHexUpper
				default:
					// Recording the case pattern would leak which positions are letters.
					return nil, &EmbeddedKeyError{Place: place,
						note: "the key cannot be withheld exactly in mixed case; store it in one case"}
				}
				off := bytes.Index(v, t)
				p := WithheldPlace{Namespace: s.Namespace, Secret: s.Name, Key: k, Form: form}
				if off > 0 {
					p.Prefix = append([]byte(nil), v[:off]...)
				}
				if end := off + len(t); end < len(v) {
					p.Suffix = append([]byte(nil), v[end:]...)
				}
				found = append(found, withheldRef{p, i})
				continue
			}
			if sc.contains(v) {
				return nil, &EmbeddedKeyError{Place: place}
			}
		}
		for _, n := range sortedStringKeys(s.Annotations) {
			if sc.contains([]byte(n)) || sc.contains([]byte(s.Annotations[n])) {
				return nil, &EmbeddedKeyError{Place: base + "annotation:" + red(sc, n)}
			}
		}
		for _, n := range sortedStringKeys(s.Labels) {
			if sc.contains([]byte(n)) || sc.contains([]byte(s.Labels[n])) {
				return nil, &EmbeddedKeyError{Place: base + "label:" + red(sc, n)}
			}
		}
	}
	// Objects are scanned in group, kind, namespace and name order, as the
	// Secrets are in theirs, so a run with copies in two objects always names
	// the same one, whatever order the caller listed them in.
	byName := slices.Clone(objects)
	slices.SortStableFunc(byName, func(a, b ObjectEntry) int {
		return cmp.Or(cmp.Compare(a.Group, b.Group), cmp.Compare(a.Kind, b.Kind),
			cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	for _, o := range byName {
		kind, ns, nm := red(sc, o.Kind), red(sc, o.Namespace), red(sc, o.Name)
		place := "object:" + kind + "/" + ns + "/" + nm
		if kind != o.Kind || ns != o.Namespace || nm != o.Name {
			return nil, &EmbeddedKeyError{Place: place}
		}
		hit, err := sc.containsTree(o.Object, 1)
		if err != nil {
			// err is errTreeTooDeep or errTreeNoJSON, both fixed texts.
			return nil, fmt.Errorf("%s cannot be scanned for the master key: %w", place, err)
		}
		if hit {
			return nil, &EmbeddedKeyError{Place: place}
		}
	}

	places := make([]WithheldPlace, 0, len(found))
	for _, f := range found {
		delete(secrets[f.idx].Data, f.place.Key)
		places = append(places, f.place)
	}
	sort.SliceStable(places, func(a, b int) bool {
		x, y := places[a], places[b]
		if x.Namespace != y.Namespace {
			return x.Namespace < y.Namespace
		}
		if x.Secret != y.Secret {
			return x.Secret < y.Secret
		}
		return x.Key < y.Key
	})
	return places, nil
}

// ReinsertMasterKey writes Prefix + the key in the form it was withheld in +
// Suffix back, so the value is byte-identical to the original. An error names
// the place, never the value.
func ReinsertMasterKey(secrets []SecretEntry, places []WithheldPlace, masterKeyHex string) error {
	raw, err := ParseMasterKey(masterKeyHex)
	if err != nil {
		return err
	}
	lower := hex.EncodeToString(raw)
	for _, p := range places {
		at := p.Namespace + "/" + p.Secret + "/" + p.Key
		if p.Namespace == "" || p.Secret == "" || p.Key == "" {
			return fmt.Errorf("withheld place %q names no complete Secret key", at)
		}
		var h string
		switch p.Form {
		case formHexLower:
			h = lower
		case formHexUpper:
			h = strings.ToUpper(lower)
		default:
			return fmt.Errorf("withheld place %s has unknown form %q", at, p.Form)
		}
		var s *SecretEntry
		for i := range secrets {
			if secrets[i].Namespace == p.Namespace && secrets[i].Name == p.Secret {
				s = &secrets[i]
				break
			}
		}
		if s == nil {
			return fmt.Errorf("withheld place %s: the Secret is not in the bundle", at)
		}
		if _, ok := s.Data[p.Key]; ok {
			return fmt.Errorf("withheld place %s: the key is already present", at)
		}
		if s.Data == nil {
			s.Data = map[string][]byte{}
		}
		v := make([]byte, 0, len(p.Prefix)+len(h)+len(p.Suffix))
		v = append(v, p.Prefix...)
		v = append(v, h...)
		v = append(v, p.Suffix...)
		s.Data[p.Key] = v
	}
	return nil
}

func sortedKeys(m map[string][]byte) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

func sortedStringKeys(m map[string]string) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}
