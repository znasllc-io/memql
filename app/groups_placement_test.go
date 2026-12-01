package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/integrations/groups"
)

// groupRowsEngine answers groupById from fixed rows, in the envelope the
// groups store reads, and fails every read when `err` is set.
type groupRowsEngine struct {
	rows map[string]map[string]any
	err  error
}

func (e groupRowsEngine) Execute(_ context.Context, q string) (any, error) {
	if e.err != nil {
		return nil, e.err
	}
	for id, row := range e.rows {
		if strings.HasPrefix(q, "query groupById(") && strings.Contains(q, `"`+id+`"`) {
			return map[string]any{"rows": []any{row}}, nil
		}
	}
	return map[string]any{"rows": []any{}}, nil
}

// The acceptance seam's D10 question, through the placer the node wires in:
// one carried group that is an active group of the organization is enough,
// and anything unreadable is a no.
func TestInvitationJoinsOrganizationThroughOneActiveGroupOfIt(t *testing.T) {
	rows := map[string]map[string]any{
		"acct-org-a": {"id": "acct-org-a", "name": "A", "kind": "account", "accountId": "org-a", "status": "active"},
		"old-org-a":  {"id": "old-org-a", "name": "Old", "kind": "custom", "accountId": "org-a", "status": "archived"},
		"acct-org-b": {"id": "acct-org-b", "name": "B", "kind": "account", "accountId": "org-b", "status": "active"},
	}
	for _, tc := range []struct {
		name   string
		groups []string
		err    error
		want   bool
	}{
		{name: "it carries the organization's active group", groups: []string{"acct-org-b", "acct-org-a"}, want: true},
		{name: "its only group of the organization is archived", groups: []string{"old-org-a"}},
		{name: "it carries another organization's group", groups: []string{"acct-org-b"}},
		{name: "it carries no group"},
		{name: "the groups cannot be read", groups: []string{"acct-org-a"}, err: errors.New("database unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &groupPlacer{groups: groups.New(groupRowsEngine{rows: rows, err: tc.err}, func(string, ...any) {})}
			if got := p.invitationJoinsOrganization(context.Background(), tc.groups, "org-a"); got != tc.want {
				t.Fatalf("invitationJoinsOrganization(%v, org-a) = %v, want %v", tc.groups, got, tc.want)
			}
		})
	}
	var nilPlacer *groupPlacer
	if nilPlacer.invitationJoinsOrganization(context.Background(), []string{"acct-org-a"}, "org-a") {
		t.Fatal("a node with no groups integration answered yes")
	}
}

// arrivalRowsEngine answers the two reads domain join makes, and records every
// read made without the fresh mark.
type arrivalRowsEngine struct {
	joinDomains map[string]string
	groups      map[string]map[string]any
	err         error
	reads       int
	unmarked    []string
}

func (e *arrivalRowsEngine) Execute(ctx context.Context, q string) (any, error) {
	e.reads++
	if !memql.FreshReadFromContext(ctx) {
		e.unmarked = append(e.unmarked, q)
	}
	if e.err != nil {
		return nil, e.err
	}
	switch {
	case strings.HasPrefix(q, "query accountForDomainJoin("):
		for domain, account := range e.joinDomains {
			if strings.Contains(q, `"`+domain+`"`) {
				return map[string]any{"rows": []any{map[string]any{"id": account}}}, nil
			}
		}
	case strings.HasPrefix(q, "query groupById("):
		for id, row := range e.groups {
			if strings.Contains(q, `"`+id+`"`) {
				return map[string]any{"rows": []any{row}}, nil
			}
		}
	}
	return map[string]any{"rows": []any{}}, nil
}

// arrivalRolesFake stands in for the engine's half of a role that names a
// client account (memql.AccountOfArrivalRole, memql.PlaceArrivalByRole):
// accounts maps a role to the account it places its holder in, err fails every
// question, placeErr every placement, and every question and placement is
// recorded.
type arrivalRolesFake struct {
	accounts map[string]string
	err      error
	placeErr error
	asked    []string
	placed   []string
}

