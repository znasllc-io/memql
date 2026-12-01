package auth

// THE ACTOR-SHAPED CAPABILITY RESOLVER (app access grants record, section 1;
// epic memql#5295).
//
// Capable(role, verb, resource) answered a question about a ROLE. This file
// answers the one every gate actually asks -- may THIS ACTOR do verb on
// resource -- and it is the only such function: the seven call sites that used
// to ask the role-shaped question ask this one now, and the role-shaped
// function is gone (memql#5296).
//
// # The rule
//
//  1. Start from the role catalog: does the actor's role hold (verb, resource),
//     with the catalog's own deny-wins rule inside that level.
//  2. Overlay the actor's active GROUP grants. Any active group grant on the
//     pair replaces the role's answer; if the actor's groups disagree, deny
//     wins within the level, since no group is more specific than another.
//     In a decision about the cluster (Subject.Account empty) only the groups
//     that BIND the actor take part (GroupBindingSource): a client account's
//     group does not follow primary staff outside that account, so there its
//     grants decide nothing for them, allow and deny alike. A decision about
//     an account carries that account's groups, and all of them take part.
//  3. Overlay the actor's own USER grants. An active user grant replaces
//     whatever the previous levels said.
//
// Most specific wins ACROSS levels, deny wins WITHIN a level (decisions D1,
// D2). The alternative -- deny anywhere wins -- was rejected because it makes
// "give this one person access" fail silently whenever any group they are in
// says no.
//
// # Who is a subject
//
// A PRINCIPAL: a person holding a rung on the role ladder. MaintenanceActor,
// the seed materializer, an automation's system actor and borrowed authority
// (ContextWithUserActor) are not principals -- they carry
// AccessContext.Unranked, the rank rules do not govern them (memql#4832, D4),
// and neither do grants. A deny naming the person a worker borrows must not
// stop the worker's own write on that person's behalf. An Unranked subject
// resolves exactly as the role catalog alone answers, and costs no read.
//
// # Why the package holds the source rather than taking it as a parameter
//
// The same argument capability_catalog.go makes for the catalog: the gates are
// free functions called across four modules, and a half-threaded resolver --
// some sites reading rows, some not -- would have two opinions about one
// caller on one request. component/memql installs a graph-backed GrantSource
// at engine start and a MembershipSource beside it; before that, or on a node
// with no database, CapableFor is the catalog's answer and nothing else.
//
// # Cost (D9)
//
// Grants are read PER REQUEST and memoised on the context, beside the account
// scope. No new cache and no cross-node reload: a grant written on one replica
// is honoured on every other at the next request, because every request reads
// the rows. ContextWithGrantMemo installs the memo; component/memql does so at
// its execute entry, so two gates on one request cost one read of each level.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// The two subject kinds a grant may name. A ROLE IS NEVER A SUBJECT: a role's
// abilities are edited on the role, and putting them in two places is how
// they drift.
const (
	SubjectKindUser  = "user"
	SubjectKindGroup = "group"
)

// The two effects. Both are legal at every level (D1).
const (
	GrantAllow = "allow"
	GrantDeny  = "deny"
)

// Subject is the actor a capability question is asked about.
//
// Role and UserId come off the verified AccessContext; GroupIds are the
// actor's ACTIVE memberships, resolved by the installed MembershipSource and
// memoised by the engine per request. Unranked marks a non-principal, whose
// grants are not consulted -- see the header.
//
// Account says WHAT THE DECISION IS ABOUT: the bare id of one account, or
// empty for a decision about the cluster. It is set only where a subject is
// narrowed to that account's groups (and the groups of no account) in the
// same step: component/memql's organizationCapabilityDecision, the engine's
// decision for one organization, and integrations/groups'
// requireOrganizationCapability, who may manage an account's groups. Nothing a
// request carries sets it. It changes one thing here: which groups bind is
// asked only for a decision about the cluster (GroupBindingSource).
type Subject struct {
	Role     Role
	UserId   string
	GroupIds []string
	Unranked bool
	Account  string
}

