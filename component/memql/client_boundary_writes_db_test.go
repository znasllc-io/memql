package memql

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
)

// The client boundary on the WRITE path (client approval design, step 1:
// "They cannot create a row in, or move a row into, a client account they are
// not in", docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md).
// client_boundary_reads_db_test.go holds what a read returns; this file holds
// what a write may change and where it may put a row.
//
// Four rules, each for a person the boundary judges and a kind it covers, and
// for nobody else:
//  1. a stored row must pass the boundary before it is changed
//     (contentWriteAllowed, first in the write guard, ahead of the
//     cluster-owner escape and internal origin);
//  2. a Viewer of the account a row records does not change it;
//  3. a row is stored only under accounts the caller is in, at Member or above
//     (validateContentPlacement, after the account stamp);
//  4. an account a write names is held to the same set (callerMayWriteAccount,
//     the stamp's own check).
// The organization-owned kinds are also held by validateOrganizationOwnership
// and organizationDecision, which ask MayAccessAccountContent.
//
// THE CAST is boundaryCast's: primary-owner (a Developer of "client" and the
// owner of "other"), dev, adm and own2 in no client account, the client's own
// people, and "third", a client account nobody from the primary side is in.

// rawInsertOf is the raw insert literal for one row, the surface every writer
// has. On an id that already has a row it is an update: the executor
// read-merges onto the stored row.
func rawInsertOf(t *testing.T, concept, id string, payload map[string]any) string {
	t.Helper()
	encoded, err := json.Marshal(payload)
	require.NoError(t, err)
	return fmt.Sprintf(`insert(%s, id=%s, payload=%s)`, langparser.QuoteString(concept), langparser.QuoteString(id), string(encoded))
}

// storedVersionOf is the newest stored version of a row, nil when none is.
func storedVersionOf(t *testing.T, e *MemQLEngine, concept, id string) map[string]any {
	t.Helper()
	row, found, err := authorityRow(context.Background(), e.database(), concept, id)
	require.NoError(t, err)
	if !found {
		return nil
	}
	return accountRowPayload(row)
}

// writeOn runs one write through Execute, the path every client and every
// server writer reaches executeWrite by.
func writeOn(e *MemQLEngine, ctx context.Context, call string) error {
	_, err := e.Execute(ctx, call)
	return err
}

// edgePublishContext is the edge publisher's actor as component/edge builds it
// (publishActorContext): the owner role, an id under system:, and no Synthetic
// flag, on all three surfaces a write reads.
func edgePublishContext() context.Context {
	claims := map[string]any{"sub": "system:edge-publish", "role": string(auth.RoleOwner)}
	ctx := auth.ContextWithClaims(context.Background(), claims)
	ctx = auth.ContextWithToken(ctx, auth.BuildTokenInfo(claims))
	return auth.ContextWithAccess(ctx, &auth.AccessContext{UserId: "system:edge-publish", Role: auth.RoleOwner})
}

// shopperFormContext is the context component/server builds for a shopper's
// form posted to a site of account that owner built (shopperContext,
// shopper_handler.go). With marked false the unattended mark is left off.
func shopperFormContext(owner, account string, marked bool) context.Context {
	ctx := auth.ContextWithVisitorBorrow(auth.ContextWithCallAccount(auth.ContextWithUserActor(context.Background(), owner), account))
	if marked {
		ctx = auth.ContextWithUnattendedAccount(ctx, account)
	}
	return ctx
}

// demoteToViewer is the client's owner removing primary-owner from "client"
// and adding him back as a Viewer, through account access management.
func demoteToViewer(t *testing.T, e *MemQLEngine) {
	t.Helper()
	_, err := accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"primary-owner"}, "remove": true})
	require.NoError(t, err)
	_, err = accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"primary-owner"}, "role": "viewer"})
	require.NoError(t, err)
	require.Equal(t, auth.AccountViewer, inAccountOf(t, e, "client", "primary-owner"), "fixture: the account made him a Viewer")
}

// pipelineRunFixture is a v1:pipelines:run row as the pipelines runner stores
// one, every required field present, so a write the boundary admits over it
// validates.
func pipelineRunFixture() map[string]any {
	return map[string]any{
		"pipelineId": "v1:pipelines:pipeline:b3-pipeline", "repository": "client/storefront", "sha": "0123456789abcdef",
		"mode": "full", "event": "manual", "runKey": "b3-run-key", "attempt": 1, "trigger": "manual",
		"status": "queued", "queuedAt": "2026-11-01T10:00:00Z",
	}
}

func renameFolderCall(id, name string) string {
	return fmt.Sprintf(`mutation renameLibraryFolder(folderId: %s, name: %s)`, langparser.QuoteString(id), langparser.QuoteString(name))
}

func siteSettingsCall(id, theme string) string {
	return fmt.Sprintf(`mutation updateSiteSettings(siteId: %s, settings: {"theme": %s})`, langparser.QuoteString(id), langparser.QuoteString(theme))
}

// The refusal validateOrganizationOwnership has always given a caller who does
// not belong to the account a write names, now given to a judged person too.
const notAMemberOfTheOrganization = "organization_forbidden: you are not a member of the selected organization"

