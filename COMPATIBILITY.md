# Platform Compatibility

This is the **hub document** for how the MemQL platform repos fit
together at a given point in time. MemQL is the upstream engine, so
this doc lives here; downstream repos link to it.

It answers one question: **given a version of one repo, what versions
of the others does it work with?** The answer is a **pin chain**, not
a single global version number — repos version independently
(see [VERSIONING.md](VERSIONING.md)) and coherence is maintained by
explicit pins rather than lockstep.

## Web deployment destinations

Starting with 0.33.0, repository builds, CI bundle uploads and Library zip uploads stage web builds in the sandbox. Publish the reviewed candidate in Deployables to update production. Existing production domains and bundles keep their addresses. Configure sandbox runtime settings separately. Install the engine before publishing a CallKey client that hands simulated provider operations to the sandbox overlay.

## Fleet pipeline resource contract

The shared-capacity implementation requires
`actionContracts["workerHost.pipeline_step"] = 5` on opted-in workers. It adds
enforced container CPU/memory bounds and shared host admission. The controller
requires that exact action contract; a registration label or a version string
does not replace it. Contract 4 workers and controllers must be upgraded in a
coordinated idle window before Fleet intake resumes. Cockpit 0.22.0 is the first
contract 5 version; 0.21.1 is the last contract 4 release. Cockpit source now lives
in this repository's `cockpit/` module; its release artifacts remain separate.

Deploy the capability before enabling manifest `placement: pool`, selecting an
installed `computePlacement` policy, or switching the admission writer to
version 2. Every agent and workbench must understand the scoped admission file
and `pipelineStepV11` first; a version-2 cloud hold denies every new cloud
allocation. An engine without release trains (removed 2026-11-05) refuses an
admission decision that still carries `allowTrainRuns`, so the writer stops
emitting it before that engine is deployed. See [the pipeline reference](docs/public/operate/pipelines.md#operator-run-admission)
and [worker admission](cockpit/docs/pipelines.md#shared-host-admission). These
contracts describe source behavior, not evidence that an installation has
already been upgraded.

## Fleet permission evidence (September 2026)

MemQL engine **0.22.0** and Cockpit **0.15.1** are the coordinated release for
native macOS app onboarding. Cockpit measures permissions in its running worker
and reports fresh tri-state evidence on registration and heartbeats. Fleet waits
for that evidence and a real inference response before marking onboarding ready.
Deploy the engine before offering the new Cockpit installation from Fleet.

## The repo shape

Every product built on MemQL follows the same constellation (see
[docs/public/operate/downstream-stacks.md](docs/public/operate/downstream-stacks.md)):

| Source | Role |
|---|---|
| `znasllc-io/memql` (this repo) | The engine + node-type binaries (bff / voice / cognition / agent / planner / workbench / utcp / identity) and the wire protocol. **Upstream.** |
| the product's **carrier** repo | Imports MemQL's Go packages, registers its DSL subtree + product integrations through the plugin-SDK seams, and builds the deployable backend (carrier) images. Owns the product's deploy/release estate. |
| the product's **frontend** repo | The SPA and its client-side deploy config. |
| `cockpit/` in `znasllc-io/memql` | The **fleet worker CLI** (display name "MemQL Cockpit"), installed as the `memql` command; the worker run-mode binary. A gRPC client with independent release artifacts. |

The concrete repo names, versions, and pin values for a given product
live in that product's carrier repo (its VERSIONING/COMPATIBILITY
docs), not here.

## The pin chain

The dependency graph points **downward toward MemQL**, and so does the
pinning:

```
  product frontend
      │  deploy/backend-version pins ──►
      ▼
  product carrier  (BFF carrier)
      │  go.mod require + image built from ──►
      ▼
  memql  (engine + protocol)          ◄── Cockpit declares the
                                          min MemQL / protocol it speaks
```

1. **frontend → carrier.** The frontend's `deploy/backend-version`
   file pins the **carrier** version it deploys against. This is the
   one number the product team bumps to move to a newer backend.

2. **carrier → memql.** The carrier imports MemQL's Go packages
   (`app`, `server`, `envregistry`, `core/...`) and mounts its own DSL
   subtree via `dsl.RegisterTree`. It pins the MemQL version it
   builds against and bakes it into the immutable backend image.
   Because the import graph is **carrier → MemQL** (never the
   reverse), MemQL carries no require on any carrier — see the product
   pack repo's docs/operate/deployment-strategy.md.

3. **Cockpit → MemQL (declared minimum).** Cockpit is a gRPC
   client, not part of the backend image, so it is not in the build
   pin chain above. Instead it **declares the minimum MemQL engine /
   wire-protocol version it speaks** and checks the connected
   cluster's reported version against that minimum at connect time.
   Cockpit and the engine can therefore advance on independent
   release cadences as long as the cluster meets Cockpit's declared
   floor. Their source builds use the same monorepo checkout.

### How a deploy resolves

A running product deployment is fully determined by walking the
chain once:

```
  frontend @ deploy/backend-version = carrier vA.B.C
        └─► product carrier vA.B.C  (built against memql vX.Y.Z)
                  └─► memql vX.Y.Z  (immutable memql:X.Y.Z image)
```

One product bump (the `backend-version` pin) transitively fixes one
carrier build, which transitively fixes one MemQL engine build. The
image tag `memql:X.Y.Z` is **write-once / immutable**, which is what
makes each link in the chain a trustworthy pin.

## The platform train

Repos version **independently** by default — MemQL may be at `0.14`
while a carrier is at `0.11` and Cockpit at `0.10`. The pins above
keep any deployed combination coherent without forcing the numbers to
match.

The **exception** is the `1.0.0` cut at the invite-only beta
(~Aug 2026). At the beta, all platform repos are tagged `1.0.0`
**together as a coordinated train** — a single coherent
"first real users" release across the engine, the product's carrier +
frontend repos, and Cockpit. After the train departs, components
resume **independent semver** and the pin chain again does the work of
keeping combinations coherent.

So:

- **Normally:** independent semver + the pin chain. Numbers diverge;
  pins guarantee coherence.
- **At the 1.0 beta:** one coordinated train — everyone tags `1.0.0`
  at once.

See each repo's `VERSIONING.md` for its own baseline and policy; this
repo's is [VERSIONING.md](VERSIONING.md).