// Grant is one v1:rbac:grant row as the resolver sees it: the pair it names
// and its effect. Inactive carries the row's lifecycle flag so that ONE place
// -- this resolver -- decides that an inactive grant decides nothing; a source
// reports the row and does not editorialise.
//
// SubjectId is the user or group the row names, as the source read it. It
// decides nothing: it is how a Decision says WHICH group answered, which an
// operator reading somebody's access needs ("from the group Acme") and the
// level alone cannot say once a person is in more than one group. A source
// that leaves it empty costs the decision its SourceId and nothing else.
type Grant struct {
	Verb      string
	Resource  string
	Effect    string
	Inactive  bool
	SubjectId string
}

// GrantSource reads a subject's grants. Implemented by component/memql over
// the v1:rbac:grant rows (newest version per id), installed at engine start.
//
// Both methods are keyed by the subject's ids in whichever spelling the caller
// holds; the implementation matches bare and canonical alike, because an
// AccessContext.UserId arrives in both forms.
type GrantSource interface {
	// ActiveGrantsForUser returns the grants whose subject is this user.
	ActiveGrantsForUser(ctx context.Context, userId string) ([]Grant, error)
	// ActiveGrantsForGroups returns the grants whose subject is any of these
	// groups. Called only for a subject with at least one group.
	ActiveGrantsForGroups(ctx context.Context, groupIds []string) ([]Grant, error)
}

// GroupBindingSource is an OPTIONAL answer a GrantSource gives: which of a
// subject's groups bind them in a decision ABOUT THE CLUSTER, that is, whose
// grants take part in the group level of that decision.
//
// WHY THE QUESTION EXISTS. A group grant replaces the role's answer for every
// member of the group. That is right for a group whose members are its own
// people, and wrong OUTSIDE THE ACCOUNT for a CLIENT ACCOUNT'S group that
// holds somebody from the primary side: placing the cluster owner or a primary
// developer in a client's account (the account admits them, the primary owner
// stands in for it, a one-time pass records who already works there) must not
// change what they may do anywhere else. Without this a client's `deny` on its
// own group bars the cluster owner from an app on the whole cluster the moment
// he is placed in it, and its `allow` hands a primary admin an app their role
// does not hold. The grant writer's rank rule cannot prevent either: it is
// asked when the grant is written, and the membership can come afterwards.
//
// WHY ONLY FOR THE CLUSTER. Inside its account the group is the client's own
// instrument: a deny on it is how a client keeps a person, primary staff
// included, out of its organization's data, and that control stays. A decision
// about an account says so on its subject (Subject.Account) and carries the
// groups of that account only, so readGrants does not ask and all of them
// bind.
//
// WHY HERE. Subjects are built in several places (SubjectFromContext, the
// engine's own gates, a read about a named person), and every one of them
// reaches its group grants through readGrants. Asking there gives every gate
// that decides for the cluster one answer; the one reader of group grants
// outside readGrants, role testing's start gate, asks through the same
// function (BindingGroups). Narrowing the memberships
// themselves would not do: a person's group ids also decide what is SHARED
// with them (a machine, a Library file), and those are not grants.
//
// WHY THE SOURCE ANSWERS, AND WHY IT IS HANDED THE SUBJECT. The rule needs
// facts this package cannot read: the account each group is tied to and, for a
// subject whose role is a stand-in (Unranked), the role the person's row
// stores. The source reads rows; this package only asks. The whole subject
// goes with the question so that a role which is the person's own answers
// without a read: this is asked on every request that resolves a capability.
// A source that does not implement the interface binds every group, which is
// the rule before this one and what every test double gets.
//
// The answer is a subset of subject.GroupIds in the spelling given. A source
// that cannot read what it needs returns them unchanged and notes the failure
// (NoteReadFailure): a failed read must never turn into "no groups", which
// would take their group's apps from every client's people.
type GroupBindingSource interface {
	GroupsBinding(ctx context.Context, subject Subject) []string
}

