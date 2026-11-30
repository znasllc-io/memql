package memql

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
)

func organizationInsert(t *testing.T, e *MemQLEngine, ctx context.Context, concept, id string, payload map[string]any) error {
	t.Helper()
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.Execute(ctx, fmt.Sprintf(`insert(%s, id=%s, payload=%s)`, langparser.QuoteString(concept), langparser.QuoteString(id), encoded))
	return err
}

// Fixtures for organization policy carry an active owner and an explicit app
// ceiling. Keep this separate from organizationInsert: that helper exercises
// the real raw-write guards, including the account domain invariant.
func seedOrganizationAccount(t *testing.T, e *MemQLEngine, id string, payload map[string]any) error {
	t.Helper()
	owner := "fixture-owner-" + BareShortId(id)
	role := auth.Role("viewer")
	if BareShortId(id) == "self" {
		role = auth.RoleOwner
	}
	seedPrincipal(t, e, owner, role)
	payload["ownerUserId"] = owner
	payload["allowedApps"] = []string{"app:deployables", "app:pipelines", "app:email", "app:users", "app:accounts"}
	seedAuthorityFixture(t, e, conceptAccountsAccount, id, payload)
	return nil
}

func TestOrganizationPersistedAttributionAndCrossReplicaMembership(t *testing.T) {
	engine, db, _ := sharedReadMergeEngine(t)
	previousGrants, previousMembers := auth.InstalledGrantSource(), auth.InstalledMembershipSource()
	engine.InstallGrantResolution()
	t.Cleanup(func() { auth.SetGrantSource(previousGrants); auth.SetMembershipSource(previousMembers) })
	suffix := uniqueSuffix("org")
	acme, beta := "acme-"+suffix, "beta-"+suffix
	member, multi, operator := "member-"+suffix, "multi-"+suffix, "operator-"+suffix
	seedPrincipal(t, engine, member, auth.RoleWriter)
	seedPrincipal(t, engine, multi, auth.RoleWriter)
	seedPrincipal(t, engine, operator, auth.RoleOwner)
	for _, account := range []string{acme, beta, "self"} {
		if err := seedOrganizationAccount(t, engine, account, map[string]any{"name": account, "status": "active", "domainStatus": "unverified"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, account := range []string{acme, beta} {
		seedGroup(t, engine, "g-"+account, account, "account", account)
	}
	// The operator works in Beta below, as its Developer: since client
	// approval a primary person acts in a client account only once it has
	// admitted them (Task B4), and that is not what this test is about.
	admitToAccount(t, engine, beta, operator, auth.AccountDeveloper)
	seedMembership(t, engine, "g-"+acme, member, "active")
	seedMembership(t, engine, "g-"+acme, multi, "active")
	seedMembership(t, engine, "g-"+beta, multi, "active")
	for _, part := range []string{"deploy", "publish"} {
		writeGrant(t, engine, auth.SubjectKindGroup, "g-"+acme, auth.VerbExecute, "app:deployables/"+part, auth.GrantAllow)
	}
	actor := rankActorCtx(member, auth.RoleWriter)
	// Actual raw writes exercise defaulting, owner stamping, schema validation
	// and persistence, not just a helper returning a guessed account id.
	cases := []struct {
		concept string
		payload map[string]any
	}{
		{"v1:campaigns:audience", map[string]any{"name": "Audience", "status": "active"}},
		{"v1:campaigns:template", map[string]any{"name": "Template", "subject": "Subject", "textBody": "Hello", "status": "ready"}},
		{"v1:campaigns:senderIdentity", map[string]any{"address": "news@example.test", "fromName": "News", "status": "active"}},
		{"v1:platform:package", map[string]any{"name": "Package", "sourceKind": "repo", "status": "active"}},
		{"v1:platform:site", map[string]any{"hostname": "site-" + suffix + "." + siteHostnamePolicyDomain(), "kind": "spa", "bundleRef": "blob://sites/v1-platform-site-" + suffix + "/v1/", "status": "live"}},
	}
	for _, tc := range cases {
		id := strings.ReplaceAll(tc.concept, ":", "-") + "-" + suffix
		tc.payload["ownerUserId"] = "forged-other-user"
		if tc.concept == "v1:campaigns:template" {
			if err := organizationInsert(t, engine, actor, tc.concept, id, tc.payload); err == nil {
				t.Fatal("raw template write bypassed the revision-checked capability")
			}
			// The capability's internal write still stamps the original actor.
			if _, err := engine.Execute(auth.ContextWithInternalOrigin(actor), fmt.Sprintf(`mutation createTemplate(templateId: %s, accountId: %s, name: "Template", subject: "Subject", textBody: "Hello", versionTime: "2029-01-01T00:00:00Z")`, langparser.QuoteString(id), langparser.QuoteString(acme))); err != nil {
				t.Fatal(err)
			}
		} else if err := organizationInsert(t, engine, actor, tc.concept, id, tc.payload); err != nil {
			t.Fatalf("%s: %v", tc.concept, err)
		}
		var rows []memorynodes.MemoryNode
		if err := db.NewSelect().Model(&rows).Where("concept = ?", tc.concept).Where("id = ?", tc.concept+":"+id).OrderExpr(`"createdAt" DESC`).Limit(1).Scan(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 {
			t.Fatalf("%s was not persisted", tc.concept)
		}
		p := accountRowPayload(rows[0])
		if BareShortId(stringFromAny(p["accountId"])) != acme || BareShortId(stringFromAny(p["ownerUserId"])) != member || BareShortId(rows[0].CreatedBy) != member {
			t.Fatalf("%s incorrect persisted attribution: %v", tc.concept, p)
		}
	}
	audience := "v1-campaigns-audience-" + suffix
	template := "v1-campaigns-template-" + suffix
	campaign := "campaign-" + suffix
	// Derived rows persist the same account and original person while rejecting
	// a supplied organization that disagrees with their authoritative parent.
	childRows := []struct {
		concept, id string
		payload     map[string]any
	}{
		{"v1:campaigns:emailRule", "rule-" + suffix, map[string]any{"name": "Rule", "triggerConcept": "v1:campaigns:recipient", "eventKind": "created", "templateId": template, "audienceId": audience, "recipientMode": "audience", "status": "draft"}},
		{"v1:campaigns:recipient", "recipient-" + suffix, map[string]any{"audienceId": audience, "email": "recipient@example.test", "subscriptionStatus": "subscribed", "source": "manual"}},
		{"v1:platform:packageDeployment", "run-" + suffix, map[string]any{"packageId": "v1-platform-package-" + suffix, "status": "analyzing"}},
	}
	for _, child := range childRows {
		if child.concept == "v1:platform:packageDeployment" {
			// A run is @serverWritten: no client creates one, the pipeline does,
			// through openPackageDeployment (@serverOnly) as the package's owner
			// under the engine's own origin -- it borrows the owner exactly so. So the
			// fixture opens it that way, and what is measured below is what the
			// derivation does for that write; it does not depend on the origin. A
			// client's own raw insert is refused first, so a fixture that went stale
			// would say so.
			if err := organizationInsert(t, engine, actor, child.concept, child.id, child.payload); err == nil || !strings.Contains(err.Error(), "@serverWritten requires internal origin") {
				t.Fatalf("a client created a deployment run: %v", err)
			}
			open := fmt.Sprintf(`mutation openPackageDeployment(deploymentId: %s, packageId: %s, startedAt: %s)`,
				langparser.QuoteString(child.id), langparser.QuoteString(stringFromAny(child.payload["packageId"])),
				langparser.QuoteString(time.Now().UTC().Format(time.RFC3339)))
			if _, err := engine.Execute(auth.ContextWithInternalOrigin(actor), open); err != nil {
				t.Fatalf("child %s: %v", child.concept, err)
			}
		} else if err := organizationInsert(t, engine, actor, child.concept, child.id, child.payload); err != nil {
			t.Fatalf("child %s: %v", child.concept, err)
		}
		var rows []memorynodes.MemoryNode
		if err := db.NewSelect().Model(&rows).Where("concept = ?", child.concept).Where("id = ?", child.concept+":"+child.id).OrderExpr(`"createdAt" DESC`).Limit(1).Scan(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || BareShortId(stringFromAny(accountRowPayload(rows[0])["accountId"])) != acme || BareShortId(rows[0].CreatedBy) != member {
			t.Fatalf("child attribution not persisted: %s", child.concept)
		}
		if decl := rowAuthzDeclFor(child.concept); decl != nil && decl.Owner != "" && BareShortId(stringFromAny(accountRowPayload(rows[0])[decl.Owner])) != member {
			t.Fatalf("child owning user not persisted: %s", child.concept)
		}
	}

	if _, err := engine.Execute(actor, fmt.Sprintf(`mutation createCampaign(campaignId: %s, name: "Campaign", audienceId: %s, templateId: %s)`, langparser.QuoteString(campaign), langparser.QuoteString(audience), langparser.QuoteString(template))); err != nil {
		t.Fatal(err)
	}
	namedSite := "named-site-" + suffix
	if _, err := engine.Execute(actor, fmt.Sprintf(`mutation createSite(siteId: %s, hostname: %s, bundleRef: %s, accountId: %s)`, langparser.QuoteString(namedSite), langparser.QuoteString(namedSite+"."+siteHostnamePolicyDomain()), langparser.QuoteString("blob://sites/"+namedSite+"/v1/"), langparser.QuoteString(acme))); err != nil {
		t.Fatal(err)
	}
	for concept, id := range map[string]string{"v1:campaigns:campaign": campaign, "v1:platform:site": namedSite} {
		var rows []memorynodes.MemoryNode
		if err := db.NewSelect().Model(&rows).Where("concept = ?", concept).Where("id = ?", concept+":"+id).OrderExpr(`"createdAt" DESC`).Limit(1).Scan(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 {
			t.Fatalf("named %s not persisted", concept)
		}
		p := accountRowPayload(rows[0])
		if BareShortId(stringFromAny(p["accountId"])) != acme || BareShortId(stringFromAny(p["ownerUserId"])) != member || BareShortId(rows[0].CreatedBy) != member {
			t.Fatalf("named %s attribution failed: %v", concept, p)
		}
	}
	if err := organizationInsert(t, engine, rankActorCtx(operator, auth.RoleOwner), "v1:campaigns:audience", "operator-audience-"+suffix, map[string]any{"name": "Default", "ownerUserId": operator}); err != nil {
		t.Fatalf("operator omitted organization: %v", err)
	}
	var own []memorynodes.MemoryNode
	if err := db.NewSelect().Model(&own).Where("concept = ?", "v1:campaigns:audience").Where("id = ?", "v1:campaigns:audience:operator-audience-"+suffix).OrderExpr(`"createdAt" DESC`).Limit(1).Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(own) != 1 || stringFromAny(accountRowPayload(own[0])["accountId"]) != selfAccountId {
		t.Fatal("operator resource did not persist the cluster's own organization")
	}
	if err := organizationInsert(t, engine, rankActorCtx(multi, auth.RoleWriter), "v1:campaigns:audience", "ambiguous-"+suffix, map[string]any{"name": "Ambiguous"}); err == nil {
		t.Fatal("multiple memberships silently defaulted")
	}
	if err := organizationInsert(t, engine, rankActorCtx(multi, auth.RoleWriter), "v1:campaigns:audience", "explicit-"+suffix, map[string]any{"name": "Explicit", "accountId": beta}); err != nil {
		t.Fatal(err)
	}
	if err := organizationInsert(t, engine, actor, "v1:campaigns:audience", "forged-"+suffix, map[string]any{"name": "Forbidden", "accountId": beta}); err == nil {
		t.Fatal("foreign account create succeeded")
	}
	// Shared test configuration/results are written by governed capabilities
	// under their initiating actor and read by the same organization boundary.
	for _, row := range []struct {
		concept, id string
		payload     map[string]any
	}{
		{"v1:campaigns:testSettings", "test-settings-" + suffix, map[string]any{"accountId": acme, "audienceId": audience}},
		{"v1:campaigns:campaign", "test-run-" + suffix, map[string]any{"accountId": acme, "name": "Test run", "audienceId": audience, "templateId": template, "testSourceCampaignId": campaign, "status": "draft"}},
	} {
		row.payload["ownerUserId"] = member
		if err := organizationInsert(t, engine, auth.ContextWithInternalOrigin(actor), row.concept, row.id, row.payload); err != nil {
			t.Fatal(err)
		}
	}
	// A fresh receiver gets only a verified forwarded identity and re-reads
	// membership rows. It has none of the originating request's account memo.
	receiver, err := New(db)
	if err != nil {
		t.Fatal(err)
	}
	receiver.Logger = engine.Logger
	if err := bootPrivateEngine(receiver, memorynodes.DefaultRegistry()); err != nil {
		t.Fatal(err)
	}
	// The receiving replica has no originating request state. Its verified
	// operator identity resolves the same cluster default, while an explicit
	// client selection still wins. Exercise the public create mutation too. The
	// client account has admitted the operator: the client boundary (client
	// approval, step 1) refuses a primary person a row in one that has not,
	// on every replica.
	admitToAccount(t, engine, beta, operator, auth.AccountDeveloper)
	ownerAccess, _ := auth.AccessFromContext(rankActorCtx(operator, auth.RoleOwner))
	ownerWire, err := auth.ForwardedAuthorityForUser(ownerAccess, auth.ForwardedClassUser, "", time.Time{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	remoteOwner, err := auth.VerifyForwardedAuthority(ownerWire, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	remoteOwnerCtx := auth.BindForwardedContext(context.Background(), ownerWire.Principal().Claims, remoteOwner, ownerWire)
	for _, account := range []string{"", beta} {
		id := "operator-site-" + account + "-" + suffix
		argument, want := "", selfAccountId
		if account != "" {
			argument, want = ", accountId: "+langparser.QuoteString(account), conceptAccountsAccount+":"+account
		}
		if _, err := receiver.Execute(remoteOwnerCtx, fmt.Sprintf(`mutation createSite(siteId: %s, hostname: %s, bundleRef: %s%s)`, langparser.QuoteString(id), langparser.QuoteString(id+"."+siteHostnamePolicyDomain()), langparser.QuoteString("blob://sites/"+id+"/v1/"), argument)); err != nil {
			t.Fatalf("operator site after hop (account %q): %v", account, err)
		}
		var rows []memorynodes.MemoryNode
		if err := db.NewSelect().Model(&rows).Where("id = ?", "v1:platform:site:"+id).OrderExpr(`"createdAt" DESC`).Limit(1).Scan(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || stringFromAny(accountRowPayload(rows[0])["accountId"]) != want {
			t.Fatalf("operator site after hop did not persist organization %q", want)
		}
	}
	if _, err := receiver.Execute(remoteOwnerCtx, `mutation archiveClientAccount(accountId: "self")`); err == nil || !strings.Contains(err.Error(), "cannot be archived") {
		t.Fatalf("cluster organization archive after hop: %v", err)
	}
	ac, _ := auth.AccessFromContext(rankActorCtx(multi, auth.RoleWriter))
	wire, err := auth.ForwardedAuthorityForUser(ac, auth.ForwardedClassUser, "", time.Time{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	remote, err := auth.VerifyForwardedAuthority(wire, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	read := func(want int) {
		t.Helper()
		for _, query := range []string{
			fmt.Sprintf(`query campaignById(campaignId: %s)`, langparser.QuoteString(campaign)),
			fmt.Sprintf(`query campaignTestSettings(accountId: %s)`, langparser.QuoteString(acme)),
			fmt.Sprintf(`query campaignTestRuns(campaignId: %s)`, langparser.QuoteString(campaign)),
		} {
			ctx := auth.ContextWithAccess(context.Background(), remote)
			result, err := receiver.Execute(ctx, query)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(MaterializeRows(result)); got != want {
				t.Fatalf("organization read after hop: %s: got %d rows, want %d", query, got, want)
			}
		}
	}
	read(1)
	// Another authorized person may edit organization work without becoming
	// its owner. Test both a named actor-stamping mutation and a raw upsert;
	// createdBy still attributes this new version to its actual writer.
	peer := rankActorCtx(multi, auth.RoleWriter)
	if _, err := receiver.Execute(auth.ContextWithInternalOrigin(peer), fmt.Sprintf(`mutation updateTemplate(status: "draft", versionTime: "2030-01-01T00:00:00Z", templateId: %s, name: "Peer edit", subject: "Edited", textBody: "Edited")`, langparser.QuoteString(template))); err != nil {
		t.Fatal(err)
	}
	if err := organizationInsert(t, receiver, peer, "v1:campaigns:audience", audience, map[string]any{"name": "Peer raw edit", "ownerUserId": multi}); err != nil {
		t.Fatal(err)
	}
	for concept, id := range map[string]string{"v1:campaigns:template": template, "v1:campaigns:audience": audience} {
		var rows []memorynodes.MemoryNode
		if err := db.NewSelect().Model(&rows).Where("concept = ?", concept).Where("id = ?", concept+":"+id).OrderExpr(`"createdAt" DESC`).Limit(1).Scan(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || BareShortId(stringFromAny(accountRowPayload(rows[0])["ownerUserId"])) != member || BareShortId(rows[0].CreatedBy) != multi {
			t.Fatalf("peer edit changed original owner or lost editor attribution: %s", concept)
		}
	}
	streamCtx := receiver.SubscriptionRankContext(context.Background())
	eventPayload, _ := json.Marshal(map[string]any{"ownerUserId": member, "accountId": acme})
	if AdmitSubscriptionRow(streamCtx, remote, "v1:campaigns:campaign", campaign, eventPayload) != SubscriptionAdmit {
		t.Fatal("authorized receiver stream denied organization event")
	}
	seedMembership(t, engine, "g-"+acme, multi, "removed")
	read(0)
	if AdmitSubscriptionRow(streamCtx, remote, "v1:campaigns:campaign", campaign, eventPayload) != SubscriptionDeny {
		t.Fatal("open receiver stream retained revoked organization membership")
	}

	// A queued worker borrows the real user's identity, not their synthetic
	// RoleWriter's permissive app baseline. A later grant denial must be visible
	// on the receiver before it can resume the work.
	receiver.InstallGrantResolution()
	// A reader in both organizations has write grants in Acme only. The
	// global transport capability may admit the request, but the target's
	// organization must independently authorize both raw creates and updates.
	delegated := "delegated-" + suffix
	seedPrincipal(t, engine, delegated, auth.RoleReader)
	seedMembership(t, engine, "g-"+acme, delegated, "active")
	seedMembership(t, engine, "g-"+beta, delegated, "active")
	for _, verb := range []string{auth.VerbCreate, auth.VerbUpdate} {
		writeGrant(t, engine, auth.SubjectKindGroup, "g-"+acme, verb, auth.ResourceData, auth.GrantAllow)
	}
	delegatedCtx := rankActorCtx(delegated, auth.RoleReader)
	if !receiver.OrganizationCapable(delegatedCtx, acme, auth.VerbUpdate, auth.ResourceData) || receiver.OrganizationCapable(delegatedCtx, beta, auth.VerbUpdate, auth.ResourceData) {
		t.Fatal("organization data grant escaped its group's account")
	}
	if err := organizationInsert(t, receiver, delegatedCtx, "v1:campaigns:audience", "delegated-"+suffix, map[string]any{"name": "Delegated", "accountId": acme}); err != nil {
		t.Fatalf("delegated Acme create: %v", err)
	}
	if err := organizationInsert(t, receiver, delegatedCtx, "v1:campaigns:audience", "delegated-beta-"+suffix, map[string]any{"name": "Denied", "accountId": beta}); err == nil {
		t.Fatal("Acme data grant permitted a Beta create")
	}
	if err := organizationInsert(t, engine, rankActorCtx(operator, auth.RoleOwner), "v1:campaigns:audience", "beta-source-"+suffix, map[string]any{"name": "Beta source", "accountId": beta, "ownerUserId": operator}); err != nil {
		t.Fatal(err)
	}
	if err := organizationInsert(t, receiver, delegatedCtx, "v1:campaigns:audience", "beta-source-"+suffix, map[string]any{"accountId": acme}); err == nil {
		t.Fatal("Acme write grant moved a Beta row without source write authority")
	}
	writeGrant(t, engine, auth.SubjectKindGroup, "g-"+acme, auth.VerbRead, "app:email", auth.GrantAllow)
	writeGrant(t, engine, auth.SubjectKindGroup, "g-"+beta, auth.VerbRead, "app:email", auth.GrantDeny)
	subject, _ := auth.SubjectFromContext(delegatedCtx)
	if auth.CapableFor(delegatedCtx, subject, auth.VerbRead, "app:email") {
		t.Fatal("control: global deny-wins answer should be denied")
	}
	discovered := receiver.ResolveOrganizationCapabilities(delegatedCtx, auth.EffectiveCapabilities(delegatedCtx, subject))
	byAccount := map[string]string{}
	for _, entry := range discovered {
		if entry.Verb == auth.VerbRead && entry.Resource == "app:email" {
			byAccount[entry.AccountID] = entry.Effect
		}
	}
	if byAccount[acme] != auth.GrantAllow || byAccount[beta] != auth.GrantDeny || len(byAccount) != 2 {
		t.Fatalf("discovery lost target-specific permissions: %v", byAccount)
	}
	// A deny on Beta's publish grant cannot block an allowed Acme target, or
	// become an unscoped allow that reaches Beta. Use the real named mutation.
	writeGrant(t, engine, auth.SubjectKindUser, delegated, auth.VerbUpdate, auth.ResourceData, auth.GrantAllow)
	writeGrant(t, engine, auth.SubjectKindGroup, "g-"+acme, auth.VerbExecute, "app:deployables/publish", auth.GrantAllow)
	writeGrant(t, engine, auth.SubjectKindGroup, "g-"+beta, auth.VerbExecute, "app:deployables/publish", auth.GrantDeny)
	betaSite := "beta-action-" + suffix
	if err := organizationInsert(t, engine, rankActorCtx(operator, auth.RoleOwner), "v1:platform:site", betaSite, map[string]any{"accountId": beta, "ownerUserId": operator, "hostname": betaSite + "." + siteHostnamePolicyDomain(), "kind": "spa", "status": "live", "bundleRef": "blob://sites/" + betaSite + "/v1/"}); err != nil {
		t.Fatal(err)
	}
	if _, err := receiver.Execute(delegatedCtx, fmt.Sprintf(`mutation updateSiteStatus(siteId: %s, status: "disabled")`, langparser.QuoteString(namedSite))); err != nil {
		t.Fatalf("Acme target refused by Beta's flattened publish denial: %v", err)
	}
	if _, err := receiver.Execute(delegatedCtx, fmt.Sprintf(`mutation updateSiteStatus(siteId: %s, status: "disabled")`, langparser.QuoteString(betaSite))); err == nil || !strings.Contains(err.Error(), CodeCapabilityNotHeld) {
		t.Fatalf("Beta target did not refuse publish capability: %v", err)
	}
	if err := organizationInsert(t, receiver, delegatedCtx, "v1:platform:site", betaSite, map[string]any{"status": "disabled"}); err == nil || !strings.Contains(err.Error(), CodeCapabilityNotHeld) {
		t.Fatalf("raw lifecycle bypass: %v", err)
	}
	writeGrant(t, engine, auth.SubjectKindUser, delegated, auth.VerbCreate, auth.ResourceData, auth.GrantAllow)
	if err := organizationInsert(t, receiver, delegatedCtx, "v1:platform:site", "beta-live-create-"+suffix, map[string]any{"accountId": beta, "hostname": "beta-live-create-" + suffix + "." + siteHostnamePolicyDomain(), "kind": "spa", "status": "live"}); err == nil || !strings.Contains(err.Error(), CodeCapabilityNotHeld) {
		t.Fatalf("initial live creation bypass: %v", err)
	}
	if err := organizationInsert(t, receiver, delegatedCtx, "v1:platform:site", "beta-draft-create-"+suffix, map[string]any{"accountId": beta, "hostname": "beta-draft-create-" + suffix + "." + siteHostnamePolicyDomain(), "kind": "spa", "status": "draft", "bundleRef": ""}); err != nil {
		t.Fatalf("empty draft creation should remain ordinary data: %v", err)
	}
	// The actual loaded builtin must pass its evaluated target into the same
	// gate. Only the external deploy executor is replaced to avoid a build.
	writeGrant(t, engine, auth.SubjectKindGroup, "g-"+acme, auth.VerbExecute, "app:deployables/deploy", auth.GrantAllow)
	writeGrant(t, engine, auth.SubjectKindGroup, "g-"+beta, auth.VerbExecute, "app:deployables/deploy", auth.GrantDeny)
	betaPackage := "beta-package-" + suffix
	if err := organizationInsert(t, engine, rankActorCtx(operator, auth.RoleOwner), "v1:platform:package", betaPackage, map[string]any{"name": "Beta", "sourceKind": "repo", "status": "active", "accountId": beta, "ownerUserId": operator}); err != nil {
		t.Fatal(err)
	}
	if err := organizationInsert(t, engine, groupSeedCtx(), "v1:platform:packageDeployment", "beta-run-"+suffix, map[string]any{"packageId": betaPackage, "accountId": beta, "status": "awaiting_confirm"}); err != nil {
		t.Fatal(err)
	}
	deploys := 0
	receiver.builtinExecutorHandlers["integration.packages.deploy"] = func(context.Context, map[string]any, int) ([]memorynodes.MemoryNode, error) {
		deploys++
		return nil, nil
	}
	packageID := "v1-platform-package-" + suffix
	for _, extra := range []string{"", ", confirm: true, deploymentId: " + langparser.QuoteString("run-"+suffix), ", fromDeploymentId: " + langparser.QuoteString("run-"+suffix)} {
		if _, err := receiver.Execute(delegatedCtx, fmt.Sprintf(`builtin packageDeploy(packageId: %s%s)`, langparser.QuoteString(packageID), extra)); err != nil {
			t.Fatalf("allowed package deploy/confirm/retry refused: %v", err)
		}
	}
	for _, query := range []string{
		fmt.Sprintf(`builtin packageDeploy(packageId: %s)`, langparser.QuoteString(betaPackage)),
		fmt.Sprintf(`builtin packageDeploy(packageId: %s, confirm: true, deploymentId: %s)`, langparser.QuoteString(packageID), langparser.QuoteString("beta-run-"+suffix)),
		fmt.Sprintf(`builtin packageDeploy(packageId: %s, fromDeploymentId: %s)`, langparser.QuoteString(packageID), langparser.QuoteString("beta-run-"+suffix)),
	} {
		if _, err := receiver.Execute(delegatedCtx, query); err == nil || !strings.Contains(err.Error(), CodeCapabilityNotHeld) {
			t.Fatalf("foreign package/run action not denied: %v", err)
		}
	}
	if deploys != 3 {
		t.Fatalf("denied action reached deploy executor: %d", deploys)
	}
	borrowed := auth.ContextWithUserActor(context.Background(), member)
	if !receiver.organizationAppAllows(borrowed, acme, "app:email") {
		t.Fatal("borrowed owner's initial app permission missing")
	}
	campaignQuery := fmt.Sprintf(`query campaignById(campaignId: %s)`, langparser.QuoteString(campaign))
	beforeDeny, err := receiver.Execute(auth.ContextWithUserActor(context.Background(), member), campaignQuery)
	if err != nil || len(MaterializeRows(beforeDeny)) != 1 {
		t.Fatalf("before denial: %v", err)
	}
	writeGrant(t, engine, auth.SubjectKindUser, member, auth.VerbRead, "app:email", auth.GrantDeny)
	afterDeny, err := receiver.Execute(auth.ContextWithUserActor(context.Background(), member), campaignQuery)
	if err != nil || len(MaterializeRows(afterDeny)) != 0 {
		t.Fatalf("cached read survived app denial: %v", err)
	}
	if receiver.organizationAppAllows(auth.ContextWithUserActor(context.Background(), member), acme, "app:email") {
		t.Fatal("borrowed worker ignored persisted app denial")
	}
	// Neither an internal stamp nor owning the old row bypasses that denial.
	if err := organizationInsert(t, receiver, auth.ContextWithInternalOrigin(rankActorCtx(member, auth.RoleWriter)), "v1:campaigns:audience", "internal-denied-"+suffix, map[string]any{"name": "Denied", "accountId": acme}); err == nil {
		t.Fatal("internal origin bypassed real caller app denial")
	}
	// Transferring a parent alone would leave its already-saved children in a
	// different account, so the existing graph makes the operation refuse.
	if _, err := engine.Execute(rankActorCtx(operator, auth.RoleOwner), fmt.Sprintf(`mutation updateAudience(audienceId: %s, accountId: %s)`, langparser.QuoteString(audience), langparser.QuoteString(beta))); err == nil {
		t.Fatal("retagged an audience without moving its campaign")
	}
	foreign := rankActorCtx(multi, auth.RoleWriter)
	for concept, id := range map[string]string{"v1:campaigns:campaign": campaign, "v1:platform:site": namedSite, "v1:platform:package": "v1-platform-package-" + suffix} {
		res, err := receiver.Execute(foreign, fmt.Sprintf(`concept==%s && row.id==%s`, langparser.QuoteString(concept), langparser.QuoteString(concept+":"+id)))
		if err != nil {
			t.Fatal(err)
		}
		if len(MaterializeRows(res)) != 0 {
			t.Fatalf("foreign read leaked %s", concept)
		}
		if err := organizationInsert(t, receiver, foreign, concept, id, map[string]any{"accountId": beta}); err == nil {
			t.Fatalf("foreign update succeeded for %s", concept)
		}
	}

}

// TestOrganizationDecisionsForAPersonAreTheirsNotTheCallers: the per-
// organization decisions an operator reads for somebody ELSE
// (ResolveOrganizationDecisionsFor, behind integration.rbac's
// effectiveAccessForSubject) are that person's, even on a request whose
// account scope was already resolved for the caller.
//
// The request memo holds ONE resolved scope. Had the person's resolution
// reused it, the operator's everyAccount would answer for them: no
// organization decisions at all, so every organization pair would fall back
// to one merged answer -- the confusion the read exists to end. And the
// caller's request must still answer for the caller afterwards.
func TestOrganizationDecisionsForAPersonAreTheirsNotTheCallers(t *testing.T) {
	engine, _, _ := sharedReadMergeEngine(t)
	previousGrants, previousMembers := auth.InstalledGrantSource(), auth.InstalledMembershipSource()
	engine.InstallGrantResolution()
	t.Cleanup(func() { auth.SetGrantSource(previousGrants); auth.SetMembershipSource(previousMembers) })
	suffix := fmt.Sprintf("decisions-for-%d", time.Now().UnixNano())
	acme, person, operator := "acme-"+suffix, "person-"+suffix, "operator-"+suffix
	seedPrincipal(t, engine, person, auth.RoleWriter)
	seedGroup(t, engine, "g-"+acme, acme, "account", acme)
	seedMembership(t, engine, "g-"+acme, person, "active")
	writeGrant(t, engine, auth.SubjectKindGroup, "g-"+acme, auth.VerbRead, "app:deployables", auth.GrantDeny)

	// The control is that the caller's own scope is not the person's: had the
	// caller's scope answered for the person, acme would have no decision. An
	// operator's scope is their own accounts since client approval, not every
	// account, and acme is not among them.
	callerCtx := contextWithAccountScopeMemo(rankActorCtx(operator, auth.RoleAdmin), engine)
	callerScope := engine.accountScopeFor(callerCtx)
	if callerScope == nil || callerScope.everyAccount || callerScope.admits(acme) {
		t.Fatalf("control: the operator's own scope = %+v, want their own accounts and not the person's", callerScope)
	}

	var deployables *OrganizationDecision
	decisions := engine.ResolveOrganizationDecisionsFor(callerCtx, person, auth.RoleWriter, nil)
	for i := range decisions {
		if decisions[i].AccountID == acme && decisions[i].Verb == auth.VerbRead && decisions[i].Resource == "app:deployables" {
			deployables = &decisions[i]
		}
	}
	if deployables == nil {
		t.Fatalf("no decision in the person's organization; the caller's scope answered for them: %+v", decisions)
	}
	if deployables.Held || deployables.Source != auth.SourceGroup || deployables.SourceId != "g-"+acme {
		t.Fatalf("read app:deployables in the person's organization = %+v, want denied by the group g-%s", deployables.Decision, acme)
	}
	if scope := engine.accountScopeFor(callerCtx); scope == nil || scope.admits(acme) || scope.fingerprint != callerScope.fingerprint {
		t.Fatalf("the person's resolution replaced the caller's own scope on the caller's request: %+v", scope)
	}
}

// A lane's ledger row is about a person a pack's row (or an order) names, and
// that person has no recipient row: the recipient reference is waived for it
// when, and only when, the row says which row it is about (rowConcept and
// rowId, which only server code writes). Every other reference and the
// organization itself are still held.
func TestALaneLedgerRowIsExemptFromTheRecipientReferenceAndFromNothingElse(t *testing.T) {
	engine, _, _ := sharedReadMergeEngine(t)
	previousGrants, previousMembers := auth.InstalledGrantSource(), auth.InstalledMembershipSource()
	engine.InstallGrantResolution()
	t.Cleanup(func() { auth.SetGrantSource(previousGrants); auth.SetMembershipSource(previousMembers) })
	suffix := uniqueSuffix("lane")
	acme, beta := "acme-"+suffix, "beta-"+suffix
	merchant, other := "merchant-"+suffix, "other-"+suffix
	seedPrincipal(t, engine, merchant, auth.RoleWriter)
	seedPrincipal(t, engine, other, auth.RoleWriter)
	for _, account := range []string{acme, beta} {
		if err := seedOrganizationAccount(t, engine, account, map[string]any{"name": account, "status": "active", "domainStatus": "unverified"}); err != nil {
			t.Fatal(err)
		}
		seedGroup(t, engine, "g-"+account, account, "account", account)
	}
	seedMembership(t, engine, "g-"+acme, merchant, "active")
	seedMembership(t, engine, "g-"+beta, other, "active")
	// The borrowed merchant: a real person of the organization, not synthetic,
	// writing through the server's own origin as a trusted job does.
	job := auth.ContextWithInternalOrigin(rankActorCtx(merchant, auth.RoleWriter))
	template := func(ctx context.Context, id, account string) {
		t.Helper()
		if _, err := engine.Execute(ctx, fmt.Sprintf(`mutation createTemplate(templateId: %s, accountId: %s, name: "Lane", subject: "Subject", textBody: "Hello", versionTime: "2029-01-01T00:00:00Z")`, langparser.QuoteString(id), langparser.QuoteString(account))); err != nil {
			t.Fatal(err)
		}
	}
	template(job, "tpl-"+suffix, acme)
	template(auth.ContextWithInternalOrigin(rankActorCtx(other, auth.RoleWriter)), "tpl-beta-"+suffix, beta)

	delivery := func(ctx context.Context, request, templateID string, row map[string]string) error {
		args := fmt.Sprintf(`recipientId: %s, email: "person@example.com", status: "sent", attempts: 1, accountId: %s, requestId: %s, templateId: %s`,
			langparser.QuoteString("row-"+request), langparser.QuoteString(acme), langparser.QuoteString(request), langparser.QuoteString(templateID))
		for _, key := range []string{"rowConcept", "rowId", "rowKind"} {
			if v, ok := row[key]; ok {
				args += ", " + key + ": " + langparser.QuoteString(v)
			}
		}
		_, err := engine.Execute(ctx, "mutation recordCampaignDelivery("+args+")")
		return err
	}
	lane := map[string]string{"rowConcept": "v1:test:laneRow", "rowId": "lane-row-" + suffix, "rowKind": "approved"}

	if err := delivery(job, "lane-sent-"+suffix, "tpl-"+suffix, lane); err != nil {
		t.Fatalf("a lane's ledger row was refused: %v", err)
	}
	if err := delivery(job, "lane-foreign-"+suffix, "tpl-beta-"+suffix, lane); err == nil || !strings.Contains(err.Error(), "organization_mismatch: templateId must belong to the same organization") {
		t.Fatalf("a lane's ledger row naming another organization's template: %v", err)
	}
	if err := delivery(job, "lane-norow-"+suffix, "tpl-"+suffix, map[string]string{"rowConcept": "v1:test:laneRow", "rowId": ""}); err == nil || !strings.Contains(err.Error(), "organization_reference: recipientId is unavailable") {
		t.Fatalf("a ledger row with a concept and no row id: %v", err)
	}
	if err := delivery(job, "lane-plain-"+suffix, "tpl-"+suffix, nil); err == nil || !strings.Contains(err.Error(), "organization_reference: recipientId is unavailable") {
		t.Fatalf("a ledger row naming no recipient row and no lane row: %v", err)
	}
	if err := delivery(rankActorCtx(merchant, auth.RoleWriter), "lane-client-"+suffix, "tpl-"+suffix, lane); err == nil {
		t.Fatal("a client wrote a delivery through the server's mutation")
	}
	raw := map[string]any{"recipientId": "row-raw", "email": "person@example.com", "status": "pending", "accountId": acme, "requestId": "lane-raw-" + suffix,
		"templateId": "tpl-" + suffix, "rowConcept": "v1:test:laneRow", "rowId": "lane-row-" + suffix, "ownerUserId": merchant}
	if err := organizationInsert(t, engine, rankActorCtx(merchant, auth.RoleWriter), "v1:campaigns:delivery", "raw-"+suffix, raw); err == nil ||
		!strings.Contains(err.Error(), "v1:campaigns:delivery: @serverWritten requires internal origin") {
		t.Fatalf("a client's raw insert of a lane's ledger row was not refused as server-written: %v", err)
	}
}
