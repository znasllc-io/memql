# One definition of the utcp node's runtime, shared with product backends (2026-12-08)

Requested on 2026-12-08, after a product backend crash-looped in production, by
the session that fixed it. That request left the mechanism to the implementing
session; this record is the choice and its reasons. The owner has not reviewed
it yet.

## Why

A product backend built on the engine's `app.Run` with the `utcp` build tag
(the first is memql-meli's `meli-backend`: the utcp binary plus the product's
routes) is an engine node. It joins the mesh and the shared database, can win
the cluster-wide cron lease and the campaign drain lease that rides it, signs
in to the vendors as the cluster and sends the cluster's mail. So it needs the
pod runtime the engine's utcp node has: the `memql-engine` ServiceAccount, all
of `memql-secrets`, the storage, email, federation, database-pool and package
ConfigMaps, the projected tokens for Azure email, Anthropic and OpenAI, the CA
bundle, the mesh and verifier env, and the instance settings.

On 2026-12-08 `meli-backend` crash-looped on the production installation. Its
hand-written pod spec carried three `memql-secrets` keys and the default
ServiceAccount, and on a domain that is not a local name the email pack refuses
to boot without a mail sender (memql#4477). memql-meli `ef959e88c5b3` fixed it
by copying utcp's pod runtime into the product's `deploy/k8s/base/backend.yaml`
and cloud overlay, held by a hand-written list in its
`scripts/ci/product-overlay.py`. The copy differed from utcp's runtime on the
day it was written: it left out the two identity-token path variables and named
the CA volume differently. Nothing would have noticed the next change to utcp's
runtime until another product pod failed to start.

## The decision

The engine defines the runtime once, as the kustomize Component
`deploy/k8s/components/utcp-node`, and every Deployment that runs the utcp
binary reads it:

- The engine's base lists it under `components:`. `base/utcp.yaml` keeps only
  what is utcp's own: its service name, its listen address (tied to its
  container port and Service), and the issuer placeholder that the instance
  overlays delete. Ports, probes, resources and the security context stay
  there too.
- A product lists the same component by a remote reference pinned to an engine
  commit, the form memql-znas already uses for engine components:
  `https://github.com/znasllc-io/memql//deploy/k8s/components/utcp-node?ref=<commit>&timeout=120s&submodules=false`.
  It labels its backend Deployment `memql/node-type: utcp` and writes only its
  own name, env (service name, listen address, a narrower database pool if it
  wants one), image, ports, probes, resources and security context. It
  appends the instance settings in its own `patches:`, which kustomize applies
  after its `components:`.

How the component applies its fields (its `kustomization.yaml` header has the
detail):

- It selects with `labelSelector: memql/node-type=utcp`, which kustomize
  matches against the Deployment's own metadata (a pod-template label selects
  nothing). Container 0 is taken to be the engine container.
- A strategic merge sets `serviceAccountName` and
  `terminationGracePeriodSeconds` and merges `volumes` by name, so a
  consumer's own volumes stay beside the runtime's.
- Container fields go by index (JSON 6902). A strategic merge matches a
  container by name, every consumer names its own, and a merge naming `utcp`
  would add a second container to a product's Deployment. `env` is appended
  after the consumer's own entries, so a consumer must declare an env list;
  without one the build fails at `/spec/template/spec/containers/0/env/-`.
  `envFrom`, `volumeMounts` and `lifecycle` are set.

What it leaves out, deliberately:

- The instance settings, the `memql-domain` ConfigMap. They are delivered
  after the component by `components/domain-derive` in the engine's overlays,
  by `components/tenant` for a tenant, and by a product's own patch. In the
  component they would be mounted twice wherever one of those runs.
- Everything an installation sets per node: the blob container, the ACME
  issuer, the production instance's removal of the token paths. Those are
  values, not runtime.

## Alternatives considered

1. **A check only, in the engine or the instance repository**, comparing a
   product's rendered Deployment with utcp's. It finds drift but keeps two
   hand-maintained copies, and every runtime change becomes a cross-repository
   chore that turns a product's checks red until someone copies it by hand.
   A check is kept, on the product side, as the second gate: it catches what
   the component cannot (a stale pin, a product patch that overrides the
   runtime).
2. **The product reuses `base/utcp.yaml` itself and renames it.** That brings
   utcp's Service, disruption budget, ports, probes, resources and listen
   address along, and the product must undo each one. Every later change to
   utcp's own fields would then reach the product unasked.
3. **Composing the runtime in the instance repository** (memql-znas patching
   `meli-backend`). It is a third place to keep the runtime, repeated by every
   instance, and a product's local stack would never have it, which breaks
   local parity.
4. **Helm or another template engine.** The deploy path is kustomize and
   ArgoCD everywhere (environment parity), and a template engine would be a
   second way to deploy.
5. **Admission-time injection** (a mutating webhook or a policy engine). It
   adds a cluster dependency, the runtime disappears from every render, and the
   gates read renders.
6. **A vendored copy kept current by a sync script.** It is still a copy, and
   the drift returns the first time the sync is skipped. A remote reference
   pins one engine commit instead.