// MembershipSource answers a person's ACTIVE group ids. Implemented by
// component/memql over v1:identity:groupMembership, memoised per request on
// the same holder the account scope uses, so a request costs one membership
// read whichever gates it passes.
type MembershipSource interface {
	ActiveGroupIdsForUser(ctx context.Context, userId string) []string
}

var (
	installedGrantSource      atomic.Pointer[GrantSource]
	installedMembershipSource atomic.Pointer[MembershipSource]
)

// SetGrantSource installs (or, with nil, clears) the cluster's grant source.
// Called by the engine at start; clearing is for tests.
func SetGrantSource(s GrantSource) {
	if s == nil {
		installedGrantSource.Store(nil)
		return
	}
	installedGrantSource.Store(&s)
}

// InstalledGrantSource returns the installed source, or nil.
func InstalledGrantSource() GrantSource {
	if p := installedGrantSource.Load(); p != nil {
		return *p
	}
	return nil
}

// SetMembershipSource installs (or, with nil, clears) the membership source.
func SetMembershipSource(s MembershipSource) {
	if s == nil {
		installedMembershipSource.Store(nil)
		return
	}
	installedMembershipSource.Store(&s)
}

// InstalledMembershipSource returns the installed source, or nil.
func InstalledMembershipSource() MembershipSource {
	if p := installedMembershipSource.Load(); p != nil {
		return *p
	}
	return nil
}

// SubjectFromContext builds the subject for the VERIFIED caller on ctx: role
// and user id off the AccessContext, group ids from the installed membership
// source. Nothing a request could forge reaches it.
//
// The bool is "there is a caller at all". An anonymous or connector actor is a
// caller with no groups: neither is a person, so neither is a member of
// anything, and asking the source for `anonymous` would be a read for a row
// that cannot exist.
func SubjectFromContext(ctx context.Context) (Subject, bool) {
	ac, ok := AccessFromContext(ctx)
	if !ok {
		return Subject{}, false
	}
	s := Subject{
		// LOWERCASED, the principalOf discipline: AccessContext.Role is
		// stamped straight off the user row without folding case, and an
		// unfolded value ranks 0 and holds nothing.
		Role:     Role(normalizeSlug(string(ac.Role))),
		UserId:   strings.TrimSpace(ac.UserId),
		Unranked: ac.Unranked,
	}
	if s.Unranked || s.UserId == "" || ac.IsAnonymousActor() || ac.IsConnector() {
		return s, true
	}
	if ms := InstalledMembershipSource(); ms != nil {
		s.GroupIds = ms.ActiveGroupIdsForUser(ctx, s.UserId)
	}
	return s, true
}

// The three levels a decision can come from -- the PROVENANCE the effective
// read reports beside every answer, so a person can be told "inherited from
// your role", "allowed by a group you are in" or "denied for you" rather than
// only yes or no (record section 3, "Reads"; epic memql#5298).
const (
	SourceRole  = "role"
	SourceGroup = "group"
	SourceUser  = "user"
)

// Decision is one resolved (verb, resource) answer with where it came from.
//
// Source names the MOST SPECIFIC level that spoke. A pair no grant names is
// the role's answer whichever way it points -- "your role does not hold this"
// is as much a role-level fact as "your role holds this".
//
// SourceId names WHO spoke at that level: the subject's role slug for the
// role level, the id of the group whose grant decided for the group level
// (the denying group when the subject's groups disagree, since deny wins
// there), the subject's own id for the user level. Empty when the source
// could not say -- a GrantSource that reports no SubjectId.
//
// Barred reports that a limit on the subject's ROLE refused the pair before
// any level was consulted (ScopedRoleMayUse): an organization role on a
// cluster surface, or Fleet below the roles that may manage it. Held is then
// false whatever any grant says, and no grant can lift it -- which is a
// different answer to give a person than "nothing grants it".
type Decision struct {
	Verb     string
	Resource string
	Held     bool
	Source   string
	SourceId string
	Barred   bool
}

