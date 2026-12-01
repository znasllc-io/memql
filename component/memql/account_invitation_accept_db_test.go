package memql

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
)

// ACCEPTING AN INVITATION THAT NAMES A ROLE IN AN ACCOUNT (client approval
// design, docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// steps 2 and 4; account_invitation_accept.go). The identity node spends the
// invitation, then asks the engine to place the person. These tests start
// where the identity node leaves off: the invitee's user row exists and the
// invitation is stamped accepted, naming them (seedAcceptedInvitation). The
// order in which the accept seam asks is tested in component/identity/invitation
// (accept_account_db_test.go).
//
// THE CAST is boundaryCast (client_boundary_reads_db_test.go) unless a test
// says otherwise: client owned by client-owner, primary-owner its Developer by
// the fixture's own handover and the primary owner by the primary account's
// row; dev and adm, primary staff in no account; own2, a second owner-role
// person the primary account does not name; third, a client account of
// client-owner's that nobody from the primary side is in.

// seedAcceptedInvitation writes the invitation row the identity node leaves
// once Accept has written the invitee's user row and the accepted stamp
// (markUserInvitationAccepted): a user invitation into account at role, from
// inviter, accepted by invitee, carrying the account's own group as the issue
// path writes it. over is merged last, and a key set to nil is removed.
func seedAcceptedInvitation(t *testing.T, e *MemQLEngine, id, account string, role auth.AccountRole, inviter, invitee string, over map[string]any) {
	t.Helper()
	payload := map[string]any{
		"active": true, "kind": "user", "status": "accepted", "inviteeRole": "viewer",
		"expiresAt":    time.Now().Add(24 * time.Hour).Format(time.RFC3339Nano),
		"respondedAt":  time.Now().UTC().Format(time.RFC3339Nano),
		"inviteeEmail": invitee + "@example.test", "inviteeId": conceptIdentityUser + ":" + invitee,
		"inviterId": conceptIdentityUser + ":" + inviter, "inviterName": inviter + "@example.test",
		"groupIds": []string{"acct-" + account}, "accountId": account, "accountRole": string(role),
		"tokenHash": "hash-" + id,
	}
	for key, value := range over {
		if value == nil {
			delete(payload, key)
			continue
		}
		payload[key] = value
	}
	seedAuthorityFixture(t, e, "v1:identity:invitation", id, payload)
}

// pendingInvitation is seedAcceptedInvitation's override for the row as it
// stands before anybody accepts it: pending, naming no invitee.
var pendingInvitation = map[string]any{"status": "pending", "inviteeId": nil, "respondedAt": nil}

// invitationLapseAudits is the newest version of every audit row an accepted
// invitation's lapse wrote, in the order of their ids (a test that holds more
// than one finds each by its invitation).
func invitationLapseAudits(t *testing.T, e *MemQLEngine) []map[string]any {
	t.Helper()
	rows, err := authorityRows(context.Background(), e.database(), conceptIdentityAuditEvent)
	require.NoError(t, err)
	var out []map[string]any
	for _, row := range rows {
		p := accountRowPayload(row)
		switch stringFromAny(p["action"]) {
		case "account_invitation_lapsed", "account_owner_invitation_lapsed":
			out = append(out, p)
		}
	}
	return out
}

// lapseDetail is one lapse audit row's detail.
func lapseDetail(t *testing.T, audit map[string]any) map[string]any {
	t.Helper()
	detail, ok := audit["detail"].(map[string]any)
	require.True(t, ok, "the lapse names what lapsed: %v", audit)
	return detail
}

