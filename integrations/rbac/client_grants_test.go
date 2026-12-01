package rbac

import (
	"context"
	"errors"
	"strings"
	"testing"

	"google.golang.org/protobuf/types/known/structpb"

	componentAuth "github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
)

// A GRANT OR A READ THAT REACHES INTO A CLIENT ACCOUNT ASKS THE ENGINE WHO
// MANAGES IT (client approval design, step 1, D14,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md).
//
// No database here. The engine's two answers (memql.MayManageClientAccount and
// MayManageClientPerson) are the double's, so what these cases hold is the
// guard's side: it asks them for the subjects that belong to a client account
// and for no other, after the four rules and never in place of one, and a
// node that cannot answer opens nothing. client_grants_db_test.go holds the
// same rules against the engine's own answers.

// clientAnswers is the recording engine with the engine's answers about a
// client account's managers. Every subject the plain recording engine knows
// is in no client account, so by default the caller manages all of them, which
// keeps the governance cases in grants_test.go about the rule they name.
type clientAnswers struct {
	*recordingEngine
	// groupAccounts is the account a group of the recording engine is tied to,
	// in the spelling a row would carry it. A group it does not name is tied
	// to none.
	groupAccounts map[string]string
	// notManaged is the client accounts, bare, the caller is not a manager of;
	// notManagedPeople the people, bare, the caller does not manage.
	notManaged       map[string]bool
	notManagedPeople map[string]bool
	// personErr is what MayManageClientPerson answers when the rows behind it
	// could not be read.
	personErr error
	// asked records every question, as "account:<id>" or "person:<id>".
	asked []string
}

func (e *clientAnswers) Execute(ctx context.Context, q string) (*memql.ExecuteResult, error) {
	res, err := e.recordingEngine.Execute(ctx, q)
	if err != nil || res == nil || res.Bundle == nil || !strings.HasPrefix(q, "query groupById") {
		return res, err
	}
	if account := e.groupAccounts[bareTestId(quotedArg(q, "groupId"))]; account != "" {
		for _, n := range res.Bundle.Nodes {
			if n.Payload != nil {
				n.Payload.Fields["accountId"] = structpb.NewStringValue(account)
			}
		}
	}
	return res, nil
}

func (e *clientAnswers) MayManageClientAccount(_ context.Context, accountID string) bool {
	e.asked = append(e.asked, "account:"+accountID)
	return !e.notManaged[accountID]
}

func (e *clientAnswers) MayManageClientPerson(_ context.Context, targetUserID string) (bool, error) {
	e.asked = append(e.asked, "person:"+bareTestId(targetUserID))
	if e.personErr != nil {
		return false, e.personErr
	}
	return !e.notManagedPeople[bareTestId(targetUserID)], nil
}

// answersOf is the double grantsEngine installed.
func answersOf(t *testing.T, i *Integration) *clientAnswers {
	t.Helper()
	answers, ok := i.engine.(*clientAnswers)
	if !ok {
		t.Fatalf("the integration's engine is %T, not the double grantsEngine installs", i.engine)
	}
	return answers
}

var errManagersUnreadable = errors.New("the rows saying who manages them could not be read")

