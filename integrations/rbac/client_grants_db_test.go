package rbac

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

	componentAuth "github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

// GRANTS, AND READING ACCESS, INSIDE A CLIENT ACCOUNT ARE ITS MANAGERS' (client
// approval design, step 1, "Administering a client account from outside it",
// D14, docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md).
//
// Against the real engine and database, through the builtins as a client calls
// them, because the answer is the engine's own (who is in which client account,
// at which role, read from the rows) and the gate under test is the one place
// that asks it.
//
// THE CAST, built by each case from what it names. The client account comes
// from accessWorld.organization: its owner is a client's own person on the
// cluster role viewer, and its group is acct-<account>. The cluster owner is
// `owner`, who is in no client account unless a case puts him there. A primary
// person comes to be in a client account the one way the design allows, by the
// account's own owner adding them (accessWorld.place), which records the
// owner's approval on the membership.

// place has the account's own owner add user to the account's group at role,
// through account access management. That records the owner's approval
// (clientApprovedBy), without which a membership does not put a primary
// person in a client account.
func (w *accessWorld) place(account, user, role string) {
	w.t.Helper()
	owner := accessCaller(w.id(account+"-owner"), componentAuth.Role("viewer"))
	state := w.accountAccess(owner, account)
	_, err := w.eng.Execute(owner, fmt.Sprintf(
		`builtin accountAccessUpdate(accountId: %s, revision: %s, operation: "members", userIds: [%s], role: %s)`,
		langparser.QuoteString(account), langparser.QuoteString(fmt.Sprint(state["revision"])),
		langparser.QuoteString(user), langparser.QuoteString(role)))
	if err != nil {
		w.t.Fatalf("the owner of %s placing %s as %s: %v", account, user, role, err)
	}
}

// remove has the account's own owner remove user from the account's group,
// through account access management.
func (w *accessWorld) remove(account, user string) {
	w.t.Helper()
	owner := accessCaller(w.id(account+"-owner"), componentAuth.Role("viewer"))
	state := w.accountAccess(owner, account)
	_, err := w.eng.Execute(owner, fmt.Sprintf(
		`builtin accountAccessUpdate(accountId: %s, revision: %s, operation: "members", userIds: [%s], remove: true)`,
		langparser.QuoteString(account), langparser.QuoteString(fmt.Sprint(state["revision"])), langparser.QuoteString(user)))
	if err != nil {
		w.t.Fatalf("the owner of %s removing %s: %v", account, user, err)
	}
}

// otherReplica boots a second engine over the database accessEngine uses,
// with this package's integration registered on it: another replica, which
// shares nothing with the first but the rows.
func otherReplica(t *testing.T) *memql.MemQLEngine {
	t.Helper()
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN()))), pgdialect.New())
	t.Cleanup(func() { _ = db.Close() })
	eng, err := memql.New(db)
	if err != nil {
		t.Fatalf("the second replica: %v", err)
	}
	eng.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := eng.Init(memorynodes.DefaultRegistry()); err != nil {
		t.Fatalf("the second replica's Init: %v", err)
	}
	if err := eng.RegisterIntegration(New(eng, nil)); err != nil {
		t.Fatalf("the second replica's integration: %v", err)
	}
	return eng
}

// accountAccess is the account's roster as the caller reads it.
func (w *accessWorld) accountAccess(ctx context.Context, account string) map[string]any {
	w.t.Helper()
	res, err := w.eng.Execute(ctx, fmt.Sprintf(`builtin accountAccess(accountId: %s)`, langparser.QuoteString(account)))
	if err != nil {
		w.t.Fatalf("reading the roster of %s: %v", account, err)
	}
	state := memql.MaterializeRows(res)[0]
	if payload, ok := state["payload"].(map[string]any); ok {
		state = payload
	}
	return state
}

// standIn writes a client account the cluster owner owns, as he does one that
// primary staff below him created (D15), and its group, and returns the
// group's id. He is in it as its Owner.
func (w *accessWorld) standIn(account string) string {
	w.t.Helper()
	payload, _ := json.Marshal(map[string]any{"name": account, "ownerUserId": w.person("owner", "owner"), "status": "active", "domainStatus": "unverified"})
	w.exec(fmt.Sprintf(`insert("v1:accounts:account", id=%s, payload=%s)`, langparser.QuoteString(account), payload))
	group := "acct-" + account
	w.group(group, "account", account)
	return group
}

