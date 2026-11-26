package recoverybundle

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/deploycontrol"
)

// Reading the Kubernetes API (design record section 4, "Reading"): the one
// call a bundle needs, paging, API discovery, and the one place an answer
// outside 2xx becomes an error. The workspace has no client-go on purpose
// (component/deploycontrol/k8sapi.go says why); this sits on
// deploycontrol.ClusterAPI and adds nothing to the module graph.
//
// No error this package returns carries an answer's body or a page's continue
// token. deploycontrol keeps the body in its StatusError because the API
// server's refusal text helps an operator, but an answer to a Secrets read is
// the one place in this job a Secret value could ride into an error, and from
// there into stderr, the status record and the owner's alert. A continue token
// is base64url JSON whose start key is the last name its page returned, which
// for a Secrets list is a Secret's name, and the status record holds no Secret
// name (design record section 9). So an error keeps the method, the
// collection's path, the page number, the code and the status line: everything
// a caller here branches on, a 403 or a 404 becoming a PrerequisiteError
// naming what is missing.

// The API groups the bundle reads, named once.
const (
	groupExternalSecrets = "external-secrets.io"
	groupCNPG            = "postgresql.cnpg.io"
	groupBarman          = "barmancloud.cnpg.io"
	groupArgo            = "argoproj.io"
)

// API is the one call the bundle needs from the API server.
// *deploycontrol.ClusterAPI satisfies it; tests point that same client at an
// httptest server.
type API interface {
	Do(ctx context.Context, method, path, contentType string, body []byte) ([]byte, error)
}

var _ API = (*deploycontrol.ClusterAPI)(nil)

// PrerequisiteError says a run cannot go on because something the installation
// provides is missing or may not be read: a namespace, a grant, the master
// key, the database Cluster or its ObjectStore. What names the thing and never
// a value. The subcommand exits 4 on it (design record section 4, "Output and
// exit codes").
type PrerequisiteError struct {
	What string
}

func (e *PrerequisiteError) Error() string {
	return "recovery bundle: prerequisite missing: " + e.What
}

// apiError is an answer outside 2xx without its body and, for a page of a list,
// without the page's URL (see the file comment). Unwrap gives a
// *deploycontrol.StatusError with the same method, code and status, the
// collection's path and an empty Body, so deploycontrol.IsNotFound and
// IsConflict answer through it.
type apiError struct {
	status *deploycontrol.StatusError
	page   int // the page of a list, from 1; 0 for a single object
}

func (e *apiError) Error() string {
	status := e.status.Status
	if status == "" {
		status = strconv.Itoa(e.status.Code)
	}
	return request(e.status.Method, e.status.Path, e.page) + ": " + status
}

func (e *apiError) Unwrap() error { return e.status }

// bodyless is se without its body, at path (a page's own URL carries its
// continue token) and page.
func bodyless(se *deploycontrol.StatusError, path string, page int) *apiError {
	return &apiError{
		status: &deploycontrol.StatusError{Method: se.Method, Path: path, Code: se.Code, Status: se.Status},
		page:   page,
	}
}

// request names a request in an error: its method, the collection or object
// path, and for a page of a list the page number in place of the page's URL.
func request(method, path string, page int) string {
	if page > 0 {
		return method + " " + path + ", page " + strconv.Itoa(page)
	}
	return method + " " + path
}

// withoutBody replaces an API server answer outside 2xx with an apiError,
// dropping its body and any text wrapped around it. Errors this file made pass
// through, and so do failures with no answer (a refused connection, a
// deadline), which carry none.
func withoutBody(err error) error {
	var ae *apiError
	if errors.As(err, &ae) {
		return err
	}
	var se *deploycontrol.StatusError
	if errors.As(err, &se) {
		return bodyless(se, se.Path, 0)
	}
	return err
}

// pageError is a page of a list that got no answer: a refused or hung-up
// connection, a deadline. The client's own error names the request's URL,
// continue token and all, so only its cause is kept (for the client's
// *url.Error that is the network's error, which names no URL), with any token
// blanked out of its text in case a cause quotes the URL too. Unwrap keeps
// errors.Is working for a context that ended.
type pageError struct {
	at    string
	cause error
}