// An accepted invitation places its invitee in the account it names, at the
// role it names: one membership of the account's own group, of origin
// invitation, written as the inviter, and the account's access revision
// advances because its people changed. On the primary account the user row
// already carries the cluster role the invitation named, and the place is the
// account role that role means.
func TestAnAcceptedInvitationPlacesThePersonAtItsRole(t *testing.T) {
	e := boundaryCast(t)
	seedGroup(t, e, "acct-self", "Primary", "account", "self")
	for _, c := range []struct {
		name, account, inviter, invitee string
		role                            auth.AccountRole
		clusterRole                     auth.Role
		over                            map[string]any
	}{
		{"an Admin of client, from its owner", "client", "client-owner", "invited-admin", auth.AccountAdmin, clientOwnerRole, nil},
		{"a Viewer of client, from primary staff it made its Developer", "client", "primary-owner", "invited-viewer", auth.AccountViewer, clientOwnerRole, nil},
		{"a Member of the primary account, from the primary owner", "self", "primary-owner", "invited-member", auth.AccountMember, auth.Role("user"),
			map[string]any{"groupIds": []string{}, "inviteeRole": "user"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			seedPrincipal(t, e, c.invitee, c.clusterRole)
			id := "invite-" + c.invitee
			seedAcceptedInvitation(t, e, id, c.account, c.role, c.inviter, c.invitee, c.over)
			before := accessRevisionOf(t, e, c.account)
			require.NoError(t, e.AcceptAccountInvitation(context.Background(), id, c.invitee))

			place := membershipRow(t, e, "acct-"+c.account, c.invitee)
			require.NotNil(t, place, "no place was written")
			require.Equal(t, "active", place["status"])
			require.Equal(t, string(c.role), place["organizationRole"])
			require.Equal(t, "invitation", place["origin"])
			require.Equal(t, c.inviter, BareShortId(stringFromAny(place["addedBy"])), "written as the inviter")
			require.Equal(t, 1, boundaryMembershipVersions(t, e, "acct-"+c.account, c.invitee), "one place, written once")
			require.Equal(t, c.role, inAccountOf(t, e, c.account, c.invitee))
			require.NotEqual(t, before, accessRevisionOf(t, e, c.account), "the account's people changed, and its access revision did not advance")
		})
	}
	require.Empty(t, invitationLapseAudits(t, e))
	require.Empty(t, storedNotices(t, e), "a place changes no owner, and announces nothing")
}

// D10 by invitation: the primary owner invited a new owner for client, and
// accepting makes them its owner in one change, recorded and announced as the
// primary owner's replacement of the owner, naming the invitation. The
// previous owner stays as a Developer (D12).
func TestAnAcceptedOwnerInvitationMakesThePersonTheOwner(t *testing.T) {
	e := boundaryCast(t)
	seedPrincipal(t, e, "new-owner", clientOwnerRole)
	seedAcceptedInvitation(t, e, "owner-invite", "client", auth.AccountOwner, "primary-owner", "new-owner", nil)
	since := time.Now().UTC()
	before := accessRevisionOf(t, e, "client")
	require.NoError(t, e.AcceptAccountInvitation(context.Background(), "owner-invite", "new-owner"))

	require.Equal(t, "new-owner", storedAccountOwner(t, e, "client"))
	require.Equal(t, auth.AccountOwner, inAccountOf(t, e, "client", "new-owner"))
	require.NotEqual(t, before, accessRevisionOf(t, e, "client"))
	previous := membershipRow(t, e, "acct-client", "client-owner")
	require.Equal(t, "active", previous["status"])
	require.Equal(t, "developer", previous["organizationRole"])
	require.Equal(t, membershipOriginTransfer, previous["origin"])
	require.Equal(t, auth.AccountDeveloper, inAccountOf(t, e, "client", "client-owner"))
	// The new owner's own Developer place, the one every owner change writes
	// as the person who made it.
	next := membershipRow(t, e, "acct-client", "new-owner")
	require.Equal(t, "developer", next["organizationRole"])
	require.Equal(t, "primary-owner", BareShortId(stringFromAny(next["addedBy"])))

	audits := ownerChangeAudits(t, e, since)
	require.Len(t, audits, 1)
	require.Equal(t, auditAccountOwnerReplaced, audits[0].payload["action"])
	require.Equal(t, "primary-owner", BareShortId(stringFromAny(audits[0].payload["actorUserId"])))
	require.Equal(t, "owner-invite", audits[0].detail["invitationId"])
	require.Equal(t, "client-owner", audits[0].detail["previousOwnerUserId"])
	require.Equal(t, "new-owner", audits[0].detail["newOwnerUserId"])

	notices := noticesOf(t, e)
	require.Len(t, notices, 2)
	require.Equal(t, "client-owner", notices[AccountNoticeOwnerReplacedPrevious].Recipient)
	require.Equal(t, "new-owner", notices[AccountNoticeOwnerReplacedNew].Recipient)
	require.Empty(t, invitationLapseAudits(t, e))
}

