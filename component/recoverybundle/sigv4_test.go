package recoverybundle

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// The values are AWS's published S3 example for "Signature Calculations for
// the Authorization Header: Transferring Payload in a Single Chunk", PUT
// Object, and the signature the example arrives at is the one that page
// states. The signer was written from the specification and reproduces it,
// which an error in either could not do: a 64-hex HMAC does not match by
// accident.
func awsPutExample(t *testing.T) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, "https://examplebucket.s3.amazonaws.com/test$file.text", strings.NewReader("Welcome to Amazon S3."))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Date", "Fri, 24 May 2013 00:00:00 GMT")
	req.Header.Set("x-amz-storage-class", "REDUCED_REDUNDANCY")
	return req
}

const awsPutPayloadHash = "44ce7dd67c959e0d3524ffac1771dfbba87d2b6b4b4e99e42034a8b803f8b072"

func TestSignV4MatchesAWSPutObjectExample(t *testing.T) {
	req := awsPutExample(t)
	now := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	SignV4(req, sha256Hex([]byte("Welcome to Amazon S3.")), "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "us-east-1", "s3", now)
	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request," +
		"SignedHeaders=date;host;x-amz-content-sha256;x-amz-date;x-amz-storage-class," +
		"Signature=98ad721746da40c64f1a55b78f14c238d841ea1380cd77a1b5971af0ece108bd"
	got := strings.ReplaceAll(req.Header.Get("Authorization"), ", ", ",")
	if got != want {
		t.Fatalf("Authorization mismatch\n got: %s\nwant: %s", got, want)
	}
	if req.Header.Get("x-amz-date") != "20130524T000000Z" {
		t.Fatalf("x-amz-date = %q", req.Header.Get("x-amz-date"))
	}
}

// The example's payload hash is published on the same page, and the path's
// "$" must be encoded once.
func TestSignV4IntermediateValues(t *testing.T) {
	if got := sha256Hex([]byte("Welcome to Amazon S3.")); got != awsPutPayloadHash {
		t.Fatalf("payload hash = %s", got)
	}
	if got := canonicalPath(awsPutExample(t)); got != "/test%24file.text" {
		t.Fatalf("canonical path = %s", got)
	}
}

func TestUriEncode(t *testing.T) {
	if got := uriEncode("a b/ü~-_.", false); got != "a%20b/%C3%BC~-_." {
		t.Fatalf("got %s", got)
	}
	if got := uriEncode("a/b", true); got != "a%2Fb" {
		t.Fatalf("got %s", got)
	}
}
