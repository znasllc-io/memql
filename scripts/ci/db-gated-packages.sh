#!/usr/bin/env bash
# The DB-gated package set, and its complement (znasllc-io/memql#3160).
#
# # The duplication being removed
#
# `go-checks` ran `go test ./...` over all 182 packages; `db-tests` then re-ran
# six trees carrying 543+ test files (component/memql 342, component/automations
# 100, component/grpc 42, examples/referencepack). Both jobs therefore compiled
# and executed those files on every PR.
#
# `app`, `integrations/compose` and `integrations/planner` exercise persisted
# work drafts and materialization across independent engine instances. Their
# database assertions belong here so they also run on every relevant CI build.
# In go-checks the DB-gated cases skip (no MEMQL_DATABASE_DSN), but the packages
# still compile and their non-DB tests still run.
#
# So: db-tests owns those trees entirely, and go-checks runs the COMPLEMENT.
# The non-DB tests in those packages are not lost -- db-tests runs the whole
# package, not just the gated cases.
#
# # The ONE list, and who reads it (memql#5485)
#
# DB_GATED_TREES below is the only copy of the set. Until memql#5485 db-tests
# carried a second one -- literal `./<tree>/...` arguments on its `go test`
# lines -- because scripts/cidb derived the lane's selector from those literals
# and refused a step that sourced a script, and a test held the two equal.
#
# The planner removed that copy. db-tests is a matrix of shards, and
# scripts/ci/affected builds it by RUNNING this script (`--trees` and
# `--complement`), so every refusal below refuses the plan too. scripts/cidb
# runs `--patterns` for its coverage assertions and runs the real planner to
# prove every provisioned package lands in a shard; and
# scripts/ci/db_gated_packages_test.go fails if a literal comes back.
set -euo pipefail

# MODULE_PATH is pinned, NOT read from `go list -m` (memql#3165).
#
# `go list -m` prints ONE line only while this repo is a single module with no
# go.work. Under a workspace it prints one line PER module, and the multi-line
# value was being interpolated straight into a `grep -E` pattern -- where a
# newline is grep's own pattern separator. The pattern
# `^mod-a/component/memql(/|$)` plus a stray `^mod-b` alternative matches every
# package in mod-b, `grep -Ev` emits nothing, and the complement collapses to
# empty. `go test` then ran with no package arguments at all: it tested the
# current directory and exited 0 over 169 unrun packages. That is the
# memql#2972 fail-open shape, reachable by adding a file this script never
# reads.
#
# Pinned here, the value cannot acquire a newline. verify_module_path below
# makes the pin falsifiable rather than a second place for the module path to
# rot: it fails loudly if the pinned path is not a module in scope.
readonly MODULE_PATH="github.com/znasllc-io/memql"