func TestAPrimaryPersonCannotCreateARowInAClientAccountTheyAreNotIn(t *testing.T) {
	e := boundaryCast(t)
	site := func(id, owner string) string {
		return rawInsertOf(t, conceptPlatformSite, id, map[string]any{
			"ownerUserId": owner, "title": id, "hostname": id + ".memql.localhost", "kind": "spa", "status": "draft",
			"bundleRef": "blob://sites/" + id + "/v1/", "accountId": "client",
		})
	}
	pkg := func(id string) string {
		return fmt.Sprintf(`mutation createPackage(packageId: %s, name: "Client source", sourceKind: "repo", accountId: "client", repoUrl: %s, repoRef: "main")`,
			langparser.QuoteString(id), langparser.QuoteString("https://github.com/client/"+id))
	}

	dev := func() context.Context { return ownSession(t, e, "dev", auth.RoleDeveloper) }
	require.ErrorContains(t, writeOn(e, dev(), site("site-dev-client", "dev")), notAMemberOfTheOrganization,
		"a raw insert filed a site in a client account dev is not in")
	require.Nil(t, storedVersionOf(t, e, conceptPlatformSite, "site-dev-client"))
	// The named create is refused too. The package's action gate asks the
	// organization about the account the call names before the write runs, and
	// the barred decision answers it.
	require.Error(t, writeOn(e, dev(), pkg("pkg-dev-client")), "createPackage filed a package in a client account dev is not in")
	require.Nil(t, storedVersionOf(t, e, conceptPlatformPackage, "pkg-dev-client"))

	// The same two writes by somebody the account admitted.
	owner := func() context.Context { return ownSession(t, e, "primary-owner", auth.RoleOwner) }
	require.NoError(t, writeOn(e, owner(), site("site-owner-client", "primary-owner")))
	require.Equal(t, "client", bareAccount(storedVersionOf(t, e, conceptPlatformSite, "site-owner-client")["accountId"]))
	require.NoError(t, writeOn(e, owner(), pkg("pkg-owner-client")))
	require.Equal(t, "client", bareAccount(storedVersionOf(t, e, conceptPlatformPackage, "pkg-owner-client")["accountId"]))
}

func TestAPrimaryPersonCannotMoveARowIntoOne(t *testing.T) {
	e := boundaryCast(t)
	seedSiteFor(t, e, "site-dev-self", "dev", "self")
	dev := func() context.Context { return ownSession(t, e, "dev", auth.RoleDeveloper) }

	require.ErrorContains(t, writeOn(e, dev(), `mutation updateSiteAccount(siteId: "site-dev-self", accountId: "client")`), notAMemberOfTheOrganization)
	require.Equal(t, "self", bareAccount(storedVersionOf(t, e, conceptPlatformSite, "site-dev-self")["accountId"]), "the refused move left the row where it was")

	// Placed in "other", dev may move the same site there: the refusal above
	// was the account, not the site or the move.
	placeStaff(t, e, "other", "dev", auth.AccountDeveloper)
	require.NoError(t, writeOn(e, dev(), `mutation updateSiteAccount(siteId: "site-dev-self", accountId: "other")`))
	require.Equal(t, "other", bareAccount(storedVersionOf(t, e, conceptPlatformSite, "site-dev-self")["accountId"]))

	// A CHILD THAT FOLLOWS ITS PARENT. With recording on, the stamp files a
	// Library index row under the account of the row it indexes (`via`), and
	// the template surface follows the parent whoever writes. There is no owner
	// arm at placement: dev's own new row is not filed in "client" for them.
	e.SetAccountStampingEnabled(true)
	t.Cleanup(func() { e.SetAccountStampingEnabled(false) })
	seedRowIn(t, e, conceptNote, "note-client", "ownerUserId", userRef("member"), "client", map[string]any{"body": "The client's note"})
	index := func(owner string) string {
		return fmt.Sprintf(`mutation createArtifact(sourceConceptRef: "v1:notes:note:note-client", ownerUserId: %s, lens: "record", kind: "note", source: "user_created", title: "The client's note")`,
			langparser.QuoteString(owner))
	}
	indexRows := func() int {
		t.Helper()
		n, err := e.database().NewSelect().Model((*memorynodes.MemoryNode)(nil)).
			Where("concept = ?", conceptLibraryArtifact).Where("payload->>'sourceConceptRef' = ?", "v1:notes:note:note-client").Count(context.Background())
		require.NoError(t, err)
		return int(n)
	}
	require.ErrorIs(t, writeOn(e, dev(), index("dev")), ErrClientAccountNotJoined)
	require.Zero(t, indexRows(), "the refused child was stored")

	owner := func() context.Context { return ownSession(t, e, "primary-owner", auth.RoleOwner) }
	require.NoError(t, writeOn(e, owner(), index("primary-owner")))
	require.Equal(t, 1, indexRows())
}

