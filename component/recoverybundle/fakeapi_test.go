package recoverybundle

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/znasllc-io/memql/component/deploycontrol"
)

// fakeAPI is an in-memory Kubernetes API server for this package's tests:
// discovery for the groups a test serves, lists (honouring limit, continue and
// an equality labelSelector) and GETs of the objects a test puts, creates
// (POST to a collection) and updates (PUT to an object) of a served kind, canned
// answers for exact paths, and a record of every request. Tests reach it
// through the production client, deploycontrol.ClusterAPI, so an answer outside
// 2xx arrives as the same *deploycontrol.StatusError the code sees in a pod.
//
// Like a real API server it answers a list of a served kind in any namespace,
// an empty one included, and 404 only for a kind or group it does not serve. A
// create or update stamps a new metadata.resourceVersion; an update naming a
// resourceVersion other than the stored one is 409 Conflict, and one naming
// none is unconditional, as on a real server.
type fakeAPI struct {
	srv *httptest.Server

	mu       sync.Mutex
	groups   map[string]string           // API group -> the one version it serves
	kinds    map[string]bool             // "<group>/<plural>" -> namespaced
	objects  map[string][]map[string]any // "<group>/<plural>" -> stored objects
	canned   map[string]fakeAnswer       // URL path -> answer, ahead of everything else
	pageCap  map[string]int              // URL path -> most items one page holds
	requests []string                    // "<method> <path>?<query>", in order
	writes   []fakeWrite                 // every create and update the server accepted, in order
	version  int                         // the last resourceVersion a write stamped

	// intercept, when set, sees every request first (with the server's lock
	// held, so it must not call the fake's methods) and answers it by
	// returning true: a failure on one page, a hung-up connection.
	intercept func(w http.ResponseWriter, r *http.Request) bool
}

type fakeAnswer struct {
	code int
	body string
}

// fakeWrite is one accepted create or update: the method, the URL path and the
// object as the client sent it.
type fakeWrite struct {
	method, path string
	object       map[string]any
}

// fakeContinuePrefix makes every continue token carry characters a query
// string must escape, so a client that forgets to escape it reads the wrong
// page (and gets 410, as from a real server for a token it cannot use).
const fakeContinuePrefix = "a+b/c=="

// fakeContinueToken is the token for the page after offset. Behind the prefix
// it is what a real API server sends: base64url JSON whose start key is the
// last name the previous page returned (k8s.io/apiserver's EncodeContinue),
// which for a Secrets list is a Secret's name.
func fakeContinueToken(lastName string, offset int) string {
	b, err := json.Marshal(map[string]any{"v": "meta.k8s.io/v1", "rv": 1, "start": lastName + "\x00", "o": offset})
	if err != nil {
		panic(err)
	}
	return fakeContinuePrefix + base64.RawURLEncoding.EncodeToString(b)
}

// fakeContinueOffset reads a token fakeContinueToken made.
func fakeContinueOffset(tok string) (int, bool) {
	rest, ok := strings.CutPrefix(tok, fakeContinuePrefix)
	if !ok {
		return 0, false
	}
	b, err := base64.RawURLEncoding.DecodeString(rest)
	if err != nil {
		return 0, false
	}
	var v struct {
		O *int `json:"o"`
	}
	if json.Unmarshal(b, &v) != nil || v.O == nil {
		return 0, false
	}
	return *v.O, true
}

// hangUp closes the connection without answering: the client sees a transport
// error, not a status.
func hangUp(w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		panic(err)
	}
	_ = conn.Close()
}

func newFakeAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := &fakeAPI{
		groups:  map[string]string{},
		kinds:   map[string]bool{},
		objects: map[string][]map[string]any{},
		canned:  map[string]fakeAnswer{},
		pageCap: map[string]int{},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// api is the production client pointed at this server, sending no token.
func (f *fakeAPI) api() API {
	return deploycontrol.NewClusterAPIWith(f.srv.URL, "", f.srv.Client())
}

func (f *fakeAPI) serveGroup(group, version string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.groups[group] = version
}

// dropGroup makes the server answer 404 for the group and all its kinds, as a
// cluster without that operator does.
func (f *fakeAPI) dropGroup(group string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.groups, group)
}