# `component/database` JOINED in memql#5210, and the reason is worth stating
# because the package is the one you would assume was here already. It was not:
# nothing under it imported dbtest, so it had no db-gated case for the lane to
# run. The four retired-field migrations are the first thing here that has to be
# executed against a real database rather than read as text -- a strip that
# reaches past its concept deletes live data, and no regex over the SQL can show
# that it does not.
#
# Its db-gated file is an EXTERNAL test package (`database_test`), forced rather
# than chosen: dbtest imports memory-nodes, which imports component/database, so
# an in-package test importing dbtest is an import cycle.
#
# DB_GATED_TREES is the canonical set, and the only one: the db-tests lane runs
# exactly these trees through the planner (see the header).
#
# memql#4301 WIDENED `component/identity/recoverykey` to `component/identity`.
# The magic-link consume became a compare-and-swap under a Postgres advisory
# lock, and the test pinning "N concurrent consumers, exactly one success" has
# to run against a real Postgres or it proves nothing: a fake serialises
# because the fake serialises, which is the assumption the race was made of.
# That test exercises identity.Store and so lives in component/identity itself,
# and a db-gated test outside this lane only ever runs on the machine of
# whoever happened to have Postgres up.
#
# What the complement now means, having looked: every component/identity/...
# package moves from go-checks to db-tests. None is lost -- the lane runs whole
# packages, not just gated cases -- and only two of them touch dbtest at all
# (the root and recoverykey), so the rest are ordinary unit tests that now
# happen to run beside a database they ignore. The tree took about two seconds
# of the step's 180s budget when measured.
#
# epic memql#4966 added `integrations/work`. Every other test in that
# package speaks to a recording executor, and render_test.go hands each
# composed call to the real parser -- but a call that PARSES is not a row
# that LANDS. Four things sit between the two and none is reachable without
# Postgres: the concept's own type check (an optional object rendered as
# null refuses the whole insert, which is one of the two defects this epic
# fixed), @serverSet stamping of ownerUserId, row-authz admission -- whose
# failure mode is ZERO ROWS AND NO ERROR, indistinguishable from "this
# person has no goals" -- and whether the row exists afterwards at all.
# goal_db_test.go asserts both directions: the owner reads the goal back
# and a different actor does not. Without this entry that test runs on
# developer machines and never in CI, which is the shape of gate the root
# CLAUDE.md warns about: one skipped by default cannot be what stands
# between a feature and the bug it prevents.
#
# memql#4389 added `integrations/shopify`. The Shopify connector's
# customers/redact job rewrites the PII fields of every VERSION of every row
# referencing a customer, through raw SQL, because "every version" is exactly
# what the engine's append-only model will not let you touch. A fake with one
# row per id cannot tell the correct implementation from the broken one -- it
# passes either way, which is the worst kind of green -- so the test needs a
# real Postgres, and a db-gated test outside this lane only ever runs on the
# machine of whoever happened to have one up.
#
# What the complement now means, having looked: `integrations/shopify` moves
# from go-checks to db-tests whole. Nothing is lost -- the lane runs whole
# packages -- and the package's other suites are ordinary unit tests against a
# fake Admin endpoint that now happen to run beside a database they ignore.
#
# memql#4885 added `component/packages`. A package's source credential is
# resolved under the PACKAGE OWNER's actor through an owner-scoped @serverOnly
# query, and the claim worth testing -- a package owned by B naming A's
# credential resolves zero rows and is refused before any request leaves the
# cluster, while a cluster owner deploying A's package fetches under A's
# credential -- is a claim about the read gate's decision over real rows. The
# recording engine the package's other suites drive parses nothing and gates
# nothing, so it passes the correct resolver and the one that resolves under
# the caller equally well; only a real engine over a real Postgres can tell
# them apart, and a db-gated test outside this lane only ever runs on the
# machine of whoever happened to have one up.
#
# What the complement now means, having looked: `component/packages` moves
# from go-checks to db-tests whole. Nothing is lost -- the lane runs whole
# packages -- and the pipeline, analysis and feed suites are ordinary unit
# tests against fakes that now happen to run beside a database they ignore.
#
# memql#4906 added `component/sitetraffic`. The edge's request log is folded
# into a TimescaleDB continuous aggregate, and every claim worth testing about
# it is the DATABASE's: that the fold produces the counts the raw rows imply,
# that a half-open window makes two adjacent windows add up rather than
# double-count, and that a window nothing measured comes back as NO ROW rather
# than a zero. A fake would be asserting its own arithmetic. The authorization
# half is the same shape -- a caller reads a deployable's traffic exactly when
# `sitesAll` / `siteById` hand it back under their actor, which is a decision a
# real engine makes over real rows and a stub makes by construction.
#
# What the complement now means, having looked: `component/sitetraffic` moves
# from go-checks to db-tests whole. Nothing is lost -- the lane runs whole
# packages -- and the sink's own suite is DB-free through its insert seam, so
# it now happens to run beside a database it ignores.
#
# The 2026-11-08 statistics design added `component/emailstats`. Its rollup
# walks the campaign rows through the engine's own @serverOnly queries and
# writes keyed facts, and what is worth proving is the engine's and the
# database's: that the latest-version walk, the id spellings and the cursor give
# the facts the rules say, that ON CONFLICT makes a rerun count nothing twice,
# and that the watermark's overlap catches a late row. A fake engine asserts its
# own rows. What the complement now means, having looked: the package is new,
# and its pure fact rules run beside a database they ignore.
#
# The 2026-11-11 store statistics design added `component/storestats`. Its
# rollup lists the stores and walks their mirror rows through the engine's own
# @serverOnly reads, and writes side tables under one table lock and a store's
# generation. What is worth proving is the engine's and the database's: that
# the engine's paging lists every store once, that a writer waits for the lock
# while a reader does not, and that a write under an older generation writes
# nothing. A fake asserts its own locks. What the complement now means, having
# looked: the package moves from go-checks to db-tests whole, and its pure fact
# rules and source gates run beside a database they ignore.
#
# `test/conformance` is deliberately ABSENT, and memql#5386 re-confirmed it
# rather than changing it. The tree's db-gated cases -- the differential lane
# above all -- run in the SEPARATE utcp-conformance job, which brings up the same
# TimescaleDB service container and is one of ci-required's needs; scripts/cidb
# exempts the tree by name for that reason (dsnliteral_test.go). Adding it here
# would move it out of go-checks and into db-tests WITHOUT taking it out of
# utcp-conformance, so the ten-minute suite would run twice on every PR for no
# property that is not already held.
#
# What holds the property instead is executable, not this comment:
# scripts/ci/differential_lane_required_test.go asserts that the
# utcp-conformance job sets MEMQL_DIFFERENTIAL_REQUIRED=1 AND that the job is in
# ci-required's needs. Both facts fail open on their own, which is why both are
# gated.
# `packs` -- the storefront packs, the first pack tree in the DEFAULT BUILD
# epic memql#5532. reviews' live-e2e suite is the only place the shopper write
# path meets a real engine: the id the engine derives for a mutation that names
# none, storeId scoping through the real query and the real row gate, and the
# public projection's omission of the shopper's email. None of that is
# reachable without a database, and a db test outside this selector is one CI
# never runs. THE TREE rather than the one pack, so the wholesale pack joins
# the day it lands.
#
# Keep the array body to entries: the reasons live in these comments above it.
# (It once HAD to be, because a Go test found the array's end with the first
# `)` after the declaration; every reader now runs the script instead.)
#
# memql#5431 added `component/emailrules`. An event-email rule's fired count
# was written read-then-plus-one, and two firings that overlapped both wrote
# N+1. The fix -- a per-rule Postgres advisory lock, a fresh read inside it, and
# a version stamped after the one it read -- is a claim about what several
# replicas' writes leave in one table, and every piece of it is the database's:
# a fake engine serialises because the fake serialises, has no result cache to
# go stale, and has no clock skew to reorder versions. fired_count_db_test.go
# fires one rule from two engines over two pools and requires the stored count
# to equal the firings; a db-gated test outside this selector is one CI never
# runs.
#
# What the complement now means, having looked: `component/emailrules` moves
# from go-checks to db-tests whole. Nothing is lost -- the lane runs whole
# packages -- and the generator and activation suites are ordinary unit tests
# against fakes that now happen to run beside a database they ignore.
#
# Connect Shopify (PR 5) added `integrations/sitepreview`. Its readiness answer
# and the go-live write guard must refuse the same row for the same reason --
# the Deployables page draws Go live from one and the engine enforces the
# other -- and that parity is a claim about real rows read as the deployment
# and as the caller, which a fake engine answers either way.
# Deployable access codes added `integrations/siteaccess`. Every act on a code
# is a claim about what the row holds afterwards and who the engine took each
# read and write to be: the version fence that refuses a write decided from a
# stale read, the tier that admits one person and not another, the @serverOnly
# gate that refuses a read with no origin stamped. A fake engine has none of
# those, so it could not fail for the reason those tests exist.
# API keys (design record 2026-11-21-vendor-accounts-and-api-keys) added
# `integrations/vendorkeys`. Which of a person's keys can pay for a call is a
# claim about rows read fresh as the cluster acting, on a replica that never
# saw the key before; what a call learned about one is a write under a
# cross-replica gate that an older verdict must not win. A fake engine answers
# both whichever way a test wants.
# memql#5705 added `component/datasync`. The sync runtime's health row
# (v1:platform:syncState) is written through the real engine, and the defect
# the PR fixes -- a row id whose short segment carried colons, refused by the
# engine's id validation on every 10-minute sweep, so the Shopify connector's
# health was never recorded at all -- is invisible to the recording engine the
# package's other suites drive: it accepts any id. syncstate_write_db_test.go
# inserts the row for real and reads it back, and a db-gated test outside this
# lane only ever runs on the machine of whoever happened to have Postgres up.
#
# What the complement now means, having looked: `component/datasync` moves from
# go-checks to db-tests whole. Nothing is lost -- the lane runs whole packages
# -- and the package's other suites are ordinary unit tests over an in-memory
# store that now happen to run beside a database they ignore.
# PR memql#5707 added `test/inboundhop`. The Shopify webhook hop -- receipt on
# one engine through the inbound receiver, then the shipped
# dispatchInboundToConnector automation and an independent connector instance
# on a second engine, sharing only Postgres -- is the one proof that a staged
# row's headersJson and receivedAt survive the row -> event -> automation ->
# builtin hop, and a fake engine answers it either way. It crosses three
# modules (component/inbound, component/datasync in the root module, and
# integrations/shopify), so it cannot live in integrations/shopify without the
# integrations module requiring the other two, which module-boundaries
# refuses; the root module may depend on all three, so it sits under test/
# beside clustere2e, and a db-gated test outside this lane only ever runs on
# the machine of whoever happened to have Postgres up.
#
# epic memql#5477 added `component/pipelinerun`. Its store writes four
# @serverOnly mutations under a borrowed owner and reads eight server-only
# queries as its own system actor, and every claim worth testing about that is
# the ENGINE's over real rows: that the stamped calls are admitted and an
# unstamped one refused, that ownerUserId is stamped from the borrowed actor,
# that the owner conjunct hides a run from a stranger, that a reconnect's
# read-merge insert keeps the poll's heads, and that createPipelineRun's
# @createOnly keeps a claimed run claimed. The package's other suites drive a
# recording engine that parses every call and gates none, which passes the
# right store and a wrong one alike. What the complement now means, having
# looked: the package moves from go-checks to db-tests whole, and its unit
# suites run beside a database they ignore.
#
# epic memql#5477 (issue #5491) added `test/pipelinehop`, the seam's
# cross-node evidence: a GitHub delivery staged on one engine through the real
# inbound receiver and the shipped trigger automation opens a run that a
# SECOND engine claims and drives, the two sharing only Postgres, the advisory
# gate on it and the events the routing rules let across. Every claim in it is
# about real rows and a real lock -- one run per run key under the gate, the
# lease the run row records, the work spine the driver writes -- and a
# single-node fake would pass a driver that never left the node it was opened
# on. It crosses component/inbound, component/automations and
# component/pipelinerun, so it sits under test/ in the root module beside
# test/inboundhop, and a db-gated test outside this lane only ever runs on the
# machine of whoever happened to have Postgres up. What the complement now
# means, having looked: the package holds nothing but this test and its
# routing assertion, so it moves from go-checks to db-tests whole.
#
# memql#6022 (F1) added `test/clustere2e`. An email rule activated on one
# replica must arm on every replica, because the authored owner gate runs an
# owner's automations on ONE node of the mesh -- and "it armed over there" is a
# claim about two engines that share Postgres and nothing else.
# email_rule_arming_db_test.go activates a rule through the real engine on node
# A, carries the authoring.arm broadcast to node B through the real routing
# decision, and requires B to read the bundle out of the shared database, arm
# it and fire it -- then to disarm it when A retires the rule. A fake store
# answers "armed" whether or not the bundle row says so, and a db-gated test
# outside this lane only ever runs on the machine of whoever happened to have
# Postgres up. What the complement now means, having looked: the tree's
# untagged files (this test, its TestMain, and the hop gates that drive
# in-process fakes) move from go-checks to db-tests; its live-cluster files
# stay `//go:build clustere2e` and run in neither lane, exactly as before.
# Worker activity persistence exercises two engines and reconnect fencing.
# Include the stream owner as well as its fleet catalog in the DB lane.
# Workbench exports prove durable receipts, cross-replica recovery and actual
# downloads through Postgres; their database tests must run in this lane.
# `integrations/rbac` joined with effectiveAccessForSubject (access clarity
# plan, task 1): an operator's read of what somebody else can open runs the
# engine's own resolver for that person -- their memberships, their groups'
# organizations and the grants on both are rows, and a recording engine would
# answer whatever it was told. What the complement now means, having looked:
# the package moves from go-checks to db-tests whole, and its guard suites,
# which drive a recording engine, run beside a database they ignore.
# `integrations/accounts` joined with accountInventory and
# accountAssignmentStatus (account row ownership, design record 2026-11-12,
# section H): both are grouped counts in raw SQL over the node table and the
# assignment job's tables, and only a real Postgres says whether a row whose
# versions spell the account both ways counts once. What the complement now
# means, having looked: the package moves from go-checks to db-tests whole; it
# has no test that does not read the database.
# The generic calls capability added `integrations/calls`. Its media bootstrap
# and operator acts are claims about what the rows hold afterwards and who the
# engine took each read and write to be: one media server version and one key
# pepper when two replicas boot at once (the write gate and the fresh read under
# it), nothing written by a second boot, a key's row holding its digest and no
# row anywhere holding the key, and the part and organization gates a person's
# call crosses. A fake engine has none of those. What the complement now means,
# having looked: the package moves from go-checks to db-tests whole, and its
# config, pass and media-backend suites are unit tests that now run beside a
# database they ignore.
# Client approval (Task B8) added `integrations/identity`. Its ownership
# transfer hands a leaver's rows to an heir, and what it reports is a claim
# about what the rows hold after each write: a row the client boundary refuses
# the caller is left and listed, and a row the engine kept the owner of (an
# organization's row recorded under an account) is read back and listed as kept.
# A recording engine accepts every write and keeps nothing, so it would pass
# the transfer that counted a kept row as moved, which is the defect fixed. What
# the complement now means, having looked: the package moves from go-checks to
# db-tests whole, and its delegation, GitHub and transfer-refusal suites are
# unit tests that now run beside a database they ignore.
# Client approval (Task B2) added `integrations/worktrace`. A trace reads a
# run's history ungated, so whether the caller may read the run at all is
# decided by the run's own newest row, admitted through the engine's row gate
# and the client boundary (reader.go, runVisible). A recording engine admits
# whatever it is told, so it would pass a trace handed to somebody who may not
# read the run, which is the hole closed. What the complement now means, having
# looked: the package moves from go-checks to db-tests whole, and its render,
# timeline and integration suites are unit tests that now run beside a database
# they ignore.
readonly DB_GATED_TREES=(
    component/filebackups
	"app"
	"component/memql"
	"component/automations"
	"component/backup"
	"component/campaigns"
	"component/database"
	"component/datasync"
	"component/emailrules"
	"component/emailstats"
	"component/storestats"
	"component/grpc"
	"component/identity"
	"component/logstore"
	"component/retention"
	"component/node"
	"component/packages"
	"component/pipelinerun"
	"component/repositoryauthority"
	"component/server"
	"component/sitehealth"
	"component/sitetraffic"
	"component/worker"
	"integrations/accounts"
	"integrations/calls"
	"integrations/compose"
	"integrations/embedding"
	"integrations/knowledge"
	"integrations/similarity"
	"integrations/library"
	"integrations/groups"
	"integrations/identity"
	"integrations/worktrace"
	"integrations/installation"
	"integrations/planner"
	"integrations/procedure"
	"integrations/rbac"
	"integrations/release"
	"integrations/shopify"
	"integrations/email"
	"integrations/siteaccess"
	"integrations/sitepreview"
	"integrations/vendorkeys"
	"integrations/work"
	"integrations/workbench"
	"examples/referencepack"
	"packs"
	"test/inboundhop"
	"test/pipelinehop"
	"test/clustere2e"
)