func TestAPrimaryPersonCannotEditAClientsRowThroughTheClusterOwnerEscape(t *testing.T) {
	e := boundaryCast(t)
	seedRowIn(t, e, "v1:library:folder", "folder-client", "ownerUserId", userRef("member"), "client", map[string]any{"name": "Client folder"})

	// own2 holds the owner role and is in no client account. The folder's tier
	// admits a cluster owner and the write guard's escape returns before any
	// owner is read; the boundary answers first.
	own2 := func() context.Context { return ownSession(t, e, "own2", auth.RoleOwner) }
	require.ErrorIs(t, writeOn(e, own2(), renameFolderCall("folder-client", "Renamed by own2")), ErrOrganizationRowForbidden)
	// Internal origin says trusted Go is writing. The actor is still own2.
	require.ErrorIs(t, writeOn(e, auth.ContextWithInternalOrigin(own2()), renameFolderCall("folder-client", "Renamed by own2's server")), ErrOrganizationRowForbidden)
	require.Equal(t, "Client folder", storedVersionOf(t, e, "v1:library:folder", "folder-client")["name"])

	// primary-owner is a Developer of "client", and inside it he holds that
	// role and nothing more: the cluster-owner escape does not apply to a row
	// recorded under a client account (client_boundary_cluster_owner.go), and
	// the folder is member's private row, which a client's own Developer does
	// not rename either.
	owner := func() context.Context { return ownSession(t, e, "primary-owner", auth.RoleOwner) }
	require.ErrorIs(t, writeOn(e, owner(), renameFolderCall("folder-client", "Renamed by a Developer")), ErrClientAccountRoleBinds)
	require.Equal(t, "Client folder", storedVersionOf(t, e, "v1:library:folder", "folder-client")["name"])
}

func TestAViewerOfAClientAccountCannotChangeAnyOfItsRows(t *testing.T) {
	e := boundaryCast(t)
	seedSiteFor(t, e, "site-client", "member", "client")
	seedRowIn(t, e, "v1:library:folder", "folder-client", "ownerUserId", userRef("member"), "client", map[string]any{"name": "Client folder"})
	owner := func() context.Context { return ownSession(t, e, "primary-owner", auth.RoleOwner) }
	site := rawInsertOf(t, conceptPlatformSite, "site-viewer-client", map[string]any{
		"ownerUserId": "primary-owner", "title": "A Viewer's site", "hostname": "site-viewer-client.memql.localhost", "kind": "spa", "status": "draft",
		"bundleRef": "blob://sites/site-viewer-client/v1/", "accountId": "client",
	})

	// As a Developer of "client" he changes the account's site, as its own
	// Developer does. A member's private folder is no row of a Developer's,
	// and the cluster-owner escape does not apply inside the account
	// (client_boundary_cluster_owner.go).
	require.ErrorIs(t, writeOn(e, owner(), renameFolderCall("folder-client", "As a Developer")), ErrClientAccountRoleBinds)
	require.NoError(t, writeOn(e, owner(), siteSettingsCall("site-client", "developer")))

	demoteToViewer(t, e)
	require.False(t, gateAdmitsStored(t, e, owner(), "v1:library:folder", "folder-client"),
		"a Viewer does not read a member's private folder, as the account's own Viewer does not: the cluster-owner arm does not apply inside it")
	require.True(t, rootsVisibleTo(t, e, owner(), `query sitesAll()`)["site-client"], "a Viewer reads the site")

	require.ErrorIs(t, writeOn(e, owner(), renameFolderCall("folder-client", "As a Viewer")), ErrClientAccountViewer)
	require.ErrorIs(t, writeOn(e, auth.ContextWithInternalOrigin(owner()), renameFolderCall("folder-client", "As a Viewer's server")), ErrClientAccountViewer)
	require.Equal(t, "Client folder", storedVersionOf(t, e, "v1:library:folder", "folder-client")["name"])

	err := writeOn(e, owner(), siteSettingsCall("site-client", "viewer"))
	require.ErrorContains(t, err, "organization_forbidden")
	require.ErrorIs(t, err, ErrClientAccountViewer)
	require.Equal(t, "developer", storedVersionOf(t, e, conceptPlatformSite, "site-client")["settings"].(map[string]any)["theme"])

	// A NEW site is refused before the placement rule is reached: since Task
	// B4 the organization's own data verb bars a Viewer of a client account
	// (validateOrganizationOwnership). It says so in the Viewer's words, as
	// the write guard does for a stored row and the placement rule for a new
	// row of every kind that is not organization-owned (Task FX1).
	err = writeOn(e, owner(), site)
	require.ErrorIs(t, err, ErrClientAccountViewer, "a Viewer filed a new site in the account, or was refused in other words")
	require.Nil(t, storedVersionOf(t, e, conceptPlatformSite, "site-viewer-client"))

	// The same verb refusing a client's own Viewer, whom the boundary does not
	// judge, keeps its sentence: the wording changed for the people the
	// boundary judges and for nobody else.
	_, err = accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"member"}, "role": "viewer", "apps": []string{"app:deployables"}})
	require.NoError(t, err)
	require.Equal(t, auth.AccountViewer, inAccountOf(t, e, "client", "member"), "fixture: member is a Viewer of client")
	err = writeOn(e, ownSession(t, e, "member", clientOwnerRole), rawInsertOf(t, conceptPlatformSite, "site-member-client", map[string]any{
		"ownerUserId": "member", "title": "A client Viewer's site", "hostname": "site-member-client.memql.localhost", "kind": "spa", "status": "draft",
		"bundleRef": "blob://sites/site-member-client/v1/", "accountId": "client",
	}))
	require.ErrorContains(t, err, "organization_forbidden: this organization does not permit the requested data change")
	require.NotErrorIs(t, err, ErrClientAccountViewer)
	require.Nil(t, storedVersionOf(t, e, conceptPlatformSite, "site-member-client"))

	// The Viewer's sentence is for a person the account lets read. A judged
	// Viewer whose read of its data is denied is refused for that, in the
	// verb's own words.
	previousGrants, previousMembers := auth.InstalledGrantSource(), auth.InstalledMembershipSource()
	e.InstallGrantResolution()
	t.Cleanup(func() { auth.SetGrantSource(previousGrants); auth.SetMembershipSource(previousMembers) })
	writeGrant(t, e, auth.SubjectKindUser, "primary-owner", auth.VerbRead, auth.ResourceData, auth.GrantDeny)
	err = writeOn(e, owner(), rawInsertOf(t, conceptPlatformSite, "site-viewer-denied", map[string]any{
		"ownerUserId": "primary-owner", "title": "A denied Viewer's site", "hostname": "site-viewer-denied.memql.localhost", "kind": "spa", "status": "draft",
		"bundleRef": "blob://sites/site-viewer-denied/v1/", "accountId": "client",
	}))
	require.ErrorContains(t, err, "organization_forbidden: this organization does not permit the requested data change")
	require.NotErrorIs(t, err, ErrClientAccountViewer)
	require.Nil(t, storedVersionOf(t, e, conceptPlatformSite, "site-viewer-denied"))
}

