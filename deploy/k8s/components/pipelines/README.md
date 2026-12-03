# `pipelines` — where pipeline steps run

Every compiled pipeline step that names no need of its own runs as a Kubernetes
**Job** in the `memql-pipelines` namespace, created, watched and captured by the
**workbench** node. This component is that namespace and everything in it, plus
the one ConfigMap that points the workbench at it.

Epic memql#5478, task memql#5492.

## What it ships

| Object | Namespace | What it is for |
|---|---|---|
| `Namespace/memql-pipelines` | — | Where steps run. Pod Security `enforce: baseline`, `warn: restricted` |
| `Role` + `RoleBinding/memql-pipelines-runner` | `memql-pipelines` | The runner's grant, bound to `memql-engine-workbench` |
| `ServiceAccount/memql-pipelines-step` | `memql-pipelines` | The step pod's identity: no token mounted, nothing bound |
| `PersistentVolumeClaim/memql-pipelines-cache` | `memql-pipelines` | Go and npm caches shared across runs, mounted at `/cache` |
| `ResourceQuota/memql-pipelines-ceiling` | `memql-pipelines` | How many step Jobs may exist at once (`count/jobs.batch`); on a cluster with the pipeline queue the queue's `pods` budget decides how many run |
| `LimitRange/memql-pipelines-limits` | `memql-pipelines` | Every step container's default requests and limits |
| `NetworkPolicy/memql-pipelines-isolate` | `memql-pipelines` | Nothing in; DNS and the public internet out |
| `ConfigMap/memql-pipelines` | the mesh's | `MEMQL_PIPELINES_NAMESPACE`, `MEMQL_PIPELINES_CLONE_IMAGE`, `MEMQL_PIPELINES_WORKSPACE_LIMIT` |

It also appends that ConfigMap to the **workbench** Deployment's `envFrom`, and
to nothing else: the workbench is the one binary that contains the runner.

## Who composes it

The three instance overlays — `local`, `cloud` and `cloud-entry` — and nobody
else.

**Not tenants.** A tenant overlay renders `base` under `namespace: <tenant>`,
and `memql-pipelines` is one name per cluster: two tenants sharing a cluster
would share one namespace, one Role and one quota. The
[`tenant`](../tenant/README.md) template does not compose this component, and
`component_test.go` fails if it starts to.

**A consumer must set its own namespace with an `unsetOnly` transformer**, not
the plain `namespace:` field. The plain field rewrites every namespace it meets
— an explicit `memql-pipelines` included — so it moves these objects into the
mesh namespace, and with a second Namespace object in the stream it fails the
render outright:

```
error: namespace transformation produces ID conflict
```

The instance overlays carry `namespace-transformer.yaml`:

```yaml
apiVersion: builtin
kind: NamespaceTransformer
metadata:
  name: mesh-namespace
  namespace: memql
unsetOnly: true
```

It fills in only what states no namespace — the ConfigMap here, which belongs
beside the workbench — and keeps every stated one. Swapping it in for the plain
field rendered all three overlays byte-identical apart from this component's
objects (measured on 2026-10-03). The trade it makes: changing that value no
longer moves what `base` placed, because `base` states `memql` itself.

## Values

Each instance overlay states its values in `pipelines-values.yaml`, one
strategic-merge patch per object. The component's own numbers are what a laptop
can run.

| | `local` | `cloud` | `cloud-entry` |
|---|---|---|---|
| Cache class | cluster default (field absent) | `azureblob-nfs-premium` | `azureblob-nfs-premium` |
| Cache access mode | `ReadWriteOnce` | `ReadWriteMany` | `ReadWriteMany` |
| Cache size | 20Gi | 100Gi | 50Gi |
| Cache marked `binds-on-first-use` | yes | no | no |
| Steps at once | 2 | 2 | 1 |
| Container limit | 2 CPU / 4Gi | 2 CPU / 4Gi | 2 CPU / 4Gi |
| Container request | 250m / 512Mi | 250m / 512Mi | 250m / 512Mi |
| Container disk limit / request (`ephemeral-storage`) | 20Gi / 1Gi | 8Gi / 1Gi | 8Gi / 1Gi |
| Workspace size limit (`MEMQL_PIPELINES_WORKSPACE_LIMIT`) | 20Gi | 8Gi | 8Gi |

