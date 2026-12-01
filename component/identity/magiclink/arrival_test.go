package magiclink

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uptrace/bun/driver/pgdriver"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	"github.com/znasllc-io/memql/component/identity"
	memqlengine "github.com/znasllc-io/memql/component/memql"
)

// arrival_test.go -- a person who arrives with no invitation waits (client
// approval design, step 4, "Arrivals with no invitation"; Task E2).
//
// The registration mode decides whether a stranger MAY register. This is the
// second question, asked only once the mode has said yes: does anything place
// them in an account? When nothing does, Issue files an access request -- the
// row, the reviewers' notice and the audit the waitlist writes -- and mints
// nothing, so no link exists that could create a user row in no account.
//
// The engine is faked so every write is observable, and the registration
// policy is the issuer's own Cfg (the fake answers no settings row), so these
// tests change no shared state. The one test that needs the reviewers' notice
// to go out reads and writes the shared notice-throttle table under a
// recipient no other run uses.

// arrivalEngine answers the reads Issue makes and records every write.
type arrivalEngine struct {
	mu sync.Mutex
	// users are the addresses that already have an active user row.
	users map[string]bool
	// lookupErr fails the user lookup, the read that tells a returning person
	// from a new one.
	lookupErr error
	// invited is the address a valid, pending invitation was issued for.
	invited string
	// requests are the access requests written, by id: the address and the
	// status the pending read answers from. A test decides one by setting its
	// status (decide). pendingErr fails that read.
	requests   map[string]*arrivalRequest
	pendingErr error
	writes     []string
	unknown    []string
}

type arrivalRequest struct{ email, status string }

var (
	arrivalAddressArg  = regexp.MustCompile(`primaryEmail: "([^"]*)"`)
	arrivalRequestArgs = regexp.MustCompile(`requestId: "([^"]*)",email: "([^"]*)"`)
	arrivalPendingArg  = regexp.MustCompile(`email: "([^"]*)"`)
)

// decide sets the status of every access request written so far.
func (e *arrivalEngine) decide(status string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range e.requests {
		r.status = status
	}
}

func (e *arrivalEngine) Execute(_ context.Context, q string) (*memqlengine.ExecuteResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	empty := &memqlengine.ExecuteResult{Bundle: &memqlv1.GraphBundle{}}
	switch {
	case q == "query clusterSettingsCurrent()":
		// No saved settings: the issuer's own Cfg is the policy.
		return empty, nil
	case strings.HasPrefix(q, "query userByEmail("):
		if e.lookupErr != nil {
			return nil, e.lookupErr
		}
		m := arrivalAddressArg.FindStringSubmatch(q)
		if m == nil || !e.users[m[1]] {
			return empty, nil
		}
		return arrivalNode("v1:identity:user:u-"+m[1], map[string]*structpb.Value{
			"primaryEmail": structpb.NewStringValue(m[1]),
			"role":         structpb.NewStringValue("writer"),
			"active":       structpb.NewBoolValue(true),
		}), nil
	case strings.HasPrefix(q, "query userInvitationByTokenHash("):
		if e.invited == "" {
			return empty, nil
		}
		return arrivalNode("v1:identity:invitation:inv-1", map[string]*structpb.Value{
			"kind":         structpb.NewStringValue("user"),
			"status":       structpb.NewStringValue("pending"),
			"active":       structpb.NewBoolValue(true),
			"inviteeEmail": structpb.NewStringValue(e.invited),
			"inviteeRole":  structpb.NewStringValue("reader"),
			"expiresAt":    structpb.NewStringValue(time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)),
		}), nil
	case strings.HasPrefix(q, "query pendingAccessRequestsForEmail("):
		// The database's narrowing: pending, and the address contains the one
		// asked about in any letter case. The store matches exactly.
		if e.pendingErr != nil {
			return nil, e.pendingErr
		}
		m := arrivalPendingArg.FindStringSubmatch(q)
		var nodes []*memqlv1.MemoryNode
		for id, r := range e.requests {
			if m != nil && r.status == "pending" && strings.Contains(strings.ToLower(r.email), strings.ToLower(m[1])) {
				nodes = append(nodes, arrivalNode("v1:identity:accessRequest:"+id, map[string]*structpb.Value{
					"email":  structpb.NewStringValue(r.email),
					"status": structpb.NewStringValue(r.status),
				}).Bundle.Nodes...)
			}
		}
		return &memqlengine.ExecuteResult{Bundle: &memqlv1.GraphBundle{Nodes: nodes}}, nil
	case strings.HasPrefix(q, "mutation "):
		e.writes = append(e.writes, q)
		if m := arrivalRequestArgs.FindStringSubmatch(q); m != nil && strings.HasPrefix(q, "mutation createAccessRequest(") {
			if e.requests == nil {
				e.requests = map[string]*arrivalRequest{}
			}
			e.requests[m[1]] = &arrivalRequest{email: m[2], status: "pending"}
		}
		return empty, nil
	}
	e.unknown = append(e.unknown, q)
	return empty, nil
}