// decide runs one grantSet as the caller: whether it was written, and the
// refusal's code when it was not.
func (w *accessWorld) decide(ctx context.Context, kind, subject, verb, resource, effect string) (bool, string) {
	w.t.Helper()
	res, err := w.eng.Execute(ctx, fmt.Sprintf(
		`builtin grantSet(subjectKind: %s, subjectId: %s, verb: %s, resourceType: %s, effect: %s)`,
		langparser.QuoteString(kind), langparser.QuoteString(subject), langparser.QuoteString(verb),
		langparser.QuoteString(resource), langparser.QuoteString(effect)))
	return w.decision(res, err, "grantSet")
}

// lift runs one grantRevoke as the caller.
func (w *accessWorld) lift(ctx context.Context, grantId string) (bool, string) {
	w.t.Helper()
	res, err := w.eng.Execute(ctx, fmt.Sprintf(`builtin grantRevoke(grantId: %s)`, langparser.QuoteString(grantId)))
	return w.decision(res, err, "grantRevoke")
}

func (w *accessWorld) decision(res *memql.ExecuteResult, err error, name string) (bool, string) {
	w.t.Helper()
	if err != nil {
		w.t.Fatalf("%s: %v", name, err)
	}
	rows := memql.MaterializeRows(res)
	if len(rows) != 1 {
		w.t.Fatalf("%s answered %d rows", name, len(rows))
	}
	ok, _ := rows[0]["ok"].(bool)
	code, _ := rows[0]["code"].(string)
	return ok, code
}

// active reports whether the grant at id is written and in force.
func (w *accessWorld) active(id string) bool {
	w.t.Helper()
	ctx := componentAuth.ContextWithInternalOrigin(
		componentAuth.ContextWithAccess(context.Background(), componentAuth.SystemActor("access-db-fixture")))
	res, err := w.eng.Execute(ctx, fmt.Sprintf(`query grantById(grantId: %s)`, langparser.QuoteString(id)))
	if err != nil {
		w.t.Fatalf("reading grant %s: %v", id, err)
	}
	for _, row := range memql.MaterializeRows(res) {
		payload, _ := row["payload"].(map[string]any)
		if payload == nil {
			payload = row
		}
		if on, _ := payload["active"].(bool); on {
			return true
		}
	}
	return false
}

// holdsForTheCluster is one decision about the CLUSTER for a person, the one
// that decides whether an app's door is on their desktop: their role, their
// groups as the engine resolves them and the grants on both, with no account
// named. It runs on ContextForPerson, the context effectiveAccessForSubject
// resolves a named person on.
func (w *accessWorld) holdsForTheCluster(userId string, role componentAuth.Role, verb, resource string) bool {
	ctx := w.eng.ContextForPerson(context.Background(), userId, role)
	subject, _ := componentAuth.SubjectFromContext(ctx)
	return componentAuth.CapableFor(ctx, subject, verb, resource)
}

func refusedAs(t *testing.T, what string, ok bool, code, want string) {
	t.Helper()
	if ok || code != want {
		t.Fatalf("%s: ok=%v code=%q, want refused %s", what, ok, code, want)
	}
}

func written(t *testing.T, what string, ok bool, code string) {
	t.Helper()
	if !ok {
		t.Fatalf("%s: refused %q", what, code)
	}
}