func TestAGrantIntoAClientAccountAsksWhoManagesIt(t *testing.T) {
	const app = "app:deployables"
	for _, tc := range []struct {
		name  string
		setup func(*clientAnswers)
		args  map[string]any
		ok    bool
		code  string
		asked []string
	}{
		{
			name: "a person the caller manages", args: setArgs("user", "member", "read", app, "allow"),
			ok: true, asked: []string{"person:member"},
		},
		{
			name:  "a person the caller does not manage",
			setup: func(e *clientAnswers) { e.notManagedPeople = map[string]bool{"member": true} },
			args:  setArgs("user", "v1:identity:user:member", "read", app, "deny"),
			code:  "grant_client_not_managed", asked: []string{"person:member"},
		},
		{
			// A read that failed has not found out that the caller manages
			// them, and refusing as "not a manager" would send the operator to
			// the account's owner for a database that blinked.
			name:  "a person whose managers could not be read",
			setup: func(e *clientAnswers) { e.personErr = errManagersUnreadable },
			args:  setArgs("user", "member", "read", app, "allow"),
			code:  codeGrantUnknownSubject, asked: []string{"person:member"},
		},
		{
			name:  "a group of a client account the caller manages",
			setup: func(e *clientAnswers) { e.groupAccounts = map[string]string{"support": "acme"} },
			args:  setArgs("group", "support", "read", app, "allow"),
			ok:    true, asked: []string{"account:acme"},
		},
		{
			name: "a group of a client account the caller does not manage, the account stored canonical",
			setup: func(e *clientAnswers) {
				e.groupAccounts = map[string]string{"support": "v1:accounts:account:acme"}
				e.notManaged = map[string]bool{"acme": true}
			},
			args: setArgs("group", "support", "read", app, "deny"),
			code: "grant_client_not_managed", asked: []string{"account:acme"},
		},
		{
			name:  "a group of no account asks nothing",
			setup: func(e *clientAnswers) { e.notManaged = map[string]bool{"acme": true} },
			args:  setArgs("group", "support", "read", app, "allow"),
			ok:    true,
		},
		{
			name: "a group of the primary account asks nothing",
			setup: func(e *clientAnswers) {
				e.groupAccounts = map[string]string{"support": "self"}
				e.notManaged = map[string]bool{"self": true}
			},
			args: setArgs("group", "support", "read", app, "allow"),
			ok:   true,
		},
		{
			// AFTER THE FOUR RULES: the rank rule answers first and the
			// engine is not asked, so the manager test is never asked in
			// place of it.
			name:  "a subject who outranks the caller is refused by rank, not asked about",
			setup: func(e *clientAnswers) { e.notManagedPeople = map[string]bool{"dev": true} },
			args:  setArgs("user", "dev", "read", app, "allow"),
			code:  codeGrantSubjectOutranksCaller,
		},
		{
			name: "a group that outranks the caller is refused by rank, not asked about",
			setup: func(e *clientAnswers) {
				e.groupAccounts = map[string]string{"board": "acme"}
				e.notManaged = map[string]bool{"acme": true}
			},
			args: setArgs("group", "board", "read", app, "deny"),
			code: codeGrantSubjectOutranksCaller,
		},
		{
			name:  "yourself is refused as yourself, not asked about",
			setup: func(e *clientAnswers) { e.notManagedPeople = map[string]bool{"caller": true} },
			args:  setArgs("user", "caller", "read", app, "allow"),
			code:  codeGrantSelf,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i, eng := grantsEngine(t)
			answers := answersOf(t, i)
			if tc.setup != nil {
				tc.setup(answers)
			}
			ok, code, _ := setDecision(t, i, asRole("admin"), tc.args)
			if ok != tc.ok || code != tc.code {
				t.Fatalf("ok=%v code=%q, want ok=%v code=%q", ok, code, tc.ok, tc.code)
			}
			if got := strings.Join(answers.asked, ","); got != strings.Join(tc.asked, ",") {
				t.Fatalf("the engine was asked [%s], want [%s]", got, strings.Join(tc.asked, ","))
			}
			if !tc.ok && eng.wrote("mutation writeGrant") {
				t.Fatal("a refused set wrote a grant")
			}
		})
	}
}

func TestARevokeIntoAClientAccountAsksTheSame(t *testing.T) {
	const app = "app:deployables"
	i, eng := grantsEngine(t)
	answers := answersOf(t, i)
	answers.notManagedPeople = map[string]bool{"member": true}
	eng.grant = &testGrant{
		id:   componentAuth.GrantRowID("user", "member", "read", app),
		kind: "user", subject: "member", verb: "read", resource: app, effect: "deny", active: true,
	}
	// Lifting a client person's deny hands them the app, so it is their
	// manager's to do, exactly as writing it was.
	ok, code, id := revokeDecision(t, i, asRole("admin"), map[string]any{"grantId": eng.grant.id})
	if ok || code != "grant_client_not_managed" || id != eng.grant.id {
		t.Fatalf("ok=%v code=%q id=%s, want refused grant_client_not_managed naming the grant", ok, code, id)
	}
	if eng.wrote("mutation deactivateGrant") {
		t.Fatal("a refused revoke deactivated the grant")
	}

	answers.notManagedPeople = nil
	if ok, code, _ := revokeDecision(t, i, asRole("admin"), map[string]any{"grantId": eng.grant.id}); !ok {
		t.Fatalf("their manager's revoke: code=%q", code)
	}
}