func TestAPersonEditsTheirOwnRowWhereverItIsRecorded(t *testing.T) {
	e := boundaryCast(t)
	seedRowIn(t, e, conceptNote, "note-third", "ownerUserId", userRef("dev"), "third", map[string]any{"title": "Mine", "body": "In third"})
	seedRowIn(t, e, conceptGoal, "goal-third", "ownerUserId", userRef("dev"), "third",
		map[string]any{"accountIds": []string{"third"}, "statement": "Mine", "origin": "user", "status": "open"})
	seedRowIn(t, e, "v1:pipelines:run", "run-third", "ownerUserId", userRef("dev"), "third", pipelineRunFixture())
	seedRowIn(t, e, "v1:campaigns:delivery", "delivery-third", "ownerUserId", userRef("dev"), "third",
		map[string]any{"campaignId": "v1:campaigns:campaign:campaign-third", "recipientId": "v1:campaigns:recipient:recipient-third", "status": "sent", "email": "someone@example.test"})
	dev := func() context.Context { return ownSession(t, e, "dev", auth.RoleDeveloper) }

	// Their own rows, edited in place, stay where they are recorded.
	require.NoError(t, writeOn(e, dev(), `mutation updateNote(noteId: "note-third", payload: {"title": "Edited", "body": "In third"})`))
	require.NoError(t, writeOn(e, dev(), rawInsertOf(t, conceptGoal, "goal-third", map[string]any{"statement": "Edited"})))
	note, goal := storedVersionOf(t, e, conceptNote, "note-third"), storedVersionOf(t, e, conceptGoal, "goal-third")
	require.Equal(t, "Edited", note["title"])
	require.Equal(t, "third", bareAccount(note["accountId"]))
	require.Equal(t, "Edited", goal["statement"])
	require.Equal(t, "third", bareAccount(goal["accountId"]))

	// Filing it somewhere else is not an edit in place. With recording on the
	// stamp holds the list a person names to the accounts they may write to
	// (rule 4), and dev is not in "client".
	e.SetAccountStampingEnabled(true)
	t.Cleanup(func() { e.SetAccountStampingEnabled(false) })
	err := writeOn(e, dev(), rawInsertOf(t, conceptGoal, "goal-third", map[string]any{"accountIds": []string{"client"}}))
	require.ErrorContains(t, err, "organization_forbidden: you are not a member of the account this v1:work:goal row is shared with")
	require.Equal(t, "third", bareAccount(storedVersionOf(t, e, conceptGoal, "goal-third")["accountId"]))
	e.SetAccountStampingEnabled(false)

	// A run and a delivery name dev and are the account's records, not dev's
	// own rows: organization kinds have no owner arm.
	editRun := rawInsertOf(t, "v1:pipelines:run", "run-third", map[string]any{"title": "Edited"})
	editDelivery := rawInsertOf(t, "v1:campaigns:delivery", "delivery-third", map[string]any{"status": "failed"})
	require.Error(t, writeOn(e, dev(), editRun), "dev's own session edited the account's run")
	require.Error(t, writeOn(e, dev(), editDelivery), "dev's own session edited the account's delivery")
	for name, ctx := range map[string]func() context.Context{
		"dev's own session under internal origin": func() context.Context { return auth.ContextWithInternalOrigin(dev()) },
		"dev borrowed under internal origin":      func() context.Context { return auth.ContextWithInternalOrigin(borrowedRequest(e, "dev")) },
	} {
		require.ErrorIs(t, writeOn(e, ctx(), editRun), ErrOrganizationRowForbidden, "%s edited the account's run", name)
		require.ErrorIs(t, writeOn(e, ctx(), editDelivery), ErrOrganizationRowForbidden, "%s edited the account's delivery", name)
	}
	require.NotEqual(t, "Edited", storedVersionOf(t, e, "v1:pipelines:run", "run-third")["title"])
	require.Equal(t, "sent", storedVersionOf(t, e, "v1:campaigns:delivery", "delivery-third")["status"])

	// The same edit of the run, made as the server's own work for the account
	// (the mark B9 puts on such work), is admitted.
	marked := auth.ContextWithUnattendedAccount(auth.ContextWithInternalOrigin(borrowedRequest(e, "dev")), "third")
	require.NoError(t, writeOn(e, marked, editRun))
	require.Equal(t, "Edited", storedVersionOf(t, e, "v1:pipelines:run", "run-third")["title"])
}

