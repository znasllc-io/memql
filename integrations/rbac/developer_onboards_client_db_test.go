package rbac

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"testing"

	componentAuth "github.com/znasllc-io/memql/component/auth"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

// A DEVELOPER SETS A CLIENT UP WITHOUT THE OWNER (design record 2026-11-25,
// developer access). The case that started it: Jesús, a developer, gives the
// Fylo organization's group the apps its client needs -- Files and sharing,
// Deployables, Email -- and then reads what that client can open, to support
// them. Until the developer role held `update` on `principal`, every grant here
// was refused grant_caller_not_permitted and only the owner could do it.
//
// THE ROLES ARE THE SEEDS' OWN, read from dsl/rbac/seeds.memql, so this case
// fails when a seed row it relies on is removed -- not a ladder in miniature
// that would keep passing. The one role added is the organization's moderator,
// scoped to the organization, as production's `fylo-moderator` is.

const onboardModeratorRole = "client-moderator"

var seedCapabilityRow = regexp.MustCompile(`seed capability \S+ \{\s*roleSlug:\s*"([^"]+)"\s+verb:\s*"([^"]+)"\s+resourceType:\s*"([^"]+)"`)

// seededCatalogWithModerator is the predefined ladder with every capability row
// the seeds give it, plus one organization role scoped to `account`.
func seededCatalogWithModerator(t *testing.T, account string) *testCatalog {
	t.Helper()
	src, err := os.ReadFile("../../dsl/rbac/seeds.memql")
	if err != nil {
		t.Fatalf("reading the seeds: %v", err)
	}
	c := &testCatalog{
		ranks: map[string]int{"owner": 400, "developer": 300, "admin": 200, "user": 100, "writer": 100,
			"viewer": 50, "reader": 50, onboardModeratorRole: 20},
		canonical: map[string]string{"owner": "owner", "developer": "developer", "admin": "admin", "user": "user",
			"writer": "user", "viewer": "viewer", "reader": "viewer", onboardModeratorRole: onboardModeratorRole},
		names: map[string]string{"owner": "Owner", "developer": "Developer", "admin": "Admin", "user": "Member",
			"viewer": "Viewer", onboardModeratorRole: "Client moderator"},
		scopes:   map[string]string{onboardModeratorRole: account},
		inactive: map[string]bool{},
		grants:   map[string]map[componentAuth.VerbResource]bool{},
	}
	rows := seedCapabilityRow.FindAllStringSubmatch(string(src), -1)
	if len(rows) < 100 {
		t.Fatalf("read %d capability rows from the seeds; the pattern no longer matches them", len(rows))
	}
	for _, m := range rows {
		if c.grants[m[1]] == nil {
			c.grants[m[1]] = map[componentAuth.VerbResource]bool{}
		}
		c.grants[m[1]][componentAuth.VerbResource{Verb: m[2], Resource: m[3]}] = true
	}
	c.grants[onboardModeratorRole] = map[componentAuth.VerbResource]bool{
		{Verb: "read", Resource: "data"}: true, {Verb: "update", Resource: "data"}: true,
	}
	return c
}

// The apps a client's group needs, as the Users > Access screen writes them,
// and the organization each is answered in. Delegated app access is bounded
// by that organization's ceiling, including Files and its share part.
var clientApps = []struct{ verb, resource, inAccount string }{
	{"read", "app:files", "account"},
	{"execute", "app:files/share", "account"},
	{"read", "app:deployables", "account"},
	{"read", "app:email", "account"},
}

func TestADeveloperGivesAClientGroupItsAppsAndReadsWhatTheClientCanOpen(t *testing.T) {
	w := newAccessWorld(t)
	account := w.id("fylo")
	componentAuth.SetCapabilityCatalog(seededCatalogWithModerator(t, account))
	group := w.organization(account)
	client := w.person("carlos", onboardModeratorRole)
	w.join(group, account, client)
	developer := accessCaller(w.id("jesus"), componentAuth.RoleDeveloper)
	w.person("jesus", "developer")

	for _, app := range clientApps {
		res, err := w.eng.Execute(developer, fmt.Sprintf(
			`builtin grantSet(subjectKind: "group", subjectId: %s, verb: %s, resourceType: %s, effect: "allow")`,
			langparser.QuoteString(group), langparser.QuoteString(app.verb), langparser.QuoteString(app.resource)))
		if err != nil {
			t.Fatalf("grantSet %s %s: %v", app.verb, app.resource, err)
		}
		rows := memql.MaterializeRows(res)
		if len(rows) != 1 {
			t.Fatalf("grantSet %s %s answered %d rows", app.verb, app.resource, len(rows))
		}
		if ok, _ := rows[0]["ok"].(bool); !ok {
			t.Fatalf("a developer was refused %s %s on a client's group: %v", app.verb, app.resource, rows[0])
		}
	}

	// SUPPORT: the developer reads, through the engine's own resolver, what the
	// client can open in their organization -- each app from the group.
	got, err := readAccess(t, w.eng, developer, "user", client)
	if err != nil {
		t.Fatalf("a developer reading a client's access: %v", err)
	}
	for _, app := range clientApps {
		in := ""
		if app.inAccount != "" {
			in = account
		}
		expectAccess(t, got, in, app.verb, app.resource, true, "group", group)
	}
	// And nothing it was not given: the organization role's scope still holds.
	expectAccess(t, got, "", "read", "app:logs", false, "scoped-role-limit", onboardModeratorRole)
}