func (f *arrivalRolesFake) AccountOfArrivalRole(_ context.Context, role string) (string, error) {
	f.asked = append(f.asked, role)
	if f.err != nil {
		return "", f.err
	}
	return f.accounts[role], nil
}

func (f *arrivalRolesFake) PlaceArrivalByRole(_ context.Context, userID string) (string, error) {
	f.placed = append(f.placed, userID)
	if f.placeErr != nil {
		return "", f.placeErr
	}
	return "client", nil
}

// The arrival check the identity node installs on both sign-in seams (client
// approval design, step 4): a stranger the registration mode admits signs in
// only when their role is primary staff by rule, their role names a client
// account that places its holders (Task FX1), or a domain join places them.
// Anything else waits, and a check that cannot be read is an error, never a
// "no" and never a "yes".
func TestAnArrivalIsPlacedByAPrimaryStaffRoleItsRolesAccountOrADomainJoin(t *testing.T) {
	joining := func() *arrivalRowsEngine {
		return &arrivalRowsEngine{
			joinDomains: map[string]string{"client.test": "client"},
			groups: map[string]map[string]any{
				"acct-client": {"id": "acct-client", "name": "Client", "kind": "account", "accountId": "client", "status": "active"},
			},
		}
	}
	scoped := func() *arrivalRolesFake {
		return &arrivalRolesFake{accounts: map[string]string{"client-lead": "client"}}
	}
	for _, tc := range []struct {
		name    string
		email   string
		role    string
		engine  *arrivalRowsEngine
		roles   *arrivalRolesFake
		want    bool
		wantErr bool
		noReads bool
	}{
		{name: "an admin is in the primary account by rule", email: "ops@elsewhere.test", role: "admin", engine: joining(), roles: scoped(), want: true, noReads: true},
		{name: "so is a developer", email: "dev@elsewhere.test", role: "developer", engine: joining(), roles: scoped(), want: true, noReads: true},
		{name: "and the owner", email: "boss@elsewhere.test", role: "owner", engine: joining(), roles: scoped(), want: true, noReads: true},
		{name: "a role scoped to a client account that places its holders", email: "lead@elsewhere.test", role: "client-lead", engine: joining(), roles: scoped(), want: true},
		{name: "a role scoped to an account that places nobody waits", email: "lead@elsewhere.test", role: "gone-lead", engine: joining(), roles: scoped()},
		{name: "an unreadable role account is an error", email: "lead@elsewhere.test", role: "client-lead", engine: joining(),
			roles: &arrivalRolesFake{err: errors.New("database unavailable")}, wantErr: true},
		{name: "a writer on a joining domain", email: "colleague@client.test", role: "writer", engine: joining(), roles: scoped(), want: true},
		{name: "a reader on a joining domain", email: "viewer@client.test", role: "reader", engine: joining(), roles: scoped(), want: true},
		{name: "a writer on no joining domain waits", email: "stranger@elsewhere.test", role: "writer", engine: joining(), roles: scoped()},
		{name: "a joining domain whose group is archived places nobody", email: "colleague@client.test", role: "reader", roles: scoped(),
			engine: func() *arrivalRowsEngine { e := joining(); e.groups["acct-client"]["status"] = "archived"; return e }()},
		{name: "an unreadable join is an error", email: "colleague@client.test", role: "reader", roles: scoped(),
			engine: &arrivalRowsEngine{err: errors.New("database unavailable")}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &groupPlacer{groups: groups.New(tc.engine, func(string, ...any) {}), roles: tc.roles}
			got, err := p.arrivalPlaced(context.Background(), tc.email, tc.role)
			if (err != nil) != tc.wantErr {
				t.Fatalf("arrivalPlaced(%s, %s) error = %v, want error %v", tc.email, tc.role, err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("arrivalPlaced(%s, %s) = %v, want %v", tc.email, tc.role, got, tc.want)
			}
			if tc.noReads && (tc.engine.reads != 0 || len(tc.roles.asked) != 0) {
				t.Errorf("primary staff by rule needs no row, but %d read(s) were made and the role's account was asked about %v",
					tc.engine.reads, tc.roles.asked)
			}
			// The question crosses replicas: Accounts switches joining off on a
			// bff, the arrival is checked on the identity node. A read this node's
			// result cache answered could admit a person the account no longer
			// takes (integrations/groups TestJoinsOnArrivalSeesAnotherReplicasChange).
			if len(tc.engine.unmarked) != 0 {
				t.Errorf("the arrival check read %v without the fresh mark", tc.engine.unmarked)
			}
		})
	}

	// A node with no groups integration places nobody by domain; the primary
	// staff arm needs no integration, and the role's account needs only the
	// engine.
	var none *groupPlacer
	if placed, err := none.arrivalPlaced(context.Background(), "colleague@client.test", "writer"); placed || err != nil {
		t.Fatalf("a node with no groups integration answered (%v, %v), want (false, nil)", placed, err)
	}
	if placed, err := none.arrivalPlaced(context.Background(), "ops@elsewhere.test", "admin"); !placed || err != nil {
		t.Fatalf("an admin on a node with no groups integration answered (%v, %v), want (true, nil)", placed, err)
	}
	rolesOnly := &groupPlacer{roles: scoped()}
	if placed, err := rolesOnly.arrivalPlaced(context.Background(), "lead@elsewhere.test", "client-lead"); !placed || err != nil {
		t.Fatalf("a scoped role on a node with no groups integration answered (%v, %v), want (true, nil)", placed, err)
	}
	// And a node whose engine is not wired places nobody by role: such an
	// arrival waits, as before.
	if placed, err := (&groupPlacer{}).arrivalPlaced(context.Background(), "lead@elsewhere.test", "client-lead"); placed || err != nil {
		t.Fatalf("a scoped role with no engine answered (%v, %v), want (false, nil)", placed, err)
	}
}