- **The cloud numbers are sized for the default pool** `azure-provision.sh`
  creates — 2 x Standard_D2as_v4, about 3.8 allocatable CPU — with the
  overlay's own mesh already on it (cloud requests 2.4 CPU / 3Gi, entry
  250m / 640Mi, measured from the renders). A step's request multiplies with
  its containers (below), so two plain steps fit beside the cloud mesh; at the
  12 Jobs x 1 CPU / 2Gi first proposed, not one did. **A CI-heavy instance
  raises the ceiling and the requests in its own overlay, together with a
  dedicated node pool for the steps**; raising them alone gives steps that sit
  Pending until their scheduling timeout. `render_pipelines_test.go` pins all
  three overlays' numbers, so that decision shows in review.

- **The cache's access mode is not a preference.** The steps of one run land on
  whichever node has room, so on a multi-node cloud cluster the cache two step
  pods mount at once must be `ReadWriteMany`. Locally, k3d's `local-path` class
  offers `ReadWriteOnce` only — per node, not per pod — and a local-path volume
  pins the pods that mount it to its node, where they share it. "No class" is
  an **absent** `storageClassName`: an empty string means "bind only to a
  pre-made volume" and the claim sits Pending forever.
- **`azureblob-*` needs the Azure Blob CSI driver.** AKS creates those classes
  only on a cluster running it, which
  [`scripts/deploy/azure-provision.sh`](../../../../scripts/deploy/azure-provision.sh)
  turns on: `--enable-blob-driver` at create, and `az aks update
  --enable-blob-driver --yes` on a cluster that predates it (read first, so a
  converged cluster reports `changed: false`). Without the driver the claim
  sits Pending naming a class that does not exist.
- **The local cache is marked `memql.io/binds-on-first-use: "true"`.**
  `local-path` binds on first consumer, so the claim stays Pending until a step
  mounts it, and Argo CD reads a Pending claim as Progressing and an
  Application as its worst resource: without the mark every dev cluster's
  Application reported Progressing until a pipeline had run, and anything
  waiting for Healthy waited forever. The ArgoCD bootstrap carries a
  PersistentVolumeClaim health customization
  ([`deploy/argocd/bootstrap/pvc-health.yaml`](../../../argocd/bootstrap/pvc-health.yaml))
  that reads a marked Pending claim as Healthy and gives every other claim Argo
  CD's own answer. The cloud claims are not marked: there a Pending cache can
  mean its class does not exist, which must keep reading Progressing.
  `make up` gives every dev cluster the customization: a fresh one through the
  bootstrap's `kubectl apply -k`, an existing one -- where up.sh skips that
  apply rather than re-fetch the upstream install -- by merging
  `pvc-health.yaml` into the live `argocd-cm` with a JSON merge patch, which
  leaves every other key and label as it is.
- **The ceiling is a count of Jobs**, enforced atomically by the API server
  across every workbench replica. A step that meets a full quota is refused
  with `exceeded quota` and the runner waits, bounded by the run's wall-clock
  ceiling, rather than failing it. **It counts Jobs and nothing else**: a
  compute quota is enforced when the Job's pod is created, after the Job
  exists, so a step it refused would wait inside its own
  `activeDeadlineSeconds` and time out having never run.
  Job deletion uses foreground propagation: a terminating pod keeps its Job
  present and its quota slot occupied until garbage collection finishes.
  Receipt acknowledgement and isolation-probe cleanup verify absence.
