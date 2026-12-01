package memql

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
)

// REPLACING A CLIENT ACCOUNT'S OWNER, AND ANNOUNCING EVERY CHANGE OF ONE
// (client approval design,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 2, D10 and D12; account_owner_change.go).
//
// THE CAST is boundaryCast (client_boundary_reads_db_test.go): the hierarchy
// fixture (client owned by client-owner, primary-owner its Developer by the
// fixture's own handover; other owned by primary-owner), the primary account
// naming primary-owner, dev and adm (primary staff in no account), own2 (a
// second owner-role person the primary account does not name) and third (a
// client account of client-owner's that nobody from the primary side is in).
// seedHierarchy leaves the outbox empty, so each test reads exactly the
// notices its own changes wrote.

// ownerChangeAudit is one stored audit row of an owner change.
type ownerChangeAudit struct {
	payload map[string]any
	detail  map[string]any
}

// ownerChangeAudits is every audit row of an owner change written after
// since, oldest first. The fixture's own handover writes one too
// (seedHierarchy), so a test marks the moment its own changes begin.
func ownerChangeAudits(t *testing.T, e *MemQLEngine, since time.Time) []ownerChangeAudit {
	t.Helper()
	rows, err := authorityRows(context.Background(), e.database(), conceptIdentityAuditEvent)
	require.NoError(t, err)
	sort.Slice(rows, func(a, b int) bool { return rows[a].CreatedAt.Before(rows[b].CreatedAt) })
	var out []ownerChangeAudit
	for _, row := range rows {
		if !row.CreatedAt.After(since) {
			continue
		}
		p := accountRowPayload(row)
		switch stringFromAny(p["action"]) {
		case auditAccountOwnerReplaced, auditAccountOwnerTransferred:
			detail, _ := p["detail"].(map[string]any)
			out = append(out, ownerChangeAudit{payload: p, detail: detail})
		}
	}
	return out
}

// storedNoticeFacts is a stored notice's facts.
func storedNoticeFacts(t *testing.T, n noticeRecord) AccountNoticeFacts {
	t.Helper()
	var facts AccountNoticeFacts
	require.NoError(t, json.Unmarshal(n.Facts, &facts))
	return facts
}

// noticesOf is the stored notices keyed by kind; a test that expects one
// notice of a kind fails on two.
func noticesOf(t *testing.T, e *MemQLEngine) map[string]noticeRecord {
	t.Helper()
	out := map[string]noticeRecord{}
	for _, n := range storedNotices(t, e) {
		_, twice := out[n.Kind]
		require.False(t, twice, "two notices of kind %s", n.Kind)
		out[n.Kind] = n
	}
	return out
}

// transferClient asks for one owner change of an account, as the screen does.
func transferClient(t *testing.T, e *MemQLEngine, actor string, role auth.Role, account, target string) (map[string]any, error) {
	t.Helper()
	return accessChange(t, e, actor, role, account, map[string]any{"operation": "transfer", "userId": target})
}

// castPerson is how a notice names somebody the cast seeded (seedPrincipal: the
// display name is the id).
func castPerson(id string, role auth.AccountRole) NoticePerson {
	return NoticePerson{ID: id, Name: id, Email: id + "@example.test", Role: string(role)}
}

// operatorsInAccount is every primary person in an account as its stored rows
// say after a change, read back through a fresh state: D12's list as it is, to
// hold the notice's list against.
func operatorsInAccount(t *testing.T, e *MemQLEngine, account string) []NoticePerson {
	t.Helper()
	s, err := loadedState(t, e, account)
	require.NoError(t, err)
	var out []NoticePerson
	for uid := range s.users {
		if role := s.inAccount(uid); role != "" && s.operator(uid) {
			out = append(out, castPerson(uid, role))
		}
	}
	return out
}

// scopedRoleCatalog is the seeded catalog with one role more, scoped to one
// account: a role an administrator authored for that account (groups and
// grants design, D10). Every other role answers as the seeds say.
type scopedRoleCatalog struct {
	auth.CapabilityCatalog
	slug, account string
}

func (c scopedRoleCatalog) Rank(slug string) (int, bool) {
	if slug == c.slug {
		return 150, true
	}
	return c.CapabilityCatalog.Rank(slug)
}

func (c scopedRoleCatalog) Active(slug string) bool {
	return slug == c.slug || c.CapabilityCatalog.Active(slug)
}