// Two owner invitations for one account can both be pending when the primary
// owner sends two at once: the one-pending check is read without a lock
// (component/identity/adminops, account_role_invitation.go). Each is accepted
// as his replacement of the owner. The second replaces the owner the first
// made, who stays as a Developer, and both changes are recorded and announced.
func TestASecondOwnerInvitationReplacesTheOwnerTheFirstMade(t *testing.T) {
	e := boundaryCast(t)
	ctx := context.Background()
	since := time.Now().UTC()
	for _, invitee := range []string{"first-owner", "second-owner"} {
		seedPrincipal(t, e, invitee, clientOwnerRole)
		seedAcceptedInvitation(t, e, invitee+"-invite", "client", auth.AccountOwner, "primary-owner", invitee, nil)
	}
	require.NoError(t, e.AcceptAccountInvitation(ctx, "first-owner-invite", "first-owner"))
	require.NoError(t, e.AcceptAccountInvitation(ctx, "second-owner-invite", "second-owner"))

	require.Equal(t, "second-owner", storedAccountOwner(t, e, "client"))
	require.Equal(t, auth.AccountDeveloper, inAccountOf(t, e, "client", "first-owner"))
	require.Equal(t, auth.AccountDeveloper, inAccountOf(t, e, "client", "client-owner"))
	audits := ownerChangeAudits(t, e, since)
	require.Len(t, audits, 2)
	require.Equal(t, "first-owner", audits[1].detail["previousOwnerUserId"])
	require.Equal(t, "second-owner-invite", audits[1].detail["invitationId"])
	require.Len(t, storedNotices(t, e), 4, "each change tells the owner it replaced and the owner it made")
}

// Review Focus 4: only the primary owner gives Owner, and he must still be the
// primary owner when the invitee arrives (default 7). By then the primary
// account names another owner: the identity node is told the invitation has
// lapsed before it writes anything. If the change lands between that question
// and the placement, the placement changes no owner: the invitee gets the
// Viewer place an invitation into a client's group gives, when the former
// primary owner may still place people there (issuerMayPlace), and nothing
// when he may not; the lapse is recorded either way.
func TestAnOwnerInvitationLapsesWhenItsInviterIsNoLongerThePrimaryOwner(t *testing.T) {
	e := boundaryCast(t)
	ctx := context.Background()
	seedPrincipal(t, e, "new-owner", clientOwnerRole)
	seedAcceptedInvitation(t, e, "owner-invite", "client", auth.AccountOwner, "primary-owner", "new-owner", pendingInvitation)
	require.NoError(t, e.AccountInvitationAcceptable(ctx, "owner-invite"), "precondition: its inviter is the primary owner")

	seedAccountOwnedBy(t, e, "own2", auth.RoleOwner, "self", "Primary")
	require.ErrorIs(t, e.AccountInvitationAcceptable(ctx, "owner-invite"), ErrAccountInvitationLapsed)

	// The race: accepted after the identity node asked.
	seedAcceptedInvitation(t, e, "owner-invite", "client", auth.AccountOwner, "primary-owner", "new-owner", nil)
	since := time.Now().UTC()
	require.NoError(t, e.AcceptAccountInvitation(ctx, "owner-invite", "new-owner"))
	require.Equal(t, "client-owner", storedAccountOwner(t, e, "client"), "the owner changed")
	place := membershipRow(t, e, "acct-client", "new-owner")
	require.NotNil(t, place, "the invitee was not placed")
	require.Equal(t, "viewer", place["organizationRole"])
	require.Equal(t, "invitation", place["origin"])
	require.Equal(t, "primary-owner", BareShortId(stringFromAny(place["addedBy"])))
	require.Equal(t, auth.AccountViewer, inAccountOf(t, e, "client", "new-owner"))
	require.Empty(t, ownerChangeAudits(t, e, since))
	require.Empty(t, storedNotices(t, e), "a change that did not happen was announced")
	lapses := invitationLapseAudits(t, e)
	require.Len(t, lapses, 1)
	require.Equal(t, "account_owner_invitation_lapsed", lapses[0]["action"])
	require.Equal(t, "admin", lapses[0]["category"])
	require.Equal(t, "account", lapses[0]["targetType"])
	require.Equal(t, "client", lapses[0]["targetId"])
	detail := lapseDetail(t, lapses[0])
	require.Equal(t, "owner-invite", detail["invitationId"])
	require.Equal(t, "new-owner", detail["userId"])
	require.Equal(t, "viewer", detail["placedAs"])

	// The account removes the former primary owner, so his invitation places
	// nobody, as any invitation from primary staff the account no longer has as
	// a manager (B12's redemption rule).
	_, err := accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"primary-owner"}, "remove": true})
	require.NoError(t, err)
	seedPrincipal(t, e, "later-owner", clientOwnerRole)
	seedAcceptedInvitation(t, e, "later-owner-invite", "client", auth.AccountOwner, "primary-owner", "later-owner", nil)
	require.NoError(t, e.AcceptAccountInvitation(ctx, "later-owner-invite", "later-owner"))
	require.Nil(t, membershipRow(t, e, "acct-client", "later-owner"), "an issuer the account removed placed somebody")
	require.Equal(t, "client-owner", storedAccountOwner(t, e, "client"))
	lapses = invitationLapseAudits(t, e)
	require.Len(t, lapses, 2)
	for _, lapse := range lapses {
		if detail := lapseDetail(t, lapse); detail["invitationId"] == "later-owner-invite" {
			require.Equal(t, "account_owner_invitation_lapsed", lapse["action"])
			require.Equal(t, "", detail["placedAs"])
		}
	}

	// The former primary owner is still the owner of other, so the rule would
	// let him hand it on himself; his owner invitation still lapses, because
	// it was the primary owner's replacement of the owner (D10), and he no
	// longer is the primary owner.
	seedPrincipal(t, e, "other-new-owner", clientOwnerRole)
	seedAcceptedInvitation(t, e, "other-owner-invite", "other", auth.AccountOwner, "primary-owner", "other-new-owner", nil)
	require.NoError(t, e.AcceptAccountInvitation(ctx, "other-owner-invite", "other-new-owner"))
	require.Equal(t, "primary-owner", storedAccountOwner(t, e, "other"), "a lapsed owner invitation completed as its inviter's own handover")
	require.Equal(t, auth.AccountViewer, inAccountOf(t, e, "other", "other-new-owner"))
	require.Empty(t, ownerChangeAudits(t, e, since))
}

