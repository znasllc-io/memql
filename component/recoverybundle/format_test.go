package recoverybundle

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/backup"
)

// testKey is built from a fixed byte pattern, never a real key.
func testKey(seed byte) string {
	b := make([]byte, 32)
	for i := range b {
		b[i] = seed + byte(i)
	}
	const hexd = "0123456789abcdef"
	var sb strings.Builder
	for _, c := range b {
		sb.WriteByte(hexd[c>>4])
		sb.WriteByte(hexd[c&0xf])
	}
	return sb.String()
}

var testNow = time.Date(2026, 11, 25, 3, 10, 0, 0, time.UTC)

// mustSeal is Seal for a test that needs a file and its header: a Seal error
// is the test's failure, never ignored.
func mustSeal(t *testing.T, key string, payload []byte) ([]byte, Header) {
	t.Helper()
	file, h, err := Seal(key, payload, testNow)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	return file, h
}

func headerLine(t *testing.T, file []byte) (start, end int) {
	t.Helper()
	start = len(Magic)
	end = start + bytes.IndexByte(file[start:], '\n')
	if end < start {
		t.Fatal("no header line")
	}
	return start, end
}

func TestSealOpenRoundTrip(t *testing.T) {
	k := testKey(1)
	p := []byte(`{"secrets":["synthetic"]}`)
	file, h, err := Seal(k, p, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if h.KeyFingerprint != backup.KeyFingerprint(k) {
		t.Fatalf("fingerprint %q", h.KeyFingerprint)
	}
	oh, got, err := Open(file, k)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, p) {
		t.Fatal("payload differs")
	}
	if oh.KeyFingerprint != h.KeyFingerprint || !oh.CreatedAt.Equal(testNow) {
		t.Fatalf("header differs: %+v", oh)
	}
	// A trailing newline on a stored key is common and must not matter.
	if _, _, err := Open(file, k+"\n"); err != nil {
		t.Fatalf("whitespace key: %v", err)
	}
}

func TestSealedFileStartsWithMagicAndOneHeaderLine(t *testing.T) {
	file, _, err := Seal(testKey(1), []byte("x"), testNow)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(file, []byte(Magic)) {
		t.Fatal("no magic")
	}
	s, e := headerLine(t, file)
	var raw struct {
		KDF struct {
			Name string `json:"name"`
			Salt []byte `json:"salt"`
			Info string `json:"info"`
		} `json:"kdf"`
		AEAD struct {
			Name  string `json:"name"`
			Nonce []byte `json:"nonce"`
		} `json:"aead"`
		Compression string `json:"compression"`
	}
	if err := json.Unmarshal(file[s:e], &raw); err != nil {
		t.Fatal(err)
	}
	if raw.KDF.Name != "HKDF-SHA256" || raw.KDF.Info != HKDFInfo || len(raw.KDF.Salt) != 32 ||
		raw.AEAD.Name != "AES-256-GCM" || len(raw.AEAD.Nonce) != 12 || raw.Compression != "gzip" {
		t.Fatalf("header: %s", file[s:e])
	}
}

func TestTwoSealsOfOnePayloadDiffer(t *testing.T) {
	k := testKey(1)
	a, ha := mustSeal(t, k, []byte("same"))
	b, hb := mustSeal(t, k, []byte("same"))
	if bytes.Equal(ha.KDF.Salt, hb.KDF.Salt) || bytes.Equal(ha.AEAD.Nonce, hb.AEAD.Nonce) {
		t.Fatal("salt or nonce reused")
	}
	_, ea := headerLine(t, a)
	_, eb := headerLine(t, b)
	if bytes.Equal(a[ea:], b[eb:]) {
		t.Fatal("ciphertext identical")
	}
}

// A wrong key is named as that, with the header it was compared against, so
// the caller can say which key the bundle needs.
func TestOpenWithAnotherKeyIsErrWrongKey(t *testing.T) {
	file, sealed := mustSeal(t, testKey(1), []byte("x"))
	h, got, err := Open(file, testKey(2))
	if !errors.Is(err, ErrWrongKey) {
		t.Fatalf("err = %v", err)
	}
	if got != nil {
		t.Fatal("plaintext returned")
	}
	if h.KeyFingerprint != sealed.KeyFingerprint || h.KeyFingerprint != backup.KeyFingerprint(testKey(1)) {
		t.Fatalf("the header returned with ErrWrongKey names %q, want the sealing key's %q", h.KeyFingerprint, sealed.KeyFingerprint)
	}
}

