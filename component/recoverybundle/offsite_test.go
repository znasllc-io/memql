package recoverybundle

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // matches Content-MD5
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func offsiteSecret(f *fakeAPI, data map[string]string) {
	enc := map[string]any{}
	for k, v := range data {
		enc[k] = base64.StdEncoding.EncodeToString([]byte(v))
	}
	f.answerJSON("/api/v1/namespaces/ns/secrets/off", map[string]any{"data": enc})
}

func TestReadOffsiteTargetAbsentIsOff(t *testing.T) {
	f := newFakeAPI(t)
	f.answer("/api/v1/namespaces/ns/secrets/off", 404, `{"kind":"Status"}`)
	got, err := ReadOffsiteTarget(context.Background(), f.api(), "ns", "off")
	if err != nil || got != nil {
		t.Fatalf("want nil, nil; got target-present=%v err=%v", got != nil, err)
	}
}

func TestReadOffsiteTargetOtherFailureIsError(t *testing.T) {
	f := newFakeAPI(t)
	f.answer("/api/v1/namespaces/ns/secrets/off", 403, `{"kind":"Status"}`)
	got, err := ReadOffsiteTarget(context.Background(), f.api(), "ns", "off")
	if err == nil || got != nil {
		t.Fatalf("want error and no target, got target-present=%v err=%v", got != nil, err)
	}
}

func TestReadOffsiteTargetReadsAndTrims(t *testing.T) {
	f := newFakeAPI(t)
	offsiteSecret(f, map[string]string{"endpoint": "s3.example.com\n", "region": "r", "bucket": "b", "accessKeyId": "id", "secretAccessKey": "sec"})
	got, err := ReadOffsiteTarget(context.Background(), f.api(), "ns", "off")
	if err != nil || got == nil {
		t.Fatalf("got nil target or error: %v", err)
	}
	if got.Endpoint != "s3.example.com" || got.Prefix != "" || got.SecretAccessKey != "sec" {
		t.Fatal("target fields not read and trimmed as expected")
	}
}

func TestReadOffsiteTargetMissingKeyNamesIt(t *testing.T) {
	f := newFakeAPI(t)
	offsiteSecret(f, map[string]string{"endpoint": "e", "region": "r", "bucket": "b", "secretAccessKey": "VALUE-NEVER-SHOWN"})
	_, err := ReadOffsiteTarget(context.Background(), f.api(), "ns", "off")
	if err == nil || !strings.Contains(err.Error(), "accessKeyId") || strings.Contains(err.Error(), "VALUE-NEVER-SHOWN") {
		t.Fatalf("err = %v", err)
	}
}

func testTarget(srv *httptest.Server) OffsiteTarget {
	return OffsiteTarget{Endpoint: strings.TrimPrefix(srv.URL, "https://"), Region: "us-west-004", Bucket: "bucket", Prefix: "prefix/", AccessKeyID: "AKIDTEST123", SecretAccessKey: "SECRET-TEST-KEY"}
}

func TestPutOffsiteSendsSignedPathStyleRequest(t *testing.T) {
	body := []byte("bundle bytes")
	var seen bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = true
		sum := md5.Sum(body) //nolint:gosec
		if r.Method != http.MethodPut || r.URL.EscapedPath() != "/bucket/prefix/name%20x.mrb" {
			t.Errorf("%s %s", r.Method, r.URL.EscapedPath())
		}
		if r.Header.Get("Content-MD5") != base64.StdEncoding.EncodeToString(sum[:]) {
			t.Error("Content-MD5")
		}
		if r.Header.Get("x-amz-content-sha256") != sha256Hex(body) {
			t.Error("x-amz-content-sha256")
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=AKIDTEST123/") ||
			!strings.Contains(r.Header.Get("Authorization"), "content-md5") {
			t.Error("Authorization")
		}
	}))
	defer srv.Close()
	key, err := PutOffsite(context.Background(), srv.Client(), testTarget(srv), "name x.mrb", body, time.Now())
	if err != nil || key != "prefix/name x.mrb" || !seen {
		t.Fatalf("%q %v %v", key, err, seen)
	}
}

