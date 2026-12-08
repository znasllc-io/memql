package auth

// RBAC model: the Go-side mirror of the DSL-defined role + capability model
// (dsl/rbac/, epic memql#2062). E1.5 (memql#2073) migrates the scattered,
// hardcoded role-constant checks in rbac.go to resolve through THIS single
// model -- a role's RANK plus its CAPABILITY set (verb x resourceType grants),
// matching the DSL base-role seeds (dsl/rbac/seeds.memql). The Can* helpers in
// rbac.go are reduced to thin adapters over roleCapability / roleRank here, so
// "what owner/developer/admin/writer/reader may do" has ONE definition that
// agrees with the DSL catalog (the load-tested source of truth).
//
// Legacy-slug reconciliation (the locked E1.5 decision):
//   - developer / admin / owner  -> the DSL base roles of the same slug.
//   - writer  -> the `user` (member) tier: read/write data plane (CanWrite),
//     read on the catalogs. Same capability profile as the base `user` role.
//   - reader  -> the `viewer` tier: read-only. A low-rank capability profile
//     below user; reads the data plane + catalogs, writes nothing.
//
// The capability sets below are byte-for-byte the grants authored as seeds in
// dsl/rbac/seeds.memql for owner/developer/admin/user, plus the viewer profile
// for the reader slug. A conformance test (rbac_model_test.go) pins that every
// legacy Can* result is preserved across all five slugs.

// verbResource is a (verb, resourceType) capability key. Verbs + resource
// types mirror the DSL v1:rbac:capability enum / vocabulary.
type verbResource struct {
	verb     string
	resource string
}

// Base ranks -- mirror dsl/rbac/seeds.memql (HIGHER == more privileged). The
// viewer tier (reader) sits below user; spaced so custom roles can slot in.
const (
	rankOwner     = 400
	rankDeveloper = 300
	rankAdmin     = 200
	rankUser      = 100 // the `user`/member tier (writer maps here)
	rankViewer    = 50  // the read-only tier (reader maps here)
	rankUnknown   = 0
)

// roleRank returns the numeric rank for a role slug, HIGHER == more
// privileged. Unknown slugs get rankUnknown (least privileged) so a gate that
// bounds "strictly below the actor" denies by default.
//
// READS THE CATALOG WHEN ONE IS INSTALLED (epic memql#5166, D1 and D2). The
// switch below is the seed's MIRROR and answers only before the rows are
// readable; with a catalog installed, a slug it does not carry ranks 0 rather
// than falling through -- see capability_catalog.go's header for why that
// fallback would be an escalation rather than a courtesy.
func roleRank(r Role) int {
	if rank, answered := catalogRank(string(r)); answered {
		return rank
	}
	switch r {
	case RoleOwner:
		return rankOwner
	case RoleDeveloper:
		return rankDeveloper
	case RoleAdmin:
		return rankAdmin
	case RoleWriter, seedSlugUser:
		return rankUser // writer -> member tier
	case RoleReader, seedSlugViewer:
		return rankViewer // reader -> viewer tier
	default:
		return rankUnknown
	}
}

// The seed's own slugs for the two tiers the user row names by alias
// (dsl/rbac/seeds.memql: `user` aliases writer, `viewer` aliases reader).
//
// THE MIRROR ANSWERS FOR EVERY NAME THE SEED GIVES A RUNG, slug and alias
// alike, because it is what a floor is validated against before the catalog is
// readable -- a first boot, and memqllint. Knowing only the aliases, it ranked
// "user" and "viewer" at 0, so @requiresRank("user") refused to load exactly
// until the seed it names had been written (memql#5438): the allowed-roles
// rewrite writes a list's lowest rung as the list spells it, and a list may
// spell it by the catalog's slug. TestEngineRankModelMatchesTheSeeds holds every
// seeded slug and alias to its seeded rank.
//
// They are NOT Role constants on purpose: the user row carries writer and
// reader, IsValidRole's mirror still answers for those five, and these two are
// named here only so a rank is found for them.
const (
	seedSlugUser   Role = "user"
	seedSlugViewer Role = "viewer"
)