# KNOWN_GO_MOD_DIRS is every directory this script knows carries a `go.mod`,
# repo-relative, `.` for the repo root (memql#3165 review).
#
# This is the ALLOW-LIST for verify_no_unknown_modules -- the PRIMARY
# detector for a nested module boundary. When memql#3165 genuinely creates
# modules, this array gets an explicit entry per module. That edit is the
# friction, and it is the correct friction: it is a one-line, reviewed,
# deliberate statement that the person drawing the boundary also thought about
# what the complement now means.
#
# memql#3240 added the first three: the `wire` tier. What the complement now
# means, having looked: `go list <module>/...` runs in workspace mode, so the
# wire packages are still enumerated and still tested -- the complement did not
# shrink. The count is unchanged at 181 untagged. Each wire module is
# ADDITIONALLY built and vetted with GOWORK=off by the `module-boundaries` lane,
# which is where the boundary itself is enforced.
#
# memql#3767 added `component/frontdoor`. What the complement now means, having
# looked: the same as for the wire tier. `component/frontdoor` and the two
# `cmd/frontdoor*` binaries over it are all still enumerated in workspace mode,
# so `hosts_test.go` runs in this lane and needs no lane of its own; the count
# rose to 184. The module exists because component/envregistry -- itself a module --
# derives a node's issuer and CORS origins from the SAME role-vs-site host rule
# the Ingress generator writes hosts with, and a root-module package cannot be
# imported from a nested one with GOWORK=off.
#
# memql#4970 added `component/skills` and `component/workjournal`, for exactly
# the reason `component/frontdoor` exists: both are imported from `integrations`
# (the planner's bundle mint and the skills integration take the first; the
# Library's analysis pass takes the second), and a root-module package cannot
# be imported from a nested one with GOWORK=off.
#
# What the complement now means, HAVING LOOKED rather than assumed:
#
#	go list github.com/znasllc-io/memql/... | grep -E 'component/(skills|workjournal)$'
#	  github.com/znasllc-io/memql/component/skills
#	  github.com/znasllc-io/memql/component/workjournal
#
# Both are enumerated in workspace mode, so `selection_test.go`,
# `internal_origin_precondition_test.go` and their siblings run in THIS lane and
# need no lane of their own -- and both appear in the complement itself, which
# is the check that matters and is the one that was run:
#
#	scripts/ci/db-gated-packages.sh --complement | grep -cE 'component/(skills|workjournal)$'
#	  2
#
# The complement rose to 191. Each module is additionally built and vetted with
# GOWORK=off by the `module-boundaries` lane, which is where the boundary itself
# is enforced.
#
# Neither is db-gated: `component/skills` is pure over row structs, and
# `component/workjournal` asserts the calls it renders against a recording
# executor rather than against a database -- so neither belongs in
# DB_GATED_TREES above, and adding one there would move real coverage out of
# every lane that runs without Postgres.
# epic memql#4966 added `component/work`, the work spine's PURE decision layer
# (compile order, symptom rules, postconditions, ceilings, replay modes). What
# the complement now means, having looked -- and MEASURED rather than assumed,
# because this is the question the entry exists to make somebody answer:
# `go list github.com/znasllc-io/memql/...` runs in workspace mode and DOES
# enumerate `component/work`, so its tests run in this lane and it needs no lane
# of its own. Confirmed by `make test` reporting
# `ok github.com/znasllc-io/memql/component/work`. It is ADDITIONALLY built and
# vetted with GOWORK=off by `module-boundaries`, which is where the boundary
# itself is enforced.
#
# It is a module rather than a package because it must stay a LEAF: it is
# imported by both `integrations/work` and `integrations/planner`, and its whole
# value is that it reaches no engine, no provider and no database -- which is
# what lets the spec's headline claims be proved as properties of a function
# over values. A go.mod with no internal requires is what keeps that true under
# GOWORK=off rather than by convention.
#
# `integrations/work` is NOT here and must not be: it is a package inside the
# existing `integrations` module, not a module.
#
# epic memql#5402 added `component/procedure`, the LEARNING half's pure
# algorithms (canonicalize, symbolize, mine, structure, generalize, classify,
# score, select). It exists for exactly the reason component/work,
# component/frontdoor and component/skills do: it is imported from
# `integrations`, and a root-module package cannot be imported from a nested
# one with GOWORK=off. component/proving answers the same purity question with
# a package boundary INSTEAD of a module, and that answer was unavailable here
# for that one reason.
#
# What the complement now means, having MEASURED rather than assumed -- which
# is the question this entry exists to make somebody answer:
#
#	go list github.com/znasllc-io/memql/... | grep -cE 'component/procedure$'
#	  1
#	scripts/ci/db-gated-packages.sh --complement | grep -cE 'component/procedure$'
#	  1
#
# It is enumerated in workspace mode and it appears in the complement itself,
# so its golden tests run in THIS lane and it needs no lane of its own. The
# complement stands at 190.
#
# It is NOT db-gated, and adding it to DB_GATED_TREES would be a mistake rather
# than a precaution: every function in it is a decision over values, and the
# module CANNOT reach a database by construction (its own purity_test.go makes
# that a build-graph fact). Putting it in the gated set would move real
# coverage out of every lane that runs without Postgres.
#
# `integrations/procedure` is NOT here and must not be: like `integrations/work`
# it is a package inside the existing `integrations` module.
#
# epic memql#4977 added `component/compose`, the Materializer's PURE half --
# the format writers and the provenance they embed, as functions from values
# to bytes. What the complement now means, having looked and MEASURED rather
# than assumed, because that is the question this entry exists to make
# somebody answer:
#
#	go list github.com/znasllc-io/memql/... | grep -cE 'component/compose$'
#	  1
#
# So it IS enumerated in workspace mode, its tests run in THIS lane, and it
# needs no lane of its own. It is ADDITIONALLY built and vetted with
# GOWORK=off by `module-boundaries`, which is where the boundary is enforced.
#
# It is NOT db-gated and must not join DB_GATED_TREES: every test in it is a
# property of a function over values -- render this draft in this format,
# check what the bytes carry -- with no engine, no provider and no blob
# storage anywhere near it. Moving it there would take real coverage out of
# every lane that runs without Postgres.
#
# It is a module rather than a package for `component/work`'s reason, one
# step further: it must stay a LEAF so the epic's headline claim about
# provenance is checkable without a cluster. Its only requires are one pure
# vendor PDF writer and `core/num`, and a go.mod is what keeps that true
# under GOWORK=off rather than by convention.
#
# `integrations/compose` is NOT here, for `integrations/work`'s reason: it is
# a package inside the existing `integrations` module.
#
# epic memql#5477 added `component/pipelines`, Pipelines' PURE half -- the
# manifest's pipeline: block, the compiled plan, the event-to-mode table, the
# affected set and the executor contract the substrate's runner implements.
# It is a module for procedure's reason and no other: the substrate's runner
# lives in the `integrations` module, which cannot import a root-module
# package with GOWORK=off. What the complement now means, MEASURED:
#
#	go list github.com/znasllc-io/memql/... | grep -cE 'component/pipelines$'
#	  1
#	scripts/ci/db-gated-packages.sh --complement | grep -cE 'component/pipelines$'
#	  1
#
# It is enumerated in workspace mode and sits in the complement, so its tests
# run in THIS lane. It is NOT db-gated and must not join DB_GATED_TREES: its
# purity_test.go makes "reaches no database" a build-graph fact.
# `component/pipelinerun`, the engine side, is a root-module package and is
# covered by the root pattern like any other.
#
# The account export (design record
# docs/superpowers/specs/2026-11-12-account-export-design.md) added
# `component/accountexport`: the export file's format, as a writer, a checker
# and the registry of hand-overs. It is a module for procedure's reason and no
# other: `integrations/accounts` writes a file and lives in the `integrations`
# module, which cannot import a root-module package with GOWORK=off. Its one
# require is the age encryption library. What the complement now means,
# MEASURED:
#
#	go list github.com/znasllc-io/memql/... | grep -cE 'component/accountexport$'
#	  1
#	scripts/ci/db-gated-packages.sh --complement | grep -cE 'component/accountexport$'
#	  1
#
# It is enumerated in workspace mode and sits in the complement, so its tests
# run in THIS lane. It is NOT db-gated and must not join DB_GATED_TREES: it
# reads and writes bytes and reaches no database.
#
# The generic calls capability added `component/calls`: the pure call rules
# (admission, queue order, the host-left countdown, schedules, grants, keys,
# links and calendar files), standard library only. It is a module for
# procedure's reason and no other: `integrations/calls` imports it and lives in
# the `integrations` module, which cannot import a root-module package with
# GOWORK=off. What the complement now means, MEASURED:
#
#	go list github.com/znasllc-io/memql/... | grep -cE 'component/calls$'
#	  1
#	scripts/ci/db-gated-packages.sh --complement | grep -cE 'component/calls$'
#	  1
#
# It is enumerated in workspace mode and sits in the complement, so its tests
# run in THIS lane. It is NOT db-gated and must not join DB_GATED_TREES: its
# purity_test.go makes "reaches no database" a build-graph fact.
#
# Cockpit is a separate release module already included by go.work. Its
# packages remain in the non-DB complement: the generic Go lanes own unit
# tests/build/vet, as memql-package.yaml declares. The separate Cockpit lanes
# still add Docker integration and macOS computer-use validation; the local
# `make cockpit-test` target remains available for the focused module suite.
readonly KNOWN_GO_MOD_DIRS=(
	"."
	"cockpit"
	"component/accountexport"
	"component/actions"
	"component/architecture"
	"component/auth"
	"component/automations"
	"component/bus"
	"component/bus/gen"
	"component/calls"
	"component/compose"
	"component/config"
	"component/database"
	"component/deploycontrol"
	"component/events"
	"component/fileprocessor"
	"component/frontdoor"
	"component/work"
	"component/envregistry"
	"component/grpc"
	"component/grpc/gen"
	"component/healing"
	"component/identity"
	"component/identity/admin"
	"component/inbound"
	"component/language"
	"component/language/annotations"
	"component/language/ast"
	"component/language/dslclause"
	"component/utcp"
	"component/memql"
	"component/metadata"
	"component/metrics"
	"component/node"
	"component/node/gen"
	"component/observe"
	"component/outbound"
	"component/pipelines"
	"component/planner"
	"component/procedure"
	"component/provenance"
	"component/retention"
	"component/router"
	"component/safety"
	"component/secret"
	"component/server"
	"component/service"
	"component/skills"
	"component/worker"
	"component/workjournal"
	"core"
	"docs"
	"dsl"
	"integrations"
	"integrations/email"
	"integrations/openai"
	"integrations/stt"
)