func (c scopedRoleCatalog) Scope(slug string) string {
	if slug == c.slug {
		return c.account
	}
	return c.CapabilityCatalog.Scope(slug)
}

// installScopedRole installs the seeded catalog (seededCatalog, the rows the
// rbac seeds write) with one role scoped to account, for this test only.
func installScopedRole(t *testing.T, slug, account string) {
	t.Helper()
	prior := auth.InstalledCapabilityCatalog()
	seeded, _ := seededCatalog(t)
	auth.SetCapabilityCatalog(scopedRoleCatalog{CapabilityCatalog: seeded, slug: slug, account: account})
	t.Cleanup(func() { auth.SetCapabilityCatalog(prior) })
}

// D10, the replacement itself. The primary owner makes a member the owner of
// a client account: the previous owner stays as a Developer (D12), the
// revision advances, one audit row says who replaced whom, and both owners
// are told, the new one with every primary person in the account.
func TestThePrimaryOwnerReplacesAClientAccountsOwnerWithAMember(t *testing.T) {
	e := boundaryCast(t)
	since := time.Now().UTC()
	before := accessRevisionOf(t, e, "client")
	state, err := transferClient(t, e, "primary-owner", auth.RoleOwner, "client", "member")
	require.NoError(t, err)
	require.Equal(t, "member", state["ownerUserId"])
	require.Equal(t, "member", storedAccountOwner(t, e, "client"))
	require.NotEqual(t, before, accessRevisionOf(t, e, "client"), "the access revision did not advance")

	previous := membershipRow(t, e, "acct-client", "client-owner")
	require.Equal(t, "active", previous["status"])
	require.Equal(t, "developer", previous["organizationRole"])
	require.Equal(t, membershipOriginTransfer, previous["origin"])
	require.Equal(t, auth.AccountDeveloper, inAccountOf(t, e, "client", "client-owner"))
	require.Equal(t, auth.AccountOwner, inAccountOf(t, e, "client", "member"))
	// The new owner's own Developer place, written by the person who made the
	// change, as the transfer always wrote it: the place they fall back to if
	// the account moves on from them.
	next := membershipRow(t, e, "acct-client", "member")
	require.Equal(t, "active", next["status"])
	require.Equal(t, "developer", next["organizationRole"])
	require.Equal(t, "added", next["origin"])
	require.Equal(t, "primary-owner", next["addedBy"])

	audits := ownerChangeAudits(t, e, since)
	require.Len(t, audits, 1)
	audit := audits[0].payload
	require.Equal(t, auditAccountOwnerReplaced, audit["action"])
	require.Equal(t, "admin", audit["category"])
	require.Equal(t, "primary-owner", BareShortId(stringFromAny(audit["actorUserId"])))
	require.Equal(t, "primary-owner@example.test", audit["actorEmail"])
	require.Equal(t, "owner", audit["actorRole"])
	require.Equal(t, "account", audit["targetType"])
	require.Equal(t, "client", audit["targetId"])
	require.Equal(t, "member@example.test", audit["targetEmail"])
	require.Equal(t, "success", audit["outcome"])
	detail := audits[0].detail
	require.Equal(t, "client-owner", detail["previousOwnerUserId"])
	require.Equal(t, "member", detail["newOwnerUserId"])
	require.Equal(t, "developer", detail["previousOwnerKept"])
	require.Equal(t, []any{"primary-owner"}, detail["primaryPeople"])
	require.NotContains(t, detail, "invitationId", "a change that completes no invitation names none")

	notices := noticesOf(t, e)
	require.Len(t, notices, 2)
	told := notices[AccountNoticeOwnerReplacedPrevious]
	require.Equal(t, "client-owner", told.Recipient)
	require.Equal(t, "client", told.Account)
	facts := storedNoticeFacts(t, told)
	require.True(t, facts.KeptAsDeveloper)
	require.Equal(t, "Client", facts.AccountName)
	require.Equal(t, castPerson("primary-owner", auth.AccountDeveloper), *facts.By, "the primary owner keeps the Developer place the fixture gave him")
	require.Equal(t, castPerson("member", auth.AccountOwner), *facts.New)
	require.Equal(t, castPerson("client-owner", auth.AccountDeveloper), *facts.Previous)

	told = notices[AccountNoticeOwnerReplacedNew]
	require.Equal(t, "member", told.Recipient)
	facts = storedNoticeFacts(t, told)
	require.Equal(t, []NoticePerson{castPerson("primary-owner", auth.AccountDeveloper)}, facts.PrimaryPeople)
	require.ElementsMatch(t, operatorsInAccount(t, e, "client"), facts.PrimaryPeople,
		"the new owner is told of every primary person the stored rows place in the account after the change, and of nobody else")
}