// CapableFor is THE capability decision: may this subject do verb on
// resource? Every enforcement site on the request path -- the requires-
// capability gates, the data-plane gate, the groups guard -- resolves through
// this function, so there is exactly one definition of the rule in the header.
func CapableFor(ctx context.Context, subject Subject, verb, resource string) bool {
	return DecideFor(ctx, subject, verb, resource).Held
}

// DecideFor is CapableFor with its provenance: the same rule, reporting which
// level answered. CapableFor is this function's Held field and nothing else,
// so the gates and the effective read cannot disagree about one caller.
func DecideFor(ctx context.Context, subject Subject, verb, resource string) Decision {
	role := Role(normalizeSlug(string(subject.Role)))
	if !ScopedRoleMayUse(subject.Role, resource) {
		return Decision{Verb: verb, Resource: resource, Source: SourceRole, SourceId: string(role), Barred: true}
	}
	d := Decision{
		Verb:     verb,
		Resource: resource,
		Held:     roleHasCapability(role, verb, resource),
		Source:   SourceRole,
		SourceId: string(role),
	}
	if subject.Unranked {
		return d
	}
	src := InstalledGrantSource()
	if src == nil {
		return d
	}
	userGrants, groupGrants := grantsFor(ctx, src, subject)
	return decideOver(d, subject.UserId, userGrants, groupGrants)
}

// decideOver folds the two grant levels over a role-level answer, naming the
// group or person that decided. A user grant that reports no SubjectId is
// still the subject's own, so the subject's id stands in for it.
func decideOver(d Decision, userId string, userGrants, groupGrants []Grant) Decision {
	if v, decided, by := overlay(groupGrants, d.Verb, d.Resource); decided {
		d.Held, d.Source, d.SourceId = v, SourceGroup, by
	}
	if v, decided, by := overlay(userGrants, d.Verb, d.Resource); decided {
		if by == "" {
			by = strings.TrimSpace(userId)
		}
		d.Held, d.Source, d.SourceId = v, SourceUser, by
	}
	return d
}

// EffectiveCapabilities is the caller's whole resolved set: one Decision per
// (verb, resource) pair the cluster knows about, with provenance.
//
// THE UNIVERSE IS "the pairs any role holds, plus the pairs this subject's own
// grants name". The first half is what a screen has columns for -- a resource
// exists by being seeded on at least one role (record section 2) -- and the
// second half is what keeps a deny visible: a person barred from a resource
// their role never held would otherwise see no row for it, and a bar nobody
// can see is a bar nobody can lift. Pairs are sorted by resource then verb so
// two reads of one caller render identically.
//
// ONE READ OF EACH GRANT LEVEL, through the same memo CapableFor uses. The set
// is meant to be read once per sign-in by every signed-in person, so the cost
// of resolving it is the cost of one capability question.
func EffectiveCapabilities(ctx context.Context, subject Subject) []Decision {
	role := Role(normalizeSlug(string(subject.Role)))
	universe := map[VerbResource]struct{}{}
	for _, vr := range catalogUniverse(role) {
		universe[vr] = struct{}{}
	}
	var userGrants, groupGrants []Grant
	if src := InstalledGrantSource(); src != nil && !subject.Unranked {
		userGrants, groupGrants = grantsFor(ctx, src, subject)
		for _, g := range append(append([]Grant(nil), userGrants...), groupGrants...) {
			if g.Inactive || g.Verb == "" || g.Resource == "" {
				continue
			}
			universe[VerbResource{Verb: g.Verb, Resource: g.Resource}] = struct{}{}
		}
	}
	pairs := make([]VerbResource, 0, len(universe))
	for vr := range universe {
		pairs = append(pairs, vr)
	}
	sort.Slice(pairs, func(a, b int) bool {
		if pairs[a].Resource != pairs[b].Resource {
			return pairs[a].Resource < pairs[b].Resource
		}
		return pairs[a].Verb < pairs[b].Verb
	})
	out := make([]Decision, 0, len(pairs))
	for _, vr := range pairs {
		d := Decision{
			Verb:     vr.Verb,
			Resource: vr.Resource,
			Held:     roleHasCapability(role, vr.Verb, vr.Resource),
			Source:   SourceRole,
			SourceId: string(role),
		}
		if !subject.Unranked {
			d = decideOver(d, subject.UserId, userGrants, groupGrants)
		}
		if !ScopedRoleMayUse(subject.Role, vr.Resource) {
			d.Held = false
			d.Source = SourceRole
			d.SourceId = string(role)
			d.Barred = true
		}
		out = append(out, d)
	}
	return out
}

