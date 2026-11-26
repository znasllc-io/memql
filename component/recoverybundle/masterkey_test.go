package recoverybundle

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// testKeyHex builds a synthetic key from a fixed byte pattern, never a real one.
func testKeyHex() string {
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = byte(i*7 + 0xAB)
	}
	return hex.EncodeToString(raw)
}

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

// An object's strings are scanned as decoded text, so a newline inside a
// wrapped base64 (the .env or Helm-values case) cannot hide it, including when
// a wrapped line starts with "n" (which JSON-escape stripping once confused
// with a backslash-n escape).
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
	for _, enc := range encs {
		// One line break at every position, so some line starts with "n".
		for p := 1; p < len(enc); p++ {
			v := enc[:p] + "\n" + enc[p:]
			if enc[p] == 'n' {
				sawN = true
			}
			o := ObjectEntry{Kind: "K", Namespace: "n", Name: "o", Object: map[string]any{"env": v}}
			_, err := WithholdMasterKey(k, nil, []ObjectEntry{o})
			if ok, right := isEmbedded(err, "object:K/n/o"); !ok || !right {
				t.Fatalf("break at %d: not caught", p)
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