func TestAGrantToAClientsGroupNeedsItsManager(t *testing.T) {
	w := newAccessWorld(t)
	acme := w.id("acme")
	w.installCatalog(acme)
	group := w.organization(acme)
	team := w.id("acme-team")
	w.group(team, "custom", acme)
	w.join(group, acme, w.person("member", "writer"))
	lead := w.person("lead", "developer")
	w.place(acme, lead, "developer")
	adm := w.person("adm", "admin")
	w.place(acme, adm, "member")
	existing := w.grant(group, "read", "app:email", "allow")

	// OUTSIDE ACME the cluster owner and a primary developer hold every rule a
	// grant had to pass before, and write nothing on its groups, its own or a
	// custom group tied to it, and lift nothing there either.
	for name, caller := range map[string]context.Context{
		"the cluster owner":   accessCaller(w.id("owner"), componentAuth.RoleOwner),
		"a primary developer": accessCaller(w.person("outsider", "developer"), componentAuth.RoleDeveloper),
	} {
		for _, subject := range []string{group, team} {
			ok, code := w.decide(caller, "group", subject, "read", "app:deployables", "deny")
			refusedAs(t, name+" granting on "+subject, ok, code, "grant_client_not_managed")
			if w.active(componentAuth.GrantRowID("group", subject, "read", "app:deployables")) {
				t.Fatalf("%s's refused grant on %s was written", name, subject)
			}
		}
		ok, code := w.lift(caller, existing)
		refusedAs(t, name+" revoking on acme's group", ok, code, "grant_client_not_managed")
		if !w.active(existing) {
			t.Fatalf("%s's refused revoke lifted the grant", name)
		}
	}

	// A place below Admin is in the account and is not one of its managers.
	ok, code := w.decide(accessCaller(adm, componentAuth.RoleAdmin), "group", team, "read", "app:deployables", "allow")
	refusedAs(t, "a primary admin acme made a Member", ok, code, "grant_client_not_managed")

	// ACME'S MANAGER: a primary developer its owner made a Developer.
	asLead := accessCaller(lead, componentAuth.RoleDeveloper)
	ok, code = w.decide(asLead, "group", group, "read", "app:deployables", "deny")
	written(t, "acme's Developer granting on its group", ok, code)
	ok, code = w.decide(asLead, "group", team, "read", "app:deployables", "allow")
	written(t, "acme's Developer granting on a custom group of acme", ok, code)
	ok, code = w.lift(asLead, existing)
	written(t, "acme's Developer revoking on its group", ok, code)
	if w.active(existing) {
		t.Fatal("the manager's revoke left the grant in force")
	}

	// THE ACCOUNT'S OWN OWNER: the cluster owner standing in for an account
	// he owns writes and lifts there, as its owner.
	beta := w.id("beta")
	betaGroup := w.standIn(beta)
	owner := accessCaller(w.id("owner"), componentAuth.RoleOwner)
	ok, code = w.decide(owner, "group", betaGroup, "read", "app:deployables", "deny")
	written(t, "the cluster owner granting on the group of an account he owns", ok, code)
	ok, code = w.lift(owner, componentAuth.GrantRowID("group", betaGroup, "read", "app:deployables"))
	written(t, "the cluster owner revoking on the group of an account he owns", ok, code)
}

func TestAGrantToAClientsPersonNeedsTheirManager(t *testing.T) {
	w := newAccessWorld(t)
	acme, beta := w.id("acme"), w.id("beta")
	w.installCatalog(acme)
	acmeGroup, betaGroup := w.organization(acme), w.organization(beta)
	member := w.person("member", "writer")
	w.join(acmeGroup, acme, member)
	both := w.person("both", "writer")
	w.join(acmeGroup, acme, both)
	w.join(betaGroup, beta, both)
	lead := w.person("lead", "developer")
	w.place(acme, lead, "developer")
	existing := w.grantTo(componentAuth.SubjectKindUser, member, "read", "app:email", "deny")

	for name, caller := range map[string]context.Context{
		"the cluster owner":   accessCaller(w.id("owner"), componentAuth.RoleOwner),
		"a primary developer": accessCaller(w.person("outsider", "developer"), componentAuth.RoleDeveloper),
	} {
		ok, code := w.decide(caller, "user", member, "read", "app:deployables", "deny")
		refusedAs(t, name+" granting to acme's member", ok, code, "grant_client_not_managed")
		ok, code = w.lift(caller, existing)
		refusedAs(t, name+" lifting acme's member's deny", ok, code, "grant_client_not_managed")
		if !w.active(existing) {
			t.Fatalf("%s's refused revoke lifted the deny", name)
		}
	}

	asLead := accessCaller(lead, componentAuth.RoleDeveloper)
	ok, code := w.decide(asLead, "user", member, "read", "app:deployables", "deny")
	written(t, "acme's Developer granting to acme's member", ok, code)
	ok, code = w.lift(asLead, existing)
	written(t, "acme's Developer lifting acme's member's deny", ok, code)

	// A person in two client accounts is managed only by somebody who manages
	// both: a grant follows the person into each.
	ok, code = w.decide(asLead, "user", both, "read", "app:deployables", "deny")
	refusedAs(t, "acme's Developer granting to a person who is also beta's", ok, code, "grant_client_not_managed")
}

