package recoverybundle

import (
	"context"
	"crypto/md5" //nolint:gosec // matches Content-MD5
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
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
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestReadOffsiteTargetOtherFailureIsError(t *testing.T) {
	f := newFakeAPI(t)
	f.answer("/api/v1/namespaces/ns/secrets/off", 403, `{"kind":"Status"}`)
	got, err := ReadOffsiteTarget(context.Background(), f.api(), "ns", "off")
	if err == nil || got != nil {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestReadOffsiteTargetReadsAndTrims(t *testing.T) {
	f := newFakeAPI(t)
	offsiteSecret(f, map[string]string{"endpoint": "s3.example.com\n", "region": "r", "bucket": "b", "accessKeyId": "id", "secretAccessKey": "sec"})
	got, err := ReadOffsiteTarget(context.Background(), f.api(), "ns", "off")
	if err != nil || got == nil || got.Endpoint != "s3.example.com" || got.Prefix != "" || got.SecretAccessKey != "sec" {
		t.Fatalf("got %+v, %v", got, err)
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
	for _, bad := range []string{tg.SecretAccessKey, tg.AccessKeyID, sha256Hex([]byte("b"))} {
		if strings.Contains(msg, bad) {
			t.Fatalf("error leaks %q", bad)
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