// Review Focus 2: one change, one announcement, both ways. A change rolled back
// after its notices were written takes them with it, so they are written in
// the change's own transaction and not beside it. And the notices are written
// last, so an outbox that refuses them rolls back the memberships, the owner,
// the revision and the audit row written before them, and the change says why.
func TestTheReplacementIsOneTransaction(t *testing.T) {
	e := boundaryCast(t)
	since := time.Now().UTC()
	ctx := context.Background()
	versions := allRowVersions(t, e)

	rollback := errors.New("rollback")
	written := 0
	err := e.database().RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, accountAuthorityLock); err != nil {
			return err
		}
		s, err := loadAccountAccess(ctx, tx, "client")
		if err != nil {
			return err
		}
		primary, err := primaryOwnerInTx(ctx, tx, s)
		if err != nil {
			return err
		}
		ctx, w := e.newAccountAccessWriter(ctx, tx, s, "primary-owner", accountAuthorityMutation{}, "accountAccessUpdate")
		if err := e.applyOwnerChange(ctx, tx, w, s, primary, ownerChange{accountID: "client", previous: "client-owner", next: "member", by: "primary-owner"}); err != nil {
			return err
		}
		if err := tx.NewRaw(`SELECT count(*) FROM account_notice`).Scan(ctx, &written); err != nil {
			return err
		}
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	require.Equal(t, 2, written, "the change wrote its two notices before it was rolled back")
	require.Empty(t, storedNotices(t, e), "a notice outlived the change it announced")
	require.Equal(t, versions, allRowVersions(t, e))
	require.Empty(t, ownerChangeAudits(t, e, since))

	_, err = e.database().ExecContext(ctx, `ALTER TABLE account_notice RENAME TO account_notice_away`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := e.database().ExecContext(context.Background(), `ALTER TABLE account_notice_away RENAME TO account_notice`)
		require.NoError(t, err)
	})
	memberships := boundaryMembershipVersions(t, e, "acct-client", "client-owner")
	revision := accessRevisionOf(t, e, "client")

	_, err = transferClient(t, e, "primary-owner", auth.RoleOwner, "client", "member")
	// The outbox's own refusal, not a failure further on: a change whose
	// announcement could not be written stops there and says so, rather than
	// running on in an aborted transaction to a commit that fails without
	// naming the cause.
	require.ErrorContains(t, err, "account_notice", "a change whose announcement could not be written was made, or failed without saying why")
	require.Equal(t, versions, allRowVersions(t, e), "a version outlived the change it belonged to")
	require.Equal(t, memberships, boundaryMembershipVersions(t, e, "acct-client", "client-owner"))
	require.Equal(t, revision, accessRevisionOf(t, e, "client"))
	require.Empty(t, ownerChangeAudits(t, e, since), "an audit row outlived the change it records")
	require.Equal(t, "client-owner", storedAccountOwner(t, e, "client"))
}

// Review Focus 1: nobody from the primary side becomes a client account's
// owner, by any hand. The primary owner naming himself, the primary owner
// naming primary staff the account placed, and the account's own owner
// naming them are each refused with nothing written.
func TestNobodyFromThePrimarySideBecomesAClientAccountsOwner(t *testing.T) {
	e := boundaryCast(t)
	since := time.Now().UTC()
	placeStaff(t, e, "client", "dev", auth.AccountDeveloper)
	placeStaff(t, e, "client", "adm", auth.AccountAdmin)
	for _, attempt := range []struct {
		actor  string
		role   auth.Role
		target string
	}{
		{"primary-owner", auth.RoleOwner, "primary-owner"},
		{"primary-owner", auth.RoleOwner, "dev"},
		{"primary-owner", auth.RoleOwner, "adm"},
		{"client-owner", clientOwnerRole, "dev"},
		{"client-owner", clientOwnerRole, "adm"},
		{"client-owner", clientOwnerRole, "primary-owner"},
	} {
		versions := allRowVersions(t, e)
		_, err := transferClient(t, e, attempt.actor, attempt.role, "client", attempt.target)
		require.ErrorContains(t, err, "a client account's owner cannot be on the cluster's own staff", "%s naming %s", attempt.actor, attempt.target)
		require.Equal(t, versions, allRowVersions(t, e), "%s naming %s wrote something", attempt.actor, attempt.target)
	}
	require.Equal(t, "client-owner", storedAccountOwner(t, e, "client"))
	require.Empty(t, storedNotices(t, e))
	require.Empty(t, ownerChangeAudits(t, e, since))
}

