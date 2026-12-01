package magiclink

import (
	"errors"
	"testing"

	"github.com/znasllc-io/memql/component/identity"
)

// access_request_dedup_test.go -- an address keeps one pending access request
// (identity.Store.FileAccessRequest; client approval design, step 4; Task FX1,
// E2's concern 3).
//
// A person whom nothing places waits in the access-request queue, and before
// this every attempt to sign in filed another request: a row, an audit event
// and a notice per attempt. These tests run the issuer over the arrival rig's
// fake engine, which answers the pending read from the requests it was asked
// to write. The rig wires no direct connection, so the address lock degrades
// to an unlocked read and write (the store's own database test holds the lock
// across replicas), and the reviewers' notice fails for want of its throttle
// table: each notice the issuer attempts is therefore one
// access_request_notification_failed audit event, which is how these tests
// count the notices.

// auditCount is how many audit events of action the issuer wrote.
func (r *arrivalRig) auditCount(action string) int {
	n := 0
	for _, ev := range r.audit.events {
		if ev.Action == action {
			n++
		}
	}
	return n
}

// While a request of the address is pending, another attempt, in any letter
// case and with any spaces around it, files nothing, audits nothing and tells
// nobody, and answers the same receipt.
func TestAWaitingPersonFilesOneRequestWhileItIsPending(t *testing.T) {
	r := newArrivalRig(identity.RegistrationModeOpen, answers(false))

	for _, email := range []string{"waiting@acme.test", "Waiting@Acme.TEST", "  waiting@acme.test  "} {
		if _, err := r.issue(t, IssueInput{Email: email}); !errors.Is(err, ErrAccessRequestPath) {
			t.Fatalf("Issue(%q) = %v, want ErrAccessRequestPath: a person still waiting sees the receipt again", email, err)
		}
		r.requireNothingMinted(t, email)
	}
	if n := r.engine.written("createAccessRequest", ""); n != 1 {
		t.Fatalf("%d access requests were filed for one waiting address, want 1: %v", n, r.engine.writes)
	}
	if n := r.auditCount("access_request_created"); n != 1 {
		t.Errorf("%d access_request_created events for one request, want 1", n)
	}
	if n := r.auditCount("access_request_notification_failed"); n != 1 {
		t.Errorf("the reviewers' notice was attempted %d times for one request, want 1", n)
	}
	if got := r.seam.asked; len(got) != 3 {
		t.Errorf("the placement check was asked %d times, want once per attempt: a placement since must still let the person in", len(got))
	}

	// Another address is its own request.
	if _, err := r.issue(t, IssueInput{Email: "other@acme.test"}); !errors.Is(err, ErrAccessRequestPath) {
		t.Fatalf("Issue = %v, want ErrAccessRequestPath", err)
	}
	if n := r.engine.written("createAccessRequest", ""); n != 2 {
		t.Errorf("%d requests after a second address, want 2", n)
	}
}

// A request that was decided or expired is history: the next attempt files a
// new pending request, audited and announced as any. A refusal was about that
// request at that time, and an approval delivered an invitation; neither
// closes the queue to the address.
func TestADecidedRequestIsNotReused(t *testing.T) {
	for _, status := range []string{"approved", "rejected", "expired"} {
		t.Run(status, func(t *testing.T) {
			r := newArrivalRig(identity.RegistrationModeOpen, answers(false))
			if _, err := r.issue(t, IssueInput{Email: "again@acme.test"}); !errors.Is(err, ErrAccessRequestPath) {
				t.Fatalf("Issue = %v, want ErrAccessRequestPath", err)
			}
			r.engine.decide(status)
			if _, err := r.issue(t, IssueInput{Email: "again@acme.test"}); !errors.Is(err, ErrAccessRequestPath) {
				t.Fatalf("Issue after the request was %s = %v, want ErrAccessRequestPath", status, err)
			}
			if n := r.engine.written("createAccessRequest", "again@acme.test"); n != 2 {
				t.Fatalf("%d requests after the first was %s, want 2", n, status)
			}
			if n := r.auditCount("access_request_created"); n != 2 {
				t.Errorf("%d access_request_created events, want 2", n)
			}
		})
	}
}

// The waitlist form is the same queue: a person who waits for placement and
// then fills in the form, or fills it in twice, keeps one request.
func TestTheWaitlistFormSharesTheAddressesRequest(t *testing.T) {
	r := newArrivalRig(identity.RegistrationModeWaitlist, answers(false))
	for i := 0; i < 2; i++ {
		if err := r.iss.RequestAccess(t.Context(), IssueInput{Email: "listed@acme.test", WaitlistName: "Listed"}); !errors.Is(err, ErrAccessRequestPath) {
			t.Fatalf("RequestAccess = %v, want ErrAccessRequestPath", err)
		}
	}
	if n := r.engine.written("createAccessRequest", "listed@acme.test"); n != 1 {
		t.Fatalf("%d waitlist requests for one address, want 1", n)
	}
	if err := r.iss.AwaitPlacement(t.Context(), IssueInput{Email: "LISTED@acme.test"}); !errors.Is(err, ErrAccessRequestPath) {
		t.Fatalf("AwaitPlacement = %v, want ErrAccessRequestPath", err)
	}
	if n := r.engine.written("createAccessRequest", ""); n != 1 {
		t.Errorf("a directory arrival filed a second request for an address on the waitlist: %d", n)
	}
}

// A read of the queue that fails is no evidence the address is not waiting:
// the attempt is refused, files nothing and mints nothing.
func TestAFailedPendingReadFilesNothing(t *testing.T) {
	r := newArrivalRig(identity.RegistrationModeOpen, answers(false))
	r.engine.pendingErr = errors.New("database unavailable")
	_, err := r.issue(t, IssueInput{Email: "blip@acme.test"})
	if err == nil || errors.Is(err, ErrAccessRequestPath) {
		t.Fatalf("Issue = %v, want an error that is not the receipt", err)
	}
	if n := r.engine.written("createAccessRequest", ""); n != 0 {
		t.Errorf("%d requests were filed on an unreadable queue", n)
	}
	r.requireNothingMinted(t, "blip@acme.test")
	if r.audit.find("access_request_created") != nil {
		t.Error("an access_request_created event was written for a request that was not filed")
	}
}