7. **One component for every engine node type.** The nodes share most of the
   runtime but not all of it: identity runs as `memql-deploy` with its TLS
   volume, workbench as `memql-engine-workbench` with its workspace volume,
   only utcp reads `memql-storage`, and their env differs. A shared core with
   per-node additions is plausible, but only utcp has an outside consumer
   today. Left as a follow-up.

## Tradeoffs and what changes

- **The env order of the engine's utcp changes.** Its own env now comes first
  and the runtime after; no name or value changed. Applying an engine commit
  with this change rolls utcp once. Rendered before and after for the base,
  local, cloud and cloud-entry: identical apart from the order.
- **A product render fetches the engine repository** at the pinned commit
  (kustomize clones the tree at depth 1, about 170 MB unpacked). ArgoCD's repo
  server does the same. The engine repository is public, so no credential is
  needed. A product deployed through the selected-release receiver must also
  have this repository and directory operator-allowed
  ([installation groups](../../internal/ops/installation-groups.md)).
- **The platform graph generator** (`cmd/platformgraph`) reads base files
  without kustomize. It now applies the one component shape the base uses (a
  local Component selected by one label, JSON 6902 env appends and an envFrom
  set, a strategic merge setting the ServiceAccount, the grace period and
  volumes) and refuses every other shape and any remote component. Without it,
  generation failed on the base's `components:` key, and a reader that skipped
  the component would have dropped utcp's node type, database pool and dial
  addresses from the graph.

## The invariant and its gates

A Deployment that runs the utcp engine binary gets its pod runtime from
`components/utcp-node` and from nowhere else, and the engine's rendered utcp
and a product's rendered backend agree on every field the component owns.

Engine gates, in `deploy/k8s/components/utcp-node/component_test.go`:

- `TestUtcpWritesNoRuntimeOfItsOwn`: `base/utcp.yaml` sets no runtime field,
  and every env entry it sets is listed with the reason it is utcp's own.
- `TestAProductBackendGetsUtcpsRuntime`: a product-shaped Deployment
  (`components/examples/utcp-node-product-backend`, container not named
  utcp) renders with exactly utcp's runtime, one container, its own env first
  and the instance settings last.
- `TestEveryOverlayHandsUtcpTheComponentsRuntime`: the local, cloud and
  cloud-entry overlays may add to utcp but change no runtime entry, and keep
  the runtime's envFrom first and in order.
- `TestOnlyUtcpCarriesTheSelectorLabel`: no other engine Deployment would be
  given `MEMQL_NODE_TYPE=utcp`.
- `TestTheRuntimeCarriesWhatABackendNeeds`: the ServiceAccount, the five
  sources the incident and the vendor doors need, the three token audiences,
  and `POD_IP` before `MEMQL_NODE_ADDRESS`, which expands it.
- `TestAConsumerWithNoEnvListIsRefused`: the build fails loudly rather than
  rendering a backend with its runtime env missing.
- `cmd/platformgraph`: `TestTheBaseRecordsUtcpsRuntimeFromItsComponent` and
  the refusal tests in `deploy_component_test.go`.

Product gate, memql-meli `scripts/ci/product-overlay.py` (its `deploy` check
step and its `render` make target): it renders the engine's base at
`backend/engine.commit`, the commit the backend binary is built from, and
requires the rendered backend to carry every runtime entry the engine's utcp
carries there, equal, with no env name defined twice, plus the installation's
settings on the cloud overlay. It compares renders rather than references, so
it holds whatever form the runtime takes at that commit: at v0.35.0 the
runtime was still written in `utcp.yaml`, and the comparison is the same.

## Limitations and unverified behavior

- Verified on renders only: the engine's base, local, cloud and cloud-entry,
  the example, and memql-meli's cloud and local overlays. Neither Application
  has been synced with it. The engine's utcp rolls once when an installation
  pins an engine commit that has the change; `meli-backend` rolls when
  memql-meli's commit is synced. It gains the two token-path variables and the
  CA volume's engine name. Neither vendor's state changes: the production
  installation leaves both federation ConfigMaps' ids empty (read 2026-12-08),
  and since 2026-11-22 the engine reads a token path without ids as no
  configuration (`TestAnthropicTokenFileAloneIsNotAConfiguration`,
  `TestOpenAITokenFileAloneIsNotAConfiguration`). The installation still
  removes the token paths from utcp by name, a rule written for an older
  engine that counted the path.
- Values the production instance repository sets on utcp by name (memql-znas:
  the blob container, the ACME issuer, the token-path removals) do not reach a
  product backend; what it sets on a shared ConfigMap (the emptied federation
  ids) does. memql-meli repeats the two values it needs in its cloud overlay.
  Delivering instance values through a ConfigMap every engine node reads would
  end that; not done here.
- Values the engine's local overlay adds to its nodes by name (the capture
  mail transport, the front door's CA, the installer's bootstrap envFrom) do
  not reach a product backend in a local stack.
- The component assumes container 0 is the engine container.
- `components/tenant` does not delete the base's issuer placeholder, unlike
  `components/domain-derive`. That predates this change and is not part of it.