// capabilitySets is THE SEED'S MIRROR, not the model (epic memql#5166, D1).
//
// It maps each legacy role slug to its grant set -- the (verb, resource) pairs
// the role holds -- and it mirrors the predefined seed grants in
// dsl/rbac/seeds.memql (owner/developer/admin/user) plus the viewer profile for
// reader. Until memql#5166 it WAS the model: every runtime gate resolved
// through it, so a custom role authored as data held nothing.
//
// It is now consulted only while no CapabilityCatalog is installed, which is a
// narrow and real window rather than a fallback anybody should design against:
// the identity node's gates run before the seed is readable, and a node whose
// database is unreachable still has to rank its five base slugs rather than
// ranking every principal at 0 and refusing the whole cluster its own rows.
//
// TestSeedMatchesCompiledMirror (seed_mirror_parity_test.go) reads
// dsl/rbac/seeds.memql the way the ladder parity test does and fails the build
// when a pair differs IN EITHER DIRECTION -- a pair only the seeds hold is a
// permission that appears seconds after boot and not before; a pair only this
// map holds is one that exists at boot and then vanishes.
var capabilitySets = map[Role]map[verbResource]bool{
	RoleOwner: setOf(
		// principal (user management) -- full.
		vr("read", "principal"), vr("create", "principal"), vr("update", "principal"), vr("delete", "principal"),
		// construct (authoring + inline).
		vr("create", "construct"), vr("update", "construct"), vr("delete", "construct"), vr("execute", "construct"),
		// data plane -- full.
		vr("read", "data"), vr("create", "data"), vr("update", "data"), vr("delete", "data"),
		// deployment, agent, group, role.
		vr("execute", "deployment"),
		vr("create", "agent"),
		// `update` on group is what every group builtin but groupCreate
		// checks (epic memql#5165, D7). Placing somebody into a client's
		// group is an edit OF THE GROUP -- the person's own row is
		// untouched -- so it is not `update` on principal.
		vr("create", "group"), vr("update", "group"),
		vr("read", "role"), vr("create", "role"), vr("update", "role"), vr("delete", "role"),
		vr("create", "admission"),
	),
	RoleDeveloper: setOf(
		// engineering: authoring + inline + data + forward deploy -- and, from
		// 2026-11-25, the owner's people-work (design record 2026-11-25,
		// developer access): every principal verb, agents, groups, roles. An
		// owner stays out of reach through GovernPrincipal, not a missing verb.
		vr("read", "principal"), vr("create", "principal"), vr("update", "principal"), vr("delete", "principal"),
		vr("create", "construct"), vr("update", "construct"), vr("delete", "construct"), vr("execute", "construct"),
		vr("read", "data"), vr("create", "data"), vr("update", "data"), vr("delete", "data"),
		vr("execute", "deployment"),
		vr("read", "agent"), vr("create", "agent"),
		vr("create", "group"), vr("update", "group"),
		vr("read", "role"), vr("create", "role"), vr("update", "role"), vr("delete", "role"),
		// ADMISSION: may hand somebody a credential that lets them into this
		// cluster -- a user invitation or an enrolment link. Its own resource
		// rather than `create` on `principal`, so a custom role can invite
		// people without managing them (the resource vocabulary is open by
		// design: v1:rbac:capability documents resourceType as "an open
		// string (not a closed enum)").
		vr("create", "admission"),
	),
	RoleAdmin: setOf(
		// user-management: full principal verbs + agent/group + data + deploy. NO authoring.
		vr("read", "principal"), vr("create", "principal"), vr("update", "principal"), vr("delete", "principal"),
		vr("read", "construct"),
		vr("read", "data"), vr("create", "data"), vr("update", "data"), vr("delete", "data"),
		vr("execute", "deployment"),
		vr("create", "agent"),
		vr("create", "group"), vr("update", "group"),
		vr("read", "role"), vr("create", "role"), vr("update", "role"),
		vr("create", "admission"),
	),
	RoleWriter: setOf(
		// writer -> member tier: read/write data plane + read catalogs. No mgmt/authoring/deploy.
		vr("read", "data"), vr("create", "data"), vr("update", "data"), vr("delete", "data"),
		vr("read", "agent"), vr("read", "group"),
	),
	RoleReader: setOf(
		// reader -> viewer tier: shared-data reads. Personal Files/Ask
		// actions are separately admitted and remain owner-scoped.
		vr("read", "data"), vr("read", "agent"), vr("read", "group"),
	),
}