// catalogUniverse lists every (verb, resource) pair any role holds: from the
// installed catalog when it can enumerate its slugs, and from the compiled
// mirror otherwise -- the same two answers roleHasCapability gives, in the
// same order of precedence. The subject's OWN role's grants are always in it,
// so a catalog that cannot enumerate still yields the pairs the person holds.
func catalogUniverse(role Role) []VerbResource {
	seen := map[VerbResource]struct{}{}
	if cat := InstalledCapabilityCatalog(); cat != nil {
		for _, vr := range cat.Grants(normalizeSlug(string(role))) {
			if vr.Verb != "" && vr.Resource != "" {
				seen[vr] = struct{}{}
			}
		}
		if lister, ok := cat.(interface{ Slugs() []string }); ok {
			for _, slug := range lister.Slugs() {
				for _, vr := range cat.Grants(slug) {
					if vr.Verb != "" && vr.Resource != "" {
						seen[vr] = struct{}{}
					}
				}
			}
		}
	} else {
		for _, set := range capabilitySets {
			for vr := range set {
				seen[VerbResource{Verb: vr.verb, Resource: vr.resource}] = struct{}{}
			}
		}
	}
	out := make([]VerbResource, 0, len(seen))
	for vr := range seen {
		out = append(out, vr)
	}
	return out
}

// overlay folds one level's grants over one pair: deny wins within the level,
// an allow decides otherwise, and a level with nothing to say leaves the
// previous answer standing. Inactive rows decide nothing.
//
// `by` is the subject of a grant carrying the deciding effect -- a deny when
// any denies, an allow otherwise -- the lowest id when several do, so two
// reads of one subject name the same group. It is provenance only: which
// grant is named never changes the answer.
func overlay(grants []Grant, verb, resource string) (held bool, decided bool, by string) {
	sawAllow, sawDeny := false, false
	allowBy, denyBy := "", ""
	lowest := func(current, next string) string {
		next = strings.TrimSpace(next)
		if current == "" || (next != "" && next < current) {
			return next
		}
		return current
	}
	for _, g := range grants {
		if g.Inactive || g.Verb != verb || g.Resource != resource {
			continue
		}
		switch g.Effect {
		case GrantDeny:
			sawDeny = true
			denyBy = lowest(denyBy, g.SubjectId)
		case GrantAllow:
			sawAllow = true
			allowBy = lowest(allowBy, g.SubjectId)
		}
	}
	if sawDeny {
		return false, true, denyBy
	}
	if sawAllow {
		return true, true, allowBy
	}
	return false, false, ""
}