// Review Focus 1 on the invitation path: an accepted owner invitation never
// makes primary staff a client account's owner. The issue path invites a
// newcomer as a viewer of the cluster, so this takes a user row written
// around the engine. The one rule (ownerChangeRefusal) refuses the change; the
// acceptance asks it before applyOwnerChange, so the refusal takes the lapsed
// path instead of failing the placement, and in a fresh transaction, so no
// version records the Developer place the owner path writes first.
func TestAnOwnerInvitationNeverMakesPrimaryStaffTheOwner(t *testing.T) {
	e := boundaryCast(t)
	seedPrincipal(t, e, "staff-invitee", auth.RoleAdmin)
	seedAcceptedInvitation(t, e, "owner-invite", "client", auth.AccountOwner, "primary-owner", "staff-invitee", nil)
	since := time.Now().UTC()
	require.NoError(t, e.AcceptAccountInvitation(context.Background(), "owner-invite", "staff-invitee"))

	require.Equal(t, "client-owner", storedAccountOwner(t, e, "client"), "primary staff became a client account's owner")
	require.Empty(t, ownerChangeAudits(t, e, since))
	require.Empty(t, storedNotices(t, e))
	require.Equal(t, 1, boundaryMembershipVersions(t, e, "acct-client", "staff-invitee"), "a version records the Developer place of an owner change that was refused")
	place := membershipRow(t, e, "acct-client", "staff-invitee")
	require.Equal(t, "viewer", place["organizationRole"])
	require.Equal(t, auth.AccountRole(""), inAccountOf(t, e, "client", "staff-invitee"), "primary staff are in a client account only by its own say")
	lapses := invitationLapseAudits(t, e)
	require.Len(t, lapses, 1)
	require.Equal(t, "account_owner_invitation_lapsed", lapses[0]["action"])
	detail := lapseDetail(t, lapses[0])
	require.Equal(t, "owner_change_refused", detail["reason"])
	require.Contains(t, detail["refusal"], "account_transfer_refused")
	require.Equal(t, "viewer", detail["placedAs"])
}