// TestRowsWithNoRecordedAccountAreWrittenAsBefore is Review Focus 3 on the
// write path: the boundary takes nothing from a row that records no account,
// and decides nothing about a new row that is filed nowhere or under the
// primary account.
func TestRowsWithNoRecordedAccountAreWrittenAsBefore(t *testing.T) {
	t.Setenv(memqlDomainEnv, "memql.localhost")
	e := boundaryCast(t)
	seedRowIn(t, e, "v1:library:folder", "folder-none", "ownerUserId", userRef("member"), "", map[string]any{"name": "Untied"})

	// The cluster owner's escape, as on main.
	require.NoError(t, writeOn(e, ownSession(t, e, "own2", auth.RoleOwner), renameFolderCall("folder-none", "Renamed by own2")))
	require.Equal(t, "Renamed by own2", storedVersionOf(t, e, "v1:library:folder", "folder-none")["name"])

	// A site created with no account by a primary person in their own session
	// is filed under the primary account, as on main.
	require.NoError(t, writeOn(e, ownSession(t, e, "dev", auth.RoleDeveloper),
		`mutation createSite(siteId: "site-dev-untied", hostname: "b3-dev-untied.memql.localhost", bundleRef: "blob://sites/site-dev-untied/v1/")`))
	require.Equal(t, "self", bareAccount(storedVersionOf(t, e, conceptPlatformSite, "site-dev-untied")["accountId"]))
}

func TestTheClusterActingStillWritesAClientsRows(t *testing.T) {
	e := boundaryCast(t)
	seedSiteFor(t, e, "site-third", "client-owner", "third")
	for _, actor := range []struct {
		name string
		ctx  func() context.Context
	}{
		{"the seeding actor", groupSeedCtx},
		{"the cluster acting for itself", func() context.Context { return auth.ContextWithSystemActor(context.Background(), "boundary-writes") }},
		{"a server actor holding the owner role", edgePublishContext},
	} {
		require.False(t, e.humanContentOperator(contextWithAccountScopeMemo(actor.ctx(), e)), "%s is not judged", actor.name)
		require.NoError(t, writeOn(e, actor.ctx(), siteSettingsCall("site-third", actor.name)), actor.name)
		require.Equal(t, actor.name, storedVersionOf(t, e, conceptPlatformSite, "site-third")["settings"].(map[string]any)["theme"])
	}
}

func TestAShopperFormStillWritesToAClientsSiteWhoseBuilderLeft(t *testing.T) {
	e := boundaryCast(t)
	// dev built the site and is in no client account: nothing changes a built
	// row's owner, so this is a normal state.
	seedSiteFor(t, e, "site-third-dev", "dev", "third")
	audience := func(id string) string {
		return fmt.Sprintf(`mutation createAudience(audienceId: %s, name: "Storefront shoppers", accountId: "third")`, langparser.QuoteString(id))
	}

	marked := func() context.Context { return shopperFormContext("dev", "third", true) }
	require.True(t, rootsVisibleTo(t, e, marked(), `query siteById(siteId: "site-third-dev")`)["site-third-dev"],
		"the form reads the site it was posted to")
	require.NoError(t, writeOn(e, marked(), audience("audience-shopper")))
	require.Equal(t, "third", bareAccount(storedVersionOf(t, e, conceptAudience, "audience-shopper")["accountId"]))

	unmarked := func() context.Context { return shopperFormContext("dev", "third", false) }
	require.False(t, rootsVisibleTo(t, e, unmarked(), `query siteById(siteId: "site-third-dev")`)["site-third-dev"],
		"without the mark the same borrow is dev reading, and dev is not in the account")
	require.ErrorContains(t, writeOn(e, unmarked(), audience("audience-unmarked")), notAMemberOfTheOrganization)
	require.Nil(t, storedVersionOf(t, e, conceptAudience, "audience-unmarked"))
}