// grantsFor reads both levels for a subject, through the request memo when
// one is installed.
//
// A READ ERROR LEAVES THE CATALOG ANSWER STANDING. The alternative -- refuse
// everything when the rows cannot be read -- takes every person's access away
// because the database blinked, mid request, on one replica, which is the
// failure rbac_catalog.go's header argues against for roles. The request that
// blinked here fails on its own read a moment later anyway. The error is
// noted for whoever installed a ReadFailures to hear it, and for nobody else.
func grantsFor(ctx context.Context, src GrantSource, subject Subject) (user, group []Grant) {
	memo, _ := ctx.Value(grantMemoKey{}).(*grantMemo)
	if memo == nil {
		return readGrants(ctx, src, subject)
	}
	entry := memo.entryFor(subject)
	entry.once.Do(func() { entry.user, entry.group = readGrants(ctx, src, subject) })
	return entry.user, entry.group
}

func readGrants(ctx context.Context, src GrantSource, subject Subject) (user, group []Grant) {
	if u, err := src.ActiveGrantsForUser(ctx, subject.UserId); err == nil {
		user = u
	} else {
		NoteReadFailure(ctx, err)
	}
	groups := BindingGroups(ctx, src, subject)
	if len(groups) > 0 {
		if g, err := src.ActiveGrantsForGroups(ctx, groups); err == nil {
			group = g
		} else {
			NoteReadFailure(ctx, err)
		}
	}
	return user, group
}

// BindingGroups is the subject's groups whose grants take part in its
// decision, the question readGrants asks before it reads a group grant. Which
// of the subject's groups bind is a question about the CLUSTER
// (GroupBindingSource says why), so for a decision that names no account the
// source answers it; a decision about an account carries that account's
// groups, and every one of them binds. A source that does not answer binds
// every group.
//
// Exported for the one reader of group grants outside the resolver, role
// testing's start gate (component/identity/roletest), which reads them itself
// because a read the resolver tolerates must refuse there. Asking this
// function keeps the two from disagreeing about which groups bind.
func BindingGroups(ctx context.Context, src GrantSource, subject Subject) []string {
	groups := subject.GroupIds
	if binding, ok := src.(GroupBindingSource); ok && subject.Account == "" && len(groups) > 0 {
		groups = binding.GroupsBinding(ctx, subject)
	}
	return groups
}

// grantMemo is the per-request holder, keyed BY SUBJECT rather than held as
// one value: a nested call under borrowed or system authority shares the
// request's context, and a memo that remembered the outer caller's grants
// would hand them to the inner one.
//
// The account a decision is about is part of the key. A decision about the
// cluster and one about an account can name the same person with the same
// groups and still read different grants (readGrants asks which groups bind
// only for the cluster), and one request asks both.
//
// So are the subject's role and its Unranked flag. Which groups bind a decision
// about the cluster is asked of the whole subject (GroupBindingSource): the
// engine leaves a client account's groups out for primary staff, judged by the
// role the subject carries, or by the role the person's row stores when the
// subject is a stand-in. And one request resolves one person under two roles:
// the durable authoring writes put a writer the server built for the caller
// over the caller's own session (component/memql, authoring_staged.go and its
// like). Keyed without them, whichever was asked first answered for both, so a
// client's deny on its group could bar the cluster owner for the rest of that
// request, or miss the writer it binds (Review R3, the grant memo lead
// deferred from Task B13; TestTheGrantMemoKeepsTheRoleAndTheStandInApart).
type grantMemo struct {
	mu      sync.Mutex
	entries map[string]*grantMemoEntry
}

type grantMemoEntry struct {
	once  sync.Once
	user  []Grant
	group []Grant
}

type grantMemoKey struct{}

func (m *grantMemo) entryFor(subject Subject) *grantMemoEntry {
	groups := append([]string(nil), subject.GroupIds...)
	sort.Strings(groups)
	standIn := "person"
	if subject.Unranked {
		standIn = "stand-in"
	}
	key := strings.Join([]string{subject.UserId, subject.Account, normalizeSlug(string(subject.Role)), standIn, strings.Join(groups, "\x1e")}, "\x1f")
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.entries == nil {
		m.entries = map[string]*grantMemoEntry{}
	}
	entry, ok := m.entries[key]
	if !ok {
		entry = &grantMemoEntry{}
		m.entries[key] = entry
	}
	return entry
}

