package abuse

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/iotest"

	"github.com/znasllc-io/memql/component/identity"
)

// unreadable_body_test.go -- the stack judges a body only whole (2026-12-06).
//
// # The gap this file exists for
//
// The stack reads the address and the Turnstile token from a copy of the body.
// It used to hand the request on UNCHECKED whenever that copy failed to parse,
// and to hand on a body longer than it reads with no address at all, on the
// theory that the handler would refuse what the stack could not read. The
// handlers do not: POST /auth/magic-link decodes the FIRST JSON value with a
// json.Decoder and ignores what follows it, and both routes ignore fields they
// do not use. So an address the blocklist refuses got a link when the body
// carried one stray character after the JSON object, or padding past the read
// limit, or a Turnstile field of the wrong type. Measured on the routes
// themselves: TestTheAbuseChecksJudgeEveryAddressTheJSONAPIIssuesFor
// (component/identity/http) and TestTheAbuseChecksJudgeEveryAddressTheSignInFormIssuesFor
// (component/identity/web).

// recordingAudit keeps every event the stack logs.
type recordingAudit struct {
	mu     sync.Mutex
	events []identity.AuditEvent
}

func (a *recordingAudit) Log(_ context.Context, ev identity.AuditEvent) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, ev)
}

func (a *recordingAudit) reasons() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, 0, len(a.events))
	for _, ev := range a.events {
		out = append(out, ev.FailureReason)
	}
	return out
}

// handlerRead is what the handler behind the stack read from the body: the
// address, by the route's own rules, and whether it ran at all.
type handlerRead struct {
	ran   bool
	email string
}