// The change asks the rule itself, where it writes, so a caller that does not
// (an accepted owner invitation, Task C4, calls applyOwnerChange directly)
// still cannot hand a client account to primary staff or let somebody other
// than its owner or the primary owner make the change. And a change that does
// not describe the account as the transaction holds it is refused rather than
// recorded. Each is refused before anything is written.
func TestAnOwnerChangeIsCheckedWhereItIsWritten(t *testing.T) {
	e := boundaryCast(t)
	placeStaff(t, e, "client", "dev", auth.AccountDeveloper)
	apply := func(account, writer string, c ownerChange) (int, error) {
		t.Helper()
		written := 0
		rollback := errors.New("rollback")
		err := e.database().RunInTx(context.Background(), nil, func(ctx context.Context, tx bun.Tx) error {
			if _, err := tx.ExecContext(ctx, accountAuthorityLock); err != nil {
				return err
			}
			s, err := loadAccountAccess(ctx, tx, account)
			if err != nil {
				return err
			}
			primary, err := primaryOwnerInTx(ctx, tx, s)
			if err != nil {
				return err
			}
			ctx, w := e.newAccountAccessWriter(ctx, tx, s, writer, accountAuthorityMutation{}, "accountAccessUpdate")
			changeErr := e.applyOwnerChange(ctx, tx, w, s, primary, c)
			written = len(w.written)
			if changeErr != nil {
				return changeErr
			}
			return rollback
		})
		return written, err
	}
	versions := allRowVersions(t, e)
	for _, attempt := range []struct {
		name, account, writer string
		change                ownerChange
		refusal               string
	}{
		{"primary staff named", "client", "primary-owner",
			ownerChange{accountID: "client", previous: "client-owner", next: "dev", by: "primary-owner"},
			"a client account's owner cannot be on the cluster's own staff"},
		{"made by neither owner", "client", "own2",
			ownerChange{accountID: "client", previous: "client-owner", next: "member", by: "own2"},
			"only an owner can transfer ownership"},
		{"a previous owner who is not the owner", "client", "primary-owner",
			ownerChange{accountID: "client", previous: "developer-a", next: "member", by: "primary-owner"},
			"account_owner_change_invalid"},
		{"another account's change", "client", "primary-owner",
			ownerChange{accountID: "other", previous: "client-owner", next: "member", by: "primary-owner"},
			"account_owner_change_invalid"},
		{"the primary account", "self", "primary-owner",
			ownerChange{accountID: "self", previous: "primary-owner", next: "member", by: "primary-owner"},
			"account_owner_change_invalid"},
		{"recorded under another writer", "client", "client-owner",
			ownerChange{accountID: "client", previous: "client-owner", next: "member", by: "primary-owner"},
			"account_owner_change_invalid"},
	} {
		written, err := apply(attempt.account, attempt.writer, attempt.change)
		require.ErrorContains(t, err, attempt.refusal, attempt.name)
		require.Zero(t, written, "%s: written before it was refused", attempt.name)
	}
	require.Equal(t, versions, allRowVersions(t, e))
	require.Empty(t, storedNotices(t, e))
	require.Equal(t, "client-owner", storedAccountOwner(t, e, "client"))
}