func (f *fakeAPI) serveKind(group, plural string, namespaced bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.kinds[group+"/"+plural] = namespaced
}

// put stores obj (a JSON copy), replacing a stored object with the same
// namespace and name.
func (f *fakeAPI) put(group, plural string, obj map[string]any) {
	b, err := json.Marshal(obj)
	if err != nil {
		panic(err)
	}
	var cp map[string]any
	if err := json.Unmarshal(b, &cp); err != nil {
		panic(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	key := group + "/" + plural
	ns, name := objectRef(cp)
	for i, o := range f.objects[key] {
		if ons, oname := objectRef(o); ons == ns && oname == name {
			f.objects[key][i] = cp
			return
		}
	}
	f.objects[key] = append(f.objects[key], cp)
}

func objectRef(obj map[string]any) (ns, name string) {
	m, _ := obj["metadata"].(map[string]any)
	ns, _ = m["namespace"].(string)
	name, _ = m["name"].(string)
	return ns, name
}

// answer serves code and body for one URL path (any query), ahead of
// everything the server would otherwise answer there.
func (f *fakeAPI) answer(path string, code int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.canned[path] = fakeAnswer{code: code, body: body}
}

// unanswer withdraws a canned answer.
func (f *fakeAPI) unanswer(path string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.canned, path)
}

func (f *fakeAPI) answerJSON(path string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	f.answer(path, http.StatusOK, string(b))
}

// capPages makes lists of one URL path hold at most n items a page, which an
// API server may do whatever limit was asked for.
func (f *fakeAPI) capPages(path string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pageCap[path] = n
}

func (f *fakeAPI) requested() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

// written is every create and update the server accepted, in order.
func (f *fakeAPI) written() []fakeWrite {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.writes)
}

// stored is the stored object of a kind with that namespace and name, or nil.
func (f *fakeAPI) stored(group, plural, ns, name string) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, o := range f.objects[group+"/"+plural] {
		if ons, oname := objectRef(o); ons == ns && oname == name {
			return o
		}
	}
	return nil
}

// requestsFor counts the requests whose path (query excluded) is path.
func (f *fakeAPI) requestsFor(path string) int {
	n := 0
	for _, r := range f.requested() {
		p := strings.TrimPrefix(r, "GET ")
		if i := strings.IndexByte(p, '?'); i >= 0 {
			p = p[:i]
		}
		if p == path {
			n++
		}
	}
	return n
}

