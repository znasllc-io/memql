package packages

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	memqlengine "github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/secret"
)

// client_boundary_db_test.go -- a package's own work in its owner's name,
// under the client boundary (client approval design, step 1; Task B9, part
// B9a: the borrow is ownerContext, store.go).
//
// THE CAST, built here because this package has none of component/memql's
// fixtures. dev is a user row with the developer role, in no account: primary
// staff. clientOwner is a viewer row, a client's own person, who owns acme, a
// client account made with dbtest.SeedClientAccount. The packages that name
// dev under acme are PLANTED directly, as dbtest.SeedClientAccount plants its
// own rows: a source acme's people work on whose owner is a primary person acme
// no longer counts. Nothing changes a row's owner, so that is a state that
// lasts.
//
// Postgres-gated like its neighbours: MEMQL_REQUIRE_DB=1 turns the skip into a
// failure.

type packageBoundaryCast struct {
	eng    *memqlengine.MemQLEngine
	db     *bun.DB
	suffix string
	// dev and clientOwner are bare user ids; acme is a bare account id.
	dev, clientOwner, acme string
}

func newPackageBoundaryCast(t *testing.T) *packageBoundaryCast {
	t.Helper()
	eng, db := dbEngine(t)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	c := &packageBoundaryCast{eng: eng, db: db, suffix: suffix,
		dev: "b9a-pkg-dev-" + suffix, clientOwner: "b9a-pkg-client-owner-" + suffix, acme: "b9a-pkg-acme-" + suffix}
	c.plant(t, "v1:identity:user", c.dev, map[string]any{
		"displayName": "Primary developer", "primaryEmail": c.dev + "@example.test", "role": string(auth.RoleDeveloper), "active": true,
	})
	c.plant(t, "v1:identity:user", c.clientOwner, map[string]any{
		"displayName": "Acme's owner", "primaryEmail": c.clientOwner + "@example.test", "role": "viewer", "active": true,
	})
	dbtest.SeedClientAccount(t, db.DB, c.acme, "Acme", c.clientOwner, "app:email", "app:pipelines", "app:deployables")
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE id LIKE ?`, "%"+suffix+"%")
	})
	return c
}

// plant inserts one version of a row directly, the way dbtest.SeedClientAccount
// writes its rows. No engine rule runs. The cast's cleanup removes every row
// whose id carries the test's suffix.
func (c *packageBoundaryCast) plant(t *testing.T, concept, bare string, payload map[string]any) {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(context.Background(),
		`INSERT INTO "MemoryNodes" (id,"createdAt","createdBy",concept,type,schema,payload,provenance) VALUES (?,?,'test-fixture',?,'object','{}',?,'{"kind":"system","name":"test-fixture"}')`,
		concept+":"+bare, time.Now().UTC().Truncate(time.Microsecond), concept, string(body)); err != nil {
		t.Fatalf("plant %s:%s: %v", concept, bare, err)
	}
	// A second version of one row must sort after the first.
	time.Sleep(2 * time.Millisecond)
}

// place writes a version of user's membership of account's own group, approved
// by the account's owner at role, or removed when role is "".
func (c *packageBoundaryCast) place(t *testing.T, account, user string, role auth.AccountRole) {
	t.Helper()
	payload := map[string]any{
		"groupId": "v1:identity:group:acct-" + account, "userId": "v1:identity:user:" + user,
		"accountId": "v1:accounts:account:" + account, "ownerUserId": "", "origin": "added", "status": "active",
		"organizationRole": string(role), "addedBy": c.clientOwner, "clientApprovedBy": c.clientOwner,
	}
	if role == "" {
		payload["status"], payload["organizationRole"] = "removed", string(auth.AccountDeveloper)
		delete(payload, "clientApprovedBy")
	}
	c.plant(t, "v1:identity:groupMembership", "acct-"+account+"-"+user, payload)
}

// plantPackage plants a repository source of acme's that names dev, and
// answers its canonical id.
func (c *packageBoundaryCast) plantPackage(t *testing.T, tag string, autoDeploy bool, credentialID string) string {
	t.Helper()
	bare := "b9a-pkg-" + tag + "-" + c.suffix
	payload := map[string]any{
		"ownerUserId": "v1:identity:user:" + c.dev, "accountId": "v1:accounts:account:" + c.acme,
		"name": "acme", "sourceKind": "repo", "repoUrl": "https://github.com/acme/" + bare,
		"status": "active", "autoDeploy": autoDeploy, "updateAvailable": false,
	}
	if credentialID != "" {
		payload["credentialId"] = credentialID
	}
	c.plant(t, "v1:platform:package", bare, payload)
	return "v1:platform:package:" + bare
}

// ownSessionOf is user's own signed-in session: sign-in claims on the context
// and the actor auth.IdentityResolver.LoadFromClaims resolves for them, the one
// context the client boundary takes for the person's own (Task B1b).
func ownSessionOf(t *testing.T, user string, role auth.Role) context.Context {
	t.Helper()
	claims := map[string]any{"sub": "v1:identity:user:" + memqlengine.BareShortId(user)}
	resolver := auth.NewIdentityResolver(auth.QueryRunnerFunc(func(context.Context, string) (any, error) {
		return map[string]any{"role": string(role)}, nil
	}), nil)
	ac, err := resolver.LoadFromClaims(context.Background(), claims)
	if err != nil {
		t.Fatal(err)
	}
	ctx := auth.ContextWithClaims(context.Background(), claims)
	ctx = auth.ContextWithToken(ctx, auth.BuildTokenInfo(claims))
	return auth.ContextWithAccess(ctx, ac)
}

// TestAPackageOfAClientStillDeploysWhenItsBuilderIsNotInTheAccount: rows 8
// and 9. dev built two of acme's sources while acme counted them and has since
// been removed. The feed's automatic deploy of a new version opens its run
// under acme naming dev and writes its records; a manual deploy by acme's own
// owner opens its record in dev's name. With the mark removed by hand both are
// refused, and dev in their own session reads none of it.
func TestAPackageOfAClientStillDeploysWhenItsBuilderIsNotInTheAccount(t *testing.T) {
	c := newPackageBoundaryCast(t)
	ctx := context.Background()
	c.place(t, c.acme, c.dev, auth.AccountDeveloper)
	auto := c.plantPackage(t, "auto", true, "")
	manual := c.plantPackage(t, "manual", false, "")
	c.place(t, c.acme, c.dev, "")

	s := &store{engine: c.eng, logger: discardLogger(), directDB: func() *sql.DB { return c.db.DB }}
	// The feed reads its sources as the cluster acting for itself (feeds.go).
	row, err := s.packageById(tieSeederCtx(), auto)
	if err != nil || row == nil {
		t.Fatalf("the feed's read of the source: %v %v", row, err)
	}
	if memqlengine.BareShortId(rowString(row, "ownerUserId")) != c.dev || memqlengine.BareShortId(rowString(row, "accountId")) != c.acme {
		t.Fatalf("the stored package still names dev, under acme: nothing changes owner: %v", row)
	}
	h := newHarness(t, spaOnlyPackage(), row)
	h.deps.Store = s
	h.deps.Now = time.Now
	n := 0
	h.deps.NewId = func(prefix string) string { n++; return prefix + ":b9a-run-" + c.suffix + "-" + strconv.Itoa(n) }
	deployments := func(pkg string) []map[string]any {
		t.Helper()
		rows, err := s.deploymentsForPackage(memqlengine.ContextWithFreshRead(tieSeederCtx()), pkg)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}

	// THE AUTOMATIC DEPLOY (autodeploy.go startAutoRun) of a new version.
	started, err := h.deps.startAutoRun(ctx, row, "sha-b9a-"+c.suffix)
	if err != nil || !started {
		t.Fatalf("the automatic deploy: started %v, %v", started, err)
	}
	runs := deployments(auto)
	if len(runs) != 1 {
		t.Fatalf("the automatic deploy opened %d runs, want 1", len(runs))
	}
	run := runs[0]
	if memqlengine.BareShortId(rowString(run, "accountId")) != c.acme || memqlengine.BareShortId(rowString(run, "ownerUserId")) != c.dev ||
		!rowBool(run, "automatic") || rowString(run, "status") != StatusAwaitingConfirm || run["report"] == nil {
		t.Fatalf("the run is under acme naming dev, and the deploy wrote its records (a first deploy parks for a person): %v", run)
	}

	// The mark removed by hand: the same source with its account passed as "".
	// Its owner, unmarked, reads nothing of acme's, so the deploy is refused
	// before anything is opened.
	unmarked := map[string]any{}
	for k, v := range row {
		unmarked[k] = v
	}
	unmarked["accountId"] = ""
	if started, err := h.deps.startAutoRun(ctx, unmarked, "sha-b9a-unmarked-"+c.suffix); started || RefusalCode(err) != CodeSourceUnreadable {
		t.Fatalf("an automatic deploy with its mark removed: started %v, %v", started, err)
	}
	if got := deployments(auto); len(got) != 1 {
		t.Fatalf("a refused automatic deploy opened a run: %d runs", len(got))
	}

	// THE MANUAL DEPLOY by acme's own owner, in their own session: only the
	// opening record is written in dev's name (store.go openDeployment).
	owner := ownSessionOf(t, c.clientOwner, auth.Role("viewer"))
	out, err := Deploy(owner, h.deps, DeployRequest{PackageId: manual, Actor: Actor{UserId: "v1:identity:user:" + c.clientOwner}})
	if err != nil || out == nil || out.DeploymentId == "" {
		t.Fatalf("acme's owner deploys acme's source: %+v %v", out, err)
	}
	opened := deployments(manual)
	if len(opened) != 1 || memqlengine.BareShortId(rowString(opened[0], "accountId")) != c.acme ||
		memqlengine.BareShortId(rowString(opened[0], "ownerUserId")) != c.dev || memqlengine.BareShortId(rowString(opened[0], "requestedBy")) != c.clientOwner {
		t.Fatalf("the opening record is under acme, naming dev, asked by acme's owner: %v", opened)
	}

	// The mark removed by hand: the same opening record under the plain borrow.
	if err := s.writeDeploymentOpening(auth.ContextWithUserActor(ctx, "v1:identity:user:"+c.dev), deploymentSeed{
		DeploymentId: "v1:platform:packageDeployment:b9a-plain-" + c.suffix, PackageId: manual, OwnerUserId: "v1:identity:user:" + c.dev,
		AccountId: c.acme, RequestedBy: "v1:identity:user:" + c.clientOwner, NodeId: "b9a-node", StartedAt: time.Now(),
	}); err == nil {
		t.Fatal("an opening record under acme was written under the plain borrow")
	}

	// dev, in their own session, reads neither the source nor its runs.
	dev := ownSessionOf(t, c.dev, auth.RoleDeveloper)
	for _, pkg := range []string{auto, manual} {
		if got, err := s.packageById(dev, pkg); err != nil || got != nil {
			t.Fatalf("dev reads acme's source %s in their own session: %v %v", pkg, got, err)
		}
	}
	for _, id := range []string{rowString(run, "id"), out.DeploymentId} {
		if got, err := s.deploymentById(dev, id); err != nil || got != nil {
			t.Fatalf("dev reads acme's deployment %s in their own session: %v %v", id, got, err)
		}
	}
}

// TestADeployBorrowOfNoOwnerMarksNothing: ownerContext borrows the owner and
// then marks, and the mark holds for that person alone. A package with no
// owner is the cluster's own and borrows nobody: the context is left as it was,
// with no mark set for whichever actor it already carried. No database.
func TestADeployBorrowOfNoOwnerMarksNothing(t *testing.T) {
	caller := auth.ContextWithUserActor(context.Background(), "v1:identity:user:somebody-else")
	same := ownerContext(caller, "", "acme")
	if _, marked := auth.UnattendedAccountFromContext(same); marked {
		t.Fatal("a borrow of nobody marked the caller's own actor")
	}
	if ac, _ := auth.AccessFromContext(same); ac == nil || ac.UserId != "v1:identity:user:somebody-else" {
		t.Fatalf("a borrow of nobody changed the actor: %+v", ac)
	}
	if _, marked := auth.UnattendedAccountFromContext(ownerContext(context.Background(), "v1:identity:user:dev", " ")); marked {
		t.Fatal("a package with no account marked the borrow")
	}
	borrowed := ownerContext(caller, "v1:identity:user:dev", "v1:accounts:account:acme")
	if account, marked := auth.UnattendedAccountFromContext(borrowed); !marked || account != "acme" {
		t.Fatalf("the borrow is marked for the package's account, bare: %q %v", account, marked)
	}
	if _, marked := auth.UnattendedAccountFromContext(auth.ContextWithUserActor(borrowed, "v1:identity:user:another")); marked {
		t.Fatal("the mark followed the context to another person")
	}
}

// TestSomebodyElseInTheAccountCannotConnectThePackagesSource states a limit:
// a package's source is its owner's to connect or change, here as on main.
// acme's own owner does not find dev's source among the ones they may register
// or connect; dev, outside acme, does not read it either. The package keeps
// fetching under dev's credential, which is the cluster's row and dev's alone.
func TestSomebodyElseInTheAccountCannotConnectThePackagesSource(t *testing.T) {
	c := newPackageBoundaryCast(t)
	t.Setenv(secret.EnvMasterKey, testMasterKey)
	i, s := credentialHarness(t, c.eng, discardLogger())
	dev := ownSessionOf(t, c.dev, auth.RoleDeveloper)
	token := "ghp_B9A" + c.suffix + "wxyz"
	nodes, err := i.handleSourceCredentialCreate(dev, map[string]any{"host": "github.com", "label": "b9a deploy token", "token": token}, 0)
	if err != nil {
		t.Fatalf("dev stores a credential of their own: %v", err)
	}
	credentialID, _ := replyPayload(t, nodes)["credentialId"].(string)
	if credentialID == "" {
		t.Fatal("no credentialId in the reply")
	}
	t.Cleanup(func() {
		_, _ = c.db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE id = ? OR id = ?`, credentialID, sourceCredentialConcept+":"+memqlengine.BareShortId(credentialID))
	})
	pkg := c.plantPackage(t, "source", false, credentialID)
	short := memqlengine.BareShortId(pkg)

	if idsOf(t, c.eng, ownSessionOf(t, c.clientOwner, auth.Role("viewer")), `query packagesForSourceRegistration()`)[short] {
		t.Error("acme's owner finds dev's source among the ones they may register or connect")
	}
	if idsOf(t, c.eng, dev, `query packagesForSourceRegistration()`)[short] {
		t.Error("dev, outside acme, reads acme's source in their own session")
	}
	got, err := s.resolveCredential(context.Background(), credentialID, "v1:identity:user:"+c.dev)
	if err != nil || got.Bearer != token {
		t.Fatalf("the source's credential resolves under its owner, who is outside acme: %v (bearer present: %v)", err, strings.HasPrefix(got.Bearer, "ghp_"))
	}
}