// THE SAME ANSWER ON EVERY REPLICA. Who manages a client account is read from
// rows on each request (memql.MayManageClientAccount, MayManageClientPerson),
// never from memory one node holds: a primary developer the account places on
// one replica grants into it and reads its people on another, and once the
// account removes him on the first, the other refuses him both at his next
// request. Nothing tells the second engine about either change.
func TestAPlaceGivenOrTakenOnOneReplicaDecidesGrantsOnAnother(t *testing.T) {
	w := newAccessWorld(t)
	acme := w.id("acme")
	w.installCatalog(acme)
	group := w.organization(acme)
	member := w.person("member", "writer")
	w.join(group, acme, member)
	lead := w.person("lead", "developer")
	asLead := accessCaller(lead, componentAuth.RoleDeveloper)
	other := &accessWorld{t: t, eng: otherReplica(t), suffix: w.suffix}

	ok, code := other.decide(asLead, "group", group, "read", "app:deployables", "deny")
	refusedAs(t, "a primary developer acme has not placed", ok, code, "grant_client_not_managed")

	w.place(acme, lead, "developer")
	ok, code = other.decide(asLead, "group", group, "read", "app:deployables", "deny")
	written(t, "placed as acme's Developer on one replica, granting on the other", ok, code)
	if _, err := readAccess(t, other.eng, asLead, "user", member); err != nil {
		t.Fatalf("placed as acme's Developer on one replica, reading acme's member on the other: %v", err)
	}

	w.remove(acme, lead)
	ok, code = other.decide(asLead, "group", group, "read", "app:deployables", "allow")
	refusedAs(t, "removed from acme on one replica, granting on the other", ok, code, "grant_client_not_managed")
	if _, err := readAccess(t, other.eng, asLead, "user", member); err == nil || !strings.Contains(err.Error(), "access_caller_not_permitted") {
		t.Fatalf("removed from acme on one replica, reading acme's member on the other: err = %v, want access_caller_not_permitted", err)
	}
}

// THE RULED QUESTION (Task B13; the controller's ruling, made for the owner):
// may a client account's own manager write a grant on their group that would
// bind a primary person of higher rank in it? No, as on main. The manager test
// is asked in addition to the writer's rank check, never in its place, and the
// rank check counts every active member of the group, primary staff included.
// So a group ranks as its highest-ranked member here too: a primary admin acme
// made an Admin manages acme, and writes nothing on a group that holds a
// primary developer, while that group's grants still bind the developer in
// decisions about acme (Push A as fixed).
func TestAClientsManagerCannotGrantOverAPrimaryPersonWhoOutranksThem(t *testing.T) {
	w := newAccessWorld(t)
	acme := w.id("acme")
	w.installCatalog(acme)
	group := w.organization(acme)
	member := w.person("member", "writer")
	w.join(group, acme, member)
	dev := w.person("dev", "developer")
	w.place(acme, dev, "member")
	adm := w.person("adm", "admin")
	w.place(acme, adm, "admin")
	asAdm := accessCaller(adm, componentAuth.RoleAdmin)

	ok, code := w.decide(asAdm, "group", group, "read", "app:deployables", "deny")
	refusedAs(t, "acme's Admin granting on a group a primary developer is in", ok, code, codeGrantSubjectOutranksCaller)
	ok, code = w.decide(asAdm, "user", dev, "read", "app:deployables", "deny")
	refusedAs(t, "acme's Admin granting to the primary developer", ok, code, codeGrantSubjectOutranksCaller)

	// The manager test passes for them: where nobody outranks them, their
	// grants into acme are written.
	team := w.id("acme-team")
	w.group(team, "custom", acme)
	w.join(team, acme, member)
	ok, code = w.decide(asAdm, "group", team, "read", "app:deployables", "deny")
	written(t, "acme's Admin granting on a group of acme's own people", ok, code)
	ok, code = w.decide(asAdm, "user", member, "read", "app:deployables", "deny")
	written(t, "acme's Admin granting to acme's member", ok, code)
}

