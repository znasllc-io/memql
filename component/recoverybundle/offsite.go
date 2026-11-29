package recoverybundle

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // Content-MD5 is S3's integrity header, not a security control
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/znasllc-io/memql/component/deploycontrol"
)

// The copy outside Azure (design record section 6): once a week the nightly
// job also uploads the newest proven bundle to an S3-compatible bucket at a
// second provider, with a key that can add files but neither delete nor read
// them. Path-style addressing (https://<endpoint>/<bucket>/<key>) because it
// works on every S3-compatible service without a wildcard certificate.
//
// Credentials discipline: the secret access key, the Authorization header and
// the signature never reach an error, a log line or a test message. A refused
// upload's error carries the status and at most the first offsiteErrorBody
// bytes of the answer with the key id and anything shaped like a signature
// removed, because a gateway may echo the request it refused.
// No retries: the nightly job reports the failure and tries again next night.

const (
	offsiteTimeout   = 5 * time.Minute
	offsiteDueAfter  = 6 * 24 * time.Hour
	offsiteErrorBody = 512
	offsiteReadCap   = 64 << 10
)

// OffsiteTarget is where the weekly copy goes. Read from a Secret by
// ReadOffsiteTarget; Prefix is the only optional field.
type OffsiteTarget struct {
	Endpoint, Region, Bucket, Prefix, AccessKeyID, SecretAccessKey string
}

// String, GoString and LogValue keep the secret out of every way a value gets
// printed (%v, %+v, %#v, slog): endpoint, region, bucket and prefix show, the
// key id keeps only its ends and the secret is never shown.
func (t OffsiteTarget) String() string {
	return fmt.Sprintf("OffsiteTarget{endpoint=%s region=%s bucket=%s prefix=%s accessKeyId=%s secretAccessKey=<redacted>}",
		t.Endpoint, t.Region, t.Bucket, t.Prefix, elideKeyID(t.AccessKeyID))
}

// GoString is the %#v spelling.
func (t OffsiteTarget) GoString() string { return t.String() }

// LogValue is the slog spelling.
func (t OffsiteTarget) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("endpoint", t.Endpoint), slog.String("region", t.Region),
		slog.String("bucket", t.Bucket), slog.String("prefix", t.Prefix),
		slog.String("accessKeyId", elideKeyID(t.AccessKeyID)),
		slog.String("secretAccessKey", "<redacted>"))
}

// elideKeyID keeps the first and last two characters of an id long enough to
// stay mostly hidden, and nothing of a short one.
func elideKeyID(id string) string {
	if len(id) < 10 {
		return "<redacted>"
	}
	return id[:2] + "..." + id[len(id)-2:]
}

// ReadOffsiteTarget reads the settings Secret through the API. A Secret that
// does not exist (404) means the copy is off: nil, nil. Any other failure to
// read it is an error, and so is a missing required key, which the error
// names (never a value).
func ReadOffsiteTarget(ctx context.Context, api API, namespace, secret string) (*OffsiteTarget, error) {
	obj, err := getObject(ctx, api, "/api/v1/namespaces/"+namespace+"/secrets/"+secret)
	if err != nil {
		if deploycontrol.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("recovery bundle: read off-site settings Secret %s/%s: %w", namespace, secret, withoutBody(err))
	}
	data := mapOf(obj["data"])
	get := func(key string, required bool) (string, error) {
		enc, ok := data[key].(string)
		if !ok {
			if required {
				return "", &PrerequisiteError{What: "the off-site settings Secret " + namespace + "/" + secret + " has no key " + key}
			}
			return "", nil
		}
		raw, err := base64.StdEncoding.DecodeString(enc)
		if err != nil {
			return "", &PrerequisiteError{What: "key " + key + " of the off-site settings Secret " + namespace + "/" + secret + " is not valid base64"}
		}
		v := strings.TrimSpace(string(raw))
		if v == "" && required {
			return "", &PrerequisiteError{What: "key " + key + " of the off-site settings Secret " + namespace + "/" + secret + " is empty"}
		}
		return v, nil
	}
	var t OffsiteTarget
	for _, f := range []struct {
		key string
		dst *string
		req bool
	}{
		{"endpoint", &t.Endpoint, true},
		{"region", &t.Region, true},
		{"bucket", &t.Bucket, true},
		{"prefix", &t.Prefix, false},
		{"accessKeyId", &t.AccessKeyID, true},
		{"secretAccessKey", &t.SecretAccessKey, true},
	} {
		v, err := get(f.key, f.req)
		if err != nil {
			return nil, err
		}
		*f.dst = v
	}
	return &t, nil
}