// A NODE THAT CANNOT SAY WHO MANAGES A CLIENT ACCOUNT GRANTS NOTHING THERE.
// Every production engine answers (memql.MemQLEngine implements both); a node
// that did not would otherwise hand every client's people and groups to
// whoever passed the four rules.
func TestAnEngineThatCannotSayWhoManagesGrantsNothingIntoAClientAccount(t *testing.T) {
	const app = "app:deployables"
	i, eng := grantsEngine(t)
	i.engine = eng // the plain recording engine: no answer about managers

	ok, code, _ := setDecision(t, i, asRole("admin"), setArgs("user", "member", "read", app, "allow"))
	if ok || code != codeGrantUnknownSubject {
		t.Fatalf("a person, with nobody to ask: ok=%v code=%q, want refused %s", ok, code, codeGrantUnknownSubject)
	}
	// A client account's group, on a node that reads which account the group
	// is tied to and cannot say who manages it.
	i.engine = &clientGroupsOnly{recordingEngine: eng, groupAccounts: map[string]string{"support": "acme"}}
	ok, code, _ = setDecision(t, i, asRole("admin"), setArgs("group", "support", "read", app, "allow"))
	if ok || code != codeGrantUnknownSubject {
		t.Fatalf("a client account's group, with nobody to ask: ok=%v code=%q, want refused %s", ok, code, codeGrantUnknownSubject)
	}
	if eng.wrote("mutation writeGrant") {
		t.Fatal("a refused set wrote a grant")
	}
	// A group of no account is judged as before, and needs no answer.
	i.engine = eng
	if ok, code, _ := setDecision(t, i, asRole("admin"), setArgs("group", "support", "read", app, "allow")); !ok {
		t.Fatalf("a group of no account, with nobody to ask: code=%q", code)
	}
}