// D10 is the primary owner's, and only his: a second owner-role person whom
// the primary account does not name, and a primary developer, replace nobody
// from outside, and a manager of the account who is not its owner hands it to
// nobody. A client's own owner still hands the account to one of its people,
// and that handover is announced too (a default built in the owner's
// absence): the new owner is told, the previous owner made the change and is
// not.
func TestOnlyThePrimaryOwnerReplacesFromOutside(t *testing.T) {
	e := boundaryCast(t)
	since := time.Now().UTC()
	for _, outsider := range []struct {
		id   string
		role auth.Role
	}{{"own2", auth.RoleOwner}, {"dev", auth.RoleDeveloper}} {
		_, err := transferClient(t, e, outsider.id, outsider.role, "client", "member")
		require.ErrorContains(t, err, "account_access_refused", "%s replaced the owner from outside", outsider.id)
	}
	// Nor does a manager of the account who is not its owner: the account
	// lets them change its people, and its owner is not one of those.
	_, err := accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"developer-a"}, "role": "admin"})
	require.NoError(t, err)
	_, err = transferClient(t, e, "developer-a", clientOwnerRole, "client", "member")
	require.ErrorContains(t, err, "account_transfer_refused: only an owner can transfer ownership")
	require.Equal(t, "client-owner", storedAccountOwner(t, e, "client"))
	require.Empty(t, storedNotices(t, e))

	_, err = transferClient(t, e, "client-owner", clientOwnerRole, "client", "member")
	require.NoError(t, err)
	require.Equal(t, "member", storedAccountOwner(t, e, "client"))
	audits := ownerChangeAudits(t, e, since)
	require.Len(t, audits, 1)
	require.Equal(t, auditAccountOwnerTransferred, audits[0].payload["action"])
	require.Equal(t, "client-owner", BareShortId(stringFromAny(audits[0].payload["actorUserId"])))
	notices := storedNotices(t, e)
	require.Len(t, notices, 1, "a handover tells its new owner and nobody else")
	require.Equal(t, AccountNoticeOwnerTransferredNew, notices[0].Kind)
	require.Equal(t, "member", notices[0].Recipient)
	facts := storedNoticeFacts(t, notices[0])
	require.Equal(t, castPerson("client-owner", auth.AccountDeveloper), *facts.By)
	require.Equal(t, []NoticePerson{castPerson("primary-owner", auth.AccountDeveloper)}, facts.PrimaryPeople)
}

// THE PRIMARY OWNER IS READ FROM ROWS, never from the role a request carries.
// While the primary account names nobody and two people hold the owner role,
// nobody is the primary owner and nobody replaces from outside; once one of
// the two is no longer active, the other is, and does.
func TestThePrimaryOwnerIsWhomThePrimaryAccountNames(t *testing.T) {
	e := boundaryCast(t)
	seedSelfAccount(t, e, "")
	_, err := transferClient(t, e, "primary-owner", auth.RoleOwner, "third", "client-owner")
	require.ErrorContains(t, err, "account_access_refused", "an owner-role person replaced an owner while nobody is the primary owner")
	state, err := hierarchyCall(t, e, "primary-owner", auth.RoleOwner, "third", nil)
	require.NoError(t, err, "cluster staff still read a client account's app list")
	require.Equal(t, false, state["seesPeople"])
	require.Equal(t, false, state["canReplaceOwner"])

	seedAuthorityFixture(t, e, conceptIdentityUser, "own2", map[string]any{"displayName": "own2", "primaryEmail": "own2@example.test", "role": "owner", "active": false})
	seedMembership(t, e, "acct-third", "member", "active")
	_, err = transferClient(t, e, "primary-owner", auth.RoleOwner, "third", "member")
	require.NoError(t, err, "the one active owner-role user is the primary owner when the primary account names nobody")
	require.Equal(t, "member", storedAccountOwner(t, e, "third"))
}

// An inactive previous owner is left out: no membership is written for them,
// nobody tells them, and the record says so.
func TestAPreviousOwnerWhoIsInactiveIsLeftOut(t *testing.T) {
	e := boundaryCast(t)
	since := time.Now().UTC()
	seedAuthorityFixture(t, e, conceptIdentityUser, "client-owner", map[string]any{
		"displayName": "client-owner", "primaryEmail": "client-owner@example.test", "role": "viewer", "active": false,
	})
	memberships := boundaryMembershipVersions(t, e, "acct-client", "client-owner")
	_, err := transferClient(t, e, "primary-owner", auth.RoleOwner, "client", "member")
	require.NoError(t, err)
	require.Equal(t, memberships, boundaryMembershipVersions(t, e, "acct-client", "client-owner"), "an inactive previous owner was given a place")
	require.Equal(t, auth.AccountRole(""), inAccountOf(t, e, "client", "client-owner"))

	notices := noticesOf(t, e)
	require.NotContains(t, notices, AccountNoticeOwnerReplacedPrevious, "an inactive previous owner was told")
	require.Len(t, notices, 1)
	facts := storedNoticeFacts(t, notices[AccountNoticeOwnerReplacedNew])
	require.False(t, facts.KeptAsDeveloper)
	require.Equal(t, "client-owner", facts.Previous.ID)
	audits := ownerChangeAudits(t, e, since)
	require.Len(t, audits, 1)
	require.Equal(t, "left out", audits[0].detail["previousOwnerKept"])
}