// The first sign-in of an arrival places them in the client account their
// role names, then applies domain join, whether or not the role placed them.
// A placement that fails is said and never fails the arrival: the user row
// exists by now (the file header of groups_placement.go).
func TestAFirstSignInIsPlacedInTheAccountItsRoleNames(t *testing.T) {
	var logs bytes.Buffer
	roles := &arrivalRolesFake{}
	engine := &arrivalRowsEngine{joinDomains: map[string]string{}, groups: map[string]map[string]any{}}
	p := &groupPlacer{groups: groups.New(engine, func(string, ...any) {}), roles: roles, logger: slog.New(slog.NewTextHandler(&logs, nil))}

	p.placeFirstSignIn(context.Background(), "u-1", "lead@elsewhere.test", true)
	if len(roles.placed) != 1 || roles.placed[0] != "u-1" {
		t.Fatalf("the engine was asked to place %v, want [u-1]", roles.placed)
	}
	if !strings.Contains(logs.String(), "placed in the client account their role names") {
		t.Errorf("a placement by role was not said:\n%s", logs.String())
	}
	if engine.reads == 0 {
		t.Error("domain join was not applied after the role's placement")
	}

	roles.placeErr = errors.New("database unavailable")
	p.placeFirstSignIn(context.Background(), "u-2", "lead@elsewhere.test", true)
	if !strings.Contains(logs.String(), "could not place an arriving person in the client account their role names") {
		t.Errorf("a failed placement by role was not said:\n%s", logs.String())
	}

	// No groups integration: the role's placement still runs.
	solo := &arrivalRolesFake{}
	(&groupPlacer{roles: solo}).placeFirstSignIn(context.Background(), "u-3", "lead@elsewhere.test", true)
	if len(solo.placed) != 1 {
		t.Errorf("a node with no groups integration placed %v by role, want [u-3]", solo.placed)
	}
	// No engine wired: nothing is asked and nothing breaks.
	(&groupPlacer{}).placeFirstSignIn(context.Background(), "u-4", "lead@elsewhere.test", true)
}