func TestAnyChangedByteIsErrTampered(t *testing.T) {
	k := testKey(1)
	file, _ := mustSeal(t, k, []byte("some payload worth sealing"))
	s, e := headerLine(t, file)

	// Line 1: a magic change may read as not-a-bundle.
	m := append([]byte(nil), file...)
	m[3] ^= 0x01
	if _, _, err := Open(m, k); !errors.Is(err, ErrNotABundle) && !errors.Is(err, ErrTampered) {
		t.Fatalf("magic flip: %v", err)
	}

	// Header: change a digit of createdAt, keeping the JSON valid.
	h := append([]byte(nil), file...)
	i := s + bytes.Index(file[s:e], []byte("2026"))
	h[i+3] = '7'
	if _, _, err := Open(h, k); !errors.Is(err, ErrTampered) {
		t.Fatalf("header flip: %v", err)
	}

	// The tag: the last 16 bytes.
	c := append([]byte(nil), file...)
	c[len(c)-1] ^= 0x01
	if _, _, err := Open(c, k); !errors.Is(err, ErrTampered) {
		t.Fatalf("tag flip: %v", err)
	}

	// The ciphertext itself: its first byte, ahead of the tag.
	b := append([]byte(nil), file...)
	b[e+1] ^= 0x01
	if _, _, err := Open(b, k); !errors.Is(err, ErrTampered) {
		t.Fatalf("ciphertext flip: %v", err)
	}
}

// The header limit is inclusive: a header line of exactly MaxHeaderBytes reads,
// and one byte more is refused as too large before anything else is read.
func TestHeaderOfExactlyTheLimitIsAccepted(t *testing.T) {
	file, _ := mustSeal(t, testKey(1), []byte("x"))
	s, e := headerLine(t, file)
	line := file[s:e]
	padded := func(n int) []byte {
		// An unknown field pads the line to n bytes; the header ignores it.
		pad := n - len(line) - len(`,"pad":""`)
		if pad < 0 {
			t.Fatalf("the header is already %d bytes", len(line))
		}
		l := append(append([]byte(nil), line[:len(line)-1]...), []byte(`,"pad":"`+strings.Repeat("a", pad)+`"}`)...)
		if len(l) != n {
			t.Fatalf("padded to %d bytes, want %d", len(l), n)
		}
		return append(append(append([]byte(Magic), l...), '\n'), file[e+1:]...)
	}
	h, err := ReadHeader(padded(MaxHeaderBytes))
	if err != nil {
		t.Fatalf("a header of exactly %d bytes: %v", MaxHeaderBytes, err)
	}
	if h.KeyFingerprint != backup.KeyFingerprint(testKey(1)) {
		t.Fatal("the padded header did not read as itself")
	}
	if _, err := ReadHeader(padded(MaxHeaderBytes + 1)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("a header of %d bytes: %v, want ErrTooLarge", MaxHeaderBytes+1, err)
	}
}

