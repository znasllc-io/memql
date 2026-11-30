package app

import (
	"context"
	"errors"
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

// The arrival check the identity node installs on both sign-in seams (client
// approval design, step 4): a stranger the registration mode admits signs in
// only when their role is primary staff by rule, or a domain join places them.
// Anything else waits, and a check that cannot be read is an error, never a
// "no" and never a "yes".
func TestAnArrivalIsPlacedOnlyByAPrimaryStaffRoleOrADomainJoin(t *testing.T) {
	joining := func() *arrivalRowsEngine {
		return &arrivalRowsEngine{
			joinDomains: map[string]string{"client.test": "client"},
			groups: map[string]map[string]any{
				"acct-client": {"id": "acct-client", "name": "Client", "kind": "account", "accountId": "client", "status": "active"},
			},
		}
	}
	for _, tc := range []struct {
		name    string
		email   string
		role    string
		engine  *arrivalRowsEngine
		want    bool
		wantErr bool
		noReads bool
	}{
		{name: "an admin is in the primary account by rule", email: "ops@elsewhere.test", role: "admin", engine: joining(), want: true, noReads: true},
		{name: "so is a developer", email: "dev@elsewhere.test", role: "developer", engine: joining(), want: true, noReads: true},
		{name: "and the owner", email: "boss@elsewhere.test", role: "owner", engine: joining(), want: true, noReads: true},
		{name: "a writer on a joining domain", email: "colleague@client.test", role: "writer", engine: joining(), want: true},
		{name: "a reader on a joining domain", email: "viewer@client.test", role: "reader", engine: joining(), want: true},
		{name: "a writer on no joining domain waits", email: "stranger@elsewhere.test", role: "writer", engine: joining()},
		{name: "a joining domain whose group is archived places nobody", email: "colleague@client.test", role: "reader",
			engine: func() *arrivalRowsEngine { e := joining(); e.groups["acct-client"]["status"] = "archived"; return e }()},
		{name: "an unreadable join is an error", email: "colleague@client.test", role: "reader",
			engine: &arrivalRowsEngine{err: errors.New("database unavailable")}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &groupPlacer{groups: groups.New(tc.engine, func(string, ...any) {})}
			got, err := p.arrivalPlaced(context.Background(), tc.email, tc.role)
			if (err != nil) != tc.wantErr {
				t.Fatalf("arrivalPlaced(%s, %s) error = %v, want error %v", tc.email, tc.role, err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("arrivalPlaced(%s, %s) = %v, want %v", tc.email, tc.role, got, tc.want)
			}
			if tc.noReads && tc.engine.reads != 0 {
				t.Errorf("primary staff by rule needs no row, but %d read(s) were made", tc.engine.reads)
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

	// A node with no groups integration places nobody by domain; the role arm
	// needs no integration.
	var none *groupPlacer
	if placed, err := none.arrivalPlaced(context.Background(), "colleague@client.test", "writer"); placed || err != nil {
		t.Fatalf("a node with no groups integration answered (%v, %v), want (false, nil)", placed, err)
	}
	if placed, err := none.arrivalPlaced(context.Background(), "ops@elsewhere.test", "admin"); !placed || err != nil {
		t.Fatalf("an admin on a node with no groups integration answered (%v, %v), want (true, nil)", placed, err)
	}
}
