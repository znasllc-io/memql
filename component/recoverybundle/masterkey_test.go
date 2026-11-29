package recoverybundle

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// keyHexFrom builds a synthetic key, never a real one: raw byte i is
// seed + 7*i, so a test can choose the key's first base64 character.
func keyHexFrom(seed byte) string {
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = seed + byte(i*7)
	}
	return hex.EncodeToString(raw)
}

// testKeyHex builds a synthetic key from a fixed byte pattern, never a real one.
func testKeyHex() string { return keyHexFrom(0xAB) }

func secretWith(ns, name, key string, v []byte) SecretEntry {
	return SecretEntry{Namespace: ns, Name: name, Data: map[string][]byte{key: v}}
}

func TestWithholdWholeValue(t *testing.T) {
	k := testKeyHex()
	s := []SecretEntry{secretWith("ns", "s", "MEMQL_MASTER_KEY", []byte(k))}
	places, err := WithholdMasterKey(k, s, nil)
	if err != nil {
		t.Fatal("unexpected error (text withheld: it may hold key material)")
	}
	if _, ok := s[0].Data["MEMQL_MASTER_KEY"]; ok {
		t.Fatal("value not removed")
	}
	want := []WithheldPlace{{Namespace: "ns", Secret: "s", Key: "MEMQL_MASTER_KEY", Form: "hex-lower"}}
	if !reflect.DeepEqual(places, want) {
		t.Fatal("places differ from the expected single hex-lower place")
	}
}

func TestWithholdKeepsSurroundingWhitespace(t *testing.T) {
	k := testKeyHex()
	orig := []byte(" " + k + "\n")
	s := []SecretEntry{secretWith("ns", "s", "k", append([]byte(nil), orig...))}
	places, err := WithholdMasterKey(k, s, nil)
	if err != nil {
		t.Fatal("unexpected error (text withheld: it may hold key material)")
	}
	if string(places[0].Prefix) != " " || string(places[0].Suffix) != "\n" {
		t.Fatal("prefix or suffix is not the surrounding whitespace")
	}
	if err := ReinsertMasterKey(s, places, k); err != nil {
		t.Fatal("unexpected error (text withheld: it may hold key material)")
	}
	if !bytes.Equal(s[0].Data["k"], orig) {
		t.Fatal("not byte-identical after reinsert")
	}
}

func TestEmbeddedKeyStopsTheRun(t *testing.T) {
	k := testKeyHex()
	forms, err := KeyForms(k)
	if err != nil {
		t.Fatal(err)
	}
	if len(forms) != 9 {
		t.Fatalf("forms = %d", len(forms))
	}
	for i, f := range forms {
		emb := "prefix-" + string(f) + "-suffix"
		cases := map[string]struct {
			s   SecretEntry
			o   ObjectEntry
			loc string
		}{
			"value": {s: secretWith("ns", "s", "k", []byte(emb)), loc: "ns/s/k"},
			"annotation": {s: SecretEntry{Namespace: "ns", Name: "s", Annotations: map[string]string{"a": emb}},
				loc: "ns/s/annotation:a"},
			"label": {s: SecretEntry{Namespace: "ns", Name: "s", Labels: map[string]string{"l": emb}},
				loc: "ns/s/label:l"},
			"object": {o: ObjectEntry{Kind: "Cert", Namespace: "ns", Name: "n",
				Object: map[string]any{"spec": map[string]any{"x": emb}}}, loc: "object:Cert/ns/n"},
		}
		for name, c := range cases {
			// Raw bytes are not valid in a JSON string or label unchanged; only
			// the value case can carry them verbatim.
			if i == 0 && name != "value" {
				continue
			}
			var secrets []SecretEntry
			var objs []ObjectEntry
			if c.o.Kind != "" {
				objs = []ObjectEntry{c.o}
			} else {
				secrets = []SecretEntry{c.s}
			}
			_, err := WithholdMasterKey(k, secrets, objs)
			var ek *EmbeddedKeyError
			if !errors.As(err, &ek) {
				t.Fatalf("form %d %s: not an EmbeddedKeyError (err nil: %v)", i, name, err == nil)
			}
			if ek.Place != c.loc {
				t.Fatalf("form %d %s: wrong place", i, name)
			}
			for _, g := range forms {
				if bytes.Contains([]byte(err.Error()), g) {
					t.Fatalf("form %d %s: message holds a key form", i, name)
				}
			}
		}
	}
}

func TestMixedCaseCopyInsideLongerValueIsCaught(t *testing.T) {
	k := testKeyHex()
	mixed := strings.ToUpper(k[:10]) + k[10:]
	_, err := WithholdMasterKey(k, []SecretEntry{secretWith("ns", "s", "k", []byte("x"+mixed+"y"))}, nil)
	var ek *EmbeddedKeyError
	if !errors.As(err, &ek) {
		t.Fatalf("not an EmbeddedKeyError (err nil: %v)", err == nil)
	}
}

