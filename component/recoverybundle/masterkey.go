package recoverybundle

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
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
// that core, whatever surrounds it. Cores are case-sensitive.
//
// Line-wrapped copies (GNU base64 at 76 columns, PEM at 64, xxd -p at 60) are
// caught by also searching a copy of the haystack with ASCII whitespace
// removed, for hex and cores; the raw-bytes search stays on the original.
// Accepted limits, not searched: nested encodings (base64 of base64), base64
// of mixed-case hex, and colon-separated hex.
type keyScanner struct {
	lowerHex []byte
	raw      []byte
	cores    [][]byte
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
			s.cores = append(s.cores,
				[]byte(base64.RawStdEncoding.EncodeToString(core)),
				[]byte(base64.RawURLEncoding.EncodeToString(core)))
		}
	}
	return s, nil
}

func (s *keyScanner) contains(h []byte) bool {
	if len(h) == 0 {
		return false
	}
	if bytes.Contains(h, s.raw) {
		return true
	}
	if s.containsText(h) {
		return true
	}
	// A byte loop, not bytes.Map: Map rewrites every invalid UTF-8 byte as the
	// 3-byte U+FFFD, which would corrupt non-UTF-8 data and make any length
	// comparison unreliable. The stripped copy is searched whenever it differs.
	stripped := make([]byte, 0, len(h))
	for _, b := range h {
		switch b {
		case ' ', '\t', '\r', '\n':
		default:
			stripped = append(stripped, b)
		}
	}
	return len(stripped) != len(h) && s.containsText(stripped)
}

// containsTree scans a decoded object: every map key and every string (and
// json.Number text) with the same scanner as a Data value, so no JSON escaping
// sits between the scanner and what the object actually holds.
func (s *keyScanner) containsTree(v any) (bool, error) {
	switch x := v.(type) {
	case nil, bool:
		return false, nil
	case string:
		return s.contains([]byte(x)), nil
	case json.Number:
		return s.contains([]byte(x.String())), nil
	case map[string]any:
		for k, e := range x {
			if s.contains([]byte(k)) {
				return true, nil
			}
			if hit, err := s.containsTree(e); hit || err != nil {
				return hit, err
			}
		}
		return false, nil
	case []any:
		for _, e := range x {
			if hit, err := s.containsTree(e); hit || err != nil {
				return hit, err
			}
		}
		return false, nil
	default:
		// Any other Go type (typed slices and maps, numbers): scan its JSON.
		b, err := json.Marshal(x)
		if err != nil {
			return false, err
		}
		return s.contains(b), nil
	}
}

func (s *keyScanner) containsText(h []byte) bool {
	if bytes.Contains(bytes.ToLower(h), s.lowerHex) {
		return true
	}
	for _, c := range s.cores {
		if bytes.Contains(h, c) {
			return true
		}
	}
	return false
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
// label, an annotation, a whole value in a non-hex form, or an object's JSON)
// returns an *EmbeddedKeyError naming the first location in the same order.
// Place shapes (a component that itself holds key material is replaced by
// "<redacted: contains the master key>"): <ns>/<secret> for a Secret's name,
// <ns>/<secret>/<key>, <ns>/<secret>/annotation:<name>,
// <ns>/<secret>/label:<name>, and object:<Kind>/<ns>/<name>.
//
// Names are scanned too (Secret, Data key, label and annotation keys, object
// kind, namespace and name), and every scan also searches a whitespace-stripped
// copy so line-wrapped encodings are caught. Two Secrets with one (namespace,
// name), a Secret with an empty namespace or name, or an empty Data key are
// refused, because ReinsertMasterKey could not restore such a place. It scans
// first and mutates last, so an error leaves every input unchanged.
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
	for _, o := range objects {
		place := "object:" + red(sc, o.Kind) + "/" + red(sc, o.Namespace) + "/" + red(sc, o.Name)
		hit, err := sc.containsTree(o.Object)
		if err != nil {
			return nil, fmt.Errorf("%s cannot be scanned for the master key: %w", place, err)
		}
		if hit || place != "object:"+o.Kind+"/"+o.Namespace+"/"+o.Name {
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