// ContextWithGrantMemo installs the per-request memo, once. The engine calls
// it at its execute entry; a context that already carries one is returned
// unchanged, so nested entries share the request's memo.
func ContextWithGrantMemo(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Value(grantMemoKey{}).(*grantMemo); ok {
		return ctx
	}
	return context.WithValue(ctx, grantMemoKey{}, &grantMemo{})
}

// ReadFailures hears the authorization reads that failed while one question
// was being answered.
//
// The tolerant readers -- readGrants here, the membership reads in
// component/memql -- answer from what they could read when a read fails, ON
// PURPOSE: grantsFor's header says why, and it stays the rule for every gate.
// A read ABOUT somebody is different. An operator asking what a person can
// open (integration.rbac's effectiveAccessForSubject) is shown a picture, and
// one drawn from part of the rows is a wrong picture stated with confidence.
// So such a read installs a holder; the readers still answer as they always
// do, and also note each error they swallowed on it; and the read refuses when
// anything was noted. With no holder installed, noting is a no-op.
type ReadFailures struct {
	mu    sync.Mutex
	first error
}

type readFailuresKey struct{}

// ContextWithReadFailures installs a fresh holder and returns it beside the
// context its reads must run on.
//
// A GRANT MEMO OF ITS OWN COMES WITH IT. The holder hears only the reads made
// under it, and the request's memo was filled before it, by reads whose
// failures nobody heard: an answer served from that memo could rest on a
// failure the holder never saw. Reads under the holder are memoised on the new
// memo instead, so they cost what they cost anywhere else. (The membership
// cache is component/memql's to refresh: memql.MemQLEngine.ContextForPerson.)
func ContextWithReadFailures(ctx context.Context) (context.Context, *ReadFailures) {
	if ctx == nil {
		ctx = context.Background()
	}
	failures := &ReadFailures{}
	ctx = context.WithValue(ctx, readFailuresKey{}, failures)
	return context.WithValue(ctx, grantMemoKey{}, &grantMemo{}), failures
}

// NoteReadFailure records a read's error on the context's holder, when there
// is one, and changes nothing else: the reader that calls it still answers
// from what it could read.
func NoteReadFailure(ctx context.Context, err error) {
	if ctx == nil || err == nil {
		return
	}
	failures, _ := ctx.Value(readFailuresKey{}).(*ReadFailures)
	if failures == nil {
		return
	}
	failures.mu.Lock()
	defer failures.mu.Unlock()
	if failures.first == nil {
		failures.first = err
	}
}

// Err is the first failure noted, or nil when every read answered.
func (f *ReadFailures) Err() error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.first
}

// GrantRowID derives the one id a (subjectKind, subjectId, verb, resourceType)
// tuple ever has -- the groupMembership discipline (D11): re-granting writes a
// new VERSION of one logical row rather than a second row, and revoking writes
// `active: false` at the same id.
//
// PER-PART DIGESTS, NOT A SEPARATOR (memql#3009). A resource type carries ':'
// and '/' (`app:deployables/publish`), and the id becomes the short id of a
// canonical `v1:rbac:grant:<id>` -- so a joined form would both collide on a
// moved boundary and put a colon where BareShortId splits. Each part is
// sha256-hex (a fixed 64 characters), so the concatenation has exactly one
// decomposition, and the whole is digested again so the id is one short token.
func GrantRowID(subjectKind, subjectId, verb, resourceType string) string {
	var joined strings.Builder
	for _, part := range []string{subjectKind, subjectId, verb, resourceType} {
		sum := sha256.Sum256([]byte(strings.TrimSpace(part)))
		joined.WriteString(hex.EncodeToString(sum[:]))
	}
	sum := sha256.Sum256([]byte(joined.String()))
	return hex.EncodeToString(sum[:])
}