func TestABuiltRowsOwnerOutsideTheAccountIsRefusedInTheirOwnName(t *testing.T) {
	e := boundaryCast(t)
	seedRowIn(t, e, conceptPlatformPackage, "pkg-third", "ownerUserId", userRef("dev"), "third",
		map[string]any{"name": "Third storefront", "sourceKind": "artifact", "status": "active"})
	borrowed := func(internal, marked bool) func() context.Context {
		return func() context.Context {
			ctx := auth.ContextWithUserActor(context.Background(), "dev")
			if internal {
				ctx = auth.ContextWithInternalOrigin(ctx)
			}
			if marked {
				ctx = auth.ContextWithUnattendedAccount(ctx, "third")
			}
			return ctx
		}
	}
	read := func(ctx context.Context) bool {
		return rootsVisibleTo(t, e, ctx, `query packageById(packageId: "pkg-third")`)["pkg-third"]
	}
	update := `mutation setPackageAutoDeploy(packageId: "pkg-third", autoDeploy: true)`
	deploy := func(id string) string {
		return fmt.Sprintf(`mutation openPackageDeployment(deploymentId: %s, packageId: "pkg-third", accountId: "third", startedAt: %s)`,
			langparser.QuoteString(id), langparser.QuoteString(time.Now().UTC().Format(time.RFC3339)))
	}

	for _, internal := range []bool{false, true} {
		ctx := borrowed(internal, false)
		require.False(t, read(ctx()), "internal origin %v: dev's own name reads the package", internal)
		err := writeOn(e, ctx(), update)
		if internal {
			// Internal origin passes the package's action gate, so the write
			// guard is what refuses the change.
			require.ErrorIs(t, err, ErrOrganizationRowForbidden, "dev's own name changed the package under internal origin")
		} else {
			// The action gate asks the package's organization first, and the
			// decision about an account dev is not in is barred.
			require.ErrorContains(t, err, CodeCapabilityNotHeld, "dev's own name changed the package")
		}
	}
	// The deployment record is written only under internal origin (it is
	// @serverOnly and @serverWritten), so that is where the boundary is asked.
	require.ErrorContains(t, writeOn(e, borrowed(true, false)(), deploy("deployment-unmarked")), notAMemberOfTheOrganization)
	require.Nil(t, storedVersionOf(t, e, "v1:platform:packageDeployment", "deployment-unmarked"))
	require.NotEqual(t, true, storedVersionOf(t, e, conceptPlatformPackage, "pkg-third")["autoDeploy"], "a refused update changed the package")

	// The server's own work for the package, marked for its account.
	for _, internal := range []bool{false, true} {
		ctx := borrowed(internal, true)
		require.True(t, read(ctx()), "internal origin %v: the package's own work reads it", internal)
		require.NoError(t, writeOn(e, ctx(), update), "internal origin %v", internal)
	}
	require.NoError(t, writeOn(e, borrowed(true, true)(), deploy("deployment-marked")))
	require.Equal(t, "third", bareAccount(storedVersionOf(t, e, "v1:platform:packageDeployment", "deployment-marked")["accountId"]))
	require.Equal(t, true, storedVersionOf(t, e, conceptPlatformPackage, "pkg-third")["autoDeploy"])
}

func TestAnOrganizationActionIsBarredOutsideTheAccount(t *testing.T) {
	e := boundaryCast(t)
	dev := func() context.Context { return ownSession(t, e, "dev", auth.RoleDeveloper) }

	d := e.organizationDecision(dev(), "client", auth.VerbRead, auth.ResourceData)
	require.False(t, d.Held, "dev decided about the data of a client account dev is not in")
	require.True(t, d.Barred, "the refusal is the boundary's bar, not a missing grant")
	require.False(t, e.OrganizationCapable(dev(), "client", auth.VerbRead, auth.ResourceData))
	require.False(t, e.OrganizationCapable(borrowedRequest(e, "dev"), "client", auth.VerbRead, auth.ResourceData), "dev's borrowed authority")

	// The primary account is answered as on main: a developer reads its data.
	self := e.organizationDecision(dev(), "self", auth.VerbRead, auth.ResourceData)
	require.True(t, self.Held)
	require.False(t, self.Barred)

	// primary-owner is a Developer of "client".
	require.True(t, e.OrganizationCapable(ownSession(t, e, "primary-owner", auth.RoleOwner), "client", auth.VerbRead, auth.ResourceData))
}

// TestABorrowedPrimaryPersonsOrganizationRowWithNoAccountIsRefusedAsOnMain: on
// main, an organization row with no account written in a borrowed primary
// person's name met organization_required, because the person's scope was
// every account and so offered no default. The boundary gives that person an
// allowed set, which would have defaulted the row to the primary account
// whenever the set held nothing else; main's answer is kept.
func TestABorrowedPrimaryPersonsOrganizationRowWithNoAccountIsRefusedAsOnMain(t *testing.T) {
	e := boundaryCast(t)
	create := func(id string) string {
		return fmt.Sprintf(`mutation createAudience(audienceId: %s, name: "No account named")`, langparser.QuoteString(id))
	}
	const required = "organization_required: select one of your authorized organizations"

	require.ErrorContains(t, writeOn(e, borrowedRequest(e, "dev"), create("audience-borrowed")), required)
	require.Nil(t, storedVersionOf(t, e, conceptAudience, "audience-borrowed"))
	// A server-built actor naming the person with a writer role is the same
	// question: the role on it says what the work may do, not who they are.
	serverBuilt := auth.ContextWithToken(auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "dev", Role: auth.RoleWriter}),
		&auth.TokenInfo{Subject: "dev"})
	require.ErrorContains(t, writeOn(e, serverBuilt, create("audience-server-built")), required)
	require.Nil(t, storedVersionOf(t, e, conceptAudience, "audience-server-built"))

	// The same person in their own session defaults to the primary account, as
	// on main.
	require.NoError(t, writeOn(e, ownSession(t, e, "dev", auth.RoleDeveloper), create("audience-own")))
	require.Equal(t, "self", bareAccount(storedVersionOf(t, e, conceptAudience, "audience-own")["accountId"]))
}