usage() {
	cat >&2 <<'EOF'
usage: db-gated-packages.sh (--trees | --patterns | --complement | --complement-cacheable)

  --trees                 one repo-relative tree per line (the canonical set)
  --patterns              the `./<tree>/...` patterns db-tests passes to `go test`
  --complement            every package NOT under a db-gated tree
  --complement-cacheable  the complement minus the root package, which must
                          always run uncached (see print_complement_cacheable)
EOF
}

print_trees() {
	printf '%s\n' "${DB_GATED_TREES[@]}"
}

print_patterns() {
	local t
	for t in "${DB_GATED_TREES[@]}"; do
		printf './%s/...\n' "$t"
	done
}

# verify_module_path fails if MODULE_PATH is not a module in scope.
#
# The pin above trades "always current" for "never malformed". This is the
# other half of that trade: if the module is ever renamed, this aborts with a
# named fix instead of quietly producing a complement that excludes nothing
# (every db-gated pattern would stop matching) or everything.
#
# The module list is read whole before it is searched. Piping `go list -m`
# straight into `grep -q` is a race under `set -o pipefail`: grep exits at its
# first match, `go list` is killed by SIGPIPE while it writes the rest, and the
# pipeline fails although the module was found. It happened on a loaded runner
# with two modules in scope, and the refusal named the module among the
# "Modules found" it had just said were not there.
verify_module_path() {
	local modules
	modules="$(go list -m 2>/dev/null || true)"
	if grep -Fxq "${MODULE_PATH}" <<<"${modules}"; then
		return 0
	fi
	echo "db-gated-packages.sh: '${MODULE_PATH}' is not a module in scope here." >&2
	echo "  Modules found: $(go list -m 2>&1 | tr '\n' ' ')" >&2
	echo "  If the module was renamed or moved, update MODULE_PATH in this script." >&2
	return 4
}

