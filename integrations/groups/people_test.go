package groups

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
)

// rosterAnswer stands in for the account roster the production adapter reads
// (engineAdapter.ManageAccount with no change): groupPeople asks it whether the
// caller sees a client account's people before it lists them (Task B13). It
// answers reads only. A door that tried to change an account through it would
// be a case that meant the real adapter, so a change is an error here.
type rosterAnswer struct {
	Engine
	seesPeople bool
	refusal    error
	asked      *[]string
}

func (r rosterAnswer) ManageAccount(_ context.Context, accountID string, args map[string]any) (map[string]any, error) {
	if r.asked != nil {
		*r.asked = append(*r.asked, accountID)
	}
	if args != nil {
		return nil, fmt.Errorf("the roster double answers reads only, and was asked to %v on %s", args["operation"], accountID)
	}
	if r.refusal != nil {
		return nil, r.refusal
	}
	return map[string]any{"accountId": accountID, "seesPeople": r.seesPeople}, nil
}

func TestOrganizationPeopleNeverEnumeratesAnotherClient(t *testing.T) {
	_, stub := newFixture(t)
	// The account roster lets the caller see acme's people, so what is held
	// here is what the roster lists once it may be listed.
	i := New(rosterAnswer{Engine: stub, seesPeople: true}, func(string, ...any) {})
	stub.groups["beta"] = map[string]any{"id": "beta", "accountId": "beta", "status": StatusActive, "kind": KindAccount}
	stub.users["our-person"] = map[string]any{"id": "our-person", "role": "reader", "active": true, "displayName": "Ours", "primaryEmail": "ours@example.test", "preferences": map[string]any{"private": "never-project"}}
	stub.users["their-person"] = map[string]any{"id": "their-person", "role": "reader", "active": true, "displayName": "Theirs"}
	stub.members["acct-acme"] = []any{map[string]any{"id": "m-1", "groupId": "acct-acme", "userId": "our-person", "status": StatusActive}}
	stub.members["beta"] = []any{map[string]any{"id": "m-2", "groupId": "beta", "userId": "their-person", "status": StatusActive}}
	ms := &organizationMembershipSource{groups: []string{"acct-acme"}}
	previousMembership, previousGrants := auth.InstalledMembershipSource(), auth.InstalledGrantSource()
	auth.SetMembershipSource(ms)
	auth.SetGrantSource(organizationGrantSource{})
	t.Cleanup(func() { auth.SetMembershipSource(previousMembership); auth.SetGrantSource(previousGrants) })
	res, err := i.handleGroupPeople(memberCtx(), map[string]any{"groupId": "acct-acme"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	rows := memql.MaterializeRows(res)
	if len(rows) != 1 {
		t.Fatalf("wrong roster: %#v", rows)
	}
	person, _ := rows[0]["payload"].(map[string]any)
	if rowString(person, "displayName") != "Ours" {
		t.Fatalf("wrong organization roster: %#v", rows)
	}
	if _, ok := person["preferences"]; ok {
		t.Fatal("private user fields leaked into the organization roster")
	}
	if _, err := i.handleGroupPeople(memberCtx(), map[string]any{"groupId": "beta"}, 0); err == nil {
		t.Fatal("cross-account roster admitted")
	}
	ms.groups = nil
	if _, err := New(rosterAnswer{Engine: stub, seesPeople: true}, nil).handleGroupPeople(memberCtx(), map[string]any{"groupId": "acct-acme"}, 0); err == nil {
		t.Fatal("another node reused revoked membership")
	}
}

// A CLIENT ACCOUNT'S PEOPLE ARE LISTED ONLY WHEN ITS OWN ROSTER SAYS THE CALLER
// SEES THEM (client approval design, step 1, D14; Task B13): its managers and
// the primary owner. The guards before it are unchanged, so each case below
// passes them (the caller is an admin, who holds group management by role) and
// is about the roster's answer alone.
func TestGroupPeopleOfAClientAccountAsksTheAccountsRoster(t *testing.T) {
	admin := callerCtx("u-admin", auth.RoleAdmin)
	roster := func(t *testing.T, engine Engine, group string) error {
		t.Helper()
		_, err := New(engine, func(string, ...any) {}).handleGroupPeople(admin, map[string]any{"groupId": group}, 0)
		return err
	}

	t.Run("seen", func(t *testing.T) {
		_, stub := newFixture(t)
		var asked []string
		if err := roster(t, rosterAnswer{Engine: stub, seesPeople: true, asked: &asked}, "g-custom"); err != nil {
			t.Fatalf("a caller the roster lets see acme's people: %v", err)
		}
		// One read, of the group's own account, and never a change.
		if len(asked) != 1 || asked[0] != "acme" {
			t.Fatalf("the roster was asked about %v, want [acme]", asked)
		}
	})
	t.Run("not seen", func(t *testing.T) {
		_, stub := newFixture(t)
		err := roster(t, rosterAnswer{Engine: stub}, "acct-acme")
		if RefusalCode(err) != CodeCapabilityMissing {
			t.Fatalf("a caller the roster does not let see acme's people: %v, want %s", err, CodeCapabilityMissing)
		}
	})
	t.Run("the roster refuses the caller", func(t *testing.T) {
		_, stub := newFixture(t)
		refused := errors.New("account_access_refused: this client account has not added you; its owner or one of its managers can")
		if err := roster(t, rosterAnswer{Engine: stub, refusal: refused}, "acct-acme"); !errors.Is(err, refused) {
			t.Fatalf("err = %v, want the account's own refusal", err)
		}
	})
	t.Run("a node with no account roster lists no client's people", func(t *testing.T) {
		_, stub := newFixture(t)
		if err := roster(t, stub, "acct-acme"); RefusalCode(err) != CodeCapabilityMissing {
			t.Fatalf("err = %v, want %s", err, CodeCapabilityMissing)
		}
	})
	t.Run("a group of the primary account is listed as before", func(t *testing.T) {
		_, stub := newFixture(t)
		stub.groups["acct-self"] = map[string]any{"id": "acct-self", "name": "Primary", "kind": KindAccount, "accountId": "self", "status": StatusActive}
		var asked []string
		if err := roster(t, rosterAnswer{Engine: stub, asked: &asked}, "acct-self"); err != nil {
			t.Fatalf("the primary account's group: %v", err)
		}
		if err := roster(t, stub, "acct-self"); err != nil {
			t.Fatalf("the primary account's group, on a node with no account roster: %v", err)
		}
		if len(asked) != 0 {
			t.Fatalf("the roster was asked about %v for the primary account", asked)
		}
	})
}

// judgedRoster is the roster double with the engine's answer to whom the
// client boundary judges (memql.MemQLEngine.ClientBoundaryJudges) beside it;
// judgedEngine is that answer on a node with no account roster at all.
type judgedRoster struct {
	rosterAnswer
	judged bool
}

func (r judgedRoster) ClientBoundaryJudges(context.Context) bool { return r.judged }

type judgedEngine struct {
	Engine
	judged bool
}

func (e judgedEngine) ClientBoundaryJudges(context.Context) bool { return e.judged }

// THE ROSTER IS ASKED ONLY FOR A PERSON THE CLIENT BOUNDARY JUDGES (the
// controller's ruling on Review R3, finding F3). Anybody else the organization
// guard admits is listed a client's people as before client approval, whatever
// the roster would have said and on a node with no roster; a judged caller
// still needs the roster's yes; and a double that cannot say whom the boundary
// judges is judged, as the cases above show.
func TestGroupPeopleAsksTheRosterOnlyForAPersonTheBoundaryJudges(t *testing.T) {
	admin := callerCtx("u-admin", auth.RoleAdmin)
	roster := func(t *testing.T, engine Engine) error {
		t.Helper()
		_, err := New(engine, func(string, ...any) {}).handleGroupPeople(admin, map[string]any{"groupId": "acct-acme"}, 0)
		return err
	}

	t.Run("not judged: listed, and the roster not asked", func(t *testing.T) {
		_, stub := newFixture(t)
		var asked []string
		if err := roster(t, judgedRoster{rosterAnswer: rosterAnswer{Engine: stub, asked: &asked}}); err != nil {
			t.Fatalf("a caller the boundary does not judge: %v", err)
		}
		if len(asked) != 0 {
			t.Fatalf("the roster was asked about %v for a caller the boundary does not judge", asked)
		}
	})
	t.Run("not judged, on a node with no account roster: listed", func(t *testing.T) {
		_, stub := newFixture(t)
		if err := roster(t, judgedEngine{Engine: stub}); err != nil {
			t.Fatalf("a caller the boundary does not judge, with no roster to ask: %v", err)
		}
	})
	t.Run("judged: the roster's no refuses", func(t *testing.T) {
		_, stub := newFixture(t)
		var asked []string
		err := roster(t, judgedRoster{rosterAnswer: rosterAnswer{Engine: stub, asked: &asked}, judged: true})
		if RefusalCode(err) != CodeCapabilityMissing || len(asked) != 1 {
			t.Fatalf("a judged caller the roster does not show acme's people: %v, asked %v", err, asked)
		}
	})
	t.Run("judged, on a node with no account roster: refused", func(t *testing.T) {
		_, stub := newFixture(t)
		if err := roster(t, judgedEngine{Engine: stub, judged: true}); RefusalCode(err) != CodeCapabilityMissing {
			t.Fatalf("a judged caller with no roster to ask: %v, want %s", err, CodeCapabilityMissing)
		}
	})
}

// THE PRODUCTION ADAPTER JUDGES EVERYBODY WHEN ITS ENGINE CANNOT SAY WHOM THE
// BOUNDARY JUDGES: the narrowing then applies to all, which only takes away.
// The engine's own answer is asked through it in people_boundary_db_test.go.
func TestTheAdapterJudgesEverybodyWhenItsEngineCannotSay(t *testing.T) {
	if !(engineAdapter{}).ClientBoundaryJudges(callerCtx("u-member", auth.RoleWriter)) {
		t.Fatal("an adapter whose engine cannot say whom the client boundary judges answered not judged")
	}
}