// A person whose stored role is scoped to another account is bound by that
// role to it and could not reach this one's rows, so they cannot be its owner,
// whoever names them. A role scoped to this account does not stop them.
func TestAMemberWhoseRoleBelongsToAnotherAccountCannotOwnThisOne(t *testing.T) {
	e := boundaryCast(t)
	installScopedRole(t, "other-staff", "other")
	seedAuthorityFixture(t, e, conceptIdentityUser, "member", map[string]any{
		"displayName": "member", "primaryEmail": "member@example.test", "role": "other-staff", "active": true,
	})
	require.Equal(t, auth.AccountViewer, inAccountOf(t, e, "client", "member"), "precondition: member is in client")
	versions := allRowVersions(t, e)
	for _, actor := range []struct {
		id   string
		role auth.Role
	}{{"primary-owner", auth.RoleOwner}, {"client-owner", clientOwnerRole}} {
		_, err := transferClient(t, e, actor.id, actor.role, "client", "member")
		require.ErrorContains(t, err, "this person's role belongs to another account", actor.id)
	}
	require.Equal(t, versions, allRowVersions(t, e))
	require.Equal(t, "client-owner", storedAccountOwner(t, e, "client"))

	installScopedRole(t, "client-staff", "client")
	seedAuthorityFixture(t, e, conceptIdentityUser, "member", map[string]any{
		"displayName": "member", "primaryEmail": "member@example.test", "role": "client-staff", "active": true,
	})
	_, err := transferClient(t, e, "primary-owner", auth.RoleOwner, "client", "member")
	require.NoError(t, err, "a role scoped to this account kept its holder from owning it")
	require.Equal(t, "member", storedAccountOwner(t, e, "client"))
}

// D12 and D15: handing over an account the primary owner stands in for is the
// same action. He stays as its Developer, is told nothing (he made the
// change), and the new owner's list names him.
func TestThePrimaryOwnerHandsOverAnAccountHeStandsIn(t *testing.T) {
	e := boundaryCast(t)
	since := time.Now().UTC()
	_, err := accessChange(t, e, "primary-owner", auth.RoleOwner, "other", map[string]any{"operation": "members", "userIds": []string{"member"}, "role": "viewer"})
	require.NoError(t, err)
	_, err = transferClient(t, e, "primary-owner", auth.RoleOwner, "other", "member")
	require.NoError(t, err)
	require.Equal(t, "member", storedAccountOwner(t, e, "other"))
	row := membershipRow(t, e, "acct-other", "primary-owner")
	require.Equal(t, "active", row["status"])
	require.Equal(t, "developer", row["organizationRole"])
	require.Equal(t, membershipOriginTransfer, row["origin"])
	require.Equal(t, auth.AccountDeveloper, inAccountOf(t, e, "other", "primary-owner"))

	notices := noticesOf(t, e)
	require.NotContains(t, notices, AccountNoticeOwnerReplacedPrevious, "the primary owner was told of a change he made")
	require.Len(t, notices, 1)
	told := notices[AccountNoticeOwnerReplacedNew]
	require.Equal(t, "member", told.Recipient)
	require.Equal(t, []NoticePerson{castPerson("primary-owner", auth.AccountDeveloper)}, storedNoticeFacts(t, told).PrimaryPeople)
	audits := ownerChangeAudits(t, e, since)
	require.Len(t, audits, 1)
	require.Equal(t, auditAccountOwnerReplaced, audits[0].payload["action"])
}