// readLikeTheRoutes stands in for the two issue handlers. Each reads the
// address the way the real one does: the JSON API decodes the first JSON value
// from the body, the form route parses the posted form.
func readLikeTheRoutes(got *handlerRead) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.ran = true
		if r.URL.Path == webLoginPath {
			if err := r.ParseForm(); err == nil {
				got.email = r.PostForm.Get("email")
			}
		} else {
			var body struct {
				Email string `json:"email"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
				got.email = body.Email
			}
		}
		w.WriteHeader(http.StatusOK)
	})
}

// blocklistOnly is the stack with the disposable-domain blocklist on and every
// other check off, so a refusal names either the blocklist or the body.
func blocklistOnly(audit *recordingAudit) *Middleware {
	return &Middleware{
		Cfg:   identity.Config{DisposableEmailBlocklistEnabled: true},
		Audit: audit,
	}
}

const throwawayAddress = "someone@mailinator.com"

// padTo returns s with spaces appended until it is n bytes long.
func padTo(s string, n int) string {
	if len(s) >= n {
		return s
	}
	return s + strings.Repeat(" ", n-len(s))
}

func TestTheStackRefusesABodyItCannotReadWhole(t *testing.T) {
	disposableJSON := `{"email":"` + throwawayAddress + `"}`
	disposableForm := "form=email&email=someone%40mailinator.com"
	cases := []struct {
		name        string
		path        string
		contentType string
		body        string
		wantStatus  int
	}{
		{
			name: "a JSON object with one stray character after it", path: magicLinkPath,
			contentType: "application/json", body: disposableJSON + " x",
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "a JSON object followed by a second one", path: magicLinkPath,
			contentType: "application/json", body: disposableJSON + `{"email":"person@example.test"}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "a JSON object padded one byte past the limit", path: magicLinkPath,
			contentType: "application/json", body: padTo(disposableJSON, peekRequestBody+1),
			wantStatus: http.StatusRequestEntityTooLarge,
		},
		{
			name: "a JSON object whose Turnstile field is not a string", path: magicLinkPath,
			contentType: "application/json", body: `{"email":"` + throwawayAddress + `","turnstile":5}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "a form padded one byte past the limit", path: webLoginPath,
			contentType: "application/x-www-form-urlencoded", body: padTo(disposableForm+"&pad=", peekRequestBody+1),
			wantStatus: http.StatusRequestEntityTooLarge,
		},
		{
			name: "a form with an escape that does not decode", path: webLoginPath,
			contentType: "application/x-www-form-urlencoded", body: disposableForm + "&pad=%zz",
			wantStatus: http.StatusBadRequest,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			audit := &recordingAudit{}
			var got handlerRead
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", tc.contentType)
			rec := httptest.NewRecorder()
			blocklistOnly(audit).Wrap(readLikeTheRoutes(&got)).ServeHTTP(rec, req)

			if got.ran {
				t.Fatalf("the handler ran and read the address %q, which no check judged: status %d, audit %v",
					got.email, rec.Code, audit.reasons())
			}
			if rec.Code != tc.wantStatus {
				t.Errorf("status %d, want %d", rec.Code, tc.wantStatus)
			}
			if reasons := audit.reasons(); len(reasons) != 1 || reasons[0] != FailureUnreadableBody {
				t.Errorf("audit failure reasons %v, want [%s]", reasons, FailureUnreadableBody)
			}
		})
	}

	t.Run("a body that cannot be read", func(t *testing.T) {
		audit := &recordingAudit{}
		var got handlerRead
		req := httptest.NewRequest(http.MethodPost, magicLinkPath, iotest.ErrReader(errors.New("connection reset")))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		blocklistOnly(audit).Wrap(readLikeTheRoutes(&got)).ServeHTTP(rec, req)
		if got.ran {
			t.Fatal("the handler ran on a body the stack could not read")
		}
		if rec.Code != http.StatusBadRequest {
			t.Errorf("status %d, want 400", rec.Code)
		}
		if reasons := audit.reasons(); len(reasons) != 1 || reasons[0] != FailureUnreadableBody {
			t.Errorf("audit failure reasons %v, want [%s]", reasons, FailureUnreadableBody)
		}
	})
}

// The bodies the routes' callers send still pass, the largest one the stack
// reads included, and the blocklist still sees the address in each, so the
// refusals above are the body being refused rather than a stack that refuses
// everything.
func TestTheStackStillJudgesEveryBodyItCanRead(t *testing.T) {
	jsonBody := func(email string) string { return `{"email":"` + email + `"}` }
	formBody := func(email string) string { return "form=email&email=" + url.QueryEscape(email) }
	cases := []struct {
		name        string
		path        string
		contentType string
		body        func(email string) string
	}{
		{"JSON", magicLinkPath, "application/json", jsonBody},
		{"JSON padded to exactly the limit", magicLinkPath, "application/json",
			func(email string) string { return padTo(jsonBody(email), peekRequestBody) }},
		{"a form", webLoginPath, "application/x-www-form-urlencoded", formBody},
		{"a form padded to exactly the limit", webLoginPath, "application/x-www-form-urlencoded",
			func(email string) string { return padTo(formBody(email)+"&pad=", peekRequestBody) }},
	}
	serve := func(t *testing.T, path, contentType, body string) (handlerRead, *recordingAudit) {
		t.Helper()
		if len(body) > peekRequestBody {
			t.Fatalf("the body is %d bytes, past the %d-byte limit; the case measures nothing", len(body), peekRequestBody)
		}
		audit := &recordingAudit{}
		var got handlerRead
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", contentType)
		blocklistOnly(audit).Wrap(readLikeTheRoutes(&got)).ServeHTTP(httptest.NewRecorder(), req)
		return got, audit
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, audit := serve(t, tc.path, tc.contentType, tc.body("person@example.test"))
			if !got.ran || got.email != "person@example.test" {
				t.Fatalf("the handler ran=%v and read %q, want it to read person@example.test: audit %v",
					got.ran, got.email, audit.reasons())
			}
		})
		t.Run(tc.name+", naming a throwaway address", func(t *testing.T) {
			got, audit := serve(t, tc.path, tc.contentType, tc.body(throwawayAddress))
			if got.ran {
				t.Fatalf("the handler ran and read %q; the blocklist should have refused it", got.email)
			}
			if reasons := audit.reasons(); len(reasons) != 1 || reasons[0] != FailureDisposableDomain {
				t.Errorf("audit failure reasons %v, want [%s]", reasons, FailureDisposableDomain)
			}
		})
	}
}