// WHOM A GRANT ON A CLIENT'S GROUP BINDS IS UNCHANGED (Push A as fixed,
// component/auth/grant_resolver.go). This task lets the account's manager write
// it; it does not change who it reaches. In a decision about the cluster the
// client's group binds the client's own member and leaves the primary people
// in it out, a deny and an allow alike; in a decision about the account it
// binds them all.
func TestAGrantOnAClientsGroupStillDoesNotBindThePrimaryPeopleInIt(t *testing.T) {
	w := newAccessWorld(t)
	acme := w.id("acme")
	w.installCatalog(acme)
	group := w.organization(acme)
	member := w.person("member", "writer")
	w.join(group, acme, member)
	lead := w.person("lead", "developer")
	w.place(acme, lead, "developer")
	dev := w.person("dev", "developer")
	w.place(acme, dev, "member")
	adm := w.person("adm", "admin")
	w.place(acme, adm, "member")
	asLead := accessCaller(lead, componentAuth.RoleDeveloper)

	// Preconditions: both hold Deployables, and neither the admin's role nor
	// the member's holds the reviews part.
	if !w.holdsForTheCluster(member, componentAuth.RoleWriter, "read", "app:deployables") ||
		!w.holdsForTheCluster(dev, componentAuth.RoleDeveloper, "read", "app:deployables") {
		t.Fatal("precondition: the member and the developer open Deployables by role")
	}
	if w.holdsForTheCluster(adm, componentAuth.RoleAdmin, "execute", "app:deployables/reviews") ||
		w.holdsForTheCluster(member, componentAuth.RoleWriter, "execute", "app:deployables/reviews") {
		t.Fatal("precondition: neither the admin's role nor the member's holds the reviews part")
	}

	// THE MANAGER WRITES THE DENY, although a primary developer is in the
	// group. It bars acme's own member and not the developer.
	ok, code := w.decide(asLead, "group", group, "read", "app:deployables", "deny")
	written(t, "acme's manager denying Deployables on its group", ok, code)
	if w.holdsForTheCluster(member, componentAuth.RoleWriter, "read", "app:deployables") {
		t.Fatal("the deny on acme's group did not bar acme's own member")
	}
	if !w.holdsForTheCluster(dev, componentAuth.RoleDeveloper, "read", "app:deployables") {
		t.Fatal("the deny on acme's group barred a primary developer from Deployables on the whole cluster")
	}
	// Inside acme it binds him, as it binds acme's own people, and the read
	// an operator decides access from shows it: the cluster owner, who sees a
	// client's people, reads it about him.
	rows, err := readAccess(t, w.eng, accessCaller(w.id("owner"), componentAuth.RoleOwner), "user", dev)
	if err != nil {
		t.Fatalf("the cluster owner reading the developer: %v", err)
	}
	expectAccess(t, rows, acme, "read", "app:deployables", false, "group", group)

	// AN ALLOW THERE gives a primary admin in the group nothing their role
	// lacks, and gives it to acme's own member.
	ok, code = w.decide(asLead, "group", group, "execute", "app:deployables/reviews", "allow")
	written(t, "acme's manager allowing the reviews part on its group", ok, code)
	if w.holdsForTheCluster(adm, componentAuth.RoleAdmin, "execute", "app:deployables/reviews") {
		t.Fatal("an allow on acme's group gave a primary admin a part their role does not hold")
	}
	if !w.holdsForTheCluster(member, componentAuth.RoleWriter, "execute", "app:deployables/reviews") {
		t.Fatal("the allow on acme's group did not reach acme's own member")
	}
}