func (e *pageError) Error() string { return e.at + ": " + e.cause.Error() }
func (e *pageError) Unwrap() error { return e.cause }

func pageFailed(path string, page int, token string, err error) error {
	cause := err
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		cause = ue.Err
	}
	if token != "" {
		cause = blanked{err: cause, token: token}
	}
	return &pageError{at: request(http.MethodGet, path, page), cause: cause}
}

// blanked is an error whose text has a continue token taken out, in both the
// spellings a URL can carry it in.
type blanked struct {
	err   error
	token string
}

func (b blanked) Error() string {
	text := b.err.Error()
	for _, t := range []string{url.QueryEscape(b.token), b.token} {
		text = strings.ReplaceAll(text, t, "<continue token>")
	}
	return text
}

func (b blanked) Unwrap() error { return b.err }

// statusCode is the HTTP status an error carries, or 0 when it is not an
// answer from the API server.
func statusCode(err error) int {
	var se *deploycontrol.StatusError
	if errors.As(err, &se) {
		return se.Code
	}
	return 0
}

// prerequisite turns a 404 into a PrerequisiteError saying missing, and a 403
// into one saying forbidden. Anything else comes back without an answer body.
func prerequisite(err error, missing, forbidden string) error {
	switch statusCode(err) {
	case http.StatusNotFound:
		return &PrerequisiteError{What: missing}
	case http.StatusForbidden:
		return &PrerequisiteError{What: forbidden}
	}
	return withoutBody(err)
}

const (
	// listPageSize is the limit every list asks for.
	listPageSize = 500
	// listPageBound stops a server that never stops handing out continue
	// tokens (each one different, or the same-token check would have).
	listPageBound = 1 << 16
	// clientReadCap is how much of one answer deploycontrol.ClusterAPI reads
	// (k8sapi.go, doAccepting). It cuts a longer answer without an error, so a
	// list that does not decode at exactly this length was cut, not malformed.
	clientReadCap = 8 << 20
)

// listAll reads a whole collection, limit=500 a page, following
// metadata.continue. path may carry a query (a labelSelector). Every item is
// decoded with UseNumber (DecodeObject), so object fingerprints survive the
// bundle's own JSON round trip. Its errors name path and the page number,
// never a page's URL (see the file comment), and an answer that is not a list
// is one: a 200 without an items array, null included, would otherwise read
// as an empty collection, and a namespace's Secrets would be sealed as none
// without a word.
//
// A page cut at the client's read cap is asked for again at half the size,
// down to one item, with the same continue token (a token does not bind the
// limit). Five hundred Secrets can pass 8 MiB (Helm release Secrets near 1 MiB
// each, for one), and the alternative is a bundle that fails every night until
// a release raises the cap. An item over the cap on its own fails the run.
func listAll(ctx context.Context, api API, path string) ([]map[string]any, error) {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	items := []map[string]any{}
	token, limit := "", listPageSize
	// page counts pages read, from 1; a page asked for again smaller keeps its
	// number. Halving ends at a limit of 1, so the bound still holds.
	for page := 1; page <= listPageBound; {
		req := path + sep + "limit=" + strconv.Itoa(limit)
		if token != "" {
			req += "&continue=" + url.QueryEscape(token)
		}
		body, err := api.Do(ctx, http.MethodGet, req, "", nil)
		if err != nil {
			var se *deploycontrol.StatusError
			if errors.As(err, &se) {
				return nil, bodyless(se, path, page)
			}
			return nil, pageFailed(path, page, token, err)
		}
		list, err := DecodeObject(body)
		if err != nil {
			if len(body) >= clientReadCap && limit > 1 {
				limit /= 2
				continue
			}
			return nil, notJSON(request(http.MethodGet, path, page), body)
		}
		raw, ok := list["items"].([]any)
		if !ok {
			return nil, fmt.Errorf("%s: the answer is not a list (no items array)", request(http.MethodGet, path, page))
		}
		for i, it := range raw {
			m, ok := it.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%s: item %d is not a JSON object", request(http.MethodGet, path, page), i)
			}
			items = append(items, m)
		}
		next := str(mapOf(list["metadata"])["continue"])
		if next == "" {
			return items, nil
		}
		if next == token {
			return nil, fmt.Errorf("%s: the server answered with the continue token it was sent", request(http.MethodGet, path, page))
		}
		token = next
		page++
	}
	return nil, fmt.Errorf("GET %s: still handing out continue tokens after %d pages", path, listPageBound)
}