// B12's redemption rule, asked again where the engine writes the place itself:
// the place is written with the account access key, which the store reads as
// account access management having decided, so the store's own check is not
// asked. An invitation from primary staff whom the account does not hold at
// Admin or above places nobody, and the lapse is recorded; the person stays in
// no account, on the owner's list of people to place.
func TestAnIssuerRemovedFromTheAccountPlacesNobody(t *testing.T) {
	e := boundaryCast(t)
	ctx := context.Background()
	placeStaff(t, e, "client", "adm", auth.AccountAdmin)
	seedPrincipal(t, e, "invited-early", clientOwnerRole)
	seedAcceptedInvitation(t, e, "early", "client", auth.AccountMember, "adm", "invited-early", nil)
	require.NoError(t, e.AcceptAccountInvitation(ctx, "early", "invited-early"))
	require.Equal(t, auth.AccountMember, inAccountOf(t, e, "client", "invited-early"), "precondition: a manager's invitation places")

	_, err := accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"adm"}, "remove": true})
	require.NoError(t, err)
	seedPrincipal(t, e, "invited-late", clientOwnerRole)
	seedAcceptedInvitation(t, e, "late", "client", auth.AccountMember, "adm", "invited-late", nil)
	revision := accessRevisionOf(t, e, "client")
	require.NoError(t, e.AcceptAccountInvitation(ctx, "late", "invited-late"))
	require.Nil(t, membershipRow(t, e, "acct-client", "invited-late"), "an issuer the account removed placed somebody")
	require.Equal(t, auth.AccountRole(""), inAccountOf(t, e, "client", "invited-late"))
	require.Equal(t, revision, accessRevisionOf(t, e, "client"), "nothing about the account's people changed")
	lapses := invitationLapseAudits(t, e)
	require.Len(t, lapses, 1)
	require.Equal(t, "account_invitation_lapsed", lapses[0]["action"])
	require.Equal(t, "adm", BareShortId(stringFromAny(lapses[0]["actorUserId"])))
	require.Equal(t, "client", lapses[0]["targetId"])
	detail := lapseDetail(t, lapses[0])
	require.Equal(t, "late", detail["invitationId"])
	require.Equal(t, "invited-late", detail["userId"])
	require.Equal(t, "", detail["placedAs"])

	// Primary staff the account never added place nobody either.
	seedPrincipal(t, e, "invited-by-dev", clientOwnerRole)
	seedAcceptedInvitation(t, e, "by-dev", "client", auth.AccountViewer, "dev", "invited-by-dev", nil)
	require.NoError(t, e.AcceptAccountInvitation(ctx, "by-dev", "invited-by-dev"))
	require.Nil(t, membershipRow(t, e, "acct-client", "invited-by-dev"))
	require.Len(t, invitationLapseAudits(t, e), 2)
}

// The primary account is outside B12's rule (the store asks it of a client
// account's groups only), so the acceptance does not judge the issuer of an
// invitation into it either. The difference shows only for primary staff whose
// role the primary account maps below Admin: an authored role ranked as an
// operator's.
func TestThePrimaryAccountDoesNotJudgeTheInvitationsIssuer(t *testing.T) {
	e := boundaryCast(t)
	ctx := context.Background()
	seedGroup(t, e, "acct-self", "Primary", "account", "self")
	installAuthoredOperatorRole(t, "auditor")
	seedPrincipal(t, e, "auditor-person", auth.Role("auditor"))
	s, err := loadedState(t, e, "self")
	require.NoError(t, err)
	require.True(t, s.operator("auditor-person"), "precondition: primary staff")
	require.Less(t, auth.AccountRoleRank(s.inAccount("auditor-person")), auth.AccountRoleRank(auth.AccountAdmin), "precondition: below Admin in the primary account")

	seedPrincipal(t, e, "self-invitee", auth.Role("viewer"))
	seedAcceptedInvitation(t, e, "self-invite", "self", auth.AccountViewer, "auditor-person", "self-invitee", map[string]any{"groupIds": []string{}})
	require.NoError(t, e.AcceptAccountInvitation(ctx, "self-invite", "self-invitee"))
	require.Equal(t, auth.AccountViewer, inAccountOf(t, e, "self", "self-invitee"))

	// The same issuer, into a client account that has not added them.
	seedPrincipal(t, e, "client-invitee", clientOwnerRole)
	seedAcceptedInvitation(t, e, "client-invite", "client", auth.AccountViewer, "auditor-person", "client-invitee", nil)
	require.NoError(t, e.AcceptAccountInvitation(ctx, "client-invite", "client-invitee"))
	require.Nil(t, membershipRow(t, e, "acct-client", "client-invitee"))
}

// authoredOperatorCatalog is the seeded catalog with one more role, unscoped
// and ranked above admin, so that it is an operator's: a role a cluster's
// owner authored. Every other role answers as the seeds say.
type authoredOperatorCatalog struct {
	auth.CapabilityCatalog
	slug string
}

func (c authoredOperatorCatalog) Rank(slug string) (int, bool) {
	if slug == c.slug {
		return 250, true
	}
	return c.CapabilityCatalog.Rank(slug)
}

func (c authoredOperatorCatalog) Active(slug string) bool {
	return slug == c.slug || c.CapabilityCatalog.Active(slug)
}

func (c authoredOperatorCatalog) Scope(slug string) string {
	if slug == c.slug {
		return ""
	}
	return c.CapabilityCatalog.Scope(slug)
}