// Afterwards a departed previous owner can be deactivated, once they own no
// active account: the store's own check, unchanged, decides.
func TestADepartedPreviousOwnerCanBeDeactivated(t *testing.T) {
	e := boundaryCast(t)
	deactivate := func() error {
		t.Helper()
		row, found, err := authorityRow(context.Background(), e.database(), conceptIdentityUser, "client-owner")
		require.NoError(t, err)
		require.True(t, found)
		p := accountRowPayload(row)
		p["active"] = false
		row.Payload, err = json.Marshal(p)
		require.NoError(t, err)
		row.CreatedAt = time.Now().UTC().Add(time.Second)
		return newBunStore(e.database()).InsertMemoryNode(auth.ContextWithInternalOrigin(context.Background()), &row)
	}
	const owns = "transfer the person's active accounts before deactivating them"
	require.ErrorContains(t, deactivate(), owns)

	_, err := transferClient(t, e, "primary-owner", auth.RoleOwner, "client", "member")
	require.NoError(t, err)
	require.ErrorContains(t, deactivate(), owns, "client-owner still owns third")

	seedMembership(t, e, "acct-third", "member", "active")
	_, err = transferClient(t, e, "primary-owner", auth.RoleOwner, "third", "member")
	require.NoError(t, err)
	require.NoError(t, deactivate(), "a previous owner who owns no active account could not be deactivated")
}

// The change is made on one replica and the new owner is the owner on the
// other at their next request, read from rows: in account access and in the
// per-request answer every gate asks.
func TestTheNewOwnerIsTheOwnerOnAnotherReplica(t *testing.T) {
	a, b, _, _, _ := livenessEngines(t)
	t.Cleanup(a.cache.close)
	t.Cleanup(b.cache.close)
	seedHierarchy(t, a)
	seedBoundaryCast(t, a)

	state, err := hierarchyCall(t, b, "member", clientOwnerRole, "client", nil)
	require.ErrorContains(t, err, "account_access_refused", "precondition: a Viewer of client does not read its roster on B")
	require.Nil(t, state)
	require.Equal(t, auth.AccountViewer, b.clientAccountRoles(context.Background(), "member")["client"])

	_, err = transferClient(t, a, "primary-owner", auth.RoleOwner, "client", "member")
	require.NoError(t, err)

	state, err = hierarchyCall(t, b, "member", clientOwnerRole, "client", nil)
	require.NoError(t, err)
	require.Equal(t, "owner", state["actorRole"])
	require.Equal(t, true, state["canTransfer"])
	require.Equal(t, auth.AccountOwner, b.clientAccountRoles(context.Background(), "member")["client"])
	require.Equal(t, auth.AccountDeveloper, b.clientAccountRoles(context.Background(), "client-owner")["client"])
}

// The roster says who may change the owner, so the screen offers exactly
// what the engine accepts: the account's owner hands it on, the primary owner
// also replaces it and sees its people from outside, and anybody else neither.
func TestTheRosterSaysWhoMayChangeTheOwner(t *testing.T) {
	e := boundaryCast(t)
	for _, want := range []struct {
		actor                                         string
		role                                          auth.Role
		account                                       string
		canTransfer, canReplaceOwner, seesPeople, inn bool
	}{
		{"primary-owner", auth.RoleOwner, "client", true, true, true, true},
		{"primary-owner", auth.RoleOwner, "third", true, true, true, false},
		{"client-owner", clientOwnerRole, "client", true, false, true, true},
		{"own2", auth.RoleOwner, "client", false, false, false, false},
		{"dev", auth.RoleDeveloper, "client", false, false, false, false},
	} {
		state, err := hierarchyCall(t, e, want.actor, want.role, want.account, nil)
		require.NoError(t, err, "%s on %s", want.actor, want.account)
		require.Equal(t, want.canTransfer, state["canTransfer"], "%s on %s: canTransfer", want.actor, want.account)
		require.Equal(t, want.canReplaceOwner, state["canReplaceOwner"], "%s on %s: canReplaceOwner", want.actor, want.account)
		require.Equal(t, want.seesPeople, state["seesPeople"], "%s on %s: seesPeople", want.actor, want.account)
		require.Equal(t, want.inn, state["inAccount"], "%s on %s: inAccount", want.actor, want.account)
		if !want.seesPeople {
			requireNoPeople(t, state)
		}
	}
	// The primary account keeps its own transfer: its owner transfers it, and
	// there is no owner of it to replace.
	state, err := hierarchyCall(t, e, "primary-owner", auth.RoleOwner, "self", nil)
	require.NoError(t, err)
	require.Equal(t, true, state["canTransfer"])
	require.Equal(t, false, state["canReplaceOwner"])
}