// A header that is JSON with a field of the wrong type is not a bundle, and
// says so as that rather than as "not JSON"; neither message quotes the line.
func TestHeaderWithAMistypedFieldIsNotABundle(t *testing.T) {
	file, _ := mustSeal(t, testKey(1), []byte("x"))
	_, e := headerLine(t, file)
	for _, tc := range []struct{ name, line, says string }{
		{"not JSON", `{"createdAt":`, "header is not JSON"},
		{"a salt that is not base64", `{"kdf":{"name":"HKDF-SHA256","salt":"fx-not-base64!"}}`, "wrong type or encoding"},
		{"a time that is not one", `{"createdAt":"fx-not-a-time"}`, "wrong type or encoding"},
	} {
		f := append(append(append([]byte(Magic), tc.line...), '\n'), file[e+1:]...)
		_, err := ReadHeader(f)
		if !errors.Is(err, ErrNotABundle) || !strings.Contains(err.Error(), tc.says) || strings.Contains(err.Error(), "fx-") {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestTruncatedFileIsRefused(t *testing.T) {
	k := testKey(1)
	file, _ := mustSeal(t, k, []byte("payload"))
	_, e := headerLine(t, file)
	for _, n := range []int{0, 5, len(Magic), e, e + 1, len(file) - 1} {
		if _, got, err := Open(file[:n], k); err == nil || got != nil {
			t.Fatalf("truncated to %d: err=%v", n, err)
		}
	}
}

func TestHeaderOverLimitIsErrTooLarge(t *testing.T) {
	f := append([]byte(Magic), bytes.Repeat([]byte("a"), MaxHeaderBytes+1)...)
	f = append(f, '\n')
	if _, err := ReadHeader(f); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v", err)
	}
	if _, _, err := Open(f, testKey(1)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("open err = %v", err)
	}
}

func TestFileOverLimitIsErrTooLarge(t *testing.T) {
	f := make([]byte, MaxFileBytes+1)
	copy(f, Magic)
	if _, _, err := Open(f, testKey(1)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v", err)
	}
}

func TestSealRefusesPayloadOverLimit(t *testing.T) {
	if _, _, err := Seal(testKey(1), make([]byte, MaxPayloadBytes+1), testNow); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v", err)
	}
}

func TestUnknownFormatOrAlgorithmIsErrUnsupported(t *testing.T) {
	k := testKey(1)
	file, _ := mustSeal(t, k, []byte("x"))
	s, e := headerLine(t, file)

	v2 := append([]byte("MEMQL-RECOVERY-BUNDLE 2\n"), file[len(Magic):]...)
	if _, _, err := Open(v2, k); !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), `format "2"`) {
		t.Fatalf("format: %v", err)
	}

	cases := []struct{ old, new, name string }{
		{`"HKDF-SHA256"`, `"scrypt"`, "scrypt"},
		{`"AES-256-GCM"`, `"ChaCha20"`, "ChaCha20"},
		{`"gzip"`, `"zstd"`, "zstd"},
	}
	for _, c := range cases {
		hl := bytes.Replace(file[s:e], []byte(c.old), []byte(c.new), 1)
		if bytes.Equal(hl, file[s:e]) {
			t.Fatalf("%s not in header", c.old)
		}
		f := append(append(append([]byte(Magic), hl...), '\n'), file[e+1:]...)
		_, _, err := Open(f, k)
		if !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), c.name) {
			t.Fatalf("%s: %v", c.name, err)
		}
	}
}

func TestParseMasterKey(t *testing.T) {
	k := testKey(1)
	b, err := ParseMasterKey("  " + k + "\n")
	if err != nil || len(b) != 32 {
		t.Fatalf("valid: %v %d", err, len(b))
	}
	for _, bad := range []string{k[:63], strings.Repeat("zz", 32), "", k + "00"} {
		if _, err := ParseMasterKey(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestDamagedLine1IsNotALaterFormat(t *testing.T) {
	k := testKey(1)
	file, _ := mustSeal(t, k, []byte("x"))

	// Damaged newline after the version digit: damage, not a later format.
	d := append([]byte(nil), file...)
	d[len(Magic)-1] = '\v'
	_, _, err := Open(d, k)
	if !errors.Is(err, ErrNotABundle) || errors.Is(err, ErrUnsupported) || len(err.Error()) > 200 {
		t.Fatalf("damaged newline: %v", err)
	}
	if _, err := ReadHeader(d); !errors.Is(err, ErrNotABundle) {
		t.Fatalf("ReadHeader: %v", err)
	}

	// Changed version digit: a later format, named exactly.
	v := append([]byte(nil), file...)
	v[len(Magic)-2] = '2'
	if _, err := ReadHeader(v); !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), `format "2"`) {
		t.Fatalf("version digit: %v", err)
	}

	// Prefix and binary junk with no newline: bounded, not a bundle.
	j := append([]byte(magicPrefix), bytes.Repeat([]byte{0xff}, 1<<20)...)
	_, err = ReadHeader(j)
	if !errors.Is(err, ErrNotABundle) || len(err.Error()) > 200 {
		t.Fatalf("junk: %v", err)
	}
}

func TestKeyCaseDoesNotMatter(t *testing.T) {
	k := testKey(0xa0)
	up := strings.ToUpper(k)
	if up == k {
		t.Fatal("test key has no letters")
	}
	file, _ := mustSeal(t, k, []byte("p"))
	if _, got, err := Open(file, up); err != nil || string(got) != "p" {
		t.Fatalf("upper-case key: %v", err)
	}
	a, err := KeyFingerprintOf(k)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := KeyFingerprintOf(up)
	c, _ := KeyFingerprintOf(" \n" + k + "\n")
	if a != b || a != c || a != backup.KeyFingerprint(k) {
		t.Fatalf("fingerprints differ: %s %s %s", a, b, c)
	}
	if _, err := KeyFingerprintOf("nope"); err == nil {
		t.Fatal("accepted bad key")
	}
}