// THE OWNER IN A CLIENT'S GROUP DOES NOT LOCK IT. Since the primary owner
// stands in for a client account primary staff create, he is a member of that
// account's group from its first minute. A group used to rank as its
// highest-ranked member, so only the owner could then give the client its
// apps: the developer in the case above was refused. A client account's group
// does not bind primary staff (component/memql's GroupsBinding), so they do
// not rank it either: the developer writes the grant, and it does not reach
// the owner.
func TestADeveloperGrantsToAClientsGroupTheOwnerIsIn(t *testing.T) {
	w := newAccessWorld(t)
	account := w.id("fylo")
	componentAuth.SetCapabilityCatalog(seededCatalogWithModerator(t, account))
	group := w.organization(account)
	owner := w.person("owner", "owner")
	w.join(group, account, owner)
	client := w.person("carlos", onboardModeratorRole)
	w.join(group, account, client)
	developer := accessCaller(w.id("jesus"), componentAuth.RoleDeveloper)
	w.person("jesus", "developer")

	ok, code := grantSetOutcome(t, w, developer, group, "read", "app:files", "deny")
	if !ok {
		t.Fatalf("a developer was refused a grant on a client's group because the owner is in it: %q", code)
	}

	// The deny is the client's: it bars the client's own member and not the
	// owner, whose answer is still his role's.
	asPerson := func(id string, role componentAuth.Role) componentAuth.Decision {
		ctx := accessCaller(id, role)
		subject, _ := componentAuth.SubjectFromContext(ctx)
		return componentAuth.DecideFor(ctx, subject, "read", "app:files")
	}
	if d := asPerson(owner, componentAuth.RoleOwner); !d.Held || d.Source != componentAuth.SourceRole {
		t.Fatalf("a grant on a client's group reached the owner: %+v", d)
	}
	if d := asPerson(client, onboardModeratorRole); d.Held {
		t.Fatalf("the deny on the client's group does not reach the client's own member: %+v", d)
	}
}

// THE OWNER STAYS OUT OF REACH IN EVERY OTHER GROUP. A group that is not a
// client account's binds everybody in it, so it still ranks as its
// highest-ranked member and nobody below an owner writes a grant for one the
// owner is in -- grantSet's third rule, unchanged.
func TestADeveloperCannotGrantToAGroupOfNoAccountTheOwnerIsIn(t *testing.T) {
	w := newAccessWorld(t)
	account := w.id("fylo")
	componentAuth.SetCapabilityCatalog(seededCatalogWithModerator(t, account))
	w.organization(account)
	group := w.id("board")
	w.group(group, "custom", "")
	w.join(group, "", w.person("owner", "owner"))
	developer := accessCaller(w.id("jesus"), componentAuth.RoleDeveloper)
	w.person("jesus", "developer")

	ok, code := grantSetOutcome(t, w, developer, group, "read", "app:files", "allow")
	if ok {
		t.Fatal("a developer wrote a grant for a group of no account the owner is in")
	}
	if code != codeGrantSubjectOutranksCaller {
		t.Fatalf("refused with %q, want %q", code, codeGrantSubjectOutranksCaller)
	}
}

// A CLIENT'S ADMINISTRATOR IS NOT LOCKED OUT EITHER. A primary developer placed
// in a client's group outranks everybody the client has, so the group ranked
// as a developer and the client's own administrator could no longer write a
// grant for their own group.
//
// The administrator here is one of the client's people holding `update` on
// `principal` through a grant naming them. That is the one way a client's own
// person reaches grantSet today: its first rule asks for that pair, and a role
// scoped to an organization may not hold it (auth.ScopedRoleMayUse).
func TestAClientsAdministratorWritesAGrantForAGroupAPrimaryDeveloperIsIn(t *testing.T) {
	w := newAccessWorld(t)
	account := w.id("fylo")
	componentAuth.SetCapabilityCatalog(seededCatalogWithModerator(t, account))
	group := w.organization(account)
	w.join(group, account, w.person("carlos", onboardModeratorRole))
	w.join(group, account, w.person("jesus", "developer"))
	administrator := w.person("ana", "viewer")
	w.join(group, account, administrator)
	w.grantTo(componentAuth.SubjectKindUser, administrator, "update", "principal", "allow")

	ok, code := grantSetOutcome(t, w, accessCaller(administrator, "viewer"), group, "read", "app:files", "allow")
	if !ok {
		t.Fatalf("a client's administrator was refused a grant on their own group because a primary developer is in it: %q", code)
	}
}

// grantSetOutcome calls grantSet as a client does and answers its decision.
func grantSetOutcome(t *testing.T, w *accessWorld, caller context.Context, group, verb, resource, effect string) (bool, string) {
	t.Helper()
	res, err := w.eng.Execute(caller, fmt.Sprintf(
		`builtin grantSet(subjectKind: "group", subjectId: %s, verb: %s, resourceType: %s, effect: %s)`,
		langparser.QuoteString(group), langparser.QuoteString(verb), langparser.QuoteString(resource), langparser.QuoteString(effect)))
	if err != nil {
		t.Fatalf("grantSet: %v", err)
	}
	rows := memql.MaterializeRows(res)
	if len(rows) != 1 {
		t.Fatalf("grantSet answered %d rows", len(rows))
	}
	ok, _ := rows[0]["ok"].(bool)
	code, _ := rows[0]["code"].(string)
	return ok, code
}
