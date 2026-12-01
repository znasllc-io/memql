package memql

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
)

// What people build in an account, the records of what happened, and the rule
// that nothing changes the owner of either (account_built_kinds.go).

func TestOrganizationKindsAreTheSharedOwnedKinds(t *testing.T) {
	if _, err := LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	for _, concept := range []string{conceptPlatformSite, conceptPlatformPackage, "v1:campaigns:campaign", "v1:pipelines:run"} {
		require.True(t, organizationKind(concept), "%s is a shared, owned kind of an account", concept)
	}
	for _, concept := range []string{
		conceptPlatformSourceConnection, conceptPlatformSourceCredential, vendorKeyConcept,
		"v1:platform:siteAccessCode", "v1:platform:siteAccessSession",
		conceptAccount, conceptIdentityGroup, conceptIdentityGroupMembership,
		"v1:library:artifact", "v1:work:goal",
	} {
		require.False(t, organizationKind(concept), "%s is not an organization kind", concept)
	}
	var kinds []string
	for _, concept := range sortedConceptNames() {
		if organizationKind(concept) {
			kinds = append(kinds, concept)
		}
	}
	t.Logf("organizationKind is true for %d kinds: %v", len(kinds), kinds)
}

func TestOnlyTheThingsPeopleBuildAreBuiltKinds(t *testing.T) {
	if _, err := LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	for _, concept := range []string{conceptPlatformSite, conceptPlatformPackage, "v1:pipelines:pipeline", "v1:campaigns:campaign", "v1:campaigns:emailRule"} {
		require.True(t, builtKind(concept), "%s is something people build", concept)
	}
	for _, concept := range []string{"v1:campaigns:delivery", "v1:campaigns:recipient", "v1:platform:packageDeployment", "v1:pipelines:run"} {
		require.True(t, organizationKind(concept), "%s must be an organization kind, or this measures nothing", concept)
		require.False(t, builtKind(concept), "%s is a record of what happened, not something built", concept)
	}
	t.Logf("built: %v", accountBuiltKinds())
	records := []string{}
	for name := range recordKinds {
		records = append(records, name)
	}
	sort.Strings(records)
	t.Logf("records: %v", records)
}

// Every organization kind of the shipped corpus is decided one way or the
// other, so a kind added later is a decision and not a default.
func TestEveryOrganizationKindIsClassified(t *testing.T) {
	if _, err := LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	for _, concept := range sortedConceptNames() {
		if !strings.HasPrefix(concept, "v1:campaigns:") && !strings.HasPrefix(concept, "v1:platform:") && !strings.HasPrefix(concept, "v1:pipelines:") {
			continue
		}
		if !organizationKind(concept) {
			continue
		}
		_, built := builtKinds[concept]
		_, record := recordKinds[concept]
		if built == record {
			t.Errorf("%s is an organization kind and is on %s of builtKinds and recordKinds "+
				"(account_built_kinds.go). Decide: does somebody BUILD this (the one-time pass places a primary "+
				"person who owns one in the account it is recorded under), or is it a RECORD of something that "+
				"happened (nobody is placed for owning one)? Put it on exactly one list, with its reason. "+
				"Neither list changes who owns a row: nothing does", concept, map[bool]string{true: "both", false: "neither"}[built])
		}
	}
	for _, list := range []map[string]string{builtKinds, recordKinds} {
		for concept, reason := range list {
			require.True(t, organizationKind(concept), "%s is listed as built or as a record but is not an organization kind; remove it from the list", concept)
			require.NotEmpty(t, strings.TrimSpace(reason), "%s is listed with no reason", concept)
		}
	}
}

// plantAccountSite stores a site row directly (no engine rule runs), so a
// test can place it under any account and owner spelling.
func plantAccountSite(t *testing.T, e *MemQLEngine, id, owner, account string) {
	t.Helper()
	payload := map[string]any{
		"ownerUserId": owner, "title": id, "hostname": id + ".example.test",
		"status": "live", "kind": "spa", "bundleRef": "blob://sites/" + id + "/v1/",
	}
	if account != "" {
		payload["accountId"] = account
	}
	seedAuthorityFixture(t, e, conceptPlatformSite, id, payload)
}

func plantAccountPackage(t *testing.T, e *MemQLEngine, id, owner, account string) {
	t.Helper()
	seedAuthorityFixture(t, e, conceptPlatformPackage, id, map[string]any{
		"ownerUserId": owner, "accountId": account, "name": id, "sourceKind": "artifact", "status": "active",
	})
}

func rowOwner(t *testing.T, e *MemQLEngine, concept, id string) string {
	t.Helper()
	row, found, err := authorityRow(context.Background(), e.database(), concept, id)
	require.NoError(t, err)
	require.True(t, found, "%s %s", concept, id)
	return BareShortId(stringFromAny(accountRowPayload(row)["ownerUserId"]))
}

// clientOwnerChange runs one access change as client-owner, the owner of
// "client" in the hierarchy fixture.
func clientOwnerChange(t *testing.T, e *MemQLEngine, revision string, args map[string]any) {
	t.Helper()
	args["revision"] = revision
	_, err := hierarchyCall(t, e, "client-owner", auth.Role("viewer"), "client", args)
	require.NoError(t, err)
}

// builtRowsOf reads an account's built rows the way the one-time pass does: in
// a read-only transaction, through the account index.
func builtRowsOf(t *testing.T, e *MemQLEngine, account string) []accountBuiltRow {
	t.Helper()
	var rows []accountBuiltRow
	err := e.database().RunInTx(context.Background(), &sql.TxOptions{ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var err error
		rows, err = accountBuiltRows(ctx, tx.Tx, account)
		return err
	})
	require.NoError(t, err)
	return rows
}