func TestMixedCaseWholeValueIsRefused(t *testing.T) {
	k := testKeyHex()
	mixed := strings.ToUpper(k[:10]) + k[10:]
	s := []SecretEntry{secretWith("ns", "s", "k", []byte(mixed))}
	_, err := WithholdMasterKey(k, s, nil)
	var ek *EmbeddedKeyError
	if !errors.As(err, &ek) || ek.Place != "ns/s/k" {
		t.Fatal("not an EmbeddedKeyError naming ns/s/k")
	}
	if !strings.Contains(err.Error(), "mixed case") {
		t.Fatal("message does not say mixed case")
	}
	if _, ok := s[0].Data["k"]; !ok {
		t.Fatal("input mutated on error")
	}
}

func TestErrorLeavesEveryInputUnchanged(t *testing.T) {
	k := testKeyHex()
	s := []SecretEntry{
		secretWith("a", "s", "k", []byte(k)),
		secretWith("b", "s", "k", []byte("x"+k)),
	}
	if _, err := WithholdMasterKey(k, s, nil); err == nil {
		t.Fatal("want error")
	}
	if _, ok := s[0].Data["k"]; !ok {
		t.Fatal("first secret mutated despite error")
	}
}

func TestSecondWholeValueCopyIsWithheldToo(t *testing.T) {
	k := testKeyHex()
	s := []SecretEntry{
		secretWith("z", "s", "k", []byte(k)),
		secretWith("a", "s", "k", []byte(k)),
	}
	places, err := WithholdMasterKey(k, s, nil)
	if err != nil {
		t.Fatal("unexpected error (text withheld: it may hold key material)")
	}
	if len(places) != 2 || places[0].Namespace != "a" || places[1].Namespace != "z" {
		t.Fatal("places are not the two namespaces in order")
	}
}

func TestUpperCaseHexWholeValueRoundTrips(t *testing.T) {
	k := testKeyHex()
	orig := []byte(strings.ToUpper(k) + "\r\n")
	s := []SecretEntry{secretWith("ns", "s", "k", append([]byte(nil), orig...))}
	places, err := WithholdMasterKey(k, s, nil)
	if err != nil {
		t.Fatal("unexpected error (text withheld: it may hold key material)")
	}
	if places[0].Form != "hex-upper" {
		t.Fatalf("form = %q", places[0].Form)
	}
	if err := ReinsertMasterKey(s, places, k); err != nil {
		t.Fatal("unexpected error (text withheld: it may hold key material)")
	}
	if !bytes.Equal(s[0].Data["k"], orig) {
		t.Fatal("not byte-identical")
	}
}

func TestNoKeyNoPlaces(t *testing.T) {
	k := testKeyHex()
	s := []SecretEntry{secretWith("ns", "s", "k", []byte("other"))}
	places, err := WithholdMasterKey(k, s, []ObjectEntry{{Kind: "K", Object: map[string]any{"a": "b"}}})
	if err != nil || len(places) != 0 {
		t.Fatalf("places=%d err nil: %v", len(places), err == nil)
	}
	if string(s[0].Data["k"]) != "other" {
		t.Fatal("changed")
	}
}

func TestReinsertErrorsNameThePlace(t *testing.T) {
	k := testKeyHex()
	pl := []WithheldPlace{{Namespace: "ns", Secret: "gone", Key: "k", Form: "hex-lower"}}
	err := ReinsertMasterKey([]SecretEntry{secretWith("ns", "s", "k", nil)}, pl, k)
	if err == nil || !strings.Contains(err.Error(), "ns/gone/k") || strings.Contains(err.Error(), k) {
		t.Fatal("error missing, not naming ns/gone/k, or holding the key")
	}
	if err := ReinsertMasterKey(nil, nil, "nothex"); err == nil {
		t.Fatal("bad key accepted")
	}
}

func isEmbedded(err error, place string) (bool, bool) {
	var ek *EmbeddedKeyError
	if !errors.As(err, &ek) {
		return false, false
	}
	return true, place == "" || ek.Place == place
}