// TestClientBoundaryWriteRefusalIsWhatTheWriteReturns holds the exported answer
// (ClientBoundaryWriteRefusal, Task B8's question before it writes) to the
// write guard's: for one caller and one stored row, the error is the one the
// real write is refused with.
func TestClientBoundaryWriteRefusalIsWhatTheWriteReturns(t *testing.T) {
	e := boundaryCast(t)
	seedRowIn(t, e, "v1:library:folder", "folder-client", "ownerUserId", userRef("member"), "client", map[string]any{"name": "Client folder"})
	seedSiteFor(t, e, "site-client", "member", "client")
	seedRowIn(t, e, "v1:pipelines:run", "run-third-dev", "ownerUserId", userRef("dev"), "third", pipelineRunFixture())
	owner := func() context.Context { return ownSession(t, e, "primary-owner", auth.RoleOwner) }

	ask := func(ctx context.Context, concept, id string) error {
		t.Helper()
		stored := storedVersionOf(t, e, concept, id)
		require.NotNil(t, stored)
		return e.ClientBoundaryWriteRefusal(ctx, concept, id, stored)
	}
	refusedAlike := func(name string, ctx func() context.Context, concept, id, call string, want error) {
		t.Helper()
		refusal := ask(ctx(), concept, id)
		require.ErrorIs(t, refusal, want, "%s: the exported answer", name)
		written := writeOn(e, ctx(), call)
		require.ErrorIs(t, written, refusal, "%s: the write was refused with another error than the exported answer", name)
		require.Equal(t, want.Error(), refusal.Error(), "%s", name)
	}

	// The reachable positive: a Developer of the account is not refused, and
	// the write lands on the account's site.
	require.NoError(t, ask(owner(), conceptPlatformSite, "site-client"))
	require.NoError(t, writeOn(e, owner(), siteSettingsCall("site-client", "developer")))
	// nil says only that the boundary does not refuse the write. The tier
	// still decides it: a member's private folder is no row of a Developer's,
	// and inside the account the cluster-owner escape does not apply
	// (client_boundary_cluster_owner.go).
	require.NoError(t, ask(owner(), "v1:library:folder", "folder-client"))
	require.ErrorIs(t, writeOn(e, owner(), renameFolderCall("folder-client", "By a Developer")), ErrClientAccountRoleBinds)

	refusedAlike("an account that has not added the caller", func() context.Context { return ownSession(t, e, "own2", auth.RoleOwner) },
		"v1:library:folder", "folder-client", renameFolderCall("folder-client", "By own2"), ErrOrganizationRowForbidden)
	refusedAlike("a record naming the caller that is not their own row",
		func() context.Context {
			return auth.ContextWithInternalOrigin(ownSession(t, e, "dev", auth.RoleDeveloper))
		},
		"v1:pipelines:run", "run-third-dev", rawInsertOf(t, "v1:pipelines:run", "run-third-dev", map[string]any{"title": "Edited"}), ErrOrganizationRowForbidden)
	demoteToViewer(t, e)
	refusedAlike("a Viewer", owner, "v1:library:folder", "folder-client", renameFolderCall("folder-client", "By a Viewer"), ErrClientAccountViewer)

	// Nobody the boundary does not judge is refused by it.
	require.NoError(t, ask(groupSeedCtx(), "v1:library:folder", "folder-client"))
	require.NoError(t, ask(ownSession(t, e, "member", clientOwnerRole), "v1:library:folder", "folder-client"))
}