func arrivalNode(id string, fields map[string]*structpb.Value) *memqlengine.ExecuteResult {
	fields["id"] = structpb.NewStringValue(id)
	return &memqlengine.ExecuteResult{Bundle: &memqlv1.GraphBundle{Nodes: []*memqlv1.MemoryNode{{
		Id:      id,
		Payload: &structpb.Struct{Fields: fields},
	}}}}
}

// written counts the writes of one mutation ("" for any), optionally only
// those naming an address.
func (e *arrivalEngine) written(mutation, email string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, w := range e.writes {
		if mutation != "" && !strings.HasPrefix(w, "mutation "+mutation+"(") {
			continue
		}
		if email != "" && !strings.Contains(w, `"`+email+`"`) {
			continue
		}
		n++
	}
	return n
}

// arrivalSender records which messages left: sign-in links, and the
// reviewers' notice that a request is waiting.
type arrivalSender struct {
	mu      sync.Mutex
	links   []string
	notices []string
}

func (s *arrivalSender) SendMagicLink(_ context.Context, in SendInput) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.links = append(s.links, in.Email)
	return nil
}

func (s *arrivalSender) SendSignInDisabledNotice(context.Context, NoticeInput) error { return nil }

func (s *arrivalSender) SendAccessRequestNotice(_ context.Context, to string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notices = append(s.notices, to)
	return nil
}

// arrivalSeam stands in for the node's placement check and records every
// question it was asked, as "email|role".
type arrivalSeam struct {
	mu     sync.Mutex
	answer func(email, role string) (bool, error)
	asked  []string
}

func (s *arrivalSeam) placed(_ context.Context, email, role string) (bool, error) {
	s.mu.Lock()
	s.asked = append(s.asked, email+"|"+role)
	s.mu.Unlock()
	return s.answer(email, role)
}

func answers(placed bool) func(string, string) (bool, error) {
	return func(string, string) (bool, error) { return placed, nil }
}

type arrivalRig struct {
	iss    *Issuer
	engine *arrivalEngine
	sender *arrivalSender
	audit  *auditRecorder
	seam   *arrivalSeam
}

// newArrivalRig builds an issuer under `mode` whose placement check answers
// `answer`. team.test is the cluster's internal domain, allowed.test the one
// domain_restricted admits.
func newArrivalRig(mode identity.RegistrationMode, answer func(string, string) (bool, error)) *arrivalRig {
	r := &arrivalRig{
		engine: &arrivalEngine{users: map[string]bool{}},
		sender: &arrivalSender{},
		audit:  &auditRecorder{},
		seam:   &arrivalSeam{answer: answer},
	}
	r.iss = &Issuer{
		Cfg: identity.Config{
			BaseURL:             "https://identity.test",
			BrandName:           "MemQL",
			RegistrationMode:    mode,
			RegistrationDomains: []string{"allowed.test"},
			InternalDomains:     []string{"team.test"},
			InternalDefaultRole: "writer",
		},
		Store:         &identity.Store{Engine: r.engine, Logger: slog.Default()},
		Sender:        r.sender,
		Audit:         r.audit,
		Logger:        slog.Default(),
		ArrivalPlaced: r.seam.placed,
	}
	return r
}

func (r *arrivalRig) issue(t *testing.T, in IssueInput) (IssueResult, error) {
	t.Helper()
	in.AdminSession = true
	res, err := r.iss.Issue(context.Background(), in)
	if len(r.engine.unknown) > 0 {
		t.Fatalf("Issue reached constructs the fake does not model: %s", strings.Join(r.engine.unknown, "; "))
	}
	return res, err
}