func TestBase64VariantsAreCaught(t *testing.T) {
	k := testKeyHex()
	raw, _ := hex.DecodeString(k)
	upper := strings.ToUpper(k)
	vals := map[string][]byte{
		"hex+LF":    []byte(k + "\n"),
		"hex+CRLF":  []byte(k + "\r\n"),
		"HEX+LF":    []byte(upper + "\n"),
		"space+hex": []byte(" " + k),
		"space+raw": append([]byte(" "), raw...),
		"raw+LF":    append(append([]byte(nil), raw...), '\n'),
		"hex":       []byte(k),
		"ab+hex":    []byte("ab" + k),
		"ab+raw":    append([]byte("ab"), raw...),
		"ab+raw+q":  append(append([]byte("ab"), raw...), '"'),
		"json":      []byte(`{"k":"` + k + `"}`),
		"line":      []byte("MEMQL_MASTER_KEY: " + k + "\n"),
	}
	encs := map[string]func([]byte) string{
		"std":    base64.StdEncoding.EncodeToString,
		"url":    base64.URLEncoding.EncodeToString,
		"rawstd": base64.RawStdEncoding.EncodeToString,
		"rawurl": base64.RawURLEncoding.EncodeToString,
	}
	sc, _ := newKeyScanner(k)
	for vn, v := range vals {
		for en, enc := range encs {
			e := enc(v)
			secs := map[string]SecretEntry{
				"ns/s/k":            secretWith("ns", "s", "k", []byte(e)),
				"ns/s/annotation:a": {Namespace: "ns", Name: "s", Annotations: map[string]string{"a": e}},
				"ns/s/label:l":      {Namespace: "ns", Name: "s", Labels: map[string]string{"l": e}},
			}
			for place, s := range secs {
				_, err := WithholdMasterKey(k, []SecretEntry{s}, nil)
				if ok, right := isEmbedded(err, place); !ok || !right {
					t.Fatalf("%s/%s at %s: not caught (err nil: %v)", vn, en, place, err == nil)
				}
				if err != nil && sc.contains([]byte(err.Error())) {
					t.Fatalf("%s/%s: message holds key material", vn, en)
				}
			}
			o := ObjectEntry{Kind: "K", Namespace: "n", Name: "o", Object: map[string]any{"data": map[string]any{"x": e}}}
			_, err := WithholdMasterKey(k, nil, []ObjectEntry{o})
			if ok, right := isEmbedded(err, "object:K/n/o"); !ok || !right {
				t.Fatalf("%s/%s in object: not caught", vn, en)
			}
		}
	}
}

func TestNamesHoldingTheKeyStopTheRun(t *testing.T) {
	k := testKeyHex()
	sc, _ := newKeyScanner(k)
	cases := map[string]struct {
		s []SecretEntry
		o []ObjectEntry
	}{
		"data key name":   {s: []SecretEntry{secretWith("ns", "s", k, []byte("v"))}},
		"secret name":     {s: []SecretEntry{secretWith("ns", k, "x", []byte("v"))}},
		"object name":     {o: []ObjectEntry{{Kind: "K", Namespace: "n", Name: k, Object: map[string]any{}}}},
		"core-only name":  {s: []SecretEntry{secretWith("ns", "s", string(sc.cores[0]), []byte("v"))}},
		"label name":      {s: []SecretEntry{{Namespace: "ns", Name: "s", Labels: map[string]string{k: "v"}}}},
		"annotation name": {s: []SecretEntry{{Namespace: "ns", Name: "s", Annotations: map[string]string{k: "v"}}}},
	}
	for n, c := range cases {
		_, err := WithholdMasterKey(k, c.s, c.o)
		if ok, _ := isEmbedded(err, ""); !ok {
			t.Fatalf("%s: not stopped", n)
		}
		if sc.contains([]byte(err.Error())) || !strings.Contains(err.Error(), redacted) {
			t.Fatalf("%s: message carries key material or lacks the redaction", n)
		}
	}
}

func TestDuplicateSecretNameIsRefused(t *testing.T) {
	k := testKeyHex()
	s := []SecretEntry{secretWith("ns", "s", "a", []byte(k)), secretWith("ns", "s", "b", []byte("x"))}
	_, err := WithholdMasterKey(k, s, nil)
	if err == nil || !strings.Contains(err.Error(), "ns/s") {
		t.Fatal("duplicate not refused naming ns/s")
	}
	if _, ok := s[0].Data["a"]; !ok {
		t.Fatal("mutated before refusing")
	}
}

func TestReinsertRefusals(t *testing.T) {
	k := testKeyHex()
	for _, p := range []WithheldPlace{
		{Namespace: "", Secret: "s", Key: "k", Form: "hex-lower"},
		{Namespace: "ns", Secret: "", Key: "k", Form: "hex-lower"},
		{Namespace: "ns", Secret: "s", Key: "", Form: "hex-lower"},
	} {
		if err := ReinsertMasterKey([]SecretEntry{secretWith("ns", "s", "x", nil)}, []WithheldPlace{p}, k); err == nil {
			t.Fatalf("incomplete place %q/%q/%q accepted", p.Namespace, p.Secret, p.Key)
		}
	}
	if err := ReinsertMasterKey([]SecretEntry{secretWith("ns", "s", "k", []byte("v"))},
		[]WithheldPlace{{Namespace: "ns", Secret: "s", Key: "k", Form: "hex-lower"}}, k); err == nil ||
		!strings.Contains(err.Error(), "already present") {
		t.Fatal("already-present key not refused")
	}
	if err := ReinsertMasterKey([]SecretEntry{secretWith("ns", "s", "x", nil)},
		[]WithheldPlace{{Namespace: "ns", Secret: "s", Key: "k", Form: "base64"}}, k); err == nil ||
		!strings.Contains(err.Error(), "unknown form") {
		t.Fatal("unknown form not refused")
	}
}

