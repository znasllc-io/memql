package recoverybundle

import (
	"bytes"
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
		t.Fatal(err)
	}
	if _, ok := s[0].Data["MEMQL_MASTER_KEY"]; ok {
		t.Fatal("value not removed")
	}
	want := []WithheldPlace{{Namespace: "ns", Secret: "s", Key: "MEMQL_MASTER_KEY", Form: "hex-lower"}}
	if !reflect.DeepEqual(places, want) {
		t.Fatalf("places = %+v", places)
	}
}

func TestWithholdKeepsSurroundingWhitespace(t *testing.T) {
	k := testKeyHex()
	orig := []byte(" " + k + "\n")
	s := []SecretEntry{secretWith("ns", "s", "k", append([]byte(nil), orig...))}
	places, err := WithholdMasterKey(k, s, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(places[0].Prefix) != " " || string(places[0].Suffix) != "\n" {
		t.Fatalf("prefix/suffix = %q %q", places[0].Prefix, places[0].Suffix)
	}
	if err := ReinsertMasterKey(s, places, k); err != nil {
		t.Fatal(err)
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
				t.Fatalf("form %d %s: err = %v", i, name, err)
			}
			if ek.Place != c.loc {
				t.Fatalf("form %d %s: place = %q", i, name, ek.Place)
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
		t.Fatalf("err = %v", err)
	}
}

func TestMixedCaseWholeValueIsRefused(t *testing.T) {
	k := testKeyHex()
	mixed := strings.ToUpper(k[:10]) + k[10:]
	s := []SecretEntry{secretWith("ns", "s", "k", []byte(mixed))}
	_, err := WithholdMasterKey(k, s, nil)
	var ek *EmbeddedKeyError
	if !errors.As(err, &ek) || ek.Place != "ns/s/k" {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), "mixed case") {
		t.Fatalf("message = %q", err.Error())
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
		t.Fatal(err)
	}
	if len(places) != 2 || places[0].Namespace != "a" || places[1].Namespace != "z" {
		t.Fatalf("places = %+v", places)
	}
}

func TestUpperCaseHexWholeValueRoundTrips(t *testing.T) {
	k := testKeyHex()
	orig := []byte(strings.ToUpper(k) + "\r\n")
	s := []SecretEntry{secretWith("ns", "s", "k", append([]byte(nil), orig...))}
	places, err := WithholdMasterKey(k, s, nil)
	if err != nil {
		t.Fatal(err)
	}
	if places[0].Form != "hex-upper" {
		t.Fatalf("form = %q", places[0].Form)
	}
	if err := ReinsertMasterKey(s, places, k); err != nil {
		t.Fatal(err)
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
		t.Fatalf("places=%v err=%v", places, err)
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
		t.Fatalf("err = %v", err)
	}
	if err := ReinsertMasterKey(nil, nil, "nothex"); err == nil {
		t.Fatal("bad key accepted")
	}
}