func TestPutOffsiteNon2xxIsErrorAndLeaksNothing(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		// A gateway echoing the request it refused.
		fmt.Fprintf(w, "denied\n")
		_ = r.Header.Write(w)
		fmt.Fprint(w, strings.Repeat("x", 2000))
	}))
	defer srv.Close()
	tg := testTarget(srv)
	_, err := PutOffsite(context.Background(), srv.Client(), tg, "n", []byte("b"), time.Now())
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("err = %v", err)
	}
	msg := err.Error()
	for i, bad := range []string{tg.SecretAccessKey, tg.AccessKeyID, sha256Hex([]byte("b"))} {
		if strings.Contains(msg, bad) {
			t.Fatalf("error leaks credential-shaped value number %d of 3", i)
		}
	}
	if hex64.MatchString(msg) {
		t.Fatal("error carries a signature-shaped string")
	}
	if len(msg) > 512+200 {
		t.Fatalf("error too long: %d", len(msg))
	}
}

func TestPutOffsiteRefusesHTTPAndAcceptsScheme(t *testing.T) {
	_, err := PutOffsite(context.Background(), http.DefaultClient, OffsiteTarget{Endpoint: "http://s3.example.com", Bucket: "b"}, "n", nil, time.Now())
	if err == nil || !strings.Contains(err.Error(), "endpoint") {
		t.Fatalf("err = %v", err)
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	tg := testTarget(srv)
	tg.Endpoint = srv.URL + "/"
	if _, err := PutOffsite(context.Background(), srv.Client(), tg, "n", []byte("b"), time.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestOffsiteDue(t *testing.T) {
	now := time.Date(2026, 11, 25, 3, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) *time.Time { x := now.Add(-d); return &x }
	if !OffsiteDue(nil, now) {
		t.Error("nil")
	}
	if OffsiteDue(ago(5*24*time.Hour+23*time.Hour), now) {
		t.Error("5d23h")
	}
	if !OffsiteDue(ago(6*24*time.Hour+time.Minute), now) {
		t.Error("6d1m")
	}
}

func TestOffsiteDueBoundaryAtExactlySixDays(t *testing.T) {
	now := time.Date(2026, 11, 25, 3, 0, 0, 0, time.UTC)
	exact := now.Add(-6 * 24 * time.Hour)
	if OffsiteDue(&exact, now) {
		t.Error("exactly six days is not yet due (comparison is strict)")
	}
}

func TestOffsiteTargetNeverPrintsTheSecret(t *testing.T) {
	tg := OffsiteTarget{Endpoint: "s3.example.com", Region: "r", Bucket: "b", Prefix: "p/", AccessKeyID: "AKIDTEST1234567", SecretAccessKey: "SECRET-TEST-KEY"}
	var buf bytes.Buffer
	slog.New(slog.NewTextHandler(&buf, nil)).Info("target", "t", tg)
	jb := &bytes.Buffer{}
	slog.New(slog.NewJSONHandler(jb, nil)).Info("target", "t", tg)
	outs := []string{fmt.Sprintf("%v", tg), fmt.Sprintf("%+v", tg), fmt.Sprintf("%#v", tg), fmt.Sprintf("%v", &tg), buf.String(), jb.String()}
	for i, o := range outs {
		if strings.Contains(o, tg.SecretAccessKey) || strings.Contains(o, tg.AccessKeyID) {
			t.Fatalf("spelling %d prints a credential", i)
		}
		if !strings.Contains(o, "s3.example.com") || !strings.Contains(o, "AK...67") {
			t.Fatalf("spelling %d lost endpoint or elided key id", i)
		}
	}
}

func TestPutOffsiteDoesNotFollowRedirects(t *testing.T) {
	var plain int
	insecure := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { plain++ }))
	defer insecure.Close()
	var hits int
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.Redirect(w, r, insecure.URL+"/x", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	client := srv.Client()
	_, err := PutOffsite(context.Background(), client, testTarget(srv), "n", []byte("b"), time.Now())
	if err == nil || !strings.Contains(err.Error(), "307") {
		t.Fatalf("err = %v", err)
	}
	if hits != 1 || plain != 0 {
		t.Fatalf("redirect followed: tls=%d plain=%d", hits, plain)
	}
	if client.CheckRedirect != nil {
		t.Fatal("caller's client was modified")
	}
}

// The server checks the signature over the request as it arrived: it rebuilds
// that request from what it received (method, the path as sent, the host and
// every header the Authorization says it signed), re-signs it with the same
// key and time, and the two signatures agree. SignV4 itself reproduces AWS's
// published example (sigv4_test.go); this proves PutOffsite sends the request
// it signed, with the body whose hash it signed.
func TestPutOffsiteSignsTheRequestItSends(t *testing.T) {
	body := []byte("bundle bytes, signed as sent")
	var checked bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ := io.ReadAll(r.Body)
		if r.Header.Get("x-amz-content-sha256") != sha256Hex(got) {
			t.Error("the signed payload hash is not the body's")
		}
		auth := r.Header.Get("Authorization")
		i := strings.Index(auth, "SignedHeaders=")
		if i < 0 {
			t.Fatalf("no SignedHeaders in %q", auth)
		}
		signed := strings.Split(strings.SplitN(auth[i+len("SignedHeaders="):], ",", 2)[0], ";")
		when, err := time.Parse("20060102T150405Z", r.Header.Get("x-amz-date"))
		if err != nil {
			t.Fatalf("x-amz-date: %v", err)
		}
		again, err := http.NewRequest(r.Method, "https://"+r.Host+r.URL.EscapedPath(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range signed {
			if h != "host" && !strings.HasPrefix(h, "x-amz-") {
				again.Header.Set(h, r.Header.Get(h))
			}
		}
		SignV4(again, sha256Hex(got), "AKIDTEST123", "SECRET-TEST-KEY", "us-west-004", "s3", when)
		if again.Header.Get("Authorization") != auth {
			t.Error("the signature does not hold over the request as it arrived")
		}
		checked = true
	}))
	defer srv.Close()
	if _, err := PutOffsite(context.Background(), srv.Client(), testTarget(srv), "night 1.mrb", body, time.Now()); err != nil || !checked {
		t.Fatalf("PutOffsite: %v (checked %v)", err, checked)
	}
}

// A provider's refusal that echoes the secret or the key id in another
// spelling (percent-encoded, base64) has every spelling taken out, and a
// refusal cut to its 512 bytes is cut at a character's start.
func TestPutOffsiteRefusalRedactsEncodedSpellingsAndCutsCleanly(t *testing.T) {
	var target OffsiteTarget
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		for _, s := range []string{target.SecretAccessKey, target.AccessKeyID} {
			fmt.Fprintf(w, "%s %s %s ", url.QueryEscape(s), base64.StdEncoding.EncodeToString([]byte(s)), base64.RawURLEncoding.EncodeToString([]byte(s)))
		}
		fmt.Fprint(w, strings.Repeat("é", 400))
	}))
	defer srv.Close()
	target = testTarget(srv)
	target.SecretAccessKey = "SECRET/TEST+KEY=="
	_, err := PutOffsite(context.Background(), srv.Client(), target, "n", []byte("b"), time.Now())
	if err == nil {
		t.Fatal("a refusal is not an error")
	}
	msg := err.Error()
	for i, s := range []string{target.SecretAccessKey, target.AccessKeyID} {
		for j, spelling := range []string{url.QueryEscape(s), base64.StdEncoding.EncodeToString([]byte(s)), base64.RawURLEncoding.EncodeToString([]byte(s))} {
			if strings.Contains(msg, spelling) {
				t.Errorf("credential %d leaks in spelling %d", i, j)
			}
		}
	}
	if !utf8.ValidString(msg) {
		t.Fatal("the refusal was cut inside a character")
	}
}