// OffsiteDue is true when no copy is recorded or the last one is strictly
// older than six days. The time is recorded at the end of a run, so a run that
// starts earlier in the day than the previous one finds it just under six days
// and skips that night: copies land about every seven days, not every six.
func OffsiteDue(lastCopiedAt *time.Time, now time.Time) bool {
	return lastCopiedAt == nil || now.Sub(*lastCopiedAt) > offsiteDueAfter
}

// offsiteHost is the endpoint's host[:port]. https:// is optional; http:// is
// refused because the signature headers and the bundle must not travel in the
// clear.
func offsiteHost(endpoint string) (string, error) {
	e := strings.TrimSpace(endpoint)
	if len(e) >= 7 && strings.EqualFold(e[:7], "http://") {
		return "", errors.New("recovery bundle: off-site setting endpoint must use https, not http")
	}
	if len(e) >= 8 && strings.EqualFold(e[:8], "https://") {
		e = e[8:]
	}
	e = strings.TrimSuffix(e, "/")
	if e == "" || strings.ContainsAny(e, "/?#@ ") {
		return "", errors.New("recovery bundle: off-site setting endpoint must be a host name (optionally with https://)")
	}
	return e, nil
}

// PutOffsite uploads body as one object and returns its key
// (<prefix><name>). One attempt, five minutes at most.
func PutOffsite(ctx context.Context, client *http.Client, t OffsiteTarget, name string, body []byte, now time.Time) (string, error) {
	host, err := offsiteHost(t.Endpoint)
	if err != nil {
		return "", err
	}
	key := t.Prefix + name
	ctx, cancel := context.WithTimeout(ctx, offsiteTimeout)
	defer cancel()

	u := &url.URL{Scheme: "https", Host: host, Path: "/" + t.Bucket + "/" + key}
	u.RawPath = uriEncode(u.Path, false)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u.String(), bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("recovery bundle: off-site request: %w", err)
	}
	sum := md5.Sum(body) //nolint:gosec // see import
	req.Header.Set("Content-MD5", base64.StdEncoding.EncodeToString(sum[:]))
	req.Header.Set("Content-Type", "application/octet-stream")
	SignV4(req, sha256Hex(body), t.AccessKeyID, t.SecretAccessKey, t.Region, "s3", now)

	// A redirect is never followed: it could lead to http:// (refused above for
	// the endpoint) or another host. A 3xx is reported as a failure below.
	noRedirect := *client
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := noRedirect.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) && ue.Err != nil {
			err = ue.Err
		}
		return "", fmt.Errorf("recovery bundle: off-site PUT %s/%s: %s", t.Bucket, key, redactOffsite(err.Error(), t))
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, offsiteReadCap))
		text := redactOffsite(string(b), t)
		if len(text) > offsiteErrorBody {
			// Cut at a character's start, so the record never holds half of
			// one (an invalid UTF-8 tail would be replaced on the way to JSON).
			cut := offsiteErrorBody
			for cut > 0 && !utf8.RuneStart(text[cut]) {
				cut--
			}
			text = text[:cut]
		}
		return "", fmt.Errorf("recovery bundle: off-site PUT %s/%s: %s: %s", t.Bucket, key, resp.Status, strings.TrimSpace(text))
	}
	return key, nil
}

var hex64 = regexp.MustCompile(`[0-9A-Fa-f]{64}`)

// redactOffsite removes what must not be echoed: the key id and the secret,
// as written and in the spellings a provider's answer or a client's error
// could carry them in (percent-encoded, as in a query or a URL, and base64,
// as in a Basic header echoed back), and anything shaped like a signature or
// payload hash (64 hex characters).
func redactOffsite(s string, t OffsiteTarget) string {
	for _, secret := range []string{t.SecretAccessKey, t.AccessKeyID} {
		if secret == "" {
			continue
		}
		for _, spelling := range []string{
			secret, url.QueryEscape(secret), url.PathEscape(secret),
			base64.StdEncoding.EncodeToString([]byte(secret)), base64.RawURLEncoding.EncodeToString([]byte(secret)),
		} {
			s = strings.ReplaceAll(s, spelling, "<redacted>")
		}
	}
	return hex64.ReplaceAllString(s, "<redacted>")
}