// installAuthoredOperatorRole installs authoredOperatorCatalog for this test
// only.
func installAuthoredOperatorRole(t *testing.T, slug string) {
	t.Helper()
	prior := auth.InstalledCapabilityCatalog()
	seeded, _ := seededCatalog(t)
	auth.SetCapabilityCatalog(authoredOperatorCatalog{CapabilityCatalog: seeded, slug: slug})
	t.Cleanup(func() { auth.SetCapabilityCatalog(prior) })
}

// A place this invitation made, or a lapse it recorded, ends what it can do:
// a second call writes nothing, whatever the account has done with the person
// since.
func TestAcceptingTwiceWritesNothing(t *testing.T) {
	e := boundaryCast(t)
	ctx := context.Background()
	twice := func(id, invitee string) {
		t.Helper()
		require.NoError(t, e.AcceptAccountInvitation(ctx, id, invitee))
		versions, notices := allRowVersions(t, e), len(storedNotices(t, e))
		require.NoError(t, e.AcceptAccountInvitation(ctx, id, invitee), "%s a second time", id)
		require.Equal(t, versions, allRowVersions(t, e), "%s: a second call wrote a row", id)
		require.Equal(t, notices, len(storedNotices(t, e)), "%s: a second call wrote a notice", id)
	}

	seedPrincipal(t, e, "invited-admin", clientOwnerRole)
	seedAcceptedInvitation(t, e, "admin-invite", "client", auth.AccountAdmin, "client-owner", "invited-admin", nil)
	twice("admin-invite", "invited-admin")
	// The account then removes the person. The invitation's place was made,
	// and a later call does not make it again over the account's decision.
	_, err := accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"invited-admin"}, "remove": true})
	require.NoError(t, err)
	versions := allRowVersions(t, e)
	require.NoError(t, e.AcceptAccountInvitation(ctx, "admin-invite", "invited-admin"))
	require.Equal(t, versions, allRowVersions(t, e), "a call after the account removed the person put them back")
	require.Equal(t, "removed", membershipRow(t, e, "acct-client", "invited-admin")["status"])

	seedPrincipal(t, e, "invited-by-dev", clientOwnerRole)
	seedAcceptedInvitation(t, e, "dev-invite", "client", auth.AccountViewer, "dev", "invited-by-dev", nil)
	twice("dev-invite", "invited-by-dev")
	require.Len(t, invitationLapseAudits(t, e), 1, "one lapse, recorded once")

	seedPrincipal(t, e, "new-owner", clientOwnerRole)
	seedAcceptedInvitation(t, e, "owner-invite", "client", auth.AccountOwner, "primary-owner", "new-owner", nil)
	twice("owner-invite", "new-owner")
	require.Equal(t, "new-owner", storedAccountOwner(t, e, "client"))

	// Only a place written at or after the acceptance is this invitation's: a
	// row of the person's in the account from before it (here, one already
	// removed) does not settle it, and the invitation places them.
	seedPrincipal(t, e, "returning", clientOwnerRole)
	seedAuthorityFixture(t, e, conceptIdentityGroupMembership, "acct-client-returning", map[string]any{
		"groupId": conceptIdentityGroup + ":acct-client", "userId": conceptIdentityUser + ":returning",
		"accountId": conceptAccount + ":client", "ownerUserId": "", "origin": "added", "status": "removed",
	})
	seedAcceptedInvitation(t, e, "returning-invite", "client", auth.AccountMember, "new-owner", "returning", nil)
	require.NoError(t, e.AcceptAccountInvitation(ctx, "returning-invite", "returning"))
	require.Equal(t, auth.AccountMember, inAccountOf(t, e, "client", "returning"))
}