// appReadFloors is the mirror of the APP half of the seeds (epic memql#5288,
// task memql#5300): `read` on `app:<id>` for every OS app, and on
// `app:<id>/<section>` for every floored section, on exactly the roles the
// MemQL OS registry's hand-written `roles:` floor admits today. Keyed by the
// USER-ROW spelling for the reason capabilitySets is (writer is the member
// tier, reader the viewer tier).
//
// It is a TABLE OF ROLE SETS rather than a rule, deliberately. A rule
// ("min admin means owner, developer, admin") would be a third copy of the
// floor semantics beside the OS's roleAdmits and the seeds' own reading of
// it, and the point of a mirror is to be pinned, not to be clever:
// TestSeedMatchesCompiledMirror holds every pair here equal to the seeds in
// both directions, and TestOsRegistryFloorsMatchTheAppSeeds holds the seeds
// equal to the registry. Merged into capabilitySets at init, below.
var appReadFloors = map[string][]Role{
	"app:pipelines":              {RoleOwner, RoleDeveloper},
	"app:pipelines/repositories": {RoleOwner, RoleDeveloper},
	"app:pipelines/changes":      {RoleOwner, RoleDeveloper},
	"app:pipelines/runs":         {RoleOwner, RoleDeveloper},
	"app:pipelines/releases":     {RoleOwner, RoleDeveloper},
	"app:pipelines/logs":         {RoleOwner, RoleDeveloper},
	"app:accounts":               {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:accounts/logs":          {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:accounts/approval":      {RoleOwner},
	"app:accounts/placement":     {RoleOwner},
	"app:calendar":               {RoleOwner, RoleDeveloper, RoleAdmin, RoleWriter, RoleReader},
	"app:calendar/logs":          {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:email":                  {RoleOwner, RoleDeveloper, RoleAdmin, RoleWriter, RoleReader},
	"app:email/inbox":            {RoleOwner, RoleDeveloper},
	"app:email/logs":             {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:cluster":                {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:cluster/modules":        {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:cluster/capacity":       {RoleOwner},
	"app:cluster/updates":        {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:cluster/origins":        {RoleOwner},
	"app:cluster/audit":          {RoleOwner},
	"app:cluster/logs":           {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:cluster/automations":    {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:cluster/memorysearch":   {RoleOwner},
	"app:concepts":               {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:concepts/logs":          {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:files":                  {RoleOwner, RoleDeveloper, RoleAdmin, RoleWriter, RoleReader},
	"app:files/logs":             {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:deployables":            {RoleOwner, RoleDeveloper, RoleAdmin, RoleWriter, RoleReader},
	"app:deployables/logs":       {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:fleet":                  {RoleOwner, RoleDeveloper},
	"app:fleet/logs":             {RoleOwner, RoleDeveloper},
	"app:logs":                   {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:logs/stream":            {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:materializer":           {RoleOwner, RoleDeveloper, RoleAdmin, RoleWriter, RoleReader},
	"app:materializer/logs":      {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:users":                  {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:users/logs":             {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:training":               {RoleOwner, RoleDeveloper, RoleAdmin, RoleWriter},
	"app:training/logs":          {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:nexus":                  {RoleOwner, RoleDeveloper, RoleAdmin, RoleWriter, RoleReader},
	"app:nexus/logs":             {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:settings":               {RoleOwner, RoleDeveloper, RoleAdmin, RoleWriter, RoleReader},
	"app:settings/access":        {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:settings/cluster":       {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:settings/language":      {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:settings/benchmarks":    {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:settings/integrations":  {RoleOwner, RoleDeveloper},
	"app:settings/connections":   {RoleOwner, RoleDeveloper},
	"app:settings/providers":     {RoleOwner, RoleDeveloper},
	"app:settings/levels":        {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:settings/rules":         {RoleOwner, RoleDeveloper},
	"app:settings/decisions":     {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:settings/procedures":    {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:settings/tokens":        {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:settings/keys":          {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:settings/logs":          {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:settings/pipelines":     {RoleOwner},
	"app:profile":                {RoleOwner, RoleDeveloper, RoleAdmin, RoleWriter, RoleReader},
	"app:profile/logs":           {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:identity":               {RoleOwner, RoleDeveloper, RoleAdmin, RoleWriter, RoleReader},
	"app:identity/logs":          {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:bin":                    {RoleOwner, RoleDeveloper, RoleAdmin, RoleWriter, RoleReader},
	"app:bin/logs":               {RoleOwner, RoleDeveloper, RoleAdmin},
	"app:ask":                    {RoleOwner, RoleDeveloper, RoleAdmin, RoleWriter, RoleReader},
	"app:setup":                  {RoleOwner, RoleDeveloper},
}

// appPartGrants is the mirror of the `execute` app seeds: the Deployables
// PARTS (task memql#5301), on owner and developer, and the Modules pack switch.
var appPartGrants = map[string][]Role{
	"app:pipelines/repositories": {RoleOwner, RoleDeveloper},
	"app:pipelines/connect":      {RoleOwner, RoleDeveloper},
	"app:pipelines/rerun":        {RoleOwner, RoleDeveloper},
	"app:pipelines/cancel":       {RoleOwner, RoleDeveloper},
	"app:pipelines/channels":     {RoleOwner, RoleDeveloper},
	"app:pipelines/requests":     {RoleOwner, RoleDeveloper},
	"app:settings/connections":   {RoleOwner, RoleDeveloper},
	// Adding an API key of one's own at a model vendor (design record
	// 2026-11-21-vendor-accounts-and-api-keys, K4 as amended 2026-11-22). A
	// part of its own because the act puts a credential that spends a person's
	// money on the cluster, and every predefined role holds it: model access
	// is bring-your-own for everybody. An operator withholds it with a deny.
	"app:settings/apikeys": {RoleOwner, RoleDeveloper, RoleAdmin, RoleWriter, RoleReader},
	// Having the cluster's own vendor account pay for one's calls (owner
	// decision 2026-11-22). Owner only: that account bills the organization
	// the owner connected and is not a pool for everybody. The owner gives
	// it to a person or a group.
	"app:settings/clusteraccount": {RoleOwner},
	"app:deployables/deploy":      {RoleOwner, RoleDeveloper},
	"app:deployables/publish":     {RoleOwner, RoleDeveloper},
	"app:deployables/retire":      {RoleOwner, RoleDeveloper},
	"app:deployables/domains":     {RoleOwner, RoleDeveloper},
	// Publishing a CANDIDATE version and exercising it against a development
	// store (epic memql#5531). Owner and developer, and the line between this
	// part and `publish` is the one that epic draws: preparing and proving a
	// storefront changes nothing about what the public is served, while
	// PROMOTING is what makes the public see it -- so a person may hold the
	// first without the second. Setting the preview BINDING is not in here: it
	// names a v1:shopify:store row, so it carries `store` like every other act
	// that does.
	"app:deployables/preview": {RoleOwner, RoleDeveloper},
	// Minting, regenerating, re-timing and removing a deployable's access
	// codes (deployable access codes, design record 2026-10-29). Owner and
	// developer, and a part of its own rather than a borrowed one for the
	// reason `store` and `domains` are: it is a different consequence.
	// Publishing changes what the public is served; a code lets a named
	// visitor into part of a site the public cannot see, and ends them, and a
	// person may be trusted to deploy without being trusted to do that.
	"app:deployables/access": {RoleOwner, RoleDeveloper},
	// Turning a deployable's calls capability on and minting its calls keys,
	// setting its calls limits and reading the media servers (the generic calls
	// namespace, dsl/calls). Owner and developer, a part of its own for
	// `access`'s reason: a calls deployable admits strangers to rooms on the
	// cluster's media capacity, a different consequence from publishing a build.
	"app:deployables/calls": {RoleOwner, RoleDeveloper},
	// A deployable's Health figures on its Statistics page (owner's direction,
	// 2026-11-10): for the people who run the site, not for a client reading
	// their storefront's visitors. component/sitetraffic blanks the figures for
	// a caller without the part; the OS draws the section only to a holder.
	"app:deployables/health": {RoleOwner, RoleDeveloper},
	// A storefront's sales figures on its Store statistics page. Revenue is
	// more sensitive than visits, so it is a part of its own rather than a
	// reading of `read app:deployables`: granted to a client's group beside
	// that read, held by owner and developer, and judged in the organization of
	// the site being read (component/memql organization_action_capabilities.go).
	"app:deployables/sales": {RoleOwner, RoleDeveloper},
	// The inventory part of the Accounts app (account row ownership, design
	// record 2026-11-12, section H): the rows an account holds by concept and
	// the progress of assigning existing rows. Owner and developer; an admin
	// manages a client's account without reading the cluster's whole ledger
	// of it. Enforced by the two builtins in dsl/accounts/builtins.memql.
	"app:accounts/inventory": {RoleOwner, RoleDeveloper},
	// The export and move parts of the Accounts app (account export, design
	// record 2026-11-12, section H): writing an account out to one file, and
	// listing, moving and placing its rows. Owner and developer, each its own
	// part because carrying an account out and changing what it holds are
	// different consequences. The builtins also require a person's own
	// signed-in session (RequirePersonSession).
	"app:accounts/export": {RoleOwner, RoleDeveloper},
	"app:accounts/move":   {RoleOwner, RoleDeveloper},
	// Client approval (client approval design 2026-11-28, step 1): previewing
	// and running the one-time pass that moves client accounts to the primary
	// owner and makes primary people's places count. The owner role alone; the
	// two builtins also require the caller's own session and a stored role of
	// owner (integrations/accounts/approval.go).
	"app:accounts/approval": {RoleOwner},
	// Placing the people who are in no account (client approval design
	// 2026-11-28, step 4, D13): a place opens an account's shared rows, and a
	// client account's is given from outside it. The owner role alone; the
	// engine also requires the caller's own session and that the primary
	// account names them as its owner (component/memql/account_placement.go).
	// Its `read` floor, in appReadFloors, opens the People to place section of
	// Accounts.
	"app:accounts/placement": {RoleOwner},
	// The reviews part: see a store's reviews and act on them in the
	// Deployables app. Held by the cluster's operators so they can host and
	// set a store up; the reviews pack still refuses an operator's moderation
	// decision -- the store decides, through its own people granted the part
	// in its organization.
	"app:deployables/reviews": {RoleOwner, RoleDeveloper},
	// The wholesale part: see a store's wholesale applications and act on them
	// in the Deployables app. Held by the cluster's operators so they can host
	// a store and change its settings; the wholesale pack still refuses an
	// operator's decision -- the store decides, through its own people granted
	// the part in its organization -- and setting a store up is the operators'
	// alone, not the part's.
	"app:deployables/wholesale": {RoleOwner, RoleDeveloper},
	// Attaching the Shopify store a storefront fronts (memql#5541). Owner
	// alone until v1:shopify:store took a read floor at developer (Connect
	// Shopify, D3): before it, a developer holding the part would have been
	// drawn a control and served no rows (memql#5216). A developer may now
	// bind ANY storefront they can write to any store on the cluster: every
	// account-tied client storefront, live ones included, because the site
	// tier's account grant admits staff to write them -- the same reach that
	// lets a developer pause, archive or delete those sites. D3 accepts that,
	// and every store row is made by a cluster owner or server code (D15), so
	// the Storefront token references a binding can expose are ones an owner
	// or Connect chose.
	"app:deployables/store": {RoleOwner, RoleDeveloper},
	// Sharing one of your own Library files with one person for a bounded
	// time (file sharing, owner's decision 2026-11-18). EVERY role, viewers
	// included: it is a personal act on a person's own file. Enforced by
	// libraryShareFile and libraryShareDirectory (dsl/library/builtins.memql);
	// who may be picked is the directory's question, not this part's.
	"app:files/share": {RoleOwner, RoleDeveloper, RoleAdmin, RoleWriter, RoleReader},
	// Saving the installation-wide switches of Pipelines > Settings: the two
	// AI switches and the weekly security scans. A part of its own, on the two
	// roles the app is for, because the switches are configuration variables
	// and a variable's row is written by a cluster owner or by server code
	// that has authorized its caller (component/memql
	// platform_variable_write_guard.go): component/pipelinerun's settings
	// saves are that server code, and this part is what they ask for.
	"app:pipelines/settings": {RoleOwner, RoleDeveloper},
	// The pipelines parts (epic memql#5479, task memql#5498): connecting a
	// source's pipeline, re-running a run, cancelling one, and naming where a
	// notify stage delivers -- four consequences, four parts, on the two roles
	// that deploy.
	// The pack switch in Cluster > Modules (Connect Shopify design, D4). A
	// developer holding it flips only a STOREFRONT pack: the other half of
	// that rule is component/memql's AuthorizeSetPackEnabled, and an owner
	// flips any pack there without asking this table.
	"app:cluster/modules":  {RoleOwner, RoleDeveloper},
	"app:cluster/capacity": {RoleOwner},
	// Changing memory search's model, cancelling or forcing a switch, and
	// confirming a vendor model nobody chose (design record 2026-11-23,
	// section 8). Owner only: the model decides whose machines receive every
	// person's memory text, or which vendor account pays for all of it.
	"app:cluster/memorysearch": {RoleOwner},
	// Seeding a knowledge domain's corpus or training it by hand (owner
	// decision 2026-12-08): seedDomainContent, seedAllDomainContent and a
	// direct trainSpecialist call spend model calls and the cluster's
	// embeddings, and write into a shared corpus. Owner only; the owner gives
	// it to a person or a group. The engine's own training runs need no part
	// (integrations/knowledge/train_specialist.go).
	"app:training/seed": {RoleOwner},
}

// The app tables fold into capabilitySets before anything reads it, so the
// mirror stays ONE map to every reader (roleHasCapability, principalGrantsOf,
// the parity gate) and the tables above are only a more legible way of
// writing 167 entries.
func init() {
	for resource, roles := range appReadFloors {
		for _, role := range roles {
			capabilitySets[role][vr(VerbRead, resource)] = true
		}
	}
	for resource, roles := range appPartGrants {
		for _, role := range roles {
			capabilitySets[role][vr(VerbExecute, resource)] = true
		}
	}
}

func vr(verb, resource string) verbResource { return verbResource{verb: verb, resource: resource} }

func setOf(keys ...verbResource) map[verbResource]bool {
	m := make(map[verbResource]bool, len(keys))
	for _, k := range keys {
		m[k] = true
	}
	return m
}

// roleHasCapability reports whether the role holds the (verb, resource) grant.
// The single membership predicate every migrated Can* adapter calls.
//
// The catalog answers when one is installed; the mirror below answers only
// before the rows are readable (epic memql#5166, D1).
func roleHasCapability(r Role, verb, resource string) bool {
	if held, answered := catalogHolds(string(r), verb, resource); answered {
		return held
	}
	set, ok := capabilitySets[r]
	if !ok {
		return false
	}
	return set[verbResource{verb: verb, resource: resource}]
}

// Resource types + verbs -- the canonical RBAC vocabulary, mirroring the DSL
// v1:rbac:capability enum / resourceType values. Exported so the request-path
// enforcement (E1.6, memql#2074) names them without inlining string literals.
const (
	VerbRead    = "read"
	VerbCreate  = "create"
	VerbUpdate  = "update"
	VerbDelete  = "delete"
	VerbExecute = "execute"

	ResourcePrincipal  = "principal"
	ResourceConstruct  = "construct"
	ResourceData       = "data"
	ResourceDeployment = "deployment"
	ResourceAdmission  = "admission"
	ResourceAgent      = "agent"
	ResourceGroup      = "group"
	ResourceRole       = "role"
)

// THERE IS NO ROLE-SHAPED Capable(role, verb, resource) ANY MORE (epic
// memql#5296). The canonical decision is CapableFor(ctx, subject, verb,
// resource) in grant_resolver.go, which starts from roleHasCapability below --
// catalog-first, exactly as the old function was -- and overlays the actor's
// group and user grants. A role-only question is a Subject carrying a role and
// nothing else; nothing on the request path should be asking one.
//
// Consistency across nodes still holds for the role level as before -- every
// replica installs the SAME catalog rows and reloads on the same events -- and
// for the grant levels by construction: grants are read per request, so there
// is no per-node state to diverge.

// GrantsPrincipalAuthorityBeyond reports whether `target` holds any verb on
// the `principal` resource that `actor` does not.
//
// RANK IS NOT AUTHORITY, and this exists because of the pairs where they
// disagree. Until 2026-11-25 the predefined roles carried one: developer
// ranked 300 and admin 200 while admin held create, update and delete on
// `principal` and developer only read. A custom role can still be authored
// that way, so every "must strictly outrank" rule may admit it. A gate that mints a
// credential FOR an account (an enrolment link registers a passkey as that
// person; an invitation creates one at a chosen role) therefore cannot ask
// "do I outrank them". It has to ask this.
//
// Left unasked, the gap is a two-move path to owner: mint a credential for an
// existing admin, sign in as them, then use the uncapped SetUserRole to make
// anybody an owner.
//
// SCOPED TO `principal`, NOT TO EVERY RESOURCE, and that is deliberate. Full
// capability containment refuses developer -> writer, because writer holds
// read-on-group and developer does not, and even owner -> developer, because
// developer holds read-on-agent and owner does not. Both are nonsense here.
// `principal` is the governance-bearing resource -- the one whose verbs ARE
// user management -- so it is the one that decides whether minting a
// credential hands the minter authority they lack.
//
// It COMPLEMENTS GovernPrincipal rather than replacing it: the owner carve-out
// is still what refuses admin -> owner, since both hold the same four verbs
// and this predicate sees no difference between them.
func GrantsPrincipalAuthorityBeyond(actor, target Role) bool {
	for _, vr := range principalGrantsOf(target) {
		if !roleHasCapability(actor, vr.Verb, vr.Resource) {
			return true
		}
	}
	return false
}

// principalGrantsOf lists a role's grants on the `principal` resource, from
// the catalog when one is installed and from the compiled mirror otherwise.
//
// The two readers are separate because the shapes differ -- the catalog speaks
// the exported VerbResource across a module boundary, the mirror the
// package-private one -- and merging them would mean exporting the mirror's key
// type, which is a detail of this file rather than a contract.
func principalGrantsOf(role Role) []VerbResource {
	if grants, answered := catalogGrants(string(role)); answered {
		out := make([]VerbResource, 0, len(grants))
		for _, vr := range grants {
			if vr.Resource == ResourcePrincipal {
				out = append(out, vr)
			}
		}
		return out
	}
	out := make([]VerbResource, 0, 4)
	for vr := range capabilitySets[role] {
		if vr.resource == ResourcePrincipal {
			out = append(out, VerbResource{Verb: vr.verb, Resource: vr.resource})
		}
	}
	return out
}

// RoleRank exposes a role's numeric rank (HIGHER == more privileged) from the
// consolidated model -- the value the relational governance predicates compare.
// Exported so enforcement call sites can resolve a rank without re-deriving the
// mapping. Unknown slugs return the least-privileged rank.
func RoleRank(role Role) int {
	return roleRank(role)
}