func wrap(s string, n int) string {
	var b strings.Builder
	for i := 0; i < len(s); i += n {
		end := i + n
		if end > len(s) {
			end = len(s)
		}
		b.WriteString(s[i:end])
		b.WriteByte('\n')
	}
	return b.String()
}

func TestLineWrappedSpellingsAreCaught(t *testing.T) {
	k := testKeyHex()
	raw, _ := hex.DecodeString(k)
	sc, _ := newKeyScanner(k)
	vals := map[string]string{
		"std(hex)@76": wrap(base64.StdEncoding.EncodeToString([]byte(k)), 76),
		"std(hex)@64": wrap(base64.StdEncoding.EncodeToString([]byte(k)), 64),
		"std(raw)@76": wrap(base64.StdEncoding.EncodeToString(raw), 76),
		"std(raw)@64": wrap(base64.StdEncoding.EncodeToString(raw), 64),
		"hex@60":      wrap(k, 60),
		"hex@16":      wrap(k, 16),
		"std(raw)@10": wrap(base64.StdEncoding.EncodeToString(raw), 10),
	}
	for n, v := range vals {
		secs := map[string]SecretEntry{
			"ns/s/k":            secretWith("ns", "s", "k", []byte(v)),
			"ns/s/annotation:a": {Namespace: "ns", Name: "s", Annotations: map[string]string{"a": v}},
		}
		for place, s := range secs {
			_, err := WithholdMasterKey(k, []SecretEntry{s}, nil)
			if ok, right := isEmbedded(err, place); !ok || !right {
				t.Fatalf("%s at %s: not caught", n, place)
			}
			if sc.contains([]byte(err.Error())) {
				t.Fatalf("%s: message holds key material", n)
			}
		}
		o := ObjectEntry{Kind: "K", Namespace: "n", Name: "o", Object: map[string]any{"x": v}}
		_, err := WithholdMasterKey(k, nil, []ObjectEntry{o})
		if ok, right := isEmbedded(err, "object:K/n/o"); !ok || !right {
			t.Fatalf("%s in object: not caught", n)
		}
	}
}

func TestEmptyNamesAreRefusedAtSealTime(t *testing.T) {
	k := testKeyHex()
	for n, s := range map[string]SecretEntry{
		"empty namespace": secretWith("", "s", "k", []byte(k)),
		"empty name":      secretWith("ns", "", "k", []byte(k)),
		"empty key":       secretWith("ns", "s", "", []byte(k)),
	} {
		in := []SecretEntry{s}
		if _, err := WithholdMasterKey(k, in, nil); err == nil {
			t.Fatalf("%s: accepted", n)
		}
		if len(in[0].Data) != 1 {
			t.Fatalf("%s: mutated", n)
		}
	}
}

func TestReinsertEmptyNamespaceOrSecretIsRefusedByEmptiness(t *testing.T) {
	k := testKeyHex()
	for n, c := range map[string]struct {
		s SecretEntry
		p WithheldPlace
	}{
		"empty namespace": {secretWith("", "s", "x", nil), WithheldPlace{Namespace: "", Secret: "s", Key: "k", Form: "hex-lower"}},
		"empty secret":    {secretWith("ns", "", "x", nil), WithheldPlace{Namespace: "ns", Secret: "", Key: "k", Form: "hex-lower"}},
	} {
		err := ReinsertMasterKey([]SecretEntry{c.s}, []WithheldPlace{c.p}, k)
		if err == nil || !strings.Contains(err.Error(), "no complete Secret key") {
			t.Fatalf("%s: not refused for emptiness", n)
		}
	}
}

func wrapSep(s string, n int, sep string) string {
	var parts []string
	for i := 0; i < len(s); i += n {
		end := i + n
		if end > len(s) {
			end = len(s)
		}
		parts = append(parts, s[i:end])
	}
	return strings.Join(parts, sep)
}

func TestNonUTF8WrappedCopiesAreCaught(t *testing.T) {
	k := testKeyHex()
	raw, _ := hex.DecodeString(k)
	std := func(b []byte) string { return base64.StdEncoding.EncodeToString(b) }
	vals := map[string]string{
		"ff+hex@60":        "\xff" + wrap(k, 60),
		"ff+std(hex)@64":   "\xff" + wrap(std([]byte(k)), 64),
		"fffe+std(raw)@11": "\xff\xfe" + wrap(std(raw), 11),
		"latin1+hex@32":    "caf\xe9 cr\xe8me " + wrap(k, 32),
	}
	for n, v := range vals {
		_, err := WithholdMasterKey(k, []SecretEntry{secretWith("ns", "s", "k", []byte(v))}, nil)
		if ok, right := isEmbedded(err, "ns/s/k"); !ok || !right {
			t.Fatalf("%s: not caught", n)
		}
	}
}