// Only an invitation stamped accepted, naming this person as its invitee,
// places anybody, and one that names no account role is not the engine's to
// place (the groups placer places its groups, as before). Nothing is written
// for any of them.
func TestAnInvitationNotAcceptedPlacesNobody(t *testing.T) {
	e := boundaryCast(t)
	ctx := context.Background()
	seedPrincipal(t, e, "invitee", clientOwnerRole)
	seedPrincipal(t, e, "somebody-else", clientOwnerRole)
	seedAcceptedInvitation(t, e, "pending", "client", auth.AccountAdmin, "client-owner", "invitee", pendingInvitation)
	seedAcceptedInvitation(t, e, "theirs", "client", auth.AccountAdmin, "client-owner", "somebody-else", nil)
	seedAcceptedInvitation(t, e, "no-role", "client", "", "client-owner", "invitee", map[string]any{"accountRole": nil})
	// Withdrawn after it named its invitee: it names this person and is not
	// accepted.
	seedAcceptedInvitation(t, e, "withdrawn", "client", auth.AccountAdmin, "client-owner", "invitee", map[string]any{"status": "dismissed", "active": false})
	versions := allRowVersions(t, e)

	require.ErrorContains(t, e.AcceptAccountInvitation(ctx, "pending", "invitee"), "account_invitation_not_accepted")
	require.ErrorContains(t, e.AcceptAccountInvitation(ctx, "withdrawn", "invitee"), "account_invitation_not_accepted")
	require.ErrorContains(t, e.AcceptAccountInvitation(ctx, "theirs", "invitee"), "account_invitation_not_accepted")
	require.ErrorContains(t, e.AcceptAccountInvitation(ctx, "nowhere", "invitee"), "account_invitation_unknown")
	require.NoError(t, e.AcceptAccountInvitation(ctx, "no-role", "invitee"))
	require.NoError(t, e.AccountInvitationAcceptable(ctx, "no-role"), "an invitation naming no account role asks nothing of an account")

	require.Equal(t, versions, allRowVersions(t, e))
	require.Nil(t, membershipRow(t, e, "acct-client", "invitee"))
	require.Nil(t, membershipRow(t, e, "acct-client", "somebody-else"))
	require.Empty(t, invitationLapseAudits(t, e))
}

// An account the invitation can no longer join: archived, gone, or for an
// owner invitation not a client account at all. The identity node is told
// before it writes anything; a placement that loses that race writes nothing.
func TestAnInvitationIntoAnAccountNoLongerActiveLapses(t *testing.T) {
	e := boundaryCast(t)
	ctx := context.Background()
	seedPrincipal(t, e, "invitee", clientOwnerRole)
	seedAcceptedInvitation(t, e, "member-invite", "third", auth.AccountMember, "client-owner", "invitee", pendingInvitation)
	seedAcceptedInvitation(t, e, "owner-invite", "third", auth.AccountOwner, "primary-owner", "invitee", pendingInvitation)
	require.NoError(t, e.AccountInvitationAcceptable(ctx, "member-invite"))
	require.NoError(t, e.AccountInvitationAcceptable(ctx, "owner-invite"), "precondition: the primary owner invites a new owner from outside the account (D10)")

	seedAuthorityFixture(t, e, conceptAccount, "third", map[string]any{"ownerUserId": "client-owner", "name": "Third", "status": "archived", "domainStatus": "unverified"})
	require.ErrorIs(t, e.AccountInvitationAcceptable(ctx, "member-invite"), ErrAccountInvitationLapsed)
	require.ErrorIs(t, e.AccountInvitationAcceptable(ctx, "owner-invite"), ErrAccountInvitationLapsed)

	seedAcceptedInvitation(t, e, "member-invite", "third", auth.AccountMember, "client-owner", "invitee", nil)
	versions := allRowVersions(t, e)
	require.ErrorIs(t, e.AcceptAccountInvitation(ctx, "member-invite", "invitee"), ErrAccountInvitationLapsed)
	require.Equal(t, versions, allRowVersions(t, e))
	require.Nil(t, membershipRow(t, e, "acct-third", "invitee"))

	seedAcceptedInvitation(t, e, "gone-invite", "gone", auth.AccountMember, "client-owner", "invitee", pendingInvitation)
	require.ErrorIs(t, e.AccountInvitationAcceptable(ctx, "gone-invite"), ErrAccountInvitationLapsed)
	seedAcceptedInvitation(t, e, "self-owner-invite", "self", auth.AccountOwner, "primary-owner", "invitee",
		map[string]any{"status": "pending", "inviteeId": nil, "groupIds": []string{}})
	require.ErrorIs(t, e.AccountInvitationAcceptable(ctx, "self-owner-invite"), ErrAccountInvitationLapsed, "an owner invitation is for a client account")
}

// An account whose row names no owner (written around the engine: the store
// refuses to write one) gets none from an invitation. The placement appends
// the account's row for its new revision, and the store fills an active
// account row that names nobody with the one active owner-role person: the
// primary owner would become its owner on the side, with no audit row and no
// notice. So it refuses, as account access management refuses every change of
// such an account's people. hierarchyFixture has exactly one owner-role
// person, which is what lets the store fill the row.
func TestAnInvitationGivesAnAccountThatNamesNoOwnerNone(t *testing.T) {
	e, _, _ := hierarchyFixture(t)
	seedAuthorityFixture(t, e, conceptAccount, "ownerless", map[string]any{"name": "Ownerless", "status": "active", "domainStatus": "unverified", "allowedApps": []string{}})
	seedGroup(t, e, "acct-ownerless", "Ownerless", "account", "ownerless")
	seedPrincipal(t, e, "invitee", clientOwnerRole)
	seedAcceptedInvitation(t, e, "invite", "ownerless", auth.AccountViewer, "client-owner", "invitee", nil)
	versions := allRowVersions(t, e)
	require.ErrorContains(t, e.AcceptAccountInvitation(context.Background(), "invite", "invitee"), "account_owner_required")
	require.Equal(t, versions, allRowVersions(t, e))
	require.Equal(t, "", storedAccountOwner(t, e, "ownerless"), "the account gained an owner on the side")
}

