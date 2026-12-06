package web

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/identity"
)

// device_standing_test.go -- a device is approved only by a session that
// still stands.
//
// THE FAULT. Approving on /device mints a whole new session, for another
// device, with refresh tokens of its own. The page read the approver's token
// itself (requireUserForDevice), verified its signature and went on, so it
// was the one page needing a signed-in person that never asked whether the
// session was still good. A token of a session the person had just ended with
// "sign out everywhere" could approve a device for the rest of its fifteen
// minutes, and that device stayed signed in. Measured on main before the fix:
// 200 and the device approved.

// newStandingDeviceServer is newDeviceWebServer whose approver's session and
// person are rows a test controls.
func newStandingDeviceServer(t *testing.T) (*Server, *fakeDeviceAdapter, *standingTestEngine) {
	t.Helper()
	s, adapter, _ := newDeviceWebServer(t)
	rows := &standingTestEngine{}
	s.Store = &identity.Store{Engine: rows, Logger: slog.Default()}
	return s, adapter, rows
}

// approverToken mints one more token of the approver's session.
func approverToken(t *testing.T, s *Server) string {
	t.Helper()
	tok, _, err := s.deviceFlow.Issuer.IssueAccessToken(identity.IssueInput{
		UserId: standingTestUser, SessionId: standingTestSession, Role: "owner",
	}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func approveForm() url.Values {
	return url.Values{"user_code": {deviceTestUserCode}, "action": {"approve"}}
}

func TestADeviceIsApprovedOnlyByASessionThatStands(t *testing.T) {
	t.Run("a live session approves, on its first token and on a later one", func(t *testing.T) {
		for i := 0; i < 2; i++ {
			s, adapter, _ := newStandingDeviceServer(t)
			if i == 1 {
				_ = approverToken(t, s) // the session's first token; the next one is a later one
			}
			rec := devicePost(s, approverToken(t, s), approveForm())
			if rec.Code != http.StatusOK || adapter.approvedId == "" {
				t.Fatalf("status %d, approved %q: a live session could not approve its own device", rec.Code, adapter.approvedId)
			}
		}
	})

	for _, tc := range []struct {
		name    string
		arrange func(*standingTestEngine)
	}{
		{"the session was revoked", func(e *standingTestEngine) { e.sessionRevoked = true }},
		{"the token names a session no row has", func(e *standingTestEngine) { e.sessionMissing = true }},
		{"the person was deactivated", func(e *standingTestEngine) { e.personInactive = true }},
		{"the person's role changed since the token was minted", func(e *standingTestEngine) { e.personEpoch = 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, adapter, rows := newStandingDeviceServer(t)
			first, later := approverToken(t, s), approverToken(t, s)
			if first == later {
				t.Fatal("the fixture minted the same token twice")
			}
			rows.set(tc.arrange)

			for name, tok := range map[string]string{"the session's first token": first, "a later token": later} {
				// The page itself, and the approval.
				for verb, rec := range map[string]*httptest.ResponseRecorder{
					"GET":  deviceGet(s, tok, "?user_code="+url.QueryEscape(deviceTestUserCode)),
					"POST": devicePost(s, tok, approveForm()),
				} {
					if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/login?") {
						t.Errorf("%s, %s: status %d Location %q, want the bounce to sign in that a signed-out visitor gets",
							name, verb, rec.Code, rec.Header().Get("Location"))
					}
					if strings.Contains(rec.Body.String(), "MemQL for VS Code") {
						t.Errorf("%s, %s: the approval panel was rendered", name, verb)
					}
				}
			}
			if adapter.approvedId != "" || adapter.deniedId != "" {
				t.Fatalf("approved %q, denied %q: a session that does not stand decided a device", adapter.approvedId, adapter.deniedId)
			}
			if rows.hashLookups != 0 {
				t.Errorf("the session was looked up by a bearer's hash %d time(s); that finds a session's first token only", rows.hashLookups)
			}
		})
	}

	// A check that cannot be made is not a sign-out and not an approval.
	t.Run("the rows cannot be read", func(t *testing.T) {
		s, adapter, rows := newStandingDeviceServer(t)
		tok := approverToken(t, s)
		rows.set(func(e *standingTestEngine) { e.unreadable = context.DeadlineExceeded })

		rec := devicePost(s, tok, approveForm())
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("status %d, want 503", rec.Code)
		}
		if rec.Header().Get("Location") != "" {
			t.Errorf("bounced to %q: a failed read must not send a signed-in person to sign in", rec.Header().Get("Location"))
		}
		if adapter.approvedId != "" {
			t.Fatalf("approved %q on a session nobody could check", adapter.approvedId)
		}

		// And once the rows are back, the same token approves.
		rows.reset()
		if rec := devicePost(s, tok, approveForm()); rec.Code != http.StatusOK || adapter.approvedId == "" {
			t.Errorf("after the rows came back: status %d, approved %q", rec.Code, adapter.approvedId)
		}
	})
}

// THE GUESS BUDGET IS STILL SPENT ONLY BY CALLERS WHO CAN ASK THE ORACLE.
//
// The page answers questions about a 40-bit code, so signed-in attempts are
// rate limited per address. A caller whose session is over is bounced before
// anything about the code is read, exactly as a signed-out one is, so it must
// not spend the budget of the people behind the same address who can.
func TestARefusedSessionDoesNotSpendTheGuessBudget(t *testing.T) {
	t.Setenv(envDeviceVerifyPerHour, "3")
	s, _, rows := newStandingDeviceServer(t)
	tok := approverToken(t, s)

	rows.set(func(e *standingTestEngine) { e.sessionRevoked = true })
	for i := 0; i < 10; i++ {
		if rec := deviceGet(s, tok, "?user_code="+url.QueryEscape(deviceTestUserCode)); rec.Code != http.StatusSeeOther {
			t.Fatalf("visit %d on a revoked session: status %d, want the bounce", i, rec.Code)
		}
	}

	rows.reset()
	for i := 0; i < 3; i++ {
		if rec := deviceGet(s, tok, ""); rec.Code != http.StatusOK {
			t.Fatalf("request %d on a live session: status %d, want 200. The refused visits above spent the budget", i, rec.Code)
		}
	}
}

// EVERY PAGE THAT VERIFIES A TOKEN ASKS WHETHER ITS SESSION STANDS.
//
// This package verifies tokens itself in a handful of places, and the device
// page was the one that forgot the second question. So this reads the source:
// a function that calls VerifyAccessToken must also call SessionStanding.
func TestEveryPageThatVerifiesATokenAsksWhetherItsSessionStands(t *testing.T) {
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var verifiers []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			calls := map[string]bool{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
						calls[sel.Sel.Name] = true
					}
				}
				return true
			})
			if !calls["VerifyAccessToken"] {
				continue
			}
			verifiers = append(verifiers, fn.Name.Name)
			if !calls["SessionStanding"] {
				t.Errorf("%s (%s) verifies an access token and never asks whether its session still stands.\n"+
					"A signature says the token was minted and has not expired; it does not say the person has since\n"+
					"signed out, lost the role it was minted with, or been deactivated. Call s.SessionStanding with the\n"+
					"claims (me_tokens.go).", fn.Name.Name, name)
			}
		}
	}
	sort.Strings(verifiers)
	want := []string{"optionalUser", "requireUser", "requireUserForDevice", "sessionClaims"}
	if strings.Join(verifiers, ",") != strings.Join(want, ",") {
		t.Errorf("the functions that verify a token are %v, want %v: a new one landed, or one was renamed; "+
			"check it asks about the session and update this list", verifiers, want)
	}
}