func TestWrappingSeparators(t *testing.T) {
	k := testKeyHex()
	raw, _ := hex.DecodeString(k)
	for sn, sep := range map[string]string{"CRLF": "\r\n", "tab": "\t", "space": " ", "LF": "\n"} {
		for vn, v := range map[string]string{
			"hex":      wrapSep(k, 20, sep),
			"std(hex)": wrapSep(base64.StdEncoding.EncodeToString([]byte(k)), 20, sep),
			"std(raw)": wrapSep(base64.StdEncoding.EncodeToString(raw), 20, sep),
		} {
			_, err := WithholdMasterKey(k, []SecretEntry{secretWith("ns", "s", "k", []byte(v))}, nil)
			if ok, right := isEmbedded(err, "ns/s/k"); !ok || !right {
				t.Fatalf("%s %s: not caught", sn, vn)
			}
		}
	}
}

// An object's strings are scanned as decoded text, so a single line break at
// any position of a base64 cannot hide it, and neither can the text escape \n
// or \r\n (two or four characters, not a line break), including where the next
// line starts with "n" (which JSON-escape stripping once confused with a
// backslash-n escape). Whole spellings wrapped with text escapes, as a .env
// file or a Helm values string holds them, are TestTextEscapedWrappingIsCaught.
func TestObjectStringsWithEmbeddedNewlines(t *testing.T) {
	k := testKeyHex()
	raw, _ := hex.DecodeString(k)
	sawN := false
	var encs []string
	for i := 0; i < 6; i++ {
		pad := strings.Repeat("x", i)
		encs = append(encs,
			base64.StdEncoding.EncodeToString([]byte(pad+k)),
			base64.StdEncoding.EncodeToString(append([]byte(pad), raw...)))
	}
	for _, sep := range []string{"\n", `\n`, `\r\n`} {
		for _, enc := range encs {
			// One break at every position, so some line starts with "n".
			for p := 1; p < len(enc); p++ {
				v := enc[:p] + sep + enc[p:]
				if enc[p] == 'n' {
					sawN = true
				}
				o := ObjectEntry{Kind: "K", Namespace: "n", Name: "o", Object: map[string]any{"env": v}}
				_, err := WithholdMasterKey(k, nil, []ObjectEntry{o})
				if ok, right := isEmbedded(err, "object:K/n/o"); !ok || !right {
					t.Fatalf("%q at %d: not caught", sep, p)
				}
			}
		}
	}
	if !sawN {
		t.Fatal("no case started a wrapped line with n")
	}
}

func TestPrePassMessagesRedactTheKey(t *testing.T) {
	k := testKeyHex()
	sc, _ := newKeyScanner(k)
	for n, secs := range map[string][]SecretEntry{
		"empty name, key in namespace": {secretWith(k, "", "x", []byte("v"))},
		"empty namespace, key in name": {secretWith("", k, "x", []byte("v"))},
		"duplicate, key in both":       {secretWith(k, k, "x", []byte("v")), secretWith(k, k, "y", []byte("v"))},
		"empty key, key in namespace":  {secretWith(k, "s", "", []byte("v"))},
		"empty key, key in name":       {secretWith("ns", k, "", []byte("v"))},
	} {
		_, err := WithholdMasterKey(k, secs, nil)
		if err == nil {
			t.Fatalf("%s: accepted", n)
		}
		if sc.contains([]byte(err.Error())) || !strings.Contains(err.Error(), redacted) {
			t.Fatalf("%s: message carries key material or lacks the redaction", n)
		}
	}
}

// requireStopsAtEachPlace puts v in a Data value, an annotation and an
// object's string field, and fails unless each stops the run naming that
// place with a message that holds no key material.
func requireStopsAtEachPlace(t *testing.T, k, name, v string) {
	t.Helper()
	sc, _ := newKeyScanner(k)
	for place, in := range map[string]struct {
		s []SecretEntry
		o []ObjectEntry
	}{
		"ns/s/k":            {s: []SecretEntry{secretWith("ns", "s", "k", []byte(v))}},
		"ns/s/annotation:a": {s: []SecretEntry{{Namespace: "ns", Name: "s", Annotations: map[string]string{"a": v}}}},
		"object:ConfigMap/ns/c": {o: []ObjectEntry{{Kind: "ConfigMap", Namespace: "ns", Name: "c",
			Object: map[string]any{"data": map[string]any{"app.env": v}}}}},
	} {
		_, err := WithholdMasterKey(k, in.s, in.o)
		if ok, right := isEmbedded(err, place); !ok || !right {
			t.Fatalf("%s at %s: not stopped naming that place (err nil: %v)", name, place, err == nil)
		}
		if sc.contains([]byte(err.Error())) {
			t.Fatalf("%s at %s: message holds key material", name, place)
		}
	}
}