# script_repo_root prints the repo root, derived from THIS FILE's own location.
#
# Not `$PWD` and not `git rev-parse`: the meaning of "the repo" must not depend
# on where the caller happened to be standing, and the walk below has to cover
# the same tree the toolchain reads whether or not this is a git checkout.
script_repo_root() {
	cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd
}

# find_go_mod_dirs prints every directory beneath the repo root that contains a
# `go.mod`, repo-relative, `.` for the root itself.
#
# The FILESYSTEM, not `git ls-files`: an untracked or gitignored `go.mod`
# truncates `go list` exactly as a committed one does, because the toolchain
# reads the disk.
#
# `.git` and `node_modules` are pruned, for DIFFERENT reasons -- an earlier
# revision of this comment claimed one reason for both and was wrong about
# node_modules:
#
#   .git          cannot hold a package the module pattern covers. True.
#   node_modules  CAN. Measured: planting `sdk/ts/node_modules/gopkg/g.go`
#                 takes `go list <mod>/...` from 183 to 184, so a `go.mod`
#                 beside it would truncate and this walk would not see it.
#
# It stays pruned anyway, deliberately. npm packages do ship Go source, and a
# vendored `go.mod` under node_modules is a FALSE REFUSAL that breaks CI for a
# tree that is perfectly fine -- a worse failure than the blind spot, which
# requires Go source in an npm dependency to be reachable by the main module's
# pattern. Accepted residual, recorded rather than hidden.
#
# `find`'s exit status is CAPTURED, not consumed through a process
# substitution. `while read < <(find ...)` discards it, and a walk that hit an
# unreadable directory and returned a PARTIAL list would then read as "no
# nested modules" -- the same swallow-the-status shape this whole file exists
# to refuse, one level down.
find_go_mod_dirs() {
	local root="$1" raw status=0 f rel
	raw="$(find "${root}" \( -name .git -o -name node_modules \) -prune -o -name go.mod -print)" || status=$?
	if ((status != 0)); then
		echo "db-gated-packages.sh: walking '${root}' for nested 'go.mod' files FAILED" >&2
		echo "  (find exit ${status}). A partial walk cannot be distinguished from a clean" >&2
		echo "  tree, so this refuses instead of guessing." >&2
		return 5
	fi
	if [[ -z "${raw}" ]]; then
		return 0
	fi
	while IFS= read -r f; do
		rel="${f#"${root}/"}"
		if [[ "${rel}" == "go.mod" ]]; then
			printf '.\n'
		else
			printf '%s\n' "${rel%/go.mod}"
		fi
	done <<<"${raw}" | sort
}