func (f *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.RequestURI())
	if f.intercept != nil && f.intercept(w, r) {
		return
	}
	if a, ok := f.canned[r.URL.Path]; ok {
		writeRaw(w, a.code, a.body)
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodPost, http.MethodPut:
	default:
		writeStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed")
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	var group, version string
	var rest []string
	switch {
	case len(parts) == 2 && parts[0] == "apis":
		f.serveDiscovery(w, parts[1])
		return
	case len(parts) >= 4 && parts[0] == "apis":
		group, version, rest = parts[1], parts[2], parts[3:]
		if f.groups[group] != version {
			writeStatus(w, http.StatusNotFound, "NotFound")
			return
		}
	case len(parts) >= 3 && parts[0] == "api" && parts[1] == "v1":
		version, rest = "v1", parts[2:]
	default:
		writeStatus(w, http.StatusNotFound, "NotFound")
		return
	}
	ns, plural, name := "", "", ""
	switch {
	case len(rest) >= 3 && rest[0] == "namespaces":
		ns, plural = rest[1], rest[2]
		if len(rest) == 4 {
			name = rest[3]
		} else if len(rest) > 4 {
			writeStatus(w, http.StatusNotFound, "NotFound")
			return
		}
	case len(rest) == 1:
		plural = rest[0]
	case len(rest) == 2:
		plural, name = rest[0], rest[1]
	default:
		writeStatus(w, http.StatusNotFound, "NotFound")
		return
	}
	key := group + "/" + plural
	namespaced, served := f.kinds[key]
	if !served || (ns != "" && !namespaced) || (ns == "" && name != "" && namespaced) {
		writeStatus(w, http.StatusNotFound, "NotFound")
		return
	}
	switch r.Method {
	case http.MethodPost:
		f.serveCreate(w, r, key, ns, name)
		return
	case http.MethodPut:
		f.serveUpdate(w, r, key, ns, name)
		return
	}
	if name != "" {
		for _, o := range f.objects[key] {
			if ons, oname := objectRef(o); ons == ns && oname == name {
				writeJSON(w, http.StatusOK, o)
				return
			}
		}
		writeStatus(w, http.StatusNotFound, "NotFound")
		return
	}
	f.serveList(w, r, key, ns, group, version)
}

// writtenObject decodes a create's or an update's body and checks that it names
// itself where it was sent: its name (from the path on an update), and its
// namespace when it states one. It answers the refusal itself and returns nil.
func writtenObject(w http.ResponseWriter, r *http.Request, ns, name string) map[string]any {
	var obj map[string]any
	if err := json.NewDecoder(r.Body).Decode(&obj); err != nil || obj == nil {
		writeStatus(w, http.StatusBadRequest, "BadRequest")
		return nil
	}
	meta, _ := obj["metadata"].(map[string]any)
	got, _ := meta["name"].(string)
	gotNS, _ := meta["namespace"].(string)
	if got == "" || (name != "" && got != name) || (gotNS != "" && gotNS != ns) {
		writeStatus(w, http.StatusBadRequest, "BadRequest")
		return nil
	}
	meta["namespace"] = ns
	return obj
}

// serveCreate is a POST to a collection: 409 AlreadyExists for a name taken,
// else the object stored with a new resourceVersion and answered 201.
func (f *fakeAPI) serveCreate(w http.ResponseWriter, r *http.Request, key, ns, name string) {
	if name != "" {
		writeStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed")
		return
	}
	obj := writtenObject(w, r, ns, "")
	if obj == nil {
		return
	}
	_, objName := objectRef(obj)
	for _, o := range f.objects[key] {
		if ons, oname := objectRef(o); ons == ns && oname == objName {
			writeStatus(w, http.StatusConflict, "AlreadyExists")
			return
		}
	}
	f.writes = append(f.writes, fakeWrite{method: r.Method, path: r.URL.Path, object: obj})
	stored := f.stamped(obj)
	f.objects[key] = append(f.objects[key], stored)
	writeJSON(w, http.StatusCreated, stored)
}

// stamped is obj with a new resourceVersion, the object and its metadata
// copied so the recorded write keeps what the client sent.
func (f *fakeAPI) stamped(obj map[string]any) map[string]any {
	out := make(map[string]any, len(obj))
	for k, v := range obj {
		out[k] = v
	}
	meta := map[string]any{}
	for k, v := range obj["metadata"].(map[string]any) {
		meta[k] = v
	}
	f.version++
	meta["resourceVersion"] = strconv.Itoa(f.version)
	out["metadata"] = meta
	return out
}