// TestRecordedAccountOfRowIsTheEnginesOwnRead holds RecordedAccountOfRow (Tasks
// B7 and B9 consume it) to its contract: the account a row records, read by
// the engine whoever asks, for a boundary kind only, and nothing about the
// request it is asked in.
func TestRecordedAccountOfRowIsTheEnginesOwnRead(t *testing.T) {
	e := boundaryCast(t)
	seedSiteFor(t, e, "site-third", "client-owner", "third")
	seedSiteFor(t, e, "site-none", "member", "")
	seedRowIn(t, e, "v1:library:folder", "folder-canonical", "ownerUserId", userRef("member"), conceptAccountsAccount+":client", map[string]any{"name": "Canonical"})
	ask := func(ctx context.Context, concept, id string) (string, bool) {
		t.Helper()
		account, found, err := e.RecordedAccountOfRow(ctx, concept, id)
		require.NoError(t, err, "%s %s", concept, id)
		return account, found
	}
	background := context.Background()

	account, found := ask(background, conceptPlatformSite, "site-third")
	require.True(t, found)
	require.Equal(t, "third", account, "a row under a client account")
	account, found = ask(background, conceptPlatformSite, conceptPlatformSite+":site-third")
	require.True(t, found)
	require.Equal(t, "third", account, "the canonical spelling of the id is the same row")
	account, found = ask(background, "v1:library:folder", "folder-canonical")
	require.True(t, found)
	require.Equal(t, "client", account, "only the bare account id leaves it")

	account, found = ask(background, conceptPlatformSite, "site-none")
	require.True(t, found, "a row with no account exists")
	require.Empty(t, account, "and records none")
	account, found = ask(background, conceptPlatformSite, "no-such-site")
	require.False(t, found, "an unknown id")
	require.Empty(t, account)
	require.False(t, accountContentConcept(conceptIdentityUser), "fixture: a user row records no account")
	account, found = ask(background, conceptIdentityUser, "dev")
	require.False(t, found, "a kind that records no account answers nothing, although the row exists")
	require.Empty(t, account)

	// The newest version decides, and a row stored under its bare id is the
	// same row as one stored under the canonical one: the newer head wins.
	seedRowIn(t, e, "v1:library:folder", "folder-moved", "ownerUserId", userRef("member"), "client", map[string]any{"name": "Moved"})
	time.Sleep(2 * time.Millisecond)
	seedRowIn(t, e, "v1:library:folder", "folder-moved", "ownerUserId", userRef("member"), "third", map[string]any{"name": "Moved"})
	account, _ = ask(background, "v1:library:folder", "folder-moved")
	require.Equal(t, "third", account, "the newest version names the account")
	time.Sleep(2 * time.Millisecond)
	bareRow := memorynodes.MemoryNode{ID: "folder-moved", Concept: "v1:library:folder", Type: memorynodes.NodeTypeObject,
		CreatedAt: time.Now().UTC().Truncate(time.Microsecond), CreatedBy: "test-fixture", Schema: json.RawMessage(`{}`),
		Payload: json.RawMessage(`{"ownerUserId":"member","name":"Moved","accountId":"other"}`)}
	_, err := e.database().NewInsert().Model(&bareRow).Exec(background)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = e.database().NewDelete().Model((*memorynodes.MemoryNode)(nil)).Where("id = ? AND concept = ?", bareRow.ID, bareRow.Concept).Exec(context.Background())
	})
	account, _ = ask(background, "v1:library:folder", "folder-moved")
	require.Equal(t, "other", account, "a newer version stored under the bare id is the row's newest")

	// Asked inside a judged person's request, it answers the row's account,
	// which the person may not read, and it resolves nothing on their request:
	// no judged answer, no allowed set, no account scope, and the result cache
	// is neither read nor filled.
	request := ownSession(t, e, "dev", auth.RoleDeveloper)
	memo := request.Value(accountScopeMemoKey{}).(*accountScopeMemo)
	before := e.cache.Stats()
	account, found = ask(request, conceptPlatformSite, "site-third")
	require.True(t, found)
	require.Equal(t, "third", account)
	entries := 0
	memo.access.Range(func(any, any) bool { entries++; return true })
	require.Zero(t, entries, "the read memoised an answer on the caller's request")
	require.Nil(t, memo.scope, "the read resolved the caller's account scope")
	require.Nil(t, memo.clientRoles, "the read resolved where the caller is placed")
	require.Nil(t, memo.members, "the read resolved the caller's memberships")
	require.Equal(t, before, e.cache.Stats(), "the read touched the result cache")
	require.Equal(t, accountSpellings("self"), scopeAccounts(e.accountScopeFor(request)),
		"the request's own scope resolves afterwards as dev's, not as the engine's")
	require.False(t, rootsVisibleTo(t, e, ownSession(t, e, "dev", auth.RoleDeveloper), `query siteById(siteId: "site-third")`)["site-third"],
		"dev still reads nothing of the row")
}

// TestWorkStartedInAClientAccountStopsAfterItsOwnerLeaves states a person's
// wish (Task B9, row 30, a limit): the work spine a primary person opened
// while acting in a client account is their own work, not the account's, so
// nothing marks the journal's writes, and it stops when they are not in the
// account. A goal records a client account only when the call that opened it
// stated one. Edits of its run pass, because the run is its owner's own row;
// every new step is refused by the placement, which has no owner arm. Placed
// in the account, the same person's step is stored there.
func TestWorkStartedInAClientAccountStopsAfterItsOwnerLeaves(t *testing.T) {
	e := boundaryCast(t)
	seedRowIn(t, e, conceptGoal, "goal-b9d-third", "ownerUserId", userRef("dev"), "third",
		map[string]any{"accountIds": []string{"third"}, "statement": "Mine, in third", "origin": "user", "status": "open"})
	seedRowIn(t, e, conceptRun, "run-b9d-third", "ownerUserId", userRef("dev"), "third", runPayload("goal-b9d-third"))
	// The journal's writers: dev's borrowed authority at internal origin, with
	// no mark, which is what every work-spine writer runs under.
	journal := func() context.Context {
		return auth.ContextWithInternalOrigin(auth.ContextWithUserActor(context.Background(), "dev"))
	}
	step := func(id string) string {
		return fmt.Sprintf(`mutation createWorkStep(stepId: %s, runId: "run-b9d-third", key: %s, seq: 0, stepType: "function", status: "running", attempt: 1)`,
			langparser.QuoteString(id), langparser.QuoteString(id))
	}

	require.NoError(t, writeOn(e, journal(), `mutation updateWorkRun(runId: "run-b9d-third", status: "succeeded")`),
		"the run is dev's own row, recorded under third")
	run := storedVersionOf(t, e, conceptRun, "run-b9d-third")
	require.Equal(t, "succeeded", run["status"])
	require.Equal(t, "third", bareAccount(run["accountId"]), "an edit in place leaves the run where it is recorded")

	// With recording on, a new step follows its run into third.
	e.SetAccountStampingEnabled(true)
	t.Cleanup(func() { e.SetAccountStampingEnabled(false) })
	require.ErrorIs(t, writeOn(e, journal(), step("step-b9d-outside")), ErrClientAccountNotJoined,
		"a new step of dev's run was filed in a client account dev is not in")
	require.Nil(t, storedVersionOf(t, e, conceptStep, "step-b9d-outside"))

	placeStaff(t, e, "third", "dev", auth.AccountMember)
	require.NoError(t, writeOn(e, journal(), step("step-b9d-placed")), "placed in third, dev's work continues there")
	stored := storedVersionOf(t, e, conceptStep, "step-b9d-placed")
	require.Equal(t, "third", bareAccount(stored["accountId"]))
	require.Equal(t, userRef("dev"), stored["ownerUserId"])
}