// The reader answers the built rows of one account, in either spelling of the
// ids, and nothing else: no record, no credential, no other account's row and
// no row with no account.
func TestTheBuiltRowsReaderReadsWhatPeopleBuiltInOneAccount(t *testing.T) {
	e, _, _ := hierarchyFixture(t)
	plantAccountSite(t, e, "built-bare", "developer-a", "client")
	plantAccountSite(t, e, "built-canonical", conceptIdentityUser+":developer-b", accountCanonicalPrefix+"client")
	plantAccountPackage(t, e, "built-package", "developer-a", "client")
	plantAccountSite(t, e, "built-elsewhere", "developer-a", "other")
	plantAccountSite(t, e, "built-untied", "developer-a", "")
	seedAuthorityFixture(t, e, "v1:campaigns:delivery", "a-delivery", map[string]any{"ownerUserId": "developer-a", "accountId": "client"})
	seedAuthorityFixture(t, e, "v1:pipelines:run", "a-run", map[string]any{"ownerUserId": "developer-a", "accountId": "client"})
	seedAuthorityFixture(t, e, conceptPlatformSourceConnection, "a-connection", map[string]any{
		"ownerUserId": "developer-a", "accountId": "client", "credentialId": "cred-built", "installationId": "1",
		"providerAccountId": "1", "accountLogin": "developer-a", "accountType": "User", "status": "active",
	})

	got := map[string]string{}
	for _, row := range builtRowsOf(t, e, "client") {
		got[row.concept+" "+BareShortId(row.id)] = row.owner
	}
	require.Equal(t, map[string]string{
		conceptPlatformSite + " built-bare":       "developer-a",
		conceptPlatformSite + " built-canonical":  "developer-b",
		conceptPlatformPackage + " built-package": "developer-a",
	}, got)
}

// THE RULING THIS WORK RESTS ON: nothing changes the owner of an organization
// row recorded under an account. The write below is the strongest one there
// is, the cluster's own actor under internal origin, naming a new owner and
// nothing else. The engine accepts it and puts the stored owner back
// (organizationRestore, executor_mutation.go), as it does on main. If this
// fails, somebody has added a way past the restore: account_built_kinds.go
// lists what relies on an owner staying who it was (paid call keys, a
// package's source credential, a pipeline's fleet machines, an email rule's
// arming, a package's email sync), and how ownership should move is the
// owner's decision.
func TestNobodyChangesTheOwnerOfAnOrganizationRow(t *testing.T) {
	e, _, _ := hierarchyFixture(t)
	plantAccountSite(t, e, "pin-site", "developer-a", "client")
	plantAccountPackage(t, e, "pin-package", "developer-a", "client")
	cluster := auth.ContextWithInternalOrigin(auth.ContextWithSystemActor(context.Background(), "owner-change-probe"))
	for _, row := range []struct{ concept, id string }{{conceptPlatformSite, "pin-site"}, {conceptPlatformPackage, "pin-package"}} {
		_, err := e.Execute(cluster, fmt.Sprintf(`insert(%s, id=%s, payload={"ownerUserId": "client-owner"})`,
			langparser.QuoteString(row.concept), langparser.QuoteString(row.concept+":"+row.id)))
		require.NoError(t, err, "the write itself is accepted: the engine puts the owner back rather than refusing")
		require.Equal(t, "developer-a", rowOwner(t, e, row.concept, row.id), "%s changed owner", row.concept)
	}
}

// EVIDENCE FOR THE OWNER, and the reason this work changes no owner. What
// integrations/identity's whole-user transfer does on main to a site recorded
// under an account. Its write is reassignRow's, reproduced here exactly (that
// package imports this one): a raw insert naming only the owner field, under
// the calling cluster owner's context with internal origin. Measured:
//   - a site recorded under an account: the write SUCCEEDS, and the engine's
//     organization owner restore puts the stored owner back, so nothing
//     moved. On main the transfer counted the row as moved; it now reads each
//     row back and lists this one as kept (owner_kept,
//     integrations/identity TestARowTheEngineKeptIsReportedAsNotMoved);
//   - a site with no account: the write is REFUSED (organization_required),
//     which fails the whole transfer partway, as it still does.
//
// So no working way to move an organization row's owner exists on main, and
// none is added here. How ownership should move is the owner's to decide.
func TestTheWholeUserTransfersWriteLeavesAnAccountSitesOwner(t *testing.T) {
	e, _, _ := hierarchyFixture(t)
	plantAccountSite(t, e, "transfer-site", "developer-a", "client")
	plantAccountSite(t, e, "transfer-untied", "developer-a", "")
	transfer := func(id string) error {
		_, err := e.Execute(auth.ContextWithInternalOrigin(clusterOwnerCtx("primary-owner")), fmt.Sprintf(`insert(%s, id=%s, payload={"ownerUserId": "client-owner"})`,
			langparser.QuoteString(conceptPlatformSite), langparser.QuoteString(conceptPlatformSite+":"+id)))
		return err
	}
	require.NoError(t, transfer("transfer-site"), "the write succeeds, which is why the transfer reads the row back")
	require.Equal(t, "developer-a", rowOwner(t, e, conceptPlatformSite, "transfer-site"), "and the account-recorded site keeps its owner")
	require.ErrorContains(t, transfer("transfer-untied"), "organization_required", "a site with no account refuses the transfer's write")
	require.Equal(t, "developer-a", rowOwner(t, e, conceptPlatformSite, "transfer-untied"))
}

func sortedConceptNames() []string {
	names := []string{}
	for name := range memorynodes.All() {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