// Default 6: an owner invitation is the primary owner's replacement of the
// account's owner (D10), so the account's own managers, who manage its other
// invitations, cannot withdraw it and block a replacement he may make at any
// time. A second owner-role person the account made its Admin is not the
// primary owner either. The primary owner, in the account as its Developer,
// withdraws it from the roster. (From outside the account the roster refuses
// him every change but the transfer; there he withdraws through identity
// admin, component/identity/adminops RevokeUserInvitation.)
func TestOnlyThePrimaryOwnerWithdrawsAnOwnerInvitationFromTheRoster(t *testing.T) {
	e := boundaryCast(t)
	seedRosterInvitation(t, e, "owner-invite", map[string]any{"accountRole": "owner"})
	seedRosterInvitation(t, e, "plain-invite", nil)
	placeStaff(t, e, "client", "own2", auth.AccountAdmin)
	withdraw := func(actor string, role auth.Role, id string) error {
		t.Helper()
		_, err := accessChange(t, e, actor, role, "client", map[string]any{"operation": "revokeInvitation", "invitationId": id})
		return err
	}
	const refused = "account_invitation_refused: only the cluster's owner can withdraw an owner invitation"

	versions := allRowVersions(t, e)
	require.ErrorContains(t, withdraw("client-owner", clientOwnerRole, "owner-invite"), refused)
	require.ErrorContains(t, withdraw("own2", auth.RoleOwner, "owner-invite"), refused)
	require.Equal(t, versions, allRowVersions(t, e), "a refused withdrawal wrote something")

	require.NoError(t, withdraw("client-owner", clientOwnerRole, "plain-invite"), "the account's managers still withdraw its other invitations")
	require.NoError(t, withdraw("primary-owner", auth.RoleOwner, "owner-invite"))
	row, found, err := authorityRow(context.Background(), e.database(), "v1:identity:invitation", "owner-invite")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, false, accountRowPayload(row)["active"])
	require.Equal(t, "dismissed", accountRowPayload(row)["status"])
}

// Cross-replica: an owner invitation accepted on one replica makes its invitee
// the owner on the next request to another, read from rows; and whether an
// owner invitation may still be accepted is decided from rows too, so a change
// of the primary owner made on one replica lapses it on the other.
func TestAnAcceptedOwnerInvitationIsSeenOnAnotherReplica(t *testing.T) {
	a, b, _, _, _ := livenessEngines(t)
	t.Cleanup(a.cache.close)
	t.Cleanup(b.cache.close)
	seedHierarchy(t, a)
	seedBoundaryCast(t, a)
	ctx := context.Background()
	seedPrincipal(t, a, "new-owner", clientOwnerRole)
	seedAcceptedInvitation(t, a, "owner-invite", "client", auth.AccountOwner, "primary-owner", "new-owner", nil)
	require.Empty(t, b.clientAccountRoles(ctx, "new-owner"), "precondition: in no account on B")

	require.NoError(t, a.AcceptAccountInvitation(ctx, "owner-invite", "new-owner"))
	state, err := hierarchyCall(t, b, "new-owner", clientOwnerRole, "client", nil)
	require.NoError(t, err)
	require.Equal(t, "owner", state["actorRole"])
	require.Equal(t, "new-owner", state["ownerUserId"])
	require.Equal(t, auth.AccountOwner, b.clientAccountRoles(ctx, "new-owner")["client"])
	require.Equal(t, auth.AccountDeveloper, b.clientAccountRoles(ctx, "client-owner")["client"])

	seedAcceptedInvitation(t, a, "next-owner-invite", "client", auth.AccountOwner, "primary-owner", "next-owner", pendingInvitation)
	require.NoError(t, b.AccountInvitationAcceptable(ctx, "next-owner-invite"))
	seedAccountOwnedBy(t, a, "own2", auth.RoleOwner, "self", "Primary")
	require.ErrorIs(t, b.AccountInvitationAcceptable(ctx, "next-owner-invite"), ErrAccountInvitationLapsed)
}
