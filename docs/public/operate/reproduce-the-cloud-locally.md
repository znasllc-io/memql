---
title: Reproduce the cloud locally (k3d + ArgoCD)
audience: public
status: stable
area: operate
sinceVersion: 0.9.36
owner: znas
---

# Reproduce the cloud locally (k3d + ArgoCD)

The k3d + ArgoCD cluster is the **blessed local dev topology** (memql#2061,
Epic 0 -- Argo parity): boot it with `make up`. It mirrors the cloud cluster
(AKS, `deploy/k8s/`) end to end -- the same Kustomize base, the same
ArgoCD-reconciled manifests, the same `ignoreDifferences`/selfHeal config -- so
the full class of GitOps + cross-node mesh bugs reproduces locally instead of
only after a deploy.

> **MemQL ships ONE installation shape** (epic memql#3943). There is no
> staging-versus-production dimension inside the product: an operator who wants
> a second environment installs a second instance, with its own domain and its
> own ArgoCD. Local and cloud are two INSTALLS of the same system, not two
> environments of one, which is why the only differences enumerated below are
> resource sizes and the sources of DNS, TLS and secrets.

> **Development principle: test across multiple replicas.** Scale the local
> mesh for cross-node validation; the local overlay reduces several services
> to one replica to fit developer machines. Never assume a single process. State/context/events that cross a node
> boundary need explicit plumbing (proxied/forwarded requests don't
> carry another node's session state; cross-node events need a routing
> rule). Implement AND test for the hop: a green single-node unit test
> is a false signal -- exercise the proxied/cross-node path
> (`test/clustere2e/`, `component/grpc/ai_forward_test.go`) and verify
> on this cluster. See the "Multi-node is the DEFAULT" rule in the
> root `CLAUDE.md`. (Bugs this would have caught: memql#1448, #1412,
> #1388.)

## What "parity" means here

| Aspect | Local cluster | Cloud cluster | Parity |
|---|---|---|---|
| Orchestrator | ArgoCD (k3d) | ArgoCD (AKS) | identical |
| Manifests | `deploy/k8s/overlays/local/` | `deploy/k8s/overlays/cloud/` | same base, values differ |
| Node-type split | identity / bff / utcp / agent / planner / workbench / edge | same node roles | same engine; product DSL and clients come from downstream repositories |
| Build model | engine (`Dockerfile`) for ALL node types (`memql-<type>:local`), product-agnostic | same product-agnostic engine images | identical -- a product's DSL mounts at runtime via `MEMQL_DSL_PATH` (the `dsl-bundle` component), not a per-product image; see [downstream-stacks.md](downstream-stacks.md) |
| Replicas per mesh node (default) | **1** (scale to 2 with `make scale N=2`) | **2**; scaled to 0 when idle | equivalent once scaled -- the saving is the idle time, not the width |
| Per-replica node id | `fieldRef: metadata.name` (downward API, same as the cloud) | `fieldRef: metadata.name` | **identical** |
| `MEMQL_NODE_ID` uniqueness | enforced by fieldRef -- unique per pod | enforced by fieldRef | identical |
| ArgoCD `ignoreDifferences` | `/spec/replicas` excluded | same | identical |
| Pipeline queue | Kueue (`deploy/kueue`, registered by `make up`) and `pipelines-capacity` in the local overlay: two steps at once, today's step requests | the same controller and component, composed by an installation above its overlay with its own budgets | same controller, queue, strict order and promoter; only the budgets and step requests differ |
| Database | CloudNativePG Cluster (`memql-db`), 1 instance, WAL + base backups to Azurite | CloudNativePG Cluster (`memql-db`), 3 instances across 3 zones, WAL + base backups to Azure Blob | config only -- **same operator + manifests since memql#3846**; only instances/sizes/backup destination differ |
| Connection pooler | not present locally (single db-pool pod, direct) | not present -- both DSNs point at `memql-db-rw` directly; a PgBouncer `Pooler` ships ready but not enabled (`cnpg-db/optional/pooler`) | config only |
| Blob storage | Azurite emulator | Azure Blob | config only |
| Secrets / keys | dev defaults (seeded by `make secrets`) | Key Vault via ESO | config only |
| ExternalSecrets | deleted by `$patch: delete` in local overlay | present | config only |
| Ingress | k3s-bundled traefik front door (`identity`, `api`, `utcp`, and `os` under `memql.localhost`, mkcert TLS) | ingress-nginx | divergent -- traefik vs nginx |
| Digest-pinning gate | skipped for the `local` overlay in `scripts/deploy/drift-check.sh` (`check_rendered`'s `ENV=local` branch, which still asserts the overlay renders) | enforced | divergent -- justified |

## Prerequisites

- **The machine** -- the whole cluster and its local models run on it, so it
  needs the [one-machine minimum requirements](minimum-requirements.md#one-machine-the-entire-cluster).
  `make up` checks them before `k3d cluster create` and refuses a new cluster
  below them; `make up ALLOW_BELOW_MINIMUM=1` creates it anyway, with a
  warning. An existing cluster is never refused.
- **docker** -- Docker Desktop or Colima (must be running).
- **k3d** -- `brew install k3d`.
- **kubectl** -- `brew install kubectl`.
- **mkcert** -- `brew install mkcert`. The front door terminates TLS with a
  browser-trusted `*.memql.localhost` wildcard; `make secrets` issues that pair
  for you (see [Front-door TLS](#front-door-tls) below), but it needs mkcert
  and a root CA on the machine.
- **certutil** -- `sudo apt-get install -y libnss3-tools` on Debian/Ubuntu, `brew install nss` on macOS (Firefox's trust store is NSS on both; Safari and Chrome read the system keychain and need nothing extra). `scripts/install/nss-tools.sh` installs it for you and picks the right package manager.
  (`nss-tools` on Fedora/RHEL, `nss` on Arch). Firefox and Chrome on Linux read
  their own NSS trust store rather than the system one, and mkcert can only
  write it through certutil. Without it mkcert warns and exits 0, so the pair
  is issued, the cluster comes up, and every browser refuses the front door --
  which is why it is now a hard prerequisite (memql#3560). On macOS the system
  keychain covers Safari and Chrome; only Firefox needs NSS, so it is not
  required there.

  Every `make secrets` checks for it, not only the first (memql#3730), because
  every run now re-checks that the front-door pair covers the domain. On a
  machine with **no browser at all** -- a headless box, a CI runner -- waive
  browser trust instead of installing it:

  ```bash
  MEMQL_LOCAL_TLS_ALLOW_MISSING_CERTUTIL=1 make secrets
  ```

  The front door then works for `curl`, the SDKs and the Cockpit, and stays
  untrusted in Firefox and Chrome. `--allow-missing-certutil` is the same waiver
  when calling `scripts/k3d/seed-secrets.sh` directly.
- **git** -- the cluster's ArgoCD Application points at the current git branch;
  you must push your branch before ArgoCD can sync it.

### Front-door TLS

One-time, per machine -- creating a root CA writes to the system trust store,
so it stays a deliberate step and never a prompt:

```bash
bash scripts/install/mkcert-setup.sh --confirm=install-memql-ca
```

The confirmation phrase is only needed if you have no mkcert CA yet. An
existing CA is never regenerated -- it may be signing certificates for your
other local stacks -- but `mkcert -install` IS run against it, because a CA on
disk is not evidence that anything trusts it. mkcert creates the CA first and
trusts it second, so an interrupted first run leaves a real CA that no browser
accepts; the run that follows completes the trust rather than reading the
file's presence as proof the work is done (memql#3560).

Trusting a CA writes to the system trust store, which needs a password. Run
this in a terminal: from a process with no terminal attached -- a VS Code
extension host, a CI step -- sudo has nowhere to prompt, and the capability
refuses with exit 4 and the exact command to run instead.

After that, `make up` / `make secrets` issue the `*.memql.localhost`
pair at `~/.memql/certs/dev.{crt,key}` when it is absent, reuse it when it is
present **and covers the domain being served**, and load it into the cluster as
the `memql-front-door-tls` Secret that both front-door ingresses reference.
Override the location with `MEMQL_LOCAL_TLS_CERT` / `MEMQL_LOCAL_TLS_KEY` (or
`--tls-cert` / `--tls-key`).

A pair that does **not** cover the domain is REISSUED -- with a warning naming
both the names it carried and the names it needed, and
`frontDoorTlsSource: reissued` in the result envelope (memql#3730). Reuse was
previously conditional on the file merely EXISTING, so a machine that ran the
local stack before the domain rename (memql#3593) kept seeding a valid
certificate for a domain that no longer exists: traefik had nothing matching the
requested SNI, served its own default certificate instead, and `make secrets`
reported `ok: true` over it -- permanently, because re-running it changed
nothing. A reissue overwrites the pair in place, so a hand-made certificate you
want kept belongs somewhere `MEMQL_LOCAL_TLS_CERT` points at, and must cover
`*.<domain>` and `<domain>`. A re-run over a pair that already covers them never
rotates it; deliberate reissue of a matching pair is `mkcert-setup.sh --force`.

Which domain it is checked against is, in order: `--domain` / `make secrets
DOMAIN=...`, then **the domain this cluster already serves** (the `memql-domain`
ConfigMap), then `memql.localhost`. The cluster tier matters on a custom-domain
cluster: without it, a plain `make secrets` would check the pair against
`memql.localhost` and reissue over your `lab.example.com` certificate.

`frontDoorTlsCoverageVerified` in the envelope says whether the names were
actually read. Without openssl they cannot be, and the pair is then kept
untouched and reported as **unverified** rather than as covering -- the one
outcome where a run cannot rule out serving the wrong certificate.

The bring-up asserts that `memql-front-door-tls` exists AND that the certificate
inside it covers the front-door hostnames, and FAILS on either (memql#3384,
memql#3730). It has to: traefik answers a missing referenced secret -- or one
holding a certificate for names it was not asked for -- by silently serving its
own `TRAEFIK DEFAULT CERT`, so every TLS client sees an untrusted edge while the
whole mesh reports Available. Without openssl the certificate cannot be read;
the check then says the names were not verified rather than claiming coverage it
did not establish.

Non-browser clients need the CA too. Node (the VS Code extension host, npm
tooling) does **not** read the OS trust store: point it at mkcert's root with

```bash
export NODE_EXTRA_CA_CERTS="$(mkcert -CAROOT)/rootCA.pem"
```

otherwise the connection fails with `unable to verify the first certificate`.

No product sibling repo is required: the engine cluster builds every node
image from this repo's Dockerfile, product-agnostic. A product layers in at
runtime by mounting its DSL bundle at `MEMQL_DSL_PATH` (the `dsl-bundle`
component) -- there are no per-product node images (see
[downstream-stacks.md](downstream-stacks.md)).

No env file is required for `make up`; dev secrets are hardcoded
in `scripts/k3d/seed-secrets.sh` (Azurite well-known key, `memql_dev` Postgres
password).

## Bring it up

```bash
# Single-node (fast, default):
make up

# Multi-node (2 servers + 1 agent, for cross-node mesh testing):
make up SERVERS=2 AGENTS=1
make scale N=2

# Clean slate (nuke + repave -- wipes the in-cluster DB by construction):
make up-refresh
```

`make up` is the full fresh bring-up (`scripts/k3d/bringup.sh`); it does the
following in order:

1. Creates the k3d cluster (default name `memql`), or starts it when it
   exists but is stopped.
2. Installs ArgoCD v2.13.3 (same version as the cloud) via
   `kubectl apply -k deploy/argocd/bootstrap`.
3. Seeds k8s Secrets (`memql-secrets`, `memql-db-app-creds`) via
   `scripts/k3d/seed-secrets.sh`.
4. Applies the ArgoCD Application `memql-local` pointing at
   `deploy/k8s/overlays/local` on the current git branch.
5. Waits for ArgoCD to sync and pods to become Ready (configurable via
   `MEMQL_K3D_ARGOCD_TIMEOUT`, default 300s).
6. Builds + imports the engine images (same as `make dev`) so no pod sits in
   ImagePullBackOff, then waits for every Deployment to become Available.
7. Starts the local calls media server beside the cluster (`make media-up`,
   below), unless `MEDIA=0`. If it does not start, `make up` fails after every
   other step has finished, naming the reason.

`make up-refresh` runs the same bring-up preceded by a purge teardown, so the
in-cluster Postgres is wiped and the environment repaves from scratch. It is
idempotent and honors the same `SERVERS`/`AGENTS`/`REVISION` overrides as
`make up`. Its teardown differs from `make down PURGE=1` in one thing: it
keeps the cluster's token signing key (`~/.memql/k3d/<cluster>/service-account.key`),
so the recreated cluster is the same issuer and public keys already given to a
vendor stay good. `make down PURGE=1` deletes that key, and so does the
editor's **Uninstall Local Cluster** when its install created the key; a key
kept from before the install is left where it is.

### The calls media server

Calls media servers are outside the cluster in every installation: a rented
server for a cloud one, and locally three containers beside k3d (LiveKit, the
Redis it keeps room state in, and Caddy terminating TLS in front of it), from
`deploy/media/compose.yaml`:

```bash
make media-up     # start it (make up runs this last)
make media-down   # stop it and remove its rendered configuration (make down runs this first)
make up MEDIA=0   # bring the cluster up without it (calls then fail; see below)
```

`make secrets` seeds the `memql-calls-media` Secret the bff reads: the provider
(`docker-local`), the control API (`http://host.k3d.internal:7880`, the Docker
host as the cluster's network sees it), the public URL
(`wss://media.<domain>:7443`), 50 seats, and two key pairs, one for rooms and
passes and one for webhooks. The key pairs are generated once and kept on every
later run. `make media-up` reads the same Secret and renders LiveKit's
configuration into `~/.memql/media` (mode 0700, outside every checkout, since it
holds both key pairs). Caddy serves the front door's own mkcert pair, so a
browser that trusts the front door trusts the media server, and LiveKit's
webhooks go back through the front door to `https://api.<domain>/inbound/livekit`.
The same LiveKit template configures a rented production server
([Production media server](calls.md#production-media-server)).

The bff reads the Secret optionally, so a cluster without it starts unchanged
and calls answer that no media server is configured. But `make secrets` seeds it
whether or not the media server runs: with `MEDIA=0`, after `make media-down`,
and on a cluster the editor's installer set up (it seeds the Secrets and does not
start the media server), the Secret is there and the server is not. The bff then
records the media server the Secret names when it boots and keeps it, so a call
is placed on a server that is not running and its join fails when the engine
creates the room. `make media-up` starts the server; nothing needs restarting.

`make down` stops the media server and removes its rendered configuration before
it deletes the cluster, so no container keeps running, and no key pair stays in
`~/.memql/media`, for a cluster that is gone. A dry run of `make media-up`
(`scripts/media/local-up.sh --dry-run=true`) renders the configuration into a
scratch directory, removes it and writes nothing else.

### One local stack at a time

Every local cluster publishes the same host ports (443, 80, 5432, and a
downstream stack's extra ports), so only one runs at a time. `make up` checks
before it creates or starts anything: when another k3d cluster's load balancer
is running, it refuses and names that cluster and the domain it serves. Stop
the other one first with `k3d cluster stop <name>` (it keeps its state) or
`make down` in its repo, or pass `SWITCH=1` to have `make up` stop it for you.
A downstream repo's `make up SWITCH=1` reaches the engine bring-up unchanged.

A cluster that exists but is stopped is started again rather than skipped, and
`make up` points kubectl at the cluster it is bringing up whether it created,
started or found it, so a re-run never applies into whichever cluster kubectl
was pointed at before.

### The pipeline build node

`make up` also creates one more k3d agent, `k3d-<cluster>-build-0`, for
pipeline steps only: it is labelled and tainted
`memql.io/pipeline-pool=builds`, so no serving pod lands on it, and the local
overlay pins every step Job and isolation probe to that pool. Its container is
capped at two thirds of the Docker host's CPUs and memory by default (at least
2 CPUs and 4g), or what you pass.

These caps do not isolate disk I/O: all k3d nodes still share the Docker host's
storage. The local pipeline queue admits two steps at once to limit concurrent
writes (its `pods` budget, `deploy/k8s/overlays/local/pipelines-queue-values.yaml`).
Before raising that number, verify cold-cache builds while monitoring
the serving cluster's storage latency and node restarts; warm-cache passes alone
do not establish that the host can sustain the larger workload.

### The pipeline queue

Steps reach the build node through production's queue: the Kueue controller,
which `make up` registers with cert-manager and CloudNativePG, and the
`pipelines-capacity` component, which the local overlay composes. Each step's Job is
created suspended and admitted in class order, then age; the deadline promoter
moves a waiting step forward as its run nears its ceiling. Kueue's webhooks fail
open, so a controller restart costs a waiting step time, not a failure. To see the
queue:

```bash
kubectl get clusterqueue memql-background
```

```bash
kubectl -n memql-pipelines get workloads
```

A cluster brought up before the queue existed gets the controller and the AppProject
it needs on its next `make up`. Until then, if its Application follows a revision
that composes the queue, Argo CD fails that sync on the unknown kinds and the mesh
keeps running what it had.

```bash
make up BUILD_NODE_CPUS=16 BUILD_NODE_MEMORY=40g   # explicit caps
make up NO_BUILD_NODE=1                             # no build node; steps then wait
```

An existing cluster gains the node on its next `make up`. A value larger than
the Docker host is refused before anything is created. On an existing node,
`make up` applies a new CPU cap in place, but k3d sets memory only when it
creates the node: `make up` reports the memory the node has, and when you
asked for another it names the repair (`k3d node delete
k3d-<cluster>-build-0`, then `make up` again). If the pipelines cache was bound
to another node before the build node existed, `make up` says so and prints
the repair: delete the `memql-pipelines-cache` claim, which holds only caches,
and Argo CD recreates it on the build node.

## Choosing a domain

The cluster is served at `memql.localhost` by default -- an RFC 6761 loopback
name that needs no domain ownership, no DNS provider and no third party. Bring
your own instead with `DOMAIN=`:

    make up DOMAIN=lab.example.com

Everything domain-shaped follows from that one value. It is seeded into the
cluster as the single `MEMQL_DOMAIN` key of the `memql-domain` ConfigMap, and
every node derives its identity base URL, expected issuer, discovery endpoint,
CORS origins and OAuth redirect URIs from it at boot
(`component/envregistry/domain.go`). When the domain differs from the overlay's
committed default, `k3d.up` also emits `spec.source.kustomize.patches` entries
on the ArgoCD Application that repoint every front door the overlay commits:
`api`, `identity`, `utcp`, `os`, `vscode` and `voice`, the TURN route, and the
sites front door's wildcard and apex, so MemQL OS and every hosted site follow
the domain too. No file under `deploy/` names a domain.

### The hosts file is only written when it is needed

The installer points the front-door hostnames at 127.0.0.1 -- unless they
already resolve there. If your own DNS answers 127.0.0.1 for
`api.<domain>`, `identity.<domain>`, `utcp.<domain>`, `os.<domain>` and the
apex, the hosts block is skipped entirely and no elevation prompt appears. A
hostname resolving to some OTHER address is refused rather than shadowed,
naming the address it answered.

Note that a resolver honouring RFC 6761 -- systemd-resolved does -- already
answers every `*.localhost` name on loopback, so on those machines the default
domain needs no hosts entry at all.

### The domain is chosen once

It is baked into every passkey (the WebAuthn RP id is derived from it), every
session and node token (the issuer is `https://identity.<domain>`), the
certificate's SANs and the hosts block. `make up DOMAIN=...` refuses a value
that differs from the one the cluster is already serving; rebuild with
`make up-refresh DOMAIN=...`.

### If a node will not start

`CreateContainerConfigError` naming `memql-domain` means the ConfigMap is
missing. Re-run `make secrets`.

The reference is deliberately not optional. A node with no domain would fall
back to the base manifests' placeholder issuer, boot, form a mesh, and
reject every token with an error naming neither the domain nor the ConfigMap --
so refusing to start is the honest failure.

## Port reference

After `make up`, these host ports are mapped to the k3d cluster:

| Port | Service |
|------|---------|
| `443` | the front door (traefik: TLS terminated here, routed by hostname) |
| `80` | the front door (redirects) |
| `5432` | Postgres -- debug only, never a connection path |

The identity (`8085`) mapping is gone: it was a second entrance to a service
the front door already serves, which is what
[environment-parity.md](environment-parity.md) forbids.

`make media-up` publishes the local calls media server's ports, outside k3d:

| Port | Service |
|------|---------|
| `7443` | Caddy's TLS in front of LiveKit, on loopback: the public URL browsers connect to |
| `7880` | LiveKit's control API, on every interface: the bff reaches it at `host.k3d.internal` |
| `7881` | ICE over TCP, on loopback |
| `7882/udp` | ICE over UDP, on loopback |

The engine overlay includes the product-neutral `bff` API head and MemQL OS,
served by the edge at `https://os.memql.localhost/`. Product-specific clients
and DSL bundles still belong to their own downstream overlays. Clients connect
to the engine through `api.memql.localhost` (TLS on 443, h2c gRPC from traefik
to `svc/bff:50051`); no port-forward is in the normal connection path. See
[environment parity](environment-parity.md). For
low-level gRPC debugging only, a raw port-forward is still available:

```bash
kubectl port-forward -n memql svc/bff 50051:50051   # debug only; not the connection path
```

Access identity: `https://identity.memql.localhost` (front-door TLS -- needs a
`*.memql.localhost` hosts entry; the cert is issued and seeded by `make up` /
`make secrets`, see [Front-door TLS](#front-door-tls)). The front door is the
ONLY entrance; for low-level debugging a raw
`kubectl port-forward -n memql svc/identity 8085:8085` still works.
Access the engine gRPC head: `localhost:50051` (after the port-forward above)

## Inner-loop dev

The workflow after a code change:

```bash
# Rebuild ALL nodes and restart pods:
make dev

# Rebuild a single node type (faster):
make dev NODE=bff
make dev NODE=identity
make dev NODE=agent

# Pull and import upstream infra images (postgres/azurite):
make dev PULL_INFRA=1
```

`make dev` does:

1. `docker build` the node image from this repo's Dockerfile (`BUILD_TAGS=<type>`), product-agnostic; a product delivers its DSL at runtime via `MEMQL_DSL_PATH` (the `dsl-bundle` component), not by rebuilding the image.
2. `k3d image import` -- loads the image into the cluster's containerd.
3. `kubectl rollout restart deployment/<node>` -- triggers a pod roll so
   the new image is used. ArgoCD's `ignoreDifferences` does not cover
   the `restartedAt` annotation so selfHeal won't revert this.

The inner loop is **pure-Argo**: no manifest files are applied directly. The
pod restart is purely at the pod level; ArgoCD still owns the Deployment spec.

Local updates reserve the same machine capacity as Fleet pipelines. A second
update or pipeline cannot start until the reservation is released. The workspace must
have at least 20 GiB available before work begins and before each image build
and import (`scripts/k3d/dev.sh --min-free-disk-mib=20480` changes this floor;
minimum 1024 MiB). This measures the workspace filesystem; Docker's own disk
must also have enough room.

Before restarting pods, the update verifies each imported engine image on every
cluster node, including the SHA-256, size and executable mode of `memql` and
`healthcheck` in its unpacked filesystem. Matching image metadata alone cannot
detect damaged unpacked files after a full disk.

After a healthy rollout, cache maintenance retains at least the two newest
owned builds per node type in host Docker and on each cluster node. Use
`--image-cache-keep=3` to retain more. It preserves tagged, digested, pinned and
referenced images, including stopped containers and cluster images whose host
tag has moved to a newer build. It ignores images without this build path's
ownership labels. Host removal names each reviewed image explicitly and never
prunes parent images, build caches or data volumes. `--no-wait` skips readiness verification and this maintenance. A failed
maintenance operation reports the completed rollout and any confirmed removals,
but the overall update fails and keeps its recovery record.

### Recovering an interrupted local update

A failed or interrupted update retains a separate `local-build.json` record.
This prevents another local update or Fleet pipeline from starting while Docker
may still be working. Even an ordinary compile failure needs reconciliation;
process exit alone does not prove that daemon-side work has stopped.

1. Run `python3 scripts/lib/host_build_guard.py --inspect`. Keep the returned
   `record` digest and inspect the recorded workspace and process group. Wait
   for or stop its remaining processes, and establish that its Docker builds,
   exports, imports and image-removal operations have finished. Use the failed
   operation's logs and Docker build history; if completion cannot be established,
   keep the reservation and investigate rather than clearing it.
2. Reconcile every image the failed operation built or imported with the desired
   ArgoCD Application and Deployment state. For imports, verify the exact Docker
   image ID and both engine executables on every node using the same gate as
   the update. From the checkout, the following verifies one affected image;
   repeat for each affected node type and use the operation's captured image ID:

   ```bash
   source scripts/lib/local_images.sh
   image=memql-bff:local
   image_id='sha256:<captured-image-id>'
   cluster=memql
   proof=$(local_engine_image_proof "$image_id") || exit 1
   nodes=$(local_image_nodes "$cluster") || exit 1
   local_image_matches "$image" "$image_id" || exit 1
   local_image_nodes_match "$image" "$image_id" \
     "$(local_image_canonical_ref "$image")" "$nodes" "$proof" || exit 1
   ```

   These checks make temporary inspection containers and read-only views, then
   remove them; they do not rebuild or import images. Inspect Application sync
   and Deployment rollout status as well. If the failure occurred before any
   import, verify the existing desired images remain healthy; an unimported
   failed build is not a completed deployment. Repair a failed integrity check
   before admitting another update.
3. Only after that reconciliation, acknowledge the **exact inspected record**:

   ```bash
   python3 scripts/lib/host_build_guard.py --recover \
     --record='<digest-from-inspect>' --confirm=reconciled-local-build
   ```

The recovery command takes a fresh exclusive reservation, refuses live recorded
processes or a changed record, and removes only that acknowledged local marker.
The confirmation asserts that Docker and image reconciliation is complete; the
command does not infer it from missing PIDs. Then retry `make dev`. Never delete
or truncate `pipeline.lock` or a `pipeline-slot-<n>.lock` (a machine running
several Fleet steps keeps one per extra step), and never remove Fleet's
interrupted execution records to bypass recovery.

### Rebuilding a wizard-installed cluster

A cluster the install wizard created runs RELEASED images: `k3d.up
--image-registry/--image-tag` writes `spec.source.kustomize.images` overrides
onto the ArgoCD Application, pinning every node to a registry tag. So a plain
rebuild there builds and imports images nothing references, and the checkout
the install cloned stays inert. Two params on the same `k3d.dev` capability
close that gap:

| Flag | What it names |
|---|---|
| `--repo-root=<checkout>` | the checkout the images are **built from**. Mirrors `k3d.up --repo-root`, and exists for the same reason: the packaged editor extension runs a staged copy of `scripts/` with no Go source beside it, so "this script's own repository" is not a MemQL tree there. |
| `--image-source=checkout` | after the images are imported, **remove the image override of every node this run built** so the overlay's own `:local` references apply to them. ArgoCD's resulting sync is what rolls the pods. |

The extension's **Rebuild from checkout** is exactly
`k3d.dev --repo-root=<checkout> --image-source=checkout`, driven by the one-step
graph `scripts/install/graph/rebuild.json`.

The **database operand's override is kept**. `memql-db` is not a node: it is
versioned on the PostgreSQL axis, and CloudNativePG refuses an `imageName` whose
tag it cannot parse (memql#4063), so the rebuild leaves it pinned and skips
building it.

**So does every node you did not rebuild.** With `NODE=bff` only bff's override
is dropped; the other eight keep pointing at their released images, which are
the images actually in the cluster. Dropping theirs would aim them at a
`memql-<node>:local` this run never imported -- and under
`imagePullPolicy: IfNotPresent` that is `ImagePullBackOff`, on nodes you never
asked to touch.

**It fails rather than flattering you.** An `--app-name` no Application answers
to is refused (exit 4) instead of being read as "there were no overrides to
drop", and after patching, the run waits for every Deployment to actually name
`memql-<node>:local` (exit 5 if it never does) -- because ArgoCD's `Synced` is
bookkeeping about a comparison it has already made, and can be a stale read
taken before the refresh landed.

The change is not permanent. An install, upgrade or repair rewrites those
overrides, which returns the cluster to released images -- rebuild again to go
back to the checkout's. Without `--image-source=checkout` nothing is patched, so
`make dev` behaves exactly as it always has.

### ...and bringing that checkout up to date first

**Update from origin and rebuild** sits beside it and is the same crossing with
a fetch in front: `install.updateStack` over the recorded checkout, then the
identical rebuild step, driven by `scripts/install/graph/update-rebuild.json`.
Both buttons stay, because they answer two different questions -- "test just
what I have" and "test the latest with what I have" -- and neither is a mode of
the other.

**Building node images from a checkout runs the CHECKOUT's scripts, not the
extension's** (memql#5056, corrected by memql#5064). A packaged extension carries
a staged copy of `scripts/` so an install can run before any checkout exists;
once a checkout is the thing being BUILT, it supplies the build recipe as well as
the source. Anything else is a recipe frozen at the extension's package date
driving a tree that has since moved -- which is how an update once asked for a
`voice` node and a `voice-runtime` Dockerfile stage that had both been retired in
the commits it had just pulled.

**The rule is keyed on the capability, `k3d.dev`, not on which button was
pressed.** Three step ids reach it -- `rebuildFromCheckout` on the two rebuild
graphs and `buildImages` on the from-source install -- and naming the flows
instead covered only the first two, so a fresh `main` install kept failing on the
retired node for a release longer. It is also resolved PER STEP rather than once
per run: an install's checkout is produced by `stackCheckout` several waves in,
so a session-time answer sees no checkout at all and silently keeps the frozen
scripts.

A checkout too old to carry `scripts/lib/capability.sh` falls back to the staged
copy, since it could not have run these scripts either way. The graph document
still comes from the extension: it names the steps, and the wizard is written
against them. `clusterUp` (`k3d.up`) is deliberately NOT included -- it is
reachable from the release lane against an arbitrary older tag, and a capability
script refuses an undeclared flag outright, so that one is a compatibility
question of its own.

**A failed rebuild imports nothing** (memql#5058). Every image is built first
and only then imported, so a build that fails partway leaves the cluster exactly
as it was. It used to build-and-import one node at a time, which meant a failure
on the third node left the first two with new image content under an unchanged
`:local` tag and no rollout -- invisible to `kubectl get pods`, recorded nowhere,
and waiting to move those two nodes onto different code at their next restart.

**A refusal changes nothing on disk.** That is the property the whole thing is
arranged around, because the person who presses this is a developer holding
uncommitted work:

| What it finds | What it does |
|---|---|
| behind, and your edits do not touch what is arriving | fast-forwards; your edits come along |
| your edits touch files the update also changes | stops, names the files, changes nothing |
| commits here the branch does not have | stops and says so -- or combines them, if you chose that |
| conflicts while combining | stops, names the paths, and **leaves the conflict in the editor to resolve** |
| a merge or rebase already under way | stops before it fetches |

The safety is git's rather than ours: `git merge --ff-only` and `git checkout
--detach` both carry uncommitted edits across and both refuse atomically. What
the script adds is computing the overlap first, so the refusal names files and
the checklist can predict it instead of reporting it afterwards.

**A wizard-installed checkout is cloned `--depth 1`, and the first update
deepens it.** At depth 1 the local commit and a freshly fetched tip share no
ancestry in the object store, so git cannot see a fast-forward and every update
would report a divergence that is not real. It happens once per checkout and
the checklist says so before you start.

**A release install's checkout is detached at a tag and has no branch to
update to.** That is the honest answer rather than a gap: the checklist says so
and offers no branch of its own, because substituting `main` would quietly
offer to move a pinned cluster onto the tip of a branch nobody named. A `main`
install repaired since is detached too, and there the branch the install
recorded is used.

## Multi-node mesh testing

```bash
# Scale to 2 replicas per Deployment:
make scale N=2

# Litmus: unique MEMQL_NODE_ID per pod + one shared identity signing keyset:
make status

# Scale back to single-node:
make scale N=1
```

Because `deploy/k8s/base/` sets `MEMQL_NODE_ID` via `fieldRef: metadata.name`,
each pod automatically gets a unique node id matching its pod name. No overlay
changes are needed to enable multi-node.

`make status` asserts two properties, both of which only exist once there is
more than one replica:

1. **Unique `MEMQL_NODE_ID` per pod.** Shared ids are the root cause of the
   #1042 class of mesh bugs.
2. **One shared identity signing keyset.** It reads
   `/.well-known/jwks.json` from every identity replica (through the apiserver
   pod proxy -- engine images are `FROM scratch`, so there is no shell to exec
   into) and compares the `kid` sets. Divergent keysets mean each replica has
   minted its OWN Ed25519 key, so a token issued by one is unverifiable by any
   node that fetched JWKS from the other: roughly half of all auth fails, and
   the rejection reads as an authentication error rather than a key problem.
   That is memql#3400 -- `make scale N=2` walked straight into it before
   `make secrets` started seeding a shared `MEMQL_IDENTITY_SIGNING_KEY_B64`.

A replica the litmus could not read is reported `UNKNOWN`, never as a pass.

## Re-seed secrets

```bash
make secrets
```

This re-runs `scripts/k3d/seed-secrets.sh` and is idempotent -- including for
the two values a re-run must never silently rotate: `MEMQL_MASTER_KEY`
(memql#2958) and the identity signing seed `MEMQL_IDENTITY_SIGNING_KEY_B64`
(memql#3400, whose rotation would invalidate every live session and every
minted mesh node token). Both are read back from the cluster and preserved.
Use it if you've
torn down and recreated the cluster, or if you've rotated the dev secret values.

## Database: backups and a restore drill (local)

The local database is a **CloudNativePG Cluster** (`memql-db`), not a bare
`postgres` pod — the same operator, the same operand image and the same four
resource kinds the cloud runs, with smaller numbers in them
(memql#3846). It archives WAL and takes base backups to the in-cluster
**Azurite**, so the backup path is exercised locally rather than only in the
cloud.

```bash
make status          # includes the database litmus: phase, extensions, archiving
```

The litmus reports three things a pod listing cannot distinguish:

| Line | Why it is separate |
|---|---|
| `cluster:` / `phase:` | is Postgres serving, and which pod is primary |
| `extensions:` | a Cluster reports **Ready** as soon as Postgres accepts connections — *before* the `Database` CR reconciles `timescaledb` and `vector`. A Ready cluster with no timescaledb looks healthy and fails the first `create_hypertable`. |
| `archiving:` | the one that fails **silently** — the database serves traffic perfectly with no backups behind it |

### Take a backup

```bash
kubectl apply -n memql -f - <<'YAML'
apiVersion: postgresql.cnpg.io/v1
kind: Backup
metadata: { name: manual-backup }
spec:
  cluster: { name: memql-db }
  method: plugin
  pluginConfiguration:
    name: barman-cloud.cloudnative-pg.io
    parameters: { barmanObjectName: memql-db-backup }
YAML

kubectl get backup manual-backup -n memql -w   # -> phase: completed
```

A nightly `ScheduledBackup` runs the same path unattended.

### How long backups are kept

A week. The `ObjectStore` declares `retentionPolicy: "7d"`, and the barman-cloud
plugin's sidecar on the primary enforces it about every five minutes: a base
backup older than the week, and the WAL that only it needed, is deleted from
Azurite. A restore reaches back to the oldest base backup still kept, so a
`targetTime` before it cannot be restored. The cloud keeps 30 days the same
way.

Two reads say whether it is working:

```bash
# The oldest point a restore can reach: about a week ago when retention works.
kubectl get objectstore memql-db-backup -n memql \
  -o jsonpath='{.status.serverRecoveryWindow.memql-db.firstRecoverabilityPoint}{"\n"}'

# Empty when retention works.
kubectl get events -n memql --field-selector reason=RetentionPolicyFailed
```

`make status` reports neither: its `archiving:` line is about WAL archiving,
which keeps working when deleting fails. When old backups remain, the sidecar's
log has barman's own reason:

```bash
kubectl logs -n memql -l cnpg.io/cluster=memql-db,cnpg.io/instanceRole=primary \
  -c plugin-barman-cloud --tail=500 | grep -i retention
```

Until 2026-12-08 every deletion failed and nothing was ever removed: one laptop
held 43 days and 212 GiB of backups for a 1.6 GiB database before its disk
filled. barman deletes through Azure's Blob Batch API, and Azurite accepts a
batch only when the account is the endpoint's host, which is the third setting
in the note at the end of this section. A cluster that synced the fix deletes
everything older than the week on the sidecar's next pass, and that is
permanent: point-in-time recovery to any earlier moment goes with it.

### Restore into a scratch Cluster

Recovery is a **new Cluster** bootstrapped from the object store — never an
in-place operation on the running one:

```bash
kubectl apply -n memql -f - <<'YAML'
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata: { name: memql-db-scratch }
spec:
  instances: 1
  imageName: memql-db:16-dev
  imagePullPolicy: IfNotPresent
  enablePDB: false
  postgresql:
    shared_preload_libraries: [timescaledb]
  storage: { size: 2Gi }
  bootstrap:
    recovery:
      source: origin
  externalClusters:
    - name: origin
      plugin:
        name: barman-cloud.cloudnative-pg.io
        parameters:
          barmanObjectName: memql-db-backup
          # The series to restore: serverName of the source Cluster's archiver,
          # or that Cluster's own name when it sets none, as here.
          serverName: memql-db
YAML

kubectl wait --for=condition=Ready cluster/memql-db-scratch -n memql --timeout=480s
kubectl exec -n memql memql-db-scratch-1 -c postgres -- \
  psql -U postgres -d memql -c "SELECT count(*) FROM timescaledb_information.hypertables;"
kubectl delete cluster memql-db-scratch -n memql       # tear the scratch copy down
```

Add `bootstrap.recovery.recoveryTarget.targetTime: "<RFC3339>"` to restore to a
point in time rather than to the latest backup.

> **Three local-only settings make this work, and all of them look like
> noise.** The `ObjectStore`'s `destinationPath` carries the account as the
> first path segment (`http://azurite:10000/devstoreaccount1/...`), where the
> cloud form carries it in the hostname
> (`https://<account>.blob.core.windows.net/<container>/`) — host first in
> both, never a container-only `azure://<container>/` shape (memql#4496).
> And the azurite Deployment passes `--skipApiVersionCheck`,
> because Azurite refuses the `x-ms-version` barman's SDK sends. Without either
> one there are simply no backups, and **the Cluster still reports Ready** —
> which is why `TestLocalBackupsCanActuallyReachAzurite` asserts both.
>
> The third is for deleting. The backup's credential is the overlay's own
> Secret, `memql-db-backup-azurite`, whose connection string names the account
> as the endpoint's host (`http://devstoreaccount1.azurite-blob:10000`) rather
> than the path the engine's string in `memql-secrets` uses. barman reads only
> the container from `destinationPath` and sends its requests wherever the
> connection string points; on the path form, Azurite refuses every batch
> delete with a 400, so backups are taken and never removed while archiving
> looks healthy. The name resolves because the Azurite pod declares hostname
> `devstoreaccount1` under the headless Service `azurite-blob`.
> `TestLocalBackupRetentionCanDeleteOnAzurite` asserts the pieces together.

## Tear down

```bash
make down           # delete cluster (keeps kubeconfig context)
make down PURGE=1   # also remove the kubeconfig context
```

## Config-vs-topology audit

The governing invariant: **along the mesh-delivery path, only config may differ
from the cloud -- never topology or build.** Every divergence below is enumerated
with its justification.

### Invariants -- MUST stay identical

- **Service set:** identity / bff / utcp / agent / planner / workbench / edge.
  The bff is product-neutral; product DSL bundles and clients are downstream.
  MemQL OS is the platform client included with the engine.
- **Build source per node:** every node is the same **product-agnostic engine
  image** (built here from this repo's Dockerfile; digest-pinned in the cloud
  overlay) -- local and cloud never diverge on build. Only the **DSL bundle** mounted at
  runtime (`MEMQL_DSL_PATH`) differs per product (the #1053 rule, revised under
  platform consolidation #2472).
- **`fieldRef: metadata.name`** for `MEMQL_NODE_ID` on every Deployment in
  `deploy/k8s/base/` -- identical to the cloud.
- **ArgoCD `ignoreDifferences`** on `/spec/replicas` -- identical to the cloud.
- **Inter-node addressing** (`MEMQL_NODE_ADDRESS` / `MEMQL_PARENT_ADDRESS` /
  `MEMQL_WORKER_PEERS` / `MEMQL_WORKBENCH_REMOTE`) -- via k8s Service DNS
  (same as the cloud, just cluster-local).

### Divergences -- justified

| # | Divergence | Local | Cloud | Why acceptable |
|---|---|---|---|---|
| 1 | **Replicas (default)** | 1 per Deployment | 2 per Deployment (0 when idle) | Resource-constrained laptops locally; cost in the cloud, which parks at zero between uses. Multi-node is opt-in in BOTH via `make scale N=2`. The fieldRef mechanism is identical everywhere, so the multi-node path fully reproduces wherever you scale it up. |
| 2 | **Ingress** | k3s-bundled **traefik** HTTPS front doors for identity, API, UTCP, and OS (mkcert TLS) | ingress-nginx on AKS | Same hostname-based ingress topology as cloud; traefik ships with k3s. Raw port-forwards are available for debugging, not normal client connection. |
| 3 | **Digest-pinning gate** | skipped for `ENV=local` in `scripts/deploy/drift-check.sh` | enforced | Local images are built by `make dev` with a stable `:local` tag; they have no ACR digest. `check_rendered` special-cases `ENV=local`: it skips the digest-pin assertion but still fails if the overlay does not render. As of this writing no Go test asserts this exemption specifically -- `scripts/deploy/drift_check_test.go` covers image-ref normalization, not the local-skip branch -- so the behaviour is enforced by the script alone. |
| 4 | **ExternalSecrets / Key Vault** | deleted by `$patch: delete` in local overlay | ESO syncs from Key Vault | Dev secrets are seeded directly by `make secrets`. |
| 5 | **Connection pooler** | direct Postgres connection | direct Postgres connection (a PgBouncer `Pooler` ships ready but not enabled, `cnpg-db/optional/pooler`) | Single-node dev without a pool is safe; the cloud runs without one today too, and the optional pooler can be enabled on either side if a connection-count ceiling ever demands it. |

### Config-only -- EXPECTED to differ

- `MEMQL_DATABASE_DSN` (local `memql-db-rw` vs cloud `memql-db-rw`, self-hosted CloudNativePG on both sides).
- Blob backend (Azurite connection string vs Azure Blob).
- Bootstrap/dev escape hatches (`MEMQL_IDENTITY_ALLOW_INSECURE_*`).
- `MEMQL_IDENTITY_BASE_URL` / `MEMQL_IDENTITY_VERIFIER_EXPECTED_ISSUER` (local
  HTTPS domain vs the cloud installation's HTTPS domain).

## Worked example: reproduce a cross-node mesh bug

1. `make up SERVERS=2 AGENTS=1 && make scale N=2`.
2. `make status` -- verify all pods show distinct `MEMQL_NODE_ID` values.
   If any share an id, stop: the mesh cannot reproduce cross-node bugs.
3. Reproduce the scenario (e.g. send a chat message that triggers an assistant
   reply). Watch logs:
   ```bash
   kubectl logs -n memql -l app=agent --all-containers -f | grep -Ei 'node_id|EventForward|dedup'
   ```
4. Root-cause against the cross-node path (event routing rules, session state
   on the wrong node, missing proxy forward).
5. Fix and `make dev` to rebuild + restart. ArgoCD reconciles; the pod roll
   picks up the new image.

## The previous Compose-based local stack is retired

The k3d + ArgoCD topology is the **only** supported local path as of
memql#2061 (Epic 0). The earlier Compose-based local stack is fully retired
(memql#2068 / #2088) -- the old compose files and their `make` targets are
deleted, replaced by `make up` / `make dev` / `make down`. k3d + ArgoCD wins
because:

- It uses the same manifests and reconciliation path as the cloud (Kustomize +
  ArgoCD), so GitOps bugs reproduce locally.
- `fieldRef: metadata.name` for `MEMQL_NODE_ID` is identical to the cloud.
- The ArgoCD `ignoreDifferences` and selfHeal behavior matches the cloud exactly.

There is no *nginx* front door locally, but the local overlay DOES ship a
k3s-bundled **traefik** front door on 443 for `https://identity.memql.localhost`
(`deploy/k8s/overlays/local/front-door.yaml`), terminating TLS with a
browser-trusted mkcert `*.memql.localhost` wildcard (`memql-front-door-tls`, issued and
seeded by `make secrets` at `~/.memql/certs/dev.{crt,key}` -- see
[Front-door TLS](#front-door-tls); its absence fails the bring-up rather than
degrading silently). This mirrors the cloud ingress topology. The **gRPC** heads
are still reached via kubectl port-forward -- identity is not exposed on gRPC
externally, and the `utcp` engine gRPC head `:50051` is forwarded on demand.
Postgres `:5432` is likewise port-forwarded; the product SPA + the product
`bff` (a plain engine node fronting the product's DSL bundle) are
engine-external and absent locally (#2204).
