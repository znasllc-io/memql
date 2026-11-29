package memql

// THE ENGINE'S GRANT SOURCE (app access grants record, section 1; epic
// memql#5296).
//
// component/auth declares what a grant resolver IS (grant_resolver.go); this
// file is the one that reads the rows. It is the grant-shaped twin of
// rbac_catalog.go with one deliberate difference: NOTHING IS CACHED. The role
// catalog is loaded once and reloaded on its events because every request
// reads it; grants are read PER REQUEST, memoised on the context for that
// request alone, and forgotten (D9). So there is no snapshot to go stale, no
// cross-node reload to wire, and a grant written on one replica is honoured on
// every other at the next request because every request reads the rows.
//
// # Under the engine's own identity
//
// The rows are read with bun directly, as the catalog's are, and not through
// the admin-floored DSL reads: a user-role actor has to be served THEIR OWN
// deny, and a read floored at admin could not do that. This is an
// authorization read (staged-data: MUST-NOT-GATE, for the membership reads'
// reason -- hiding a row here removes a decision somebody made, and a hidden
// deny fails OPEN).

import (
	"context"
	"strings"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// conceptRbacGrant is the canonical concept id of the grant rows.
const conceptRbacGrant = "v1:rbac:grant"

// graphGrantSource implements auth.GrantSource over v1:rbac:grant rows.
type graphGrantSource struct{ engine *MemQLEngine }

func (s graphGrantSource) ActiveGrantsForUser(ctx context.Context, userId string) ([]auth.Grant, error) {
	return s.engine.grantsForSubjects(ctx, auth.SubjectKindUser, conceptIdentityUser, []string{userId})
}

func (s graphGrantSource) ActiveGrantsForGroups(ctx context.Context, groupIds []string) ([]auth.Grant, error) {
	return s.engine.grantsForSubjects(ctx, auth.SubjectKindGroup, conceptIdentityGroup, groupIds)
}

// The engine's source answers which groups bind a subject, so the resolver's
// one group read asks it. A rename of the method below would silently turn the
// rule off (the interface is optional); this line makes it a build error.
var _ auth.GroupBindingSource = graphGrantSource{}

// GroupsBinding implements auth.GroupBindingSource: of a subject's groups, the
// ones whose grants take part in a decision about the cluster.
//
// A CLIENT ACCOUNT'S GROUP BINDS A PRIMARY PERSON ONLY IN A DECISION ABOUT THAT
// ACCOUNT (client approval design, "Decisions made while building"). For a
// decision about the cluster, when the person is primary staff (a cluster
// operator: unscoped, admin rank or above), every group tied to a client
// account -- its accountId is neither empty nor `self`, whatever the group's
// kind -- is left out, for an allow as for a deny. Client approval puts
// primary people in clients' groups as a matter of course: the account admits
// them, the primary owner stands in for an account staff create, the one-time
// pass records who already works there. A group grant replaces the role's
// answer for every member, so without this a client's `deny` on its own group
// would bar the cluster owner from an app on the whole cluster, and its
// `allow` would hand a primary admin an app their role does not hold.
//
// NOT ASKED FOR A DECISION ABOUT AN ACCOUNT. organizationCapabilityDecision
// narrows its subject to the groups of the one account it decides for and
// names that account on it (auth.Subject.Account); auth.readGrants then binds
// every group the subject carries. So inside the account the client's group
// binds a primary person as it binds the client's own people: a deny there
// keeps them out of that organization's data
// (app's TestScopedEmailStatisticsThroughWireHonorsOrganizationDenials), and a
// decision about another account never carries the group. One decision about
// an account is not made there: integrations/groups'
// requireOrganizationCapability judges a cluster operator's management of an
// account's groups with their whole subject, as a question about the cluster,
// so this rule leaves a client's group out of it and its grants on `group` do
// not bind the primary staff in it. That is left for a decision; no test pins
// it.
//
// WHAT IS LEFT ALONE. Anybody who is not primary staff, a custom group tied to
// no account, and a group of the primary account answer exactly as before.
// Only GRANTS are narrowed: the person's memberships are untouched, so what a
// client shares with its group (a machine, a Library file) still reaches a
// primary person the account placed in it.
//
// WHOSE ROLE, AND WHAT IT COSTS. This is asked on every request that resolves
// a capability for the cluster, and most people with groups are a client's
// own, so the ordinary case reads nothing: a subject's role is the person's
// own unless the subject is Unranked, and it answers. An Unranked subject
// carries a stand-in (borrowed authority runs as writer), which would call the
// cluster owner a client's person; for it the role the person's row stores
// decides, read once per request, and only after the groups' accounts (which
// the request has already resolved) show a client account's group to leave
// out. The resolver consults no grants for an Unranked subject today
// (auth.DecideFor answers from the role alone), so no gate reaches that read;
// it is here so that whoever asks about such a subject is not answered from
// the stand-in. A subject that is not Unranked and still carries a role below
// the person's own (restored work with no recorded grant runs as writer) is
// judged by the role it carries, so a client's group binds it as before this
// rule.
//
// A FAILED READ LEAVES THE GROUPS AS THEY WERE, and is noted for a reader that
// would rather refuse. Leaving groups out on a failure would take their
// group's apps from a client's own people whenever the database blinked.
// Leaving them in is the answer before this rule.
//
// Regressions: client_group_grants_db_test.go (two engines), and for the
// resolver's half component/auth
// TestAGroupThatDoesNotBindASubjectDecidesNothingForThem and
// TestADecisionAboutAnAccountBindsEveryGroupItCarries.
func (s graphGrantSource) GroupsBinding(ctx context.Context, subject auth.Subject) []string {
	e := s.engine
	groupIds := subject.GroupIds
	userId := strings.TrimSpace(subject.UserId)
	if e == nil || userId == "" || len(groupIds) == 0 {
		return groupIds
	}
	if !subject.Unranked && !auth.IsClusterOperator(subject.Role) {
		return groupIds
	}
	// Each group's account, from the membership resolution the request has
	// already made for this person (the memo): the subject's groups came from
	// it. A group it does not list is left in.
	accounts := e.membershipsFor(ctx, userId).groupAccounts
	binding := make([]string, 0, len(groupIds))
	for _, group := range groupIds {
		if account := accounts[BareShortId(group)]; account != "" && account != "self" {
			continue
		}
		binding = append(binding, group)
	}
	if len(binding) == len(groupIds) {
		// No client account's group among them: nothing to leave out, and no
		// role worth reading.
		return groupIds
	}
	if subject.Unranked {
		staff, err := e.storedPrimaryStaff(ctx, userId)
		if err != nil {
			auth.NoteReadFailure(ctx, err)
			return groupIds
		}
		if !staff {
			return groupIds
		}
	}
	return binding
}

// storedPrimaryStaff reports whether the person's own row says primary staff:
// an active user whose stored role is unscoped and at admin rank or above. Once
// per request per person when the account scope memo is installed, and correct
// without it (the memo is a cost measure, membershipsFor's rule).
func (e *MemQLEngine) storedPrimaryStaff(ctx context.Context, userId string) (bool, error) {
	memo, _ := ctx.Value(accountScopeMemoKey{}).(*accountScopeMemo)
	if memo == nil {
		return e.readStoredPrimaryStaff(ctx, userId)
	}
	entry := memo.primaryStaffEntry(BareShortId(userId))
	entry.once.Do(func() { entry.staff, entry.err = e.readStoredPrimaryStaff(ctx, userId) })
	return entry.staff, entry.err
}

// readStoredPrimaryStaff is the read behind storedPrimaryStaff. It judges the
// newest user row with activeAuthorityUser and the stored role string, the
// evidence inAccount and clientAccountRoles judge, so the three cannot
// disagree about who is primary staff. authorityRow records the staged-data
// verdict: authorization evidence is never gated.
func (e *MemQLEngine) readStoredPrimaryStaff(ctx context.Context, userId string) (bool, error) {
	db := e.database()
	if db == nil {
		return false, errNoDatabaseForCatalog
	}
	user, found, err := authorityRow(ctx, db, conceptIdentityUser, userId)
	if err != nil || !found {
		return false, err
	}
	p := accountRowPayload(user)
	return activeAuthorityUser(p) && auth.IsClusterOperator(auth.Role(stringFromAny(p["role"]))), nil
}

// graphMembershipSource implements auth.MembershipSource over the memoised
// membership resolution the account scope already performs, so the data-plane
// gate and the groups guard -- which build their subject through
// auth.SubjectFromContext -- read the same memo the engine's own gates do.
type graphMembershipSource struct{ engine *MemQLEngine }

func (s graphMembershipSource) ActiveGroupIdsForUser(ctx context.Context, userId string) []string {
	return s.engine.membershipsFor(ctx, userId).groupIds
}

// InstallGrantResolution installs this engine as the cluster's grant and
// membership source. Called from StartCapabilityCatalog at engine start, and
// explicitly by the database-gated tests, whose engines never Start.
func (e *MemQLEngine) InstallGrantResolution() {
	if e == nil {
		return
	}
	auth.SetGrantSource(graphGrantSource{engine: e})
	auth.SetMembershipSource(graphMembershipSource{engine: e})
}

// subjectFor builds the capability subject for the caller on ctx: role and id
// off the AccessContext, groups from the memoised membership resolution.
//
// Engine-side rather than through auth.SubjectFromContext so the
// requires-capability gates answer from THIS engine's memo whether or not a
// membership source has been installed -- an engine that has not Started, or
// a test engine, still resolves its own memberships.
func (e *MemQLEngine) subjectFor(ctx context.Context) (auth.Subject, bool) {
	ac, ok := auth.AccessFromContext(ctx)
	if !ok {
		return auth.Subject{}, false
	}
	s := auth.Subject{
		Role:     auth.Role(strings.ToLower(strings.TrimSpace(string(ac.Role)))),
		UserId:   strings.TrimSpace(ac.UserId),
		Unranked: ac.Unranked,
	}
	if s.Unranked || s.UserId == "" || ac.IsAnonymousActor() || ac.IsConnector() {
		return s, true
	}
	s.GroupIds = e.membershipsFor(ctx, s.UserId).groupIds
	return s, true
}

// staged-data: MUST-NOT-GATE -- an AUTHORIZATION read, the membership reads'
// verdict for the same reason: a staged grant hidden here removes a decision
// somebody made, which presents as "the app I was given is not there" and
// reads as a grant problem rather than a staging one -- and a hidden DENY
// fails OPEN, admitting the person it was written to bar.
//
// grantsForSubjects reads the newest version of every grant naming any of the
// subjects, in either spelling of their ids.
//
// The WHERE is on id-derived fields only (subjectKind and subjectId are part
// of the derived row id and cannot change across versions), so the
// `DISTINCT ON (id)` collapse still picks the newest version of each row.
// `active` is NOT in the WHERE for exactly that reason: an older active
// version must not be selected over a newer inactive one. It rides out on the
// Grant as Inactive and the resolver decides what it means.
func (e *MemQLEngine) grantsForSubjects(ctx context.Context, kind, subjectConcept string, ids []string) ([]auth.Grant, error) {
	db := e.database()
	if db == nil {
		return nil, errNoDatabaseForCatalog
	}
	spellings := make([]string, 0, len(ids))
	seen := map[string]struct{}{}
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		if _, dup := seen[v]; dup {
			return
		}
		seen[v] = struct{}{}
		spellings = append(spellings, v)
	}
	for _, id := range ids {
		add(id)
		if bare := BareShortId(id); bare != "" {
			add(bare)
			add(subjectConcept + ":" + bare)
		}
	}
	if len(spellings) == 0 {
		return nil, nil
	}
	var nodes []memorynodes.MemoryNode
	if err := db.NewSelect().
		Model(&nodes).
		DistinctOn("id").
		Where("concept = ?", conceptRbacGrant).
		Where("payload->>'subjectKind' = ?", kind).
		Where("payload->>'subjectId' IN (?)", bun.In(spellings)).
		OrderExpr(`id ASC, "createdAt" DESC`).
		Scan(ctx); err != nil {
		return nil, err
	}
	out := make([]auth.Grant, 0, len(nodes))
	for i := range nodes {
		payload := rankRowPayload(nodes[i])
		if payload == nil {
			continue
		}
		g := auth.Grant{
			Verb:     strings.TrimSpace(stringFromAny(payload["verb"])),
			Resource: strings.TrimSpace(stringFromAny(payload["resourceType"])),
			// EFFECT DEFAULTS ALLOW, matching the catalog reader: only the
			// literal "deny" narrows.
			Effect: auth.GrantAllow,
			// Bare, the spelling the row stores and every client speaks: a
			// decision names the group that answered with it (provenance only).
			SubjectId: BareShortId(strings.TrimSpace(stringFromAny(payload["subjectId"]))),
		}
		if strings.TrimSpace(stringFromAny(payload["effect"])) == auth.GrantDeny {
			g.Effect = auth.GrantDeny
		}
		if v, present := payload["active"].(bool); present && !v {
			g.Inactive = true
		}
		if g.Verb == "" || g.Resource == "" {
			continue
		}
		out = append(out, g)
	}
	return out, nil
}

// Role-test issuance must distinguish a failed membership read from no groups.
// Include memberships to archived groups too: over-refusing a test is safer
// than losing a deny while deciding whether to issue another identity.
func (s graphMembershipSource) ActiveGroupIdsForUserChecked(ctx context.Context, userId string) ([]string, error) {
	db := s.engine.database()
	if db == nil {
		return nil, errNoDatabaseForCatalog
	}
	return activeGroupIdsForUserChecked(ctx, db, userId)
}