// The TEXT \n (a backslash and the letter n, not a line break) is how a .env
// file, a JSON string held inside a value, or a double-quoted Helm values
// string wraps a multi-line secret. Lines shorter than a core hide the key
// from the plain and the whitespace-free searches.
func TestTextEscapedWrappingIsCaught(t *testing.T) {
	k := testKeyHex()
	raw, _ := hex.DecodeString(k)
	stdHex := base64.StdEncoding.EncodeToString([]byte(k))
	stdRaw := base64.StdEncoding.EncodeToString(raw)
	const lf, crlf, tab = `\n`, `\r\n`, `\t`
	for n, v := range map[string]string{
		"std(hex)@64":      wrapSep(stdHex, 64, lf) + lf,
		"std(hex)@76":      wrapSep(stdHex, 76, lf) + lf,
		"hex@60 (xxd -p)":  wrapSep(k, 60, lf) + lf,
		"HEX@60":           wrapSep(strings.ToUpper(k), 60, lf) + lf,
		"std(raw)@20":      wrapSep(stdRaw, 20, lf) + lf,
		"rawurl(raw)@20":   wrapSep(base64.RawURLEncoding.EncodeToString(raw), 20, lf),
		"std(hex)@64 CRLF": wrapSep(stdHex, 64, crlf) + crlf,
		"hex@16 tab":       wrapSep(k, 16, tab),
		".env PEM std(hex)@64": `KEY_PEM="-----BEGIN PRIVATE KEY-----` + lf + wrapSep(stdHex, 64, lf) + lf +
			`-----END PRIVATE KEY-----` + lf + `"` + "\n",
	} {
		requireStopsAtEachPlace(t, k, n, v)
	}
}