- **Dedicated build placement** is an operator setting on the workbench:
  `MEMQL_PIPELINES_NODE_POOL=builds` selects nodes labeled
  `memql.io/pipeline-pool=builds` and tolerates exactly the matching
  `NoSchedule` taint. Both step Jobs and their isolation probes use that pool;
  a step's declared Linux architecture remains required. Invalid pool names
  refuse execution. An absent pool node leaves work waiting, with no fallback
  onto serving nodes. Configure every workbench replica alike. Before enabling
  the setting, provide the labeled, tainted nodes and verify cache placement:
  an already-bound local-path cache stays on its original node. Preserve its
  data or explicitly provision a replacement; changing a selector does not
  move a volume. The unset setting retains unconstrained Linux placement.
  Locally, `make up` creates the pool's node (`k3d-<cluster>-build-0`, capped
  at two thirds of the Docker host by default) and the local overlay's
  pipeline queue runs two steps at once on it (its `pods` budget,
  `overlays/local/pipelines-queue-values.yaml`). All k3d nodes share the Docker
  host's resources; CPU and memory caps do not isolate disk I/O. Raising that
  number requires cold-cache storage measurements alongside compute
  measurements. This setting
  neither provisions a node pool nor proves every node's network enforcement.
  The first credential-free isolation listener may wait up to ten minutes for
  a node to provision and pull its image. Holder readiness then has 90 seconds
  and the network test 60 seconds; the probe Job expires after 13 minutes even
  if its runner disappears. A cold node never waives the positive and negative
  network checks. Qualify actual zero-to-one startup and idle deletion before
  relying on a scale-to-zero pool; timing out still refuses the pipeline.
- **The limits are a `LimitRange` default**, so the runner sets no resources on
  a step and this is the one place a step's size is decided. It covers every
  container in the pod — the clone init container and each service sidecar as
  well as the step. A default request above its default limit is refused by
  the API server.
- **Disk is `ephemeral-storage`**: a container's own files outside any volume
  and its logs count against its limit, and every emptyDir counts against the
  sum of the pod's — the step's workspace among them. The kubelet evicts a pod
  past either, and the step fails `pipeline_step_disk_exceeded`, so no step can
  fill its node's disk with its working copy or its containers' files. The
  workbench gives the workspace the same number as its own size limit, through
  the ConfigMap's `MEMQL_PIPELINES_WORKSPACE_LIMIT`, which bounds it however
  many services share that sum and shows the bound on the Job; each overlay
  states it beside its LimitRange, and `render_pipelines_test.go` holds the two
  equal. A declared cache is the claim's storage, not ephemeral storage, and
  counts against neither — and `local-path`, the local class, keeps its claim
  on a node's disk without enforcing the claim's size.
- **The cloud disk values are sized for the 32 GiB OS disk** `azure-provision.sh`
  gives each node (`--node-osdisk-size 32`), which holds the OS, every image
  and the mesh as well as the steps: at the ceiling both of `cloud`'s steps can
  land on one node, so 8Gi a container is sized for two beside the rest. A step
  with no services is held to 8Gi in all; each service it names adds another
  8Gi to its pod's sum, while the workspace stays within its own 8Gi. The
  kubelet enforces these by measuring periodically (a volume about once a
  minute), so a step can write past its bound for up to about a minute before
  it is evicted.
  An operator who provisions larger disks raises both values — the
  LimitRange's default ephemeral-storage limit and
  `MEMQL_PIPELINES_WORKSPACE_LIMIT` — in their own overlay, which the render
  gate keeps equal. `local`, on a workstation's disk, keeps the component's
  20Gi.

## The grant

`memql-pipelines-runner` holds exactly what the runner calls, every call of
which is in `integrations/pipelinesteps/kube.go`:

| Resource | Verbs | Why |
|---|---|---|
| `batch/jobs` | create, get, patch, delete, deletecollection | one Job per step attempt, and the isolation probe's; read back by name (the runner polls the Job it holds, so it never lists or watches Jobs); its heartbeat and outcome annotations; a step Job stays until the agent acknowledges its durably committed receipt, then cleanup confirms the Job, Secret and pods are absent; a cancelled run is swept by label |
| `pods` | list | the Job's pods, by the job-name label: they classify a failure (image pull, clone) and hold the probe's listener |
| `pods/log` | get | the step's output, followed while it runs, and the tails of the clone, the services and the probe |
| `secrets` | create, get, list, patch, delete, deletecollection | one Secret per Job: the clone token and the step's resolved secrets; listed (by label, metadata alone) by the sweep that deletes a Secret no Job ever came to own |