// READING A CLIENT ACCOUNT'S PEOPLE AND GROUPS (effectiveAccessForSubject) IS
// FOR THEIR MANAGERS AND THE CLUSTER OWNER. The person half refuses before the
// engine's resolver is asked, so the recording engine (which has none) shows
// where each case stopped: refused by this rule, or past it.
func TestReadingAClientsAccessAsksWhoManagesThem(t *testing.T) {
	read := func(t *testing.T, i *Integration, role, kind, subject string) error {
		t.Helper()
		nodes, err := i.handleEffectiveAccessForSubject(asRole(role), map[string]any{"subjectKind": kind, "subjectId": subject}, 0)
		if err != nil && len(nodes) != 0 {
			t.Fatalf("a refusal answered %d rows", len(nodes))
		}
		return err
	}
	refusedWith := func(t *testing.T, err error, code string) {
		t.Helper()
		if err == nil || !strings.HasPrefix(err.Error(), code+": ") {
			t.Fatalf("err = %v, want a refusal starting with %s", err, code)
		}
	}

	t.Run("a person the caller does not manage", func(t *testing.T) {
		i, _ := grantsEngine(t)
		answers := answersOf(t, i)
		answers.notManagedPeople = map[string]bool{"member": true}
		refusedWith(t, read(t, i, "admin", "user", "member"), codeAccessCallerNotPermitted)
		if strings.Join(answers.asked, ",") != "person:member" {
			t.Fatalf("asked %v", answers.asked)
		}
	})
	t.Run("the cluster owner is not asked about, and reads on", func(t *testing.T) {
		i, _ := grantsEngine(t)
		answers := answersOf(t, i)
		answers.notManagedPeople = map[string]bool{"member": true}
		// Past this rule the recording engine cannot resolve the person, so
		// the read stops at the resolver, which is the next refusal in line.
		err := read(t, i, "owner", "user", "member")
		refusedWith(t, err, codeAccessUnavailable)
		if !strings.Contains(err.Error(), "per-organization") || len(answers.asked) != 0 {
			t.Fatalf("err = %v, asked %v: want the resolver's refusal and no question", err, answers.asked)
		}
	})
	t.Run("a person whose managers could not be read", func(t *testing.T) {
		i, _ := grantsEngine(t)
		answersOf(t, i).personErr = errManagersUnreadable
		err := read(t, i, "admin", "user", "member")
		refusedWith(t, err, codeAccessUnavailable)
		if !strings.Contains(err.Error(), errManagersUnreadable.Error()) {
			t.Fatalf("err = %v: the refusal must carry the failed read", err)
		}
	})
	t.Run("a node that cannot say who manages a person", func(t *testing.T) {
		i, eng := grantsEngine(t)
		i.engine = eng
		err := read(t, i, "admin", "user", "member")
		refusedWith(t, err, codeAccessUnavailable)
		if strings.Contains(err.Error(), "per-organization") {
			t.Fatalf("err = %v: refused by the resolver, not by the missing answer", err)
		}
	})

	groupGrants := func(t *testing.T) {
		t.Helper()
		componentAuth.SetGrantSource(&fakeGrantSource{group: map[string][]componentAuth.Grant{
			"support": {{Verb: "read", Resource: "app:deployables", Effect: componentAuth.GrantAllow}},
		}})
		t.Cleanup(func() { componentAuth.SetGrantSource(nil) })
	}
	t.Run("a group of a client account the caller does not manage", func(t *testing.T) {
		i, _ := grantsEngine(t)
		groupGrants(t)
		answers := answersOf(t, i)
		answers.groupAccounts = map[string]string{"support": "acme"}
		answers.notManaged = map[string]bool{"acme": true}
		refusedWith(t, read(t, i, "admin", "group", "support"), codeAccessCallerNotPermitted)
		// The cluster owner sees a client account's groups whether or not he is in it.
		if err := read(t, i, "owner", "group", "support"); err != nil {
			t.Fatalf("the cluster owner reading a client's group: %v", err)
		}
		if strings.Join(answers.asked, ",") != "account:acme" {
			t.Fatalf("asked %v, want the admin's one question", answers.asked)
		}
	})
	t.Run("an archived group of a client account says nothing more to a non-manager", func(t *testing.T) {
		i, _ := grantsEngine(t)
		answers := answersOf(t, i)
		answers.groupAccounts = map[string]string{"archived": "acme"}
		answers.notManaged = map[string]bool{"acme": true}
		refusedWith(t, read(t, i, "admin", "group", "archived"), codeAccessCallerNotPermitted)
		// Whoever may read it learns it is archived, as before.
		answers.notManaged = nil
		refusedWith(t, read(t, i, "admin", "group", "archived"), codeAccessUnknownSubject)
	})
	t.Run("a group of no account or of the primary account asks nothing", func(t *testing.T) {
		i, _ := grantsEngine(t)
		groupGrants(t)
		answers := answersOf(t, i)
		answers.notManaged = map[string]bool{"self": true}
		if err := read(t, i, "admin", "group", "support"); err != nil {
			t.Fatalf("a group of no account: %v", err)
		}
		answers.groupAccounts = map[string]string{"support": "self"}
		if err := read(t, i, "admin", "group", "support"); err != nil {
			t.Fatalf("a group of the primary account: %v", err)
		}
		if len(answers.asked) != 0 {
			t.Fatalf("asked %v about groups that belong to no client account", answers.asked)
		}
	})
	t.Run("a node that cannot say who manages a client account", func(t *testing.T) {
		i, eng := grantsEngine(t)
		groupGrants(t)
		i.engine = &clientGroupsOnly{recordingEngine: eng, groupAccounts: map[string]string{"support": "acme"}}
		refusedWith(t, read(t, i, "admin", "group", "support"), codeAccessUnavailable)
	})
}

// clientGroupsOnly answers which account a group is tied to and nothing about
// who manages it: a node that cannot say.
type clientGroupsOnly struct {
	*recordingEngine
	groupAccounts map[string]string
}

func (e *clientGroupsOnly) Execute(ctx context.Context, q string) (*memql.ExecuteResult, error) {
	return (&clientAnswers{recordingEngine: e.recordingEngine, groupAccounts: e.groupAccounts}).Execute(ctx, q)
}