# verify_no_unknown_modules is the PRIMARY detector for the failure this script
# exists to refuse (memql#3165 review).
#
# The thing that silently shrinks `go list <module>/...` is a nested `go.mod`.
# Every earlier guard inferred that from a symptom -- an empty list, a short
# list, a count below a floor -- and every one of those inferences has a range
# it cannot see past: a leaf tree like scripts/ or cmd/ leaves with exit 0 and
# takes only 16-19 packages with it, which no floor loose enough to live with
# will ever notice (see MIN_COMPLEMENT).
#
# So assert the CAUSE. A `go.mod` this script does not know about is
# unambiguous, needs no calibration, and cannot drift with package churn. When
# memql#3165 draws a real boundary, KNOWN_GO_MOD_DIRS gets an explicit entry
# and whoever adds it has to look at what the complement now covers.
verify_no_unknown_modules() {
	local root dirs dir known ok status=0 found=0
	local -a unknown=()

	# Every substitution below states its own `|| return`. This function runs
	# inside print_complement, which runs inside a command substitution in
	# `--complement-cacheable` mode -- where `set -e` is suspended and an
	# implicit abort simply does not happen (see print_complement_cacheable).
	root="$(script_repo_root)" || return 5
	if [[ -z "${root}" || ! -d "${root}" ]]; then
		echo "db-gated-packages.sh: cannot resolve the repo root from this script's own" >&2
		echo "  location; the nested-module check cannot run, so it refuses." >&2
		return 5
	fi

	# The walk and `go list` must agree on WHICH tree they are talking about.
	# script_repo_root is derived from ${BASH_SOURCE[0]}; `go list` resolves
	# against $PWD. When those differ -- this script invoked from inside a
	# different checkout -- the walk clears a clean tree while `go list`
	# enumerates a truncated one, and the complement is silently short.
	# Demonstrated: cwd on a copy carrying `scripts/go.mod`, guard silent,
	# 150 packages printed. PWD-independence is the WRONG invariant here;
	# agreement is the right one.
	#
	# Name the main module EXPLICITLY. A bare `go list -m` prints one line per
	# module in the build list, and under a go.work that is every workspace
	# module -- four lines since memql#3240, which this comparison then treated
	# as a single directory name and refused on. Naming the module pins it to
	# the one root both sides mean.
	local golist_root
	golist_root="$(go list -m -f '{{.Dir}}' "${MODULE_PATH}" 2>/dev/null)" || golist_root=""
	if [[ -n "${golist_root}" ]] && [[ "$(cd -- "${golist_root}" && pwd -P)" != "$(cd -- "${root}" && pwd -P)" ]]; then
		echo "db-gated-packages.sh: this script and the Go toolchain disagree about the repo:" >&2
		echo "    this script walks : ${root}" >&2
		echo "    go list resolves  : ${golist_root}" >&2
		echo "  The nested-module walk would clear one tree while the package list came from" >&2
		echo "  another, so the complement could be silently truncated. Run this from the" >&2
		echo "  repo it lives in (ci.yml invokes it relatively from the repo root)." >&2
		return 5
	fi
	dirs="$(find_go_mod_dirs "${root}")" || status=$?
	if ((status != 0)); then
		echo "db-gated-packages.sh: the nested-module check could not enumerate 'go.mod'" >&2
		echo "  files (exit ${status}); refusing rather than reporting a tree it did not walk." >&2
		return 5
	fi

	while IFS= read -r dir; do
		if [[ -z "${dir}" ]]; then
			continue
		fi
		found=$((found + 1))
		ok=0
		for known in "${KNOWN_GO_MOD_DIRS[@]}"; do
			if [[ "${dir}" == "${known}" ]]; then
				ok=1
				break
			fi
		done
		if ((ok == 0)); then
			if [[ "${dir}" == "." ]]; then
				unknown+=("go.mod")
			else
				unknown+=("${dir}/go.mod")
			fi
		fi
	done <<<"${dirs}"

	# Zero `go.mod` files anywhere means the walk did not see the repo. That is
	# not "no nested modules", it is "this check verified nothing", and it fails
	# closed for the same reason everything else here does.
	if ((found == 0)); then
		echo "db-gated-packages.sh: found NO 'go.mod' anywhere under '${root}'." >&2
		echo "  The nested-module check cannot verify what it was written to verify, so it" >&2
		echo "  refuses rather than report a clean tree it never actually walked." >&2
		return 5
	fi

	if ((${#unknown[@]} == 0)); then
		return 0
	fi

	echo "db-gated-packages.sh: NESTED MODULE this script does not know about:" >&2
	local u
	for u in "${unknown[@]}"; do
		echo "      ${u}" >&2
	done
	echo "  A 'go.mod' beneath the repo root removes every package under it from" >&2
	echo "  'go list ${MODULE_PATH}/...'. When that tree has no external importers the" >&2
	echo "  removal is SILENT -- exit 0, no diagnostic, a shorter complement -- and" >&2
	echo "  'go test' then runs a smaller suite than this script reports. Measured, a" >&2
	echo "  'go.mod' at scripts/ costs 19 of 170 packages and trips no count floor loose" >&2
	echo "  enough to live with, which is why this check asserts the CAUSE and not a" >&2
	echo "  symptom." >&2
	echo "  If the module boundary is DELIBERATE (memql#3165), add its directory to" >&2
	echo "  KNOWN_GO_MOD_DIRS in this script and decide, in the same edit, what the" >&2
	echo "  complement should now cover -- the packages inside a new module are NOT in" >&2
	echo "  '${MODULE_PATH}/...' and need a lane of their own." >&2
	echo "  If it is NOT deliberate, delete it." >&2
	return 5
}

# MIN_COMPLEMENT is a SECONDARY, coarse backstop -- not the detector.
#
# Measured at 170 packages (169 cacheable, i.e. minus the root package) on
# 2026-08-06. Re-measure with:
#
#	scripts/ci/db-gated-packages.sh --complement | wc -l
#
# HONEST STATEMENT OF ITS RANGE (memql#3165 review; the previous version of
# this comment was measured wrong, and the correction is the point).
#
# It used to claim a `go.mod` under component/language, component/database,
# integrations/ or app/ truncates "with exit 0 and no diagnostic" at
# 154/146/135/152, three of which trip the floor. Re-measured against real
# nested `go.mod` files and the real toolchain, ALL FOUR exit 1 (`go list`
# prints 175/179/147/182 lines and still fails) because every one of those
# trees has EXTERNAL IMPORTERS -- the root module still imports packages that
# have just left it, so the load fails loudly. They are caught by the
# exit-status check in print_complement, NOT by this floor. The floor's stated
# justification described no case it actually catches.
#
# A tree can truncate with exit 0 only when NOTHING OUTSIDE IT IMPORTS IT.
# Measured, those are the leaf trees, and this is what they cost:
#
#	go.mod at scripts/        exit 0, complement 151   (-19)
#	go.mod at cmd/            exit 0, complement 154   (-16)
#	go.mod at sdk/go          exit 0, complement 163   (-7)
#	go.mod at cmd/memql-lsp   exit 0, complement 167   (-3)
#	go.mod at component/utcp   exit 0, complement 169   (-1)
#
# 21 of 170 packages must vanish before a floor of 150 fires. The LARGEST
# silent truncation this repo can produce is 19. So the floor catches NONE of
# the realistic silent cases -- which is why verify_no_unknown_modules exists
# and asserts the root cause directly instead of inferring it from a count.
#
# The floor is kept anyway, as a coarse net under everything the direct check
# cannot see: a `go list` that returns a short list for some reason nobody has
# thought of yet, with exit 0 and no new `go.mod` anywhere. It is not tightened
# to catch a 3-package truncation, because a floor that tight would fire on
# ordinary package deletion and get lowered by whoever hits it under time
# pressure -- a guard that gets edited away is worth less than a looser one
# that never cries wolf. The 12% headroom buys "never cries wolf"; it does not
# buy detection, and this comment no longer claims it does.
readonly MIN_COMPLEMENT=150

# count_lines counts the lines in a variable, treating empty as 0.
#
# `printf '%s\n' "" | wc -l` is 1, not 0, which is exactly the kind of
# off-by-one that would let a zero-package list clear a floor comparison.
count_lines() {
	if [[ -z "$1" ]]; then
		echo 0
	else
		printf '%s\n' "$1" | wc -l
	fi
}

# print_complement lists every package in the module except those under a
# db-gated tree.
#
# Anchored with a leading `/` and matched to a `/` or end-of-string boundary so
# a future package named e.g. `component/memqlx` is not swallowed by the
# `component/memql` entry.
#
# The `go list` selector is the module pattern rather than `./...` for the same
# reason MODULE_PATH is pinned: `./...` silently narrows to whichever module
# owns the working directory, so a `go.mod` added beneath the root would drop
# packages out of the complement with no diagnostic and CI would run a smaller
# suite than it reports.
print_complement() {
	# `|| return $?`, NOT a bare call (memql#3165 review). `set -e` is
	# SUSPENDED inside a command substitution subshell, and
	# print_complement_cacheable calls this function inside one -- so a bare
	# `verify_module_path` aborts when `--complement` is invoked directly and
	# is SILENTLY IGNORED when `--complement-cacheable` is. Measured against a
	# `go` stub whose `go list -m` reports a renamed module:
	#
	#	--complement            exit=4  printed=0     <-- guard fires
	#	--complement-cacheable  exit=0  printed=169   <-- guard bypassed
	#
	# Only an EXPLICIT return propagates out of a substitution, so every guard
	# in this function states one. The two modes must refuse identically or
	# the one CI actually calls is the one that does not.
	verify_module_path || return $?
	verify_no_unknown_modules || return $?

	local pattern="" t
	for t in "${DB_GATED_TREES[@]}"; do
		pattern+="${pattern:+|}^${MODULE_PATH}/${t}(/|\$)"
	done

	# NO `|| true` on this pipeline, and that is load-bearing (memql#3165
	# review). `go list` prints every package it COULD load on stdout and
	# still exits non-zero when any package fails to load, so a swallowed
	# exit status leaves `out` non-empty and TRUNCATED: the empty check below
	# passes, the script exits 0, and CI runs a smaller suite than it reports
	# -- the memql#2972 fail-open, reintroduced by the one construct that
	# looks like defensive coding. Measured A/B against a `go` stub that
	# prints 180 of 183 packages and exits 1, as the real toolchain does on a
	# partial load failure:
	#
	#	714ccbb4 (bare pipeline)  exit=1  167 packages printed
	#	1d13eef6 (`|| true`)      exit=0  167 packages printed  <-- fail-OPEN
	#	here     (status kept)    exit=5    0 packages printed
	#
	# `set -o pipefail` makes the pipeline's status non-zero if EITHER stage
	# fails, and every non-zero status is fatal here: grep's "no lines
	# selected" (1) means an empty complement, grep's usage error (2) means a
	# malformed pattern, and go list's (1) means an incomplete answer. There
	# is nothing to distinguish, only to refuse.
	local out status=0
	out="$(go list "${MODULE_PATH}/..." | grep -Ev "${pattern}")" || status=$?
	if ((status != 0)); then
		echo "db-gated-packages.sh: enumerating packages FAILED (exit ${status})." >&2
		echo "  'go list ${MODULE_PATH}/... | grep -Ev <db-gated>' did not succeed, so the" >&2
		echo "  complement cannot be trusted -- and note that 'go list' prints what it COULD" >&2
		echo "  load on stdout while still exiting non-zero, so the output being non-empty is" >&2
		echo "  NOT evidence that it is complete." >&2
		echo "  Refusing to print it: the caller would run a smaller suite than it reports." >&2
		echo "  Fix the load error 'go list ${MODULE_PATH}/...' reports; do not add '|| true'." >&2
		return 5
	fi

	local count
	count="$(count_lines "${out}")"
	if ((count < MIN_COMPLEMENT)); then
		echo "db-gated-packages.sh: the complement is ${count} packages, below the floor of" >&2
		echo "  ${MIN_COMPLEMENT} -- so it is TRUNCATED, not merely small, and this script fails" >&2
		echo "  closed rather than hand the caller a short list that tests green." >&2
		echo "  This is the SECONDARY backstop, and reaching it is informative: the direct" >&2
		echo "  nested-module check above already passed, so the usual cause -- a 'go.mod'" >&2
		echo "  beneath the repo root -- has been RULED OUT and something else shrank the" >&2
		echo "  list. Look at what 'go list' actually returned:" >&2
		echo "      go list ${MODULE_PATH}/... | wc -l" >&2
		echo "  If the repo genuinely got smaller, re-measure and lower MIN_COMPLEMENT in this" >&2
		echo "  script, recording the new number:" >&2
		echo "      scripts/ci/db-gated-packages.sh --complement | wc -l" >&2
		echo "  Do NOT silence this by lowering the floor to whatever today's count happens" >&2
		echo "  to be without establishing why the count moved." >&2
		return 5
	fi
	printf '%s\n' "${out}"
}

# print_complement_cacheable is the complement MINUS the module's root package.
#
# The root package hosts the repo-sweeping gates (docs_construct_names_test.go,
# product_neutrality_test.go, embed_inventory_test.go, area_graph_dag_test.go,
# ...) that shell out to `git ls-files` or `go list` and then read whatever
# they return. Go's test cache records the files a test OPENS, but it cannot
# record the SET a subprocess returned -- so adding a new `.md` leaves the
# cache key unchanged and the gate reports a stale green over a file it never
# looked at.
#
# That is precisely the fail-open memql#2972 was filed to close, so the root
# package is always run with -count=1 in its own step rather than being made
# cacheable. Everything else keys correctly on its own sources.
print_complement_cacheable() {
	local full
	# `|| return $?` is load-bearing, and the comment it replaces was FALSE
	# (memql#3165 review). It claimed print_complement "fails closed on its
	# own; `set -e` propagates". It does not: bash SUSPENDS `set -e` inside the
	# command-substitution subshell, so only an explicit `return N` crosses the
	# boundary. Every implicit `set -e` abort inside print_complement was
	# swallowed here, and this mode -- the one ci.yml actually calls -- printed
	# a full-looking list at exit 0 while `--complement` refused. Reproduced
	# with a `go` stub whose `go list -m` reports a renamed module:
	#
	#	before  --complement exit=4 / --complement-cacheable exit=0, 169 lines
	#	after   both exit 4, nothing printed
	#
	# print_complement now states an explicit return for each of its guards
	# too, so the propagation is correct on both sides of this boundary rather
	# than only at the seam.
	full="$(print_complement)" || return $?

	local out status=0
	out="$(printf '%s\n' "${full}" | grep -Fxv "${MODULE_PATH}")" || status=$?
	if ((status != 0)); then
		echo "db-gated-packages.sh: subtracting the root package FAILED (exit ${status})." >&2
		echo "  See print_complement." >&2
		return 5
	fi

	# Assert the subtraction removed EXACTLY the root package. `grep -Fxv`
	# removing nothing is silent, so an absent root package -- the tell for a
	# truncated `go list` -- would otherwise pass through as a list the caller
	# is told is "the complement minus the root package" when it is not.
	local full_count out_count
	full_count="$(count_lines "${full}")"
	out_count="$(count_lines "${out}")"
	if ((out_count != full_count - 1)); then
		echo "db-gated-packages.sh: expected the cacheable complement to be the complement" >&2
		echo "  minus exactly the root package '${MODULE_PATH}' (${full_count} -> $((full_count - 1)))," >&2
		echo "  got ${out_count}. Either the root package is missing from the complement (a" >&2
		echo "  truncated 'go list') or it appears more than once. Refusing to print a list" >&2
		echo "  whose composition is not what the caller is told it is." >&2
		return 5
	fi
	printf '%s\n' "${out}"
}

main() {
	if (($# != 1)); then
		usage
		return 2
	fi
	case "$1" in
	--trees) print_trees ;;
	--patterns) print_patterns ;;
	--complement) print_complement ;;
	--complement-cacheable) print_complement_cacheable ;;
	-h | --help) usage ;;
	*)
		echo "db-gated-packages.sh: unknown mode '$1'" >&2
		usage
		return 2
		;;
	esac
}

main "$@"