It is bound only to **`memql-engine-workbench`**, the workbench's dedicated
ServiceAccount. Edge, BFF, agent, planner, UTCP and identity do not receive the
pipeline Job or Secret grant. The Role remains namespace-scoped; neither
engine identity receives a ClusterRoleBinding. Custom-domain and package-roll
Roles explicitly retain both engine identities for those existing operations.

The workbench keeps the same projected vendor token volumes and configuration
IDs. Its new subject matches the documented Anthropic engine prefix. OpenAI's
existing mapping needs the explicit two-subject allowlist before rollout;
follow the [federation cutover](../../../../docs/public/operate/auth/openai-federation.md#the-cutover).
Any operator-managed Azure trust naming the old subject must also be reviewed
before activation. Vendor trust is separate from Kubernetes RBAC.

A local opt-in test creates fresh identities and the shipped runner Role in a
disposable namespace. The API server admits Job creation and Secret reads only
for the workbench, refusing the shared engine, identity and step accounts:

```bash
MEMQL_PIPELINES_ISOLATION_TEST_CONTEXT=k3d-memql \
  go test ./integrations/pipelinesteps -run '^TestPipelineRunnerGrantIsWorkbenchOnlyOnLocalCluster$' -count=1 -v
```

## The step

A step is code from a repository, in an image the platform did not build:

- It runs as `memql-pipelines-step`, which has no token mounted and nothing
  bound to it, so it holds no Kubernetes credential at all.
- Pod Security `baseline` refuses a privileged, host-path or host-network pod
  in the namespace at admission, whatever spec reaches the API server. It
  refuses a pod that ADDS a capability, not the runtime's default set, so the
  runner drops `NET_RAW` from every container itself (with it, a root process
  on a bridge network can forge ARP and read its neighbours' traffic, which no
  network policy governs): `cache-prep`, `clone` and the isolation probe drop
  every capability, the step and its services `NET_RAW` alone.
- The network policy admits nothing in and lets out only cluster DNS and the
  internet minus `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`,
  `169.254.0.0/16` and `168.63.129.16/32`: not the mesh, the database, another
  pod, a node, the cloud's instance-metadata endpoint or Azure's WireServer
  (a public address that, on AKS, serves a node's provisioning material).

**A NetworkPolicy is enforced by the cluster, not by the object.** k3s, the
local cluster, enforces it out of the box. An AKS cluster enforces it only when
it runs a network policy engine (`az aks create --network-policy ...`), and
`azure-provision.sh` does not set one today; on such a cluster the policy is
accepted and changes nothing — so the workbench's runner, which proves the
namespace isolated before it creates a step, refuses every step there
(`pipeline_isolation_unenforced`) until an engine is enabled
([the isolation proof](../../../../docs/public/operate/pipelines-substrate.md#the-isolation-proof)).

**So the workbench proves it before it starts a step.** Before the first step
it creates -- and again once a pass is an hour old -- each workbench replica
runs a probe here: one Indexed Job (`memql.io/probe=isolation`) with three
pods. Index 0 listens, index 1 tests the egress restriction, and index 2 is a
positive control with a narrow egress exception. Both connectors match the
same listener ingress rule. A pass requires DNS and the positive control to
answer every time, the restricted connector to fail every time, and the same
listener to remain ready throughout. Thus ingress denial cannot hide missing
egress protection. The probe exceptions grant ordinary steps no access.
Reaching the listener from index 1 refuses every step `pipeline_isolation_unenforced`,
naming the fix: a network policy engine. A probe that cannot decide (DNS
unreachable, the listener gone) refuses every step too, until a later proof
passes; its refusal says what it saw and, should it persist, where to look:
whether the policy engine runs and whether cluster DNS answers. The probe is
one Job, so it waits for one slot under the ceiling as a step does, and it
deletes its Job and its Secret before it answers. It runs under the runner's
grant above and needs nothing more (`integrations/pipelinesteps/isolation.go`).

## The clone image

`MEMQL_PIPELINES_CLONE_IMAGE` is the image of each Job's `clone` init container,
which runs `git` and is handed the repository token. The isolation probe runs
on it too, and needs `bash` (its `/dev/tcp`) and `perl` (the listener): an
image without them leaves the probe unable to decide, and every step refused.
It is pinned by digest —
whoever controls a mutable tag would control the token — and the digest is the
multi-arch index, measured, never typed:

```bash
docker buildx imagetools inspect docker.io/library/buildpack-deps:bookworm-scm
# Digest:    sha256:b42f74a50a22540b839042134919504ff7c51e7cf8d751b79d0f94c56566cb92   (2026-10-03)
```

## Bringing an existing cluster onto it

1. **The AppProject.** The `memql` AppProject
   ([`deploy/argocd/apps/project.yaml`](../../../argocd/apps/project.yaml))
   permits `memql-pipelines` as a destination. An install whose Argo runs its
   own AppProject must add the same destination before it syncs a revision
   carrying this component, or the sync is refused for every object here.
2. **On AKS, the Blob CSI driver.** Re-run `azure-provision.sh` against the
   cluster; it converges an existing one with the update above.
3. **A network policy engine.** Without one the workbench starts no step: its
   proof finds the namespace open and refuses each one
   `pipeline_isolation_unenforced` (see above).

## Gates

- [`../../overlays/render_pipelines_test.go`](../../overlays/render_pipelines_test.go)
  renders all three overlays: placement, the grant verb for verb, the binding
  (and that no ClusterRoleBinding reaches the engine's identity), the step
  identity, the network policy, the ceiling and limits as stated and pinned
  values (Jobs only in the quota), the cache per overlay, the
  binds-on-first-use mark (local only), and the workbench's env. It also
  renders the ArgoCD bootstrap, with the remote upstream install swapped for a
  local stand-in, and asserts `argocd-cm` carries the claim health script that
  reads the mark.
- `../../overlays/render_cloud_test.go` and `render_cloud_entry_test.go`: the
  one-namespace gates, which accept this component's objects in
  `memql-pipelines` and nothing else.
- [`../../overlays/substrate_overlay_coupling_test.go`](../../overlays/substrate_overlay_coupling_test.go):
  an `azureblob-*` cache class requires the script's `--enable-blob-driver`.
- `component_test.go` beside this file: the component's own files, read
  without a renderer.

## Artifact collection

Cluster Jobs export declared files to a bounded scratch volume. A separate
credential-free collector mounts only that volume, read-only, and stays alive
until receipt cleanup or the Job deadline. It sees no checkout, cache, clone
token or command secrets. Artifact bytes do not pass through container logs.

The runner uses the Kubernetes v5 exec protocol for a fixed `cat` invocation.
Its namespace Role grants `get` on `pods/exec`; the runner checks the Job,
controller owner reference, pod UID and container identities before and after
transfer. It admits only declared regular files from a complete bounded tar
stream. Missing, unsafe or uncertain exports fail a step even if its command
exited successfully. Files stream from private snapshots into the durable
Library upload journal, with owner/run/step/attempt/path, size and digest
verified against the returned receipt. Step V6 retains immutable upload intent
IDs in the outcome and work-step metadata. The archive cap defaults to 64 MiB
and can be raised to 2 GiB; Library file and owner quotas still apply. Shared
admission across legacy upload paths and safe physical retirement remain
separate work. See [streamed storage](../../../../docs/public/build/streamed-artifact-storage.md).

Collection must finish before the Job deadline removes its collector. A
replacement runner can reread the same completed export while that pod exists.
This does not make a node-local emptyDir survive loss of its Kubernetes node.