// notJSON describes an answer that did not decode, never quoting it: a
// decoder's error can carry a piece of the input, which here may be a Secret.
func notJSON(at string, body []byte) error {
	if len(body) >= clientReadCap {
		return fmt.Errorf("%s: the answer was cut at the client's %d MiB read limit", at, clientReadCap>>20)
	}
	return fmt.Errorf("%s: the answer is not a JSON object", at)
}

// getObject reads one object. A 404 or 403 comes back as an error whose
// statusCode says so; the caller says what it means. A null answer is not an
// object (DecodeObject reads it as a nil map, which would pass for one with
// every field absent).
func getObject(ctx context.Context, api API, path string) (map[string]any, error) {
	body, err := api.Do(ctx, http.MethodGet, path, "", nil)
	if err != nil {
		return nil, withoutBody(err)
	}
	obj, err := DecodeObject(body)
	if err != nil || obj == nil {
		return nil, notJSON(request(http.MethodGet, path, 0), body)
	}
	return obj, nil
}

// preferredVersion asks discovery (GET /apis/<group>) which version of a group
// the server prefers; a 404 means the group is not installed. The core group
// has no /apis entry and is always v1. Discovery is readable by every
// authenticated client (the system:discovery ClusterRole), so no grant of the
// component's names it.
func preferredVersion(ctx context.Context, api API, group string) (version string, installed bool, err error) {
	if group == "" {
		return "v1", true, nil
	}
	obj, err := getObject(ctx, api, "/apis/"+group)
	if err != nil {
		if statusCode(err) == http.StatusNotFound {
			return "", false, nil
		}
		return "", false, err
	}
	if v := str(mapOf(obj["preferredVersion"])["version"]); v != "" {
		return v, true, nil
	}
	if vs, _ := obj["versions"].([]any); len(vs) > 0 {
		if v := str(mapOf(vs[0])["version"]); v != "" {
			return v, true, nil
		}
	}
	return "", false, fmt.Errorf("GET /apis/%s: the API group names no version", group)
}

// groupVersion is an object's apiVersion: "v1" for the core group.
func groupVersion(group, version string) string {
	if group == "" {
		return version
	}
	return group + "/" + version
}

// collectionPath is a kind's list path, in one namespace or (namespace empty)
// at cluster scope; a single object's path is it plus "/<name>".
func collectionPath(group, version, plural, namespace string) string {
	p := "/apis/" + group + "/" + version
	if group == "" {
		p = "/api/" + version
	}
	if namespace != "" {
		p += "/namespaces/" + namespace
	}
	return p + "/" + plural
}

// Names that reach a path are checked first, so nothing a flag or an object
// carries can add a path segment or a query: Kubernetes' own rules for
// namespaces (an RFC 1123 label), object names (an RFC 1123 subdomain) and
// Secret keys.
var (
	labelName     = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	subdomainName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
	secretKeyName = regexp.MustCompile(`^[-._a-zA-Z0-9]+$`)
)

func validNamespace(s string) bool { return len(s) <= 63 && labelName.MatchString(s) }
func validName(s string) bool      { return len(s) <= 253 && subdomainName.MatchString(s) }
func validDataKey(s string) bool   { return len(s) <= 253 && secretKeyName.MatchString(s) }

// The accessors below read a decoded object, treating a missing or mistyped
// field as empty: what the API server answered decides, and every caller
// treats empty as absent.

func mapOf(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func listOf(v any) []any {
	l, _ := v.([]any)
	return l
}

// field walks nested maps.
func field(v any, path ...string) any {
	for _, p := range path {
		v = mapOf(v)[p]
	}
	return v
}

// stringMap reads labels or annotations; nil when there are none.
func stringMap(v any) map[string]string {
	m := mapOf(v)
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, val := range m {
		if s, ok := val.(string); ok {
			out[k] = s
		}
	}
	return out
}

// timeOf reads an RFC 3339 timestamp, the form of every Kubernetes time.
func timeOf(v any) (time.Time, bool) {
	s := str(v)
	if s == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, s)
	return t, err == nil
}