func TestGrantsToPrimaryPeopleAndUntiedGroupsAreAsBefore(t *testing.T) {
	w := newAccessWorld(t)
	acme := w.id("acme")
	w.installCatalog(acme)
	w.organization(acme)
	adm := w.person("adm", "admin")
	w.place(acme, adm, "admin")
	loner := w.person("loner", "writer")
	untied := w.id("untied")
	w.group(untied, "custom", "")
	w.join(untied, "", loner)
	ours := w.id("ours")
	w.group(ours, "custom", "self")
	w.join(ours, "self", loner)
	// A primary developer in no client account at all.
	outsider := accessCaller(w.person("outsider", "developer"), componentAuth.RoleDeveloper)

	for _, tc := range []struct{ what, kind, subject string }{
		{"a group of no account", "group", untied},
		{"a group of the primary account", "group", ours},
		// Primary staff are not a client's people, whichever client accounts
		// they are in.
		{"a primary admin a client account placed", "user", adm},
		{"a person in no client account", "user", loner},
	} {
		ok, code := w.decide(outsider, tc.kind, tc.subject, "read", "app:deployables", "deny")
		written(t, tc.what, ok, code)
		ok, code = w.lift(outsider, componentAuth.GrantRowID(tc.kind, tc.subject, "read", "app:deployables"))
		written(t, tc.what+", revoked", ok, code)
	}
	// And the rules before the new one still answer first.
	ok, code := w.decide(outsider, "user", w.id("owner"), "read", "app:deployables", "deny")
	refusedAs(t, "the owner, by a developer", ok, code, codeGrantSubjectOutranksCaller)
}

func TestReadingAClientsAccessNeedsAManagerOrTheClusterOwner(t *testing.T) {
	w := newAccessWorld(t)
	acme := w.id("acme")
	w.installCatalog(acme)
	group := w.organization(acme)
	member := w.person("member", "writer")
	w.join(group, acme, member)
	w.grant(group, "read", "app:logs", "allow")
	lead := w.person("lead", "developer")
	w.place(acme, lead, "developer")
	low := w.person("low", "admin")
	w.place(acme, low, "member")
	adm := w.person("adm", "admin")
	w.place(acme, adm, "admin")
	untied := w.id("untied")
	w.group(untied, "custom", "")
	w.grant(untied, "read", "app:files", "allow")
	outsider := accessCaller(w.person("outsider", "developer"), componentAuth.RoleDeveloper)

	refused := func(t *testing.T, who string, ctx context.Context, kind, subject string) {
		t.Helper()
		rows, err := readAccess(t, w.eng, ctx, kind, subject)
		if err == nil || !strings.Contains(err.Error(), "access_caller_not_permitted") {
			t.Fatalf("%s reading %s %s: err = %v, want access_caller_not_permitted", who, kind, subject, err)
		}
		if len(rows) != 0 {
			t.Fatalf("a refusal answered %d rows", len(rows))
		}
	}
	answered := func(t *testing.T, who string, ctx context.Context, kind, subject string) map[string]accessAnswer {
		t.Helper()
		rows, err := readAccess(t, w.eng, ctx, kind, subject)
		if err != nil || len(rows) == 0 {
			t.Fatalf("%s reading %s %s: rows=%d err=%v, want the answer", who, kind, subject, len(rows), err)
		}
		return rows
	}

	// A primary developer outside acme reads neither its member nor its group.
	refused(t, "a primary developer outside acme", outsider, "user", member)
	refused(t, "a primary developer outside acme", outsider, "group", group)
	// Nor does somebody acme placed below Admin.
	refused(t, "a primary admin acme made a Member", accessCaller(low, componentAuth.RoleAdmin), "user", member)
	refused(t, "a primary admin acme made a Member", accessCaller(low, componentAuth.RoleAdmin), "group", group)

	// The cluster owner sees a client account's people, in it or not (D14),
	// and the answers are the engine's own.
	owner := accessCaller(w.id("owner"), componentAuth.RoleOwner)
	expectAccess(t, answered(t, "the cluster owner", owner, "user", member), "", "read", "app:logs", true, "group", group)
	expectAccess(t, answered(t, "the cluster owner", owner, "group", group), acme, "read", "app:logs", true, "group", group)
	// So do acme's managers.
	for who, ctx := range map[string]context.Context{
		"acme's Developer": accessCaller(lead, componentAuth.RoleDeveloper),
		"acme's Admin":     accessCaller(adm, componentAuth.RoleAdmin),
	} {
		answered(t, who, ctx, "user", member)
		answered(t, who, ctx, "group", group)
	}

	// As before for everybody else: primary staff a client account placed are
	// not its people, and a group of no account is nobody's.
	answered(t, "a primary developer outside acme", outsider, "user", adm)
	answered(t, "a primary developer outside acme", outsider, "group", untied)
}