// The preview reads the same state through the same rule and writes nothing;
// what it shows is what the change then writes.
func TestThePreviewWritesNothingAndShowsWhatTheChangeWrites(t *testing.T) {
	e := boundaryCast(t)
	since := time.Now().UTC()
	versions := allRowVersions(t, e)
	preview, err := e.PreviewAccountOwnerChange(rankActorCtx("primary-owner", auth.RoleOwner), "client", "member")
	require.NoError(t, err)
	require.True(t, preview.Allowed)
	require.Empty(t, preview.Refusal)
	require.Equal(t, versions, allRowVersions(t, e), "the preview wrote a row")
	require.Empty(t, storedNotices(t, e), "the preview wrote a notice")
	require.Empty(t, ownerChangeAudits(t, e, since))

	previewed := map[string]AccountNotice{}
	for _, n := range preview.Notices {
		previewed[n.Kind] = n
	}
	require.Len(t, previewed, 2)
	require.Equal(t, NoticePerson{ID: "client-owner", Name: "client-owner", Email: "client-owner@example.test"}, previewed[AccountNoticeOwnerReplacedPrevious].Recipient)
	require.Equal(t, NoticePerson{ID: "member", Name: "member", Email: "member@example.test"}, previewed[AccountNoticeOwnerReplacedNew].Recipient)

	_, err = transferClient(t, e, "primary-owner", auth.RoleOwner, "client", "member")
	require.NoError(t, err)
	stored := noticesOf(t, e)
	require.Len(t, stored, len(previewed))
	for kind, n := range previewed {
		row, ok := stored[kind]
		require.True(t, ok, "the preview showed a %s notice the change did not write", kind)
		require.Equal(t, n.Recipient.ID, row.Recipient, kind)
		require.Equal(t, n.AccountID, row.Account, kind)
		written := storedNoticeFacts(t, row)
		shown := n.Facts
		require.False(t, shown.At.IsZero(), "the preview's notice says when")
		written.At, shown.At = time.Time{}, time.Time{}
		require.Equal(t, written, shown, "%s: the preview's facts are not what the change wrote", kind)
	}
}

// The preview refuses what the change refuses, in the change's words, and
// shows no notice then. Somebody who may not change the owner is not answered
// at all, nor is the cluster acting for itself.
func TestThePreviewRefusesWhatTheChangeRefuses(t *testing.T) {
	e := boundaryCast(t)
	placeStaff(t, e, "client", "dev", auth.AccountDeveloper)
	installScopedRole(t, "other-staff", "other")
	seedPrincipal(t, e, "scoped", auth.Role("other-staff"))
	seedMembership(t, e, "acct-client", "scoped", "active")
	for target, refusal := range map[string]string{
		"stranger": "choose an active member of this account",
		"dev":      "a client account's owner cannot be on the cluster's own staff",
		"scoped":   "this person's role belongs to another account",
	} {
		preview, err := e.PreviewAccountOwnerChange(rankActorCtx("primary-owner", auth.RoleOwner), "client", target)
		require.NoError(t, err, target)
		require.False(t, preview.Allowed, target)
		require.Contains(t, preview.Refusal, refusal, target)
		require.Empty(t, preview.Notices, target)
		_, err = transferClient(t, e, "primary-owner", auth.RoleOwner, "client", target)
		require.Error(t, err, target)
		require.Contains(t, err.Error(), preview.Refusal, "%s: the change refused in other words", target)
	}

	for name, ctx := range map[string]context.Context{
		"a second owner-role person": rankActorCtx("own2", auth.RoleOwner),
		"a client's Viewer":          rankActorCtx("developer-a", clientOwnerRole),
		"the cluster acting":         auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "system:account-access", Role: auth.RoleOwner, Synthetic: true}),
		"the operator credential":    rankActorCtx("cluster:operator", auth.RoleOwner),
	} {
		preview, err := e.PreviewAccountOwnerChange(ctx, "client", "member")
		require.Error(t, err, "%s was answered", name)
		require.Empty(t, preview.Notices, name)
	}
	_, err := e.PreviewAccountOwnerChange(rankActorCtx("primary-owner", auth.RoleOwner), "self", "member")
	require.ErrorContains(t, err, "account_owner_change_preview_refused", "the primary account's own transfer has no preview")
}