// A literal backslash written directly before a base64 that starts with n, r
// or t reads as an escape too, so removing the escapes takes the core's first
// character with it; the scan matches each core without its first character
// in that copy.
func TestBackslashBeforeTheCoreIsCaught(t *testing.T) {
	for _, c := range []struct {
		seed  byte
		first byte
	}{{0x9C, 'n'}, {0xAC, 'r'}, {0xB4, 't'}} {
		k := keyHexFrom(c.seed)
		raw, _ := hex.DecodeString(k)
		enc := base64.StdEncoding.EncodeToString(raw)
		if enc[0] != c.first {
			t.Fatalf("seed %#x: the encoding does not start with %c", c.seed, c.first)
		}
		requireStopsAtEachPlace(t, k, "after a backslash, starting "+string(c.first), `C:\`+wrapSep(enc, 20, `\n`))
	}
}

// JSON may write a slash as \/ (PHP's json_encode does by default), which
// splits a standard-alphabet base64 core at each slash.
func TestEscapedSlashIsCaught(t *testing.T) {
	k := testKeyHex()
	raw, _ := hex.DecodeString(k)
	enc := base64.StdEncoding.EncodeToString(raw)
	if !strings.Contains(enc[:40], "/") {
		t.Fatal("the test key's core has no slash")
	}
	requireStopsAtEachPlace(t, k, "escaped slash", `{"key":"`+strings.ReplaceAll(enc, "/", `\/`)+`"}`)
}

func TestObjectTreeWalkReachesEveryKeyAndString(t *testing.T) {
	k := testKeyHex()
	raw, _ := hex.DecodeString(k)
	podEnv, err := DecodeObject([]byte(`{"apiVersion":"apps/v1","kind":"Deployment","spec":{"template":{"spec":` +
		`{"containers":[{"name":"app","env":[{"name":"MEMQL_MASTER_KEY","value":"` + k + `"}]}]}}}}`))
	if err != nil {
		t.Fatal("the pod template fixture does not decode")
	}
	for n, obj := range map[string]map[string]any{
		"string in map>slice>map>slice": {"a": []any{map[string]any{"b": []any{"x", "pre-" + k + "-post"}}}},
		"map key in a slice":            {"items": []any{map[string]any{k: "v"}}},
		"line-wrapped deep map key":     {"a": []any{map[string]any{"b": map[string]any{wrap(k, 16): "v"}}}},
		"text-wrapped deep map key":     {"a": []any{map[string]any{"b": map[string]any{wrapSep(k, 16, `\n`): "v"}}}},
		"pod template env value":        podEnv,
		"json.Number text":              {"spec": map[string]any{"replicas": json.Number(k)}},
		"typed []string":                {"spec": map[string]any{"args": []string{"--key=" + k}}},
		"typed map key":                 {"spec": map[string]map[string]string{"x": {k: "v"}}},
		"typed []byte":                  {"spec": map[string]any{"blob": raw}},
		"typed []string, text-wrapped":  {"spec": map[string]any{"args": []string{wrapSep(k, 16, `\n`)}}},
	} {
		_, err := WithholdMasterKey(k, nil, []ObjectEntry{{Kind: "K", Namespace: "ns", Name: "o", Object: obj}})
		if ok, right := isEmbedded(err, "object:K/ns/o"); !ok || !right {
			t.Fatalf("%s: not stopped naming object:K/ns/o (err nil: %v)", n, err == nil)
		}
	}
}

// nestMaps returns n maps, each holding the next under "a"; the innermost
// holds leaf under "x".
func nestMaps(n int, leaf any) map[string]any {
	m := map[string]any{"x": leaf}
	for i := 1; i < n; i++ {
		m = map[string]any{"a": m}
	}
	return m
}

// nestMixed returns n containers, a map outermost and then lists and maps in
// turn; the innermost holds leaf.
func nestMixed(n int, leaf any) map[string]any {
	v := leaf
	for i := 1; i < n; i++ {
		if i%2 == 1 {
			v = []any{v}
		} else {
			v = map[string]any{"a": v}
		}
	}
	return map[string]any{"a": v}
}

// requireTooDeep fails unless obj refuses the run as nested too deep, naming
// its place without key material and before any Secret is changed.
func requireTooDeep(t *testing.T, name string, obj map[string]any) {
	t.Helper()
	k := testKeyHex()
	sc, _ := newKeyScanner(k)
	s := []SecretEntry{secretWith("ns", "s", "k", []byte(k))}
	_, err := WithholdMasterKey(k, s, []ObjectEntry{{Kind: "K", Namespace: "ns", Name: "o", Object: obj}})
	if !errors.Is(err, errTreeTooDeep) {
		t.Fatalf("%s: not refused as nested too deep (err nil: %v)", name, err == nil)
	}
	if !strings.Contains(err.Error(), "object:K/ns/o") || sc.contains([]byte(err.Error())) {
		t.Fatalf("%s: message does not name object:K/ns/o, or holds key material", name)
	}
	if _, ok := s[0].Data["k"]; !ok {
		t.Fatalf("%s: a Secret was changed before the refusal", name)
	}
}

func TestObjectNestingIsBounded(t *testing.T) {
	k := testKeyHex()
	for n, obj := range map[string]map[string]any{
		"maps":           nestMaps(maxTreeDepth, k),
		"maps and lists": nestMixed(maxTreeDepth, k),
	} {
		_, err := WithholdMasterKey(k, nil, []ObjectEntry{{Kind: "K", Namespace: "ns", Name: "o", Object: obj}})
		if ok, right := isEmbedded(err, "object:K/ns/o"); !ok || !right {
			t.Fatalf("%s at the limit: the key is not found", n)
		}
	}
	// One level past the limit the walk stops before it reaches the key.
	requireTooDeep(t, "maps, one level too deep", nestMaps(maxTreeDepth+1, k))
	requireTooDeep(t, "maps and lists, one level too deep", nestMixed(maxTreeDepth+1, k))
}

// A map or list that holds itself (code can build one, JSON cannot) ends the
// walk at the nesting limit instead of exhausting the stack.
func TestCyclicObjectIsRefused(t *testing.T) {
	self := map[string]any{}
	self["self"] = self
	list := []any{nil}
	list[0] = list
	requireTooDeep(t, "a map holding itself", self)
	requireTooDeep(t, "a list holding itself", map[string]any{"list": list})
}

// A marshal error can quote the value it failed on (an invalid json.Number is
// quoted whole), so a value with no JSON form is refused with a fixed message.
func TestUnencodableObjectValueIsRefusedWithoutItsText(t *testing.T) {
	k := testKeyHex()
	sc, _ := newKeyScanner(k)
	forms, _ := KeyForms(k)
	s := []SecretEntry{secretWith("ns", "s", "k", []byte(k))}
	obj := map[string]any{"spec": map[string]any{"ports": []json.Number{json.Number(k)}}}
	_, err := WithholdMasterKey(k, s, []ObjectEntry{{Kind: "K", Namespace: "ns", Name: "o", Object: obj}})
	if !errors.Is(err, errTreeNoJSON) {
		t.Fatalf("not refused as a value with no JSON form (err nil: %v)", err == nil)
	}
	msg := []byte(err.Error())
	if !bytes.Contains(msg, []byte("object:K/ns/o")) || sc.contains(msg) {
		t.Fatal("message does not name object:K/ns/o, or holds a key core")
	}
	for _, f := range forms {
		if bytes.Contains(msg, f) {
			t.Fatal("message holds a key form")
		}
	}
	if _, ok := s[0].Data["k"]; !ok {
		t.Fatal("a Secret was changed before the refusal")
	}
}

// Every whole-value copy is withheld and none is left behind: two keys of one
// Secret holding the key (one with a trailing newline) both lose their values
// and keep their exact whitespace in their places, and the Secret's other key
// is untouched. The raw bytes in an annotation or a label stop the run.
func TestWithholdLeavesNoCopyBehind(t *testing.T) {
	k := testKeyHex()
	s := []SecretEntry{{Namespace: "ns", Name: "s", Data: map[string][]byte{
		"A": []byte(k), "B": []byte(k + "\n"), "C": []byte("fx-other-value"),
	}}}
	places, err := WithholdMasterKey(k, s, nil)
	if err != nil {
		t.Fatal("unexpected error (text withheld: it may hold key material)")
	}
	if _, a := s[0].Data["A"]; a {
		t.Fatal("A still holds the key")
	}
	if _, b := s[0].Data["B"]; b {
		t.Fatal("B still holds the key")
	}
	if string(s[0].Data["C"]) != "fx-other-value" {
		t.Fatal("the Secret's other key changed")
	}
	if len(places) != 2 || places[0].Key != "A" || places[1].Key != "B" || len(places[0].Suffix) != 0 || string(places[1].Suffix) != "\n" {
		t.Fatal("the places are not A and B with their own whitespace")
	}
	raw, _ := hex.DecodeString(k)
	for place, in := range map[string]SecretEntry{
		"ns/s/annotation:a": {Namespace: "ns", Name: "s", Annotations: map[string]string{"a": "x" + string(raw) + "y"}},
		"ns/s/label:l":      {Namespace: "ns", Name: "s", Labels: map[string]string{"l": string(raw)}},
	} {
		if ok, right := isEmbedded(func() error { _, err := WithholdMasterKey(k, []SecretEntry{in}, nil); return err }(), place); !ok || !right {
			t.Errorf("the raw key at %s does not stop the run naming it", place)
		}
	}
}

// Copies in two objects name the same one whatever order the objects come in:
// the first by group, kind, namespace and name, as the Secrets are scanned.
func TestObjectsAreScannedInNameOrder(t *testing.T) {
	k := testKeyHex()
	a := ObjectEntry{Group: "apps", Kind: "Deployment", Namespace: "ns", Name: "a", Object: map[string]any{"k": k}}
	z := ObjectEntry{Group: "zz.example.test", Kind: "Thing", Namespace: "ns", Name: "z", Object: map[string]any{"k": k}}
	for _, order := range [][]ObjectEntry{{a, z}, {z, a}} {
		_, err := WithholdMasterKey(k, nil, order)
		if ok, right := isEmbedded(err, "object:Deployment/ns/a"); !ok || !right {
			t.Fatal("two copies are not reported at the first object by name")
		}
	}
}

// A copy wrapped with real line breaks AND with escapes written as text (a
// .env value holding a wrapped base64, one line of it re-wrapped) is caught
// only because the escapes are taken out of the copy that already lost its
// whitespace.
func TestRealAndTextLineBreaksTogetherAreCaught(t *testing.T) {
	k := testKeyHex()
	std := base64.StdEncoding.EncodeToString([]byte(k))
	var b strings.Builder
	for i := 0; i < len(std); i += 20 {
		end := min(i+20, len(std))
		b.WriteString(std[i:end])
		if (i/20)%2 == 0 {
			b.WriteString("\n")
		} else {
			b.WriteString(`\n`)
		}
	}
	requireStopsAtEachPlace(t, k, "std(hex)@20 with real and text breaks", b.String())
}

// A typed value (code-built; no decoder makes one) is walked at the level it
// sits at, so the nesting limit means the same for it as for a decoded tree: a
// typed map at the limit is walked, one level deeper is refused.
func TestTypedValuesAreWalkedAtTheirOwnLevel(t *testing.T) {
	k := testKeyHex()
	sc, err := newKeyScanner(k)
	if err != nil {
		t.Fatal(err)
	}
	wrap := func(levels int) any {
		var v any = map[string]string{"k": k}
		for i := 1; i < levels; i++ {
			v = []any{v}
		}
		return v
	}
	if hit, err := sc.containsTree(wrap(maxTreeDepth), 1); err != nil || !hit {
		t.Fatalf("a typed map at level %d: hit %v, error %v; want the key found", maxTreeDepth, hit, err)
	}
	if _, err := sc.containsTree(wrap(maxTreeDepth+1), 1); !errors.Is(err, errTreeTooDeep) {
		t.Fatalf("a typed map at level %d: %v, want errTreeTooDeep", maxTreeDepth+1, err)
	}
}