// serveUpdate is a PUT to an object: 404 when it is not stored, 409 Conflict
// when the body names a resourceVersion other than the stored one, else the
// object replaced with a new resourceVersion.
func (f *fakeAPI) serveUpdate(w http.ResponseWriter, r *http.Request, key, ns, name string) {
	if name == "" {
		writeStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed")
		return
	}
	obj := writtenObject(w, r, ns, name)
	if obj == nil {
		return
	}
	for i, o := range f.objects[key] {
		ons, oname := objectRef(o)
		if ons != ns || oname != name {
			continue
		}
		sentMeta, _ := obj["metadata"].(map[string]any)
		haveMeta, _ := o["metadata"].(map[string]any)
		sent, _ := sentMeta["resourceVersion"].(string)
		have, _ := haveMeta["resourceVersion"].(string)
		if sent != "" && sent != have {
			writeStatus(w, http.StatusConflict, "Conflict")
			return
		}
		f.writes = append(f.writes, fakeWrite{method: r.Method, path: r.URL.Path, object: obj})
		stored := f.stamped(obj)
		f.objects[key][i] = stored
		writeJSON(w, http.StatusOK, stored)
		return
	}
	writeStatus(w, http.StatusNotFound, "NotFound")
}

func (f *fakeAPI) serveDiscovery(w http.ResponseWriter, group string) {
	v, ok := f.groups[group]
	if !ok {
		writeStatus(w, http.StatusNotFound, "NotFound")
		return
	}
	gv := map[string]any{"groupVersion": group + "/" + v, "version": v}
	writeJSON(w, http.StatusOK, map[string]any{
		"kind": "APIGroup", "apiVersion": "v1", "name": group,
		"versions": []any{gv}, "preferredVersion": gv,
	})
}

func (f *fakeAPI) serveList(w http.ResponseWriter, r *http.Request, key, ns, group, version string) {
	q := r.URL.Query()
	var selKey, selValue string
	if sel := q.Get("labelSelector"); sel != "" {
		k, v, ok := strings.Cut(sel, "=")
		if !ok || strings.ContainsAny(v, ",=!") {
			writeStatus(w, http.StatusBadRequest, "BadRequest")
			return
		}
		selKey, selValue = k, v
	}
	var items []map[string]any
	for _, o := range f.objects[key] {
		ons, _ := objectRef(o)
		if ns != "" && ons != ns {
			continue
		}
		if selKey != "" {
			m, _ := o["metadata"].(map[string]any)
			labels, _ := m["labels"].(map[string]any)
			if v, _ := labels[selKey].(string); v != selValue {
				continue
			}
		}
		items = append(items, o)
	}
	slices.SortFunc(items, func(a, b map[string]any) int {
		ans, aname := objectRef(a)
		bns, bname := objectRef(b)
		if c := strings.Compare(ans, bns); c != 0 {
			return c
		}
		return strings.Compare(aname, bname)
	})

	offset := 0
	if tok := q.Get("continue"); tok != "" {
		n, ok := fakeContinueOffset(tok)
		if !ok || n < 0 || n > len(items) {
			writeStatus(w, http.StatusGone, "Expired")
			return
		}
		offset = n
	}
	size := len(items) - offset
	if l, err := strconv.Atoi(q.Get("limit")); err == nil && l > 0 && l < size {
		size = l
	}
	if c := f.pageCap[r.URL.Path]; c > 0 && c < size {
		size = c
	}
	page := items[offset : offset+size]
	meta := map[string]any{"resourceVersion": "1"}
	if offset+size < len(items) {
		_, last := objectRef(page[len(page)-1])
		meta["continue"] = fakeContinueToken(last, offset+size)
	}
	apiVersion := version
	if group != "" {
		apiVersion = group + "/" + version
	}
	out := make([]any, len(page))
	for i, o := range page {
		out[i] = o
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"kind": "List", "apiVersion": apiVersion, "metadata": meta, "items": out,
	})
}

func writeStatus(w http.ResponseWriter, code int, reason string) {
	writeJSON(w, code, map[string]any{
		"kind": "Status", "apiVersion": "v1", "status": "Failure",
		"message": "fake API server: " + reason, "reason": reason, "code": code,
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	writeRaw(w, code, string(b))
}

func writeRaw(w http.ResponseWriter, code int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(body))
}