// requireNothingMinted is the half of "waits" a caller cannot see: no
// sign-in link, no magic-link row, and so nothing that could later create a
// user row.
func (r *arrivalRig) requireNothingMinted(t *testing.T, email string) {
	t.Helper()
	if n := r.engine.written("createMagicLinkRequest", ""); n != 0 {
		t.Errorf("%d magicLinkRequest row(s) were written for %s, want 0: a row is a credential, and its first "+
			"use would create a user row in no account", n, email)
	}
	if n := r.engine.written("createUserOnFirstLogin", ""); n != 0 {
		t.Errorf("%d user row(s) were written, want 0", n)
	}
	if len(r.sender.links) != 0 {
		t.Errorf("sign-in links went to %v, want none", r.sender.links)
	}
}

// openNoticeDB opens the shared database for the reviewers' notice throttle,
// which NotifyAccessRequests claims with a row per recipient. Without it the
// notice cannot be sent at all, so this is what makes "the reviewers are
// notified" observable.
func openNoticeDB(t *testing.T) *sql.DB {
	t.Helper()
	ctx := context.Background()
	reachable, err := dbtest.EnsureSchema(ctx)
	if err != nil {
		t.Fatalf("dbtest.EnsureSchema: %v", err)
	}
	if !reachable {
		dbtest.Unreachable(t, "arrival access-request notice", dbtest.DSN(), sql.ErrConnDone)
	}
	db := sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN())))
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// TestAnOpenModeArrivalWithNoAccountWaits pins Review Focus 5: an open-mode
// arrival that nothing places files an access request and gets no link, so no
// user row and no session can follow.
func TestAnOpenModeArrivalWithNoAccountWaits(t *testing.T) {
	db := openNoticeDB(t)
	reviewer := fmt.Sprintf("reviewer-%d@example.test", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM memql_access_request_notices WHERE recipient = $1`, reviewer)
	})
	r := newArrivalRig(identity.RegistrationModeOpen, answers(false))
	r.iss.Cfg.AccessRequestNotifyEmails = []string{reviewer}
	r.iss.Store.DirectDB = func() *sql.DB { return db }

	res, err := r.issue(t, IssueInput{Email: "newcomer@acme.test", SourceIP: "203.0.113.7", UserAgent: "test-agent"})
	if !errors.Is(err, ErrAccessRequestPath) {
		t.Fatalf("Issue = %v, want ErrAccessRequestPath: an open cluster no longer signs a stranger in "+
			"before somebody places them in an account", err)
	}
	if res.RequestId != "" || res.BindingNonce != "" {
		t.Errorf("a waiting arrival was handed request material %+v; there is nothing to complete", res)
	}
	r.requireNothingMinted(t, "newcomer@acme.test")
	if n := r.engine.written("createAccessRequest", "newcomer@acme.test"); n != 1 {
		t.Fatalf("%d access request(s) were filed for the arrival, want exactly 1: %v", n, r.engine.writes)
	}
	if got := r.seam.asked; len(got) != 1 || got[0] != "newcomer@acme.test|reader" {
		t.Errorf("the placement check was asked %v, want once, for the role the first sign-in would write (reader)", got)
	}
	// The reviewers hear of it as they hear of a waitlist request.
	if len(r.sender.notices) != 1 || r.sender.notices[0] != reviewer {
		t.Errorf("reviewer notices = %v, want one to %s", r.sender.notices, reviewer)
	}
	ev := r.audit.find("access_request_created")
	if ev == nil {
		t.Fatal("no access_request_created audit row")
	}
	if ev.Detail["reason"] != "awaiting_placement" {
		t.Errorf("access_request_created detail = %v, want reason awaiting_placement, which is what tells this "+
			"request from a waitlist one", ev.Detail)
	}
	if ev.TargetEmail != "newcomer@acme.test" || ev.SourceIP != "203.0.113.7" {
		t.Errorf("the audit row names %q from %q, want the arrival and their address", ev.TargetEmail, ev.SourceIP)
	}
	if r.audit.find("magic_link_issued") != nil {
		t.Error("a magic_link_issued row was written for an arrival that got no link")
	}
}

// A domain join is the second way in: the seam says the address joins an
// account, and the person signs in as before.
func TestAnArrivalOnAJoiningDomainSignsIn(t *testing.T) {
	r := newArrivalRig(identity.RegistrationModeOpen, answers(true))

	res, err := r.issue(t, IssueInput{Email: "colleague@client.test"})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if res.RequestId == "" {
		t.Error("a placed arrival got no request id to poll")
	}
	if n := r.engine.written("createMagicLinkRequest", "colleague@client.test"); n != 1 {
		t.Errorf("%d magicLinkRequest row(s), want 1", n)
	}
	if len(r.sender.links) != 1 {
		t.Errorf("links sent = %v, want one", r.sender.links)
	}
	if n := r.engine.written("createAccessRequest", ""); n != 0 {
		t.Errorf("a placed arrival also filed %d access request(s)", n)
	}
	if len(r.seam.asked) != 1 {
		t.Errorf("the placement check was asked %d time(s), want 1", len(r.seam.asked))
	}
}

// The first way in: a role that is primary staff by rule is membership of the
// primary account by rule. The seam here is the node's own first arm, so what
// this pins is that the issuer asks about the role the first sign-in will
// WRITE: the internal default for the cluster's own domains, reader otherwise.
func TestAnArrivalWhoseRoleIsPrimaryStaffSignsIn(t *testing.T) {
	byRole := func(_ string, role string) (bool, error) { return auth.IsClusterOperator(auth.Role(role)), nil }

	t.Run("an internal address whose default role is admin", func(t *testing.T) {
		r := newArrivalRig(identity.RegistrationModeOpen, byRole)
		r.iss.Cfg.InternalDefaultRole = "admin"
		if _, err := r.issue(t, IssueInput{Email: "ops@team.test"}); err != nil {
			t.Fatalf("Issue: %v", err)
		}
		if got := r.seam.asked; len(got) != 1 || got[0] != "ops@team.test|admin" {
			t.Fatalf("the placement check was asked %v, want the internal default role admin", got)
		}
		if len(r.sender.links) != 1 || r.engine.written("createAccessRequest", "") != 0 {
			t.Errorf("links=%v requests=%d, want a link and no request", r.sender.links, r.engine.written("createAccessRequest", ""))
		}
	})

	t.Run("an internal address whose default role is writer waits", func(t *testing.T) {
		r := newArrivalRig(identity.RegistrationModeOpen, byRole)
		_, err := r.issue(t, IssueInput{Email: "colleague@team.test"})
		if !errors.Is(err, ErrAccessRequestPath) {
			t.Fatalf("Issue = %v, want ErrAccessRequestPath: the cluster's own domain is no way into the "+
				"primary account (open question 2)", err)
		}
		if got := r.seam.asked; len(got) != 1 || got[0] != "colleague@team.test|writer" {
			t.Errorf("the placement check was asked %v, want the internal default role writer", got)
		}
		r.requireNothingMinted(t, "colleague@team.test")
	})

	t.Run("any other address is asked about reader", func(t *testing.T) {
		r := newArrivalRig(identity.RegistrationModeOpen, byRole)
		if _, err := r.issue(t, IssueInput{Email: "stranger@elsewhere.test"}); !errors.Is(err, ErrAccessRequestPath) {
			t.Fatalf("Issue = %v, want ErrAccessRequestPath", err)
		}
		if got := r.seam.asked; len(got) != 1 || got[0] != "stranger@elsewhere.test|reader" {
			t.Errorf("the placement check was asked %v, want reader", got)
		}
	})
}

// Unchanged: a returning person, an invited person and the bootstrap owner are
// not arrivals the check is about, so it is never asked and they get a link
// exactly as before -- whatever it would have answered.
func TestAnExistingUserAndAnInvitationAreUnchanged(t *testing.T) {
	never := func(email, role string) (bool, error) { return false, nil }

	t.Run("a returning person on the API path, which does not say they exist", func(t *testing.T) {
		r := newArrivalRig(identity.RegistrationModeOpen, never)
		r.engine.users["back@acme.test"] = true
		if _, err := r.issue(t, IssueInput{Email: "back@acme.test"}); err != nil {
			t.Fatalf("Issue: %v", err)
		}
		r.requireLinkAndNoQuestion(t)
	})

	t.Run("a returning person the sign-in page already recognised", func(t *testing.T) {
		r := newArrivalRig(identity.RegistrationModeOpen, never)
		if _, err := r.issue(t, IssueInput{Email: "back@acme.test", ExistingUser: true}); err != nil {
			t.Fatalf("Issue: %v", err)
		}
		r.requireLinkAndNoQuestion(t)
	})

	t.Run("an invited person, under open and under invite_only", func(t *testing.T) {
		for _, mode := range []identity.RegistrationMode{identity.RegistrationModeOpen, identity.RegistrationModeInviteOnly} {
			r := newArrivalRig(mode, never)
			r.engine.invited = "invited@acme.test"
			if _, err := r.issue(t, IssueInput{Email: "invited@acme.test", InvitationId: "mql_inv_token"}); err != nil {
				t.Fatalf("%s: Issue: %v", mode, err)
			}
			r.requireLinkAndNoQuestion(t)
		}
	})

	t.Run("the bootstrap owner", func(t *testing.T) {
		r := newArrivalRig(identity.RegistrationModeInviteOnly, never)
		if _, err := r.issue(t, IssueInput{Email: "owner@acme.test", Bootstrap: true}); err != nil {
			t.Fatalf("Issue: %v", err)
		}
		r.requireLinkAndNoQuestion(t)
	})
}

func (r *arrivalRig) requireLinkAndNoQuestion(t *testing.T) {
	t.Helper()
	if len(r.seam.asked) != 0 {
		t.Errorf("the placement check was asked %v for somebody who is not a new arrival", r.seam.asked)
	}
	if len(r.sender.links) != 1 || r.engine.written("createMagicLinkRequest", "") != 1 {
		t.Errorf("links=%v rows=%d, want one link and one row, as before", r.sender.links, r.engine.written("createMagicLinkRequest", ""))
	}
	if n := r.engine.written("createAccessRequest", ""); n != 0 {
		t.Errorf("%d access request(s) were filed for somebody who is not a new arrival", n)
	}
}

// A check that fails refuses and mints nothing: not a link, which could create
// a user in no account, and not a request, which would queue somebody a domain
// may have placed.
func TestAFailedArrivalCheckIssuesNothing(t *testing.T) {
	t.Run("the placement check fails", func(t *testing.T) {
		cause := errors.New("groups: accountForDomainJoin: connection reset")
		r := newArrivalRig(identity.RegistrationModeOpen, func(string, string) (bool, error) { return false, cause })
		_, err := r.issue(t, IssueInput{Email: "newcomer@acme.test"})
		if err == nil {
			t.Fatal("a failed placement check issued anyway")
		}
		if !errors.Is(err, cause) || !strings.Contains(err.Error(), "magiclink: could not tell whether this address joins an account") {
			t.Errorf("err = %v, want the refusal naming the check and wrapping its cause", err)
		}
		if errors.Is(err, ErrAccessRequestPath) || errors.Is(err, ErrEmailNotAllowed) {
			t.Errorf("err = %v reads as an ordinary answer; a failed check is neither", err)
		}
		r.requireNothingMinted(t, "newcomer@acme.test")
		if n := r.engine.written("", ""); n != 0 {
			t.Errorf("a failed check wrote %d row(s): %v", n, r.engine.writes)
		}
	})

	t.Run("the address's user row cannot be read", func(t *testing.T) {
		// Without it nobody can tell a returning person from a new one, and
		// treating them as returning would mint a link whose first use creates
		// a user row in no account.
		r := newArrivalRig(identity.RegistrationModeOpen, answers(true))
		r.engine.lookupErr = errors.New("database unavailable")
		if _, err := r.issue(t, IssueInput{Email: "newcomer@acme.test"}); err == nil {
			t.Fatal("an unreadable user row was treated as an answer")
		}
		r.requireNothingMinted(t, "newcomer@acme.test")
		if n := r.engine.written("", ""); n != 0 {
			t.Errorf("an unreadable user row still wrote %d row(s): %v", n, r.engine.writes)
		}
	})
}

// domain_restricted admits an allowed domain exactly as open admits anybody, so
// an allowed-domain stranger nothing places waits too. A disallowed domain is
// refused by the mode before the question arises.
func TestADomainRestrictedArrivalWaitsToo(t *testing.T) {
	r := newArrivalRig(identity.RegistrationModeDomainRestricted, answers(false))
	if _, err := r.issue(t, IssueInput{Email: "newcomer@allowed.test"}); !errors.Is(err, ErrAccessRequestPath) {
		t.Fatalf("Issue = %v, want ErrAccessRequestPath", err)
	}
	r.requireNothingMinted(t, "newcomer@allowed.test")
	if n := r.engine.written("createAccessRequest", "newcomer@allowed.test"); n != 1 {
		t.Errorf("%d access request(s), want 1", n)
	}

	refused := newArrivalRig(identity.RegistrationModeDomainRestricted, answers(true))
	if _, err := refused.issue(t, IssueInput{Email: "outsider@elsewhere.test"}); !errors.Is(err, ErrEmailNotAllowed) {
		t.Fatalf("Issue = %v, want the mode's own refusal for a domain it does not admit", err)
	}
	if len(refused.seam.asked) != 0 {
		t.Errorf("the placement check was asked %v about an address the mode refused", refused.seam.asked)
	}
	if n := refused.engine.written("createAccessRequest", ""); n != 0 {
		t.Errorf("the refused address filed %d request(s); the page offers the waitlist instead", n)
	}
}

// The unset seam is a test's issuer, or a node that never wired one: it admits
// exactly as before. The identity node installs it (app's
// TestTheArrivalCheckIsInstalled).
func TestAnIssuerWithNoArrivalCheckAdmitsAsBefore(t *testing.T) {
	r := newArrivalRig(identity.RegistrationModeOpen, answers(false))
	r.iss.ArrivalPlaced = nil
	if _, err := r.issue(t, IssueInput{Email: "newcomer@acme.test"}); err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if len(r.sender.links) != 1 || r.engine.written("createAccessRequest", "") != 0 {
		t.Errorf("links=%v requests=%d, want a link and no request", r.sender.links, r.engine.written("createAccessRequest", ""))
	}
}

// RequestAccess keeps its mode check after the split: the waitlist form files
// a request, and a mode that would admit the address refuses it there, because
// for that person the request is Issue's to file, with its reason. The waitlist
// row's audit carries no reason, as before.
func TestTheWaitlistStillFilesItsOwnRequests(t *testing.T) {
	r := newArrivalRig(identity.RegistrationModeWaitlist, answers(true))
	if _, err := r.issue(t, IssueInput{Email: "hopeful@acme.test"}); !errors.Is(err, ErrAccessRequestPath) {
		t.Fatalf("Issue = %v, want ErrAccessRequestPath", err)
	}
	if len(r.seam.asked) != 0 {
		t.Errorf("waitlist mode asked the placement check %v; the mode already queues everybody", r.seam.asked)
	}
	if n := r.engine.written("createAccessRequest", "hopeful@acme.test"); n != 1 {
		t.Errorf("%d waitlist request(s), want 1", n)
	}
	if ev := r.audit.find("access_request_created"); ev == nil || ev.Detail["reason"] != nil {
		t.Errorf("waitlist audit row = %+v, want one with no reason", ev)
	}

	open := newArrivalRig(identity.RegistrationModeOpen, answers(false))
	if err := open.iss.RequestAccess(context.Background(), IssueInput{Email: "newcomer@acme.test"}); !errors.Is(err, ErrEmailNotAllowed) {
		t.Fatalf("RequestAccess under open = %v, want ErrEmailNotAllowed: the public form keeps its mode check", err)
	}
	if n := open.engine.written("createAccessRequest", ""); n != 0 {
		t.Errorf("RequestAccess under open filed %d request(s)", n)
	}
}

// AwaitPlacement is the directory sign-in's way to the same queue: the same
// row and audit as Issue's, for a person the provider authenticated.
func TestAwaitPlacementFilesTheSameRequest(t *testing.T) {
	r := newArrivalRig(identity.RegistrationModeDirectory, answers(false))
	err := r.iss.AwaitPlacement(context.Background(), IssueInput{Email: "staff@corp.test", WaitlistName: "Staff Person", SourceIP: "198.51.100.2"})
	if !errors.Is(err, ErrAccessRequestPath) {
		t.Fatalf("AwaitPlacement = %v, want ErrAccessRequestPath once the request is filed", err)
	}
	if n := r.engine.written("createAccessRequest", "staff@corp.test"); n != 1 {
		t.Fatalf("%d access request(s), want 1: %v", n, r.engine.writes)
	}
	if !strings.Contains(r.engine.writes[0], `name: "Staff Person"`) {
		t.Errorf("the request lost the name the provider asserted: %s", r.engine.writes[0])
	}
	ev := r.audit.find("access_request_created")
	if ev == nil || ev.Detail["reason"] != "awaiting_placement" || ev.SourceIP != "198.51.100.2" {
		t.Errorf("audit row = %+v, want reason awaiting_placement from the caller's address", ev)
	}
	var nilIssuer *Issuer
	if err := nilIssuer.AwaitPlacement(context.Background(), IssueInput{Email: "x@corp.test"}); err == nil || errors.Is(err, ErrAccessRequestPath) {
		t.Errorf("a nil issuer answered %v; it can file nothing and must say so", err)
	}
}
