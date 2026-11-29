package recoverybundle

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"sort"
	"strings"
	"time"
)

// AWS Signature Version 4 for one S3 request, standard library only. The
// off-site copy (offsite.go) is the only caller and sends a single PUT whose
// payload is held in memory, so this signs the payload's hash up front
// ("Transferring Payload in a Single Chunk"); there is no streaming or
// presigned form. A new signer is not worth a dependency for that.
//
// Which headers are signed: host, plus every header the request carries that
// the service reads for meaning (content-md5, content-type, date, and every
// x-amz-*). Anything else a transport adds later (User-Agent, Accept-Encoding)
// stays out, so a proxy or the HTTP stack changing it cannot break the
// signature. Verified against AWS's published PUT Object example in
// sigv4_test.go.

const sigV4Algorithm = "AWS4-HMAC-SHA256"

// SignV4 signs req in place: it sets x-amz-date, x-amz-content-sha256 (to
// payloadSHA256Hex) and Authorization. Headers already on req that are signed
// (see above) are part of the signature, so set them first. service is "s3".
func SignV4(req *http.Request, payloadSHA256Hex, accessKeyID, secretAccessKey, region, service string, now time.Time) {
	now = now.UTC()
	amzDate := now.Format("20060102T150405Z")
	day := now.Format("20060102")
	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadSHA256Hex)

	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	headers := map[string]string{"host": host}
	for name, vals := range req.Header {
		l := strings.ToLower(name)
		if l == "content-md5" || l == "content-type" || l == "date" || strings.HasPrefix(l, "x-amz-") {
			headers[l] = canonicalHeaderValue(vals)
		}
	}
	names := make([]string, 0, len(headers))
	for n := range headers {
		names = append(names, n)
	}
	sort.Strings(names)
	var ch strings.Builder
	for _, n := range names {
		ch.WriteString(n + ":" + headers[n] + "\n")
	}
	signed := strings.Join(names, ";")

	canonical := strings.Join([]string{
		req.Method,
		canonicalPath(req),
		canonicalQuery(req),
		ch.String(),
		signed,
		payloadSHA256Hex,
	}, "\n")

	scope := day + "/" + region + "/" + service + "/aws4_request"
	toSign := sigV4Algorithm + "\n" + amzDate + "\n" + scope + "\n" + sha256Hex([]byte(canonical))

	k := hmacSHA256([]byte("AWS4"+secretAccessKey), day)
	k = hmacSHA256(k, region)
	k = hmacSHA256(k, service)
	k = hmacSHA256(k, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(k, toSign))

	req.Header.Set("Authorization", sigV4Algorithm+" Credential="+accessKeyID+"/"+scope+
		", SignedHeaders="+signed+", Signature="+signature)
}

func canonicalHeaderValue(vals []string) string {
	out := make([]string, len(vals))
	for i, v := range vals {
		out[i] = strings.Join(strings.Fields(v), " ")
	}
	return strings.Join(out, ",")
}

// canonicalPath is the request path, URI-encoded once per segment (S3 does not
// double-encode), "/" kept.
func canonicalPath(req *http.Request) string {
	p := req.URL.Path
	if p == "" {
		return "/"
	}
	return uriEncode(p, false)
}

func canonicalQuery(req *http.Request) string {
	q := req.URL.Query()
	type kv struct{ k, v string }
	var all []kv
	for k, vs := range q {
		for _, v := range vs {
			all = append(all, kv{uriEncode(k, true), uriEncode(v, true)})
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].k != all[j].k {
			return all[i].k < all[j].k
		}
		return all[i].v < all[j].v
	})
	parts := make([]string, len(all))
	for i, e := range all {
		parts[i] = e.k + "=" + e.v
	}
	return strings.Join(parts, "&")
}

// uriEncode is S3's URI encoding: unreserved characters (A-Z a-z 0-9 - _ . ~)
// stay, every other byte becomes %XX in upper case, and "/" stays unless
// encodeSlash.
func uriEncode(s string, encodeSlash bool) string {
	const hexUpper = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		case c == '/' && !encodeSlash:
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hexUpper[c>>4])
			b.WriteByte(hexUpper[c&15])
		}
	}
	return b.String()
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}
