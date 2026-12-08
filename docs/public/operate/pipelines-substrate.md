---
title: Pipelines substrate -- where a pipeline's steps run, and what an operator sets up
audience: public
status: stable
area: operate
sinceVersion: 0.25.0
owner: znas
---

# Pipelines substrate

**Audience:** operators running the cluster a pipeline's steps run on, and owners whose steps run on their own machines.
**Design:** `docs/superpowers/specs/2026-09-16-pipelines-program-design.md`, decisions D10 and D11 and section 4's epic 3 (epic memql#5478).

[Pipelines](pipelines.md) is the seam: the manifest's `pipeline:` block, how a
run is chosen and planned, its secrets, and the check run it reports on GitHub.
This page starts where the seam stops, at the moment a compiled step is handed
over to be run: where it runs, what it may reach, what becomes of its output and
its files, how it ends, how long its records stay, and what an operator sets up
before the first one.

> **On AKS as `scripts/deploy/azure-provision.sh` creates it, no step runs.**
> The script enables no network policy engine, so the runner cannot prove the
> steps' namespace isolated, and it refuses every step
> `pipeline_isolation_unenforced` until an operator enables one
> ([The isolation proof](#the-isolation-proof)). A local cluster (k3s) enforces
> network policy as installed. Read [Owner actions](#owner-actions) before the
> first run.

---

## Where a step runs

Operators using Kueue can set `MEMQL_PIPELINES_QUEUE_PRIORITY_CLASSES` to a
JSON object mapping pipeline events to installed `WorkloadPriorityClass` names.
For example, `{"merge_group":"merge-gates","schedule":"background-audits"}`
lets the declared classes order pending merge candidates ahead of scheduled
audits. Unmapped events retain default admission priority. The mapping is
operator configuration; repository manifests cannot choose a priority class.
Create the referenced classes before enabling it. Malformed mappings refuse
execution, and a missing class leaves the Job suspended until repaired.

A restart of the Kueue controller costs a step time and nothing else. A new step still
creates its Job, which stays suspended until the controller returns, and a running step
finishes.

This uses [Kueue workload priority](https://kueue.sigs.k8s.io/docs/concepts/workload_priority_class/),
which is separate from Pod scheduling priority. Resource ceilings, dedicated
pool placement and the ClusterQueue's preemption policy still apply. With
preemption disabled, an admitted job finishes before higher-priority waiting
work can use its resources. Each replica derives the same class from the
serialized pipeline event; adopted Jobs keep their existing admission state. A
retried step's next attempt is a new Job and takes its class the same way, when
it is created; the engine never changes a Job's class afterwards, so a
controller of the installation's own that promotes waiting Jobs promotes a
retry's Job like any other.

The optional `deploy/k8s/components/pipelines-capacity` component also moves a
waiting step forward as its run ages, because a queue admits by class first and a
run's ceiling counts its time queued. Every five minutes a CronJob relabels each
suspended step Job: past half its run's ceiling to `memql-pipeline-aged` (350), in
the last quarter to `memql-pipeline-expiring` (400), and, for a run an operator named,
to `memql-pipeline-boosted` (375). A Job only moves up, and admitted work is never
touched. Keep the classes you map events to below 350. An operator turns it off, states
fixed windows or names a run with a patch to that CronJob; the component's README has
the patch. The local overlay composes this component, with a local cluster's sizing
([Steps at once, and their size](#steps-at-once-and-their-size)), and `make up`
installs the Kueue controller it needs. The cloud overlays do not compose it: an
installation that wants the queue composes it above its own overlay.

The agent node driving a run hands each command step to the substrate's
executor (`integrations/pipelinesteps`), which decides where it runs:

- **On the cluster**, for a container step placed on the cluster: a Kubernetes Job in the
  `memql-pipelines` namespace. The agent forwards the step over the node mesh
  to a workbench replica, whose runner creates the Job, watches it, captures its
  output, files its log and artifacts and records its outcome. Every name the
  runner uses is derived from the run, the step and the attempt, so whichever
  replica is asked next finds the same Job.
- **On one of the owner's own machines**, for `placement: fleet`, native execution, or a step that names a host need --
  `display`, `docker`, `gpu`, `macos_tooling` or `user_files`, which no step pod
  offers -- and only on a pipeline connected with `compute: cluster_and_fleet`
  ([Compute](pipelines.md#compute)). The agent dispatches the step to a machine
  through its worker dispatcher ([The fleet](#the-fleet)).
- **Through the shared pool**, for explicit `placement: pool` container steps:
  the captured installed policy prefers eligible opted-in Fleet capacity, then
  may permit cloud fallback after a confirmed refusal before execution. Each new
  cloud Job and isolation probe still passes live spending admission.

That is where a step's first attempt goes. A step that fails for a transient
reason is tried again within the installation's retry limits, and the driver
names each later attempt's place: the same machine, another machine, or the
cluster ([Retries and failover](pipelines.md#retries-and-failover)). A fleet step
never reaches the cluster, a cluster step never a machine, and a pool step the
cluster at most once. A lost reply or an uncertain dispatch authorizes another
execution only for a `repeatable` step, and a failed command only when it exited
75.

Both paths give a step the same contract environment, the same secrets and the
same effective timeout, capture its output the same way, and file its log and
artifacts in the owner's Library the same way. A notify stage's step is the driver's own and never
reaches the executor.

| Node | What it does for a step |
|---|---|
| agent | Drives the run (the seam's driver) and holds the executor: refuses what it must not route, computes the step's effective timeout, forwards a cluster step and watches for the answer, dispatches a fleet step and files that step's log and artifacts |
| workbench | Holds the runner, the only MemQL process that creates, watches and deletes a step's Job and Secret -- through the API server, as the dedicated identity `memql-engine-workbench`, whose Role reaches nothing outside `memql-pipelines` |
| the step's pod | Not a MemQL node. It holds no cluster credential |

**What each node needs.** An agent node needs a route to a workbench replica
(`MEMQL_WORKBENCH_REMOTE`, which the base sets) for cluster steps, and its worker
dispatcher for fleet steps; without one, the steps that need it fail
`pipeline_runner_unavailable`, naming the missing half. A workbench node runs
steps when it has both a clone image (`MEMQL_PIPELINES_CLONE_IMAGE`, which the
pipelines component's ConfigMap sets) and an in-cluster API server. Without
either it says once, at Info, what is missing, and answers every step it is sent
`pipelines_not_configured`, which the agent reports as
`pipeline_runner_unavailable`.

The Kubernetes objects are the `deploy/k8s/components/pipelines` component --
the namespace, the runner's Role, the step's ServiceAccount, the cache claim,
the ceiling and limits, the network policy and the workbench's ConfigMap --
composed by the `local`, `cloud` and `cloud-entry` overlays. Tenant overlays do
not compose it: `memql-pipelines` is one namespace per cluster. The component's
[README](https://github.com/znasllc-io/memql/blob/main/deploy/k8s/components/pipelines/README.md)
says why each object is shaped as it is.

---

## The step's Job

### The pod

A step's pod runs up to four kinds of container, in this order:

| Container | Kind | Image, user | What it sees |
|---|---|---|---|
| `cache-prep` | init, only when the step declares `caches` | the clone image, root | the cache claim's root, to open the step's directory under it. A fixed script: no git, no token, no checkout |
| `clone` | init | the clone image, root | the checkout volume and the clone token; never the cache |
| `svc-<name>` | native sidecar, one per service the step names, in name order | the service's `image`, its own user | its declared `env` only: no checkout, no cache, no secret |
| `step` | main | the pipeline's `image`, its own user | the checkout at `/workspace`, its repository's cache at `/cache`, the step's environment and its secrets |

An explicit `githubReadToken: true` command or image build receives a required Secret
reference as `MEMQL_GITHUB_READ_TOKEN`. The token reads only this repository's
contents, checks and pull requests; it has no write permission. Ordinary commands,
services, collectors, image builds without the flag and fleet tasks do not receive this grant.
The runner refreshes it during queue waits and masks every issued value using
the same lifecycle as checkout credentials. A missing grant refuses execution;
it never falls back to an installation-wide or anonymous credential.

For an image build, BuildKit receives the credential through its secret session
as `github_read_token`. A Dockerfile opts into it for one instruction with
`RUN --mount=type=secret,id=github_read_token,required=true`. The token is at
`/run/secrets/github_read_token` for that instruction; it is not a build argument
or an ordinary environment variable inside a Dockerfile `RUN`. Do not copy the
mounted file into an image layer. No publication or registry credential reaches
the builder.

Every container runs with `allowPrivilegeEscalation: false`, and the pod with
the `RuntimeDefault` seccomp profile, `restartPolicy: Never` and a 10-second
termination grace (the step's wrapper is PID 1 and does not forward a SIGTERM).
No container keeps the container runtime's `NET_RAW`, with which a root process
on a bridge network can forge ARP replies and read the traffic of the pods
beside it -- something no network policy governs. `cache-prep`, `clone` and the
isolation probe run fixed scripts that need no capability at all, and drop every
one; the step and each service drop `NET_RAW` alone, because their images'
entrypoints may use the rest of the runtime's set (postgres's changes its data
directory's permissions and switches to its own user, and fails without them).
The pod runs as the ServiceAccount `memql-pipelines-step`, which nothing is bound
to and whose token is never mounted, with Service links off: no cluster
credential is in it, and the only Secret it can name is its own. The namespace
enforces Pod Security `baseline` -- a privileged, host-path, host-network or
host-PID pod is refused at admission -- and warns at `restricted`, which a
typical CI image running as root would fail.

The Job is created with `backoffLimit: 0` -- Kubernetes never retries a step --
with what is left of the step's time as its `activeDeadlineSeconds`
([Time](#time)), and with a `ttlSecondsAfterFinished` of 30 minutes as a
backstop: the agent requests deletion after durably journaling the step's
outcome, then confirms its Job, Secret and pods are absent.

### The checkout

`clone` makes `/workspace` a repository and fetches exactly the commit under
test -- `git fetch --depth=1 <clone URL> <SHA>`, then `git checkout FETCH_HEAD`
-- so the step sees one commit, a detached head, no branch and no remote. A tool
that wants history or a base commit finds neither.

- **The token** is minted for the step on the workbench: a short-lived token of
  the GitHub App installation the pipeline runs under, narrowed to the one
  repository and to contents read. It reaches the clone container alone,
  through the step's Secret, and git receives it as an `http.extraheader` for
  the one fetch -- never in the URL, the repository's config or the log, and the
  step's output is masked for it. A token older than 30 minutes by the time the
  Job is created (after a long wait for a slot) is minted again. With no
  installation to mint under (installation `0`), the clone is anonymous, which
  only a public repository allows.
- **The clone URL** is `https://github.com/<owner>/<name>.git`. A URL that is
  not plain `https`, or that carries a user, a query or a fragment, refuses the
  step `pipeline_job_rejected` before anything is created.
- **The checkout is world-writable.** The clone runs as root and clears its
  umask, so the step, running as its image's own user, can write the files it
  checked out. A tool that refuses a configuration file others can write needs
  `chmod go-w` on that file in the step ([Known limitations](#known-limitations)).
- The clone's last 200 lines are kept at the end of the step's archived log.

### Services

A service the step names runs as a native sidecar (an init container with
`restartPolicy: Always`), and the step reaches it on `localhost`: the pod has one
network. Sidecars start in name order, and the kubelet starts the next container
only once a sidecar's startup probe -- the service's `ready` command, run every 2
seconds -- has passed. A service whose check has not passed after 90 tries is
restarted, and a service that stopped even once before the step started -- it
exited, or its check kept failing -- fails the step `pipeline_service_failed`.
Once the step ends the kubelet stops every service, which is not a failure. For
a failed step, each service's last 50 lines are kept at the end of the step's
archived log.

The step's command, its environment values, a service's `env` values and its
`ready` check reach their container as written: every `$` is escaped, so the
kubelet expands no `$(NAME)` and turns no `$$` into `$`.

### Caches

`caches:` names `go`, `npm` or both, the two the runner knows; any other name
fails the step `pipeline_job_rejected`. A step that declares a cache mounts one
directory of the shared claim `memql-pipelines-cache` at `/cache`, and only
that one: its owner's, its repository's, and its run's trust's
(`owners/<owner>/repos/<repository>/<trust>`: 24 hex derived from the owner's
id, 24 hex derived from the repository's owner and name, and the trust). A step
can rewrite any entry of the cache it is given, and Go trusts its build cache by
its own key, so whoever writes a cache decides what a later build that reads it
gets. Hence three walls:

- **Two owners never share a cache.**
- **Two repositories of one owner never share one.**
- **A pull request never writes what the default branch reads.** A run opened
  for a push to the default branch, the merge queue or a published release is
  `trusted`; a pull request's run is `untrusted`; each mounts its own half, so a
  collaborator's unmerged change cannot plant a build the merge queue then
  uses. A re-run keeps its original's trust: it is opened with the original's
  event.

Every step of one repository at one trust shares its cache, so the second run
starts warm; the price is one cold cache per repository and trust.
`cache-prep` creates the step's directory, world-writable and sticky (`1777`),
before the clone runs, and the step's wrapper points each declared cache at a
tree of the step's own uid:

| Cache | Variables the wrapper sets |
|---|---|
| `go` | `GOMODCACHE=/cache/go-u<uid>/mod`, `GOCACHE=/cache/go-u<uid>/build` |
| `npm` | `npm_config_cache=/cache/npm-u<uid>` |

A step whose image has no `id` command runs uncached rather than guess a uid. A
claim whose storage class does not exist -- on AKS, a cluster without the Blob
CSI driver -- stays Pending, and a step that declares a cache cannot be
scheduled: `pipeline_job_unschedulable` after 10 minutes. A claim that is bound
but cannot be mounted shows as `cache-prep` never starting (the pod's events
name the mount error), and fails the step `pipeline_job_rejected` after 10
minutes. Caches are the cluster's alone: a fleet step uses its machine's own.

### The environment

The step's command sees what every runner exports -- the `MEMQL_*` contract in
[What a step's command sees](pipelines.md#what-a-steps-command-sees) -- and the
step's allowed secrets, each under its own name. That is exactly the map the
seam renders for the step, split in two: the contract as plain values, and each
secret by reference to the step's own Secret, which the step container reads one
key at a time.

The substrate sets a few variables of its own, which are not part of the
contract and which a step must not rely on: the wrapper's
(`MEMQL_STEP_COMMAND`, `MEMQL_STEP_ARTIFACTS`, `MEMQL_ARTIFACT_MARKER`,
`MEMQL_CACHES`), git's `safe.directory` for `/workspace` (`GIT_CONFIG_COUNT`,
`GIT_CONFIG_KEY_0`, `GIT_CONFIG_VALUE_0`, because the checkout belongs to
another uid), and the cache paths above. A secret named like one of them, or
`GIT_TOKEN`, fails the step `pipeline_job_rejected`.

No step pod has a Docker daemon. A step that builds or runs containers names the
`docker` need and runs on a machine of the owner's.

### Time

A step runs under its effective timeout: the lesser of its own (`timeout:`, 20
minutes when it names none, at most 6 hours) and what is left of its run's
wall-clock ceiling (`MEMQL_PIPELINES_RUN_MAX_MINUTES`, 120 minutes by default,
counted from when the run started) when its Job is created. Whichever bound it
is names the failure,
`pipeline_step_timeout` or `pipeline_run_ceiling`, and a step whose run has less
than a second of its ceiling left is not started (`pipeline_run_ceiling`).

**Time queued is the run's, not the step's.** A step's own timeout counts from
its Job's creation, or, on a cluster with the pipeline queue (the local one
included), from the Job's admission, since a suspended Job has not started.
Before that -- waiting for a free slot under the ceiling, in the queue, for a
forward to reach a runner, or for the isolation proof -- only the run's
ceiling bounds the wait, so a stage wider than the ceiling runs every step, a
slot at a time, for as long as the run's ceiling allows. The Job is created
with the lesser of the step's timeout and what is left of the run's ceiling as
its `activeDeadlineSeconds`. A step still waiting when the run reaches its
ceiling fails `pipeline_run_ceiling` without ever starting, and its message says
what it was waiting for.

A step stopped at its deadline reports exit code -1, whatever its command did as
it was stopped; a step whose command ended before the deadline keeps its own
answer.

Long workloads require two explicit choices: a repository step timeout and an
operator run ceiling large enough for queued work and all stages. Declaring a
six-hour step does not raise the default two-hour run ceiling. An operator may
compose `deploy/k8s/components/pipelines-long-runs` in the installation overlay
to set an eight-hour ceiling on both agent and Workbench replicas. This profile
affects every pipeline in that installation; no shipping instance overlay
includes it by default. It changes no concurrency, CPU, memory, disk or cleanup
limits and provisions no worker capacity. The renderable example is
`deploy/k8s/components/examples/pipelines-long-runs`.

The engine repository's full-history secret scan declares four CPUs, 6 GiB and
a six-hour step. Its helper has a shorter 20,700-second deadline, leaving time
for setup, report finalization and collection before the Job deadline. A
complete local container measurement took 3 hours 53 minutes over 10,137 commits;
the longer budget is an explicit workload allowance, not a performance
improvement or a production qualification. The node must fit the step plus its
collector and existing workloads. The default cloud pool does not demonstrate
that capacity. Cancellation and an exhausted step or run deadline still fail
the scan; partial history coverage cannot produce a clean verdict.

### Steps at once, and their size

The namespace's ResourceQuota counts Jobs (`count/jobs.batch`): one Job is one
running step, and the API server counts it atomically across every workbench
replica. A step that finds the quota full waits, says so once in its log
(`memql: waiting for a free slot under the pipelines ceiling`), and tries again
every 10 seconds until a slot frees or its run reaches its ceiling. A finished
Job counts until the agent has durably committed its work-step receipt and
acknowledges it. Returning an execution result does not delete the evidence.
The agent sends that acknowledgement up to 5 times within a 30-second budget,
waiting twice as long before each send. The runner confirms the Job, Secret and
pods are absent; an accepted delete with a terminating pod is not enough.
Jobs are deleted with foreground propagation, retaining their quota slots
until dependent pods are gone. Isolation probes confirm their own cleanup
before returning a successful verdict or reusing the same probe name.
Unconfirmed cleanup leaves the run unfinished for recovery. A replacement
driver retries cleanup from the committed receipt without executing the command
again. The Job's 30-minute TTL remains a fallback, not evidence of deletion.
The drive whose cleanup went unconfirmed stops admitting work at once. It still
waits for the commands that have started to report, so their receipts are kept,
but it hands nothing new to a machine or a Job, and no longer waits for a step
that has not been handed over. An attempt waiting for a free machine is taken
back, and the next driver sends it again (see
[Recovering an interrupted driver](#recovering-an-interrupted-driver)); a step
waiting for a slot or for the delay before a retry is left to the next driver,
which starts it or continues it from its row. The run
therefore stops being driven once its started commands have reported, and a
recovering driver picks it up when its lease goes stale. Before 2026-12-08 that
wait lasted as long as the slowest wait could, up to the run's ceiling: one push
run stood in progress for hours behind a fleet step waiting for a busy Mac,
with nothing of it running.

On a cluster with the pipeline queue, the local one included, the runner creates
each step's Job suspended and Kueue admits it. The quota then counts waiting Jobs as
well as running ones, so it stops bounding how many run: the queue's `pods` budget
does. The local overlay's queue admits two steps at once, and its Job quota is 32,
two overlapping runs at the driver's `parallel(16)`; past that, a step waits for a
slot as above. A queued step's own timeout starts when it is admitted.

The local queue is bounded by `pods` alone. Its CPU, memory and disk budgets (64
CPUs, 64Gi, 256Gi) are larger than two step pods can request, because a step over a
budget waits at the head of the strict queue and holds every step behind it until
its run's ceiling. So local keeps the requests below, unlike an installation that
reserves each container's full limit, as `deploy/k8s/components/pipelines-capacity`
asks of one. The budgets are also larger than any laptop's build node: a step the
node cannot hold is admitted and fails `pipeline_job_unschedulable`, as it did
before the queue.

The LimitRange is the one place a step's size is decided: the runner sets no
resources, and every container of the pod -- `cache-prep`, `clone` and each
service as well as the step -- gets the namespace's default, so a step's request
multiplies with its services.

| Overlay value | `local` | `cloud` | `cloud-entry` |
|---|---|---|---|
| Steps at once | 2, the queue's `pods` | 2 | 1 |
| Jobs counted (`count/jobs.batch`) | 32, waiting ones included | 2 | 1 |
| Each container's request | 250m CPU, 512Mi, 1Gi of disk | 250m CPU, 512Mi, 1Gi of disk | 250m CPU, 512Mi, 1Gi of disk |
| Each container's limit | 2 CPU, 4Gi, 20Gi of disk | 2 CPU, 4Gi, 8Gi of disk | 2 CPU, 4Gi, 8Gi of disk |
| The workspace's size limit | 20Gi | 8Gi | 8Gi |
| Cache claim | 20Gi, `ReadWriteOnce`, the cluster's default class | 100Gi, `ReadWriteMany`, `azureblob-nfs-premium` | 50Gi, `ReadWriteMany`, `azureblob-nfs-premium` |

Set `MEMQL_PIPELINES_NODE_POOL` on every workbench replica to reserve a build
pool. For a value of `builds`, label the chosen nodes
`memql.io/pipeline-pool=builds` and taint them with
`memql.io/pipeline-pool=builds:NoSchedule`. Step Jobs and isolation probes both
select that pool and tolerate exactly that taint. The step's Linux architecture
constraint still applies. A missing matching node leaves work waiting; it does
not send the build to serving nodes. A malformed pool value refuses execution.
The unset setting preserves Linux placement without a pool constraint.

Provision the nodes before enabling this setting. The local overlay sets
`builds`, and `make up` creates that node
([The pipeline build node](reproduce-the-cloud-locally.md#the-pipeline-build-node)).
An existing local-path cache remains bound to its original node; changing
placement does not migrate it. All local k3d nodes share one Docker VM's CPU,
memory and disk. The local queue's two-step bound applies across Workbench replicas;
CPU and memory caps do not isolate disk I/O, and additional virtual nodes do
not increase physical capacity. Raising concurrency requires cold-cache storage
measurements as well as CPU and memory measurements. An isolation probe
on a selected pool does not establish enforcement on every node in that pool.

**Memory** is each container's own limit: the step's `memoryMiB` when it
declares one, otherwise the LimitRange's default, which the API server writes
into the pod as it admits it. Every process the command starts shares the step
container's limit; each service has its own. Past it, the kernel's
out-of-memory killer stops a process and the kubelet records `OOMKilled` on
the pod, and the step fails `pipeline_step_memory_exceeded`. The failure names
the limit the pod shows and keeps the exit code: 137 when the command itself
was killed, the command's own code when it outlived a process it started. The
pod is deleted with its Job, so this failure is the only record of why. A
command that loses a process and still exits 0 passes.

**Disk** is ephemeral storage. A container's own files outside any volume, and
its logs, count against its limit; every emptyDir counts against the sum of the
pod's containers' limits, the workspace among them; and the workspace has a
size limit of its own, the same number, which the Job shows
(`MEMQL_PIPELINES_WORKSPACE_LIMIT`, set by the pipelines ConfigMap beside the
LimitRange). The kubelet evicts a pod past any of them, and the step fails
`pipeline_step_disk_exceeded`, quoting the kubelet. A declared cache is the
claim's storage and counts against none of them; on a local cluster the
`local-path` class keeps that claim on a node's disk and does not enforce its
size.

**The cloud disk values are sized for the 32 GiB OS disk** `azure-provision.sh`
gives each node (`--node-osdisk-size 32`). That disk holds the OS, every image
and the mesh as well as the steps' ephemeral storage, and at the ceiling both of
`cloud`'s steps can land on one node, so 8Gi a container is sized for two steps
beside the rest. A step's pod is bounded by the sum of its containers' limits:
a step with no services is held to 8Gi in all, and each service it names adds
another 8Gi to that sum, while its workspace stays within its own 8Gi. The
kubelet enforces these by looking, not by refusing a write: it measures usage
periodically (a volume's about once a minute), so a step can write past its
bound for up to about a minute before it is evicted. An
operator who provisions nodes with larger disks raises both values -- the
LimitRange's default ephemeral-storage limit and
`MEMQL_PIPELINES_WORKSPACE_LIMIT` -- in their own overlay; the render gate
(`render_pipelines_test.go`) keeps the two equal. A local cluster, on a
workstation's disk, keeps 20Gi.

The cloud values are sized for the default node pool `azure-provision.sh`
creates (2 x Standard_D2as_v4) with the mesh already on it. An instance that runs
a real CI load raises the ceiling and the requests in its own overlay, together
with a dedicated node pool for the steps: raising them alone leaves steps
Pending until their scheduling timeout. A step's pod that cannot be scheduled
within 10 minutes fails `pipeline_job_unschedulable`.

### What a step can reach

The network policy `memql-pipelines-isolate` selects every pod in the namespace:

- **In: nothing.** No rule admits a connection to a step or its services. A step
  reaches its own services on `localhost`, which no network policy governs.
- **Out: cluster DNS and the internet.** UDP and TCP port 53 into `kube-system`,
  and `0.0.0.0/0` except `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`,
  `169.254.0.0/16` and `168.63.129.16/32`. A step can fetch from GitHub, a
  module proxy or a package registry. It cannot reach the mesh, the database,
  another pod, a node, the cloud's instance-metadata endpoint
  (`169.254.169.254`) or Azure's WireServer (`168.63.129.16`, a public address
  that on AKS serves a node's goal state and provisioning material; a step
  resolves names through cluster DNS and needs nothing from it). An API server
  with a public endpoint is on the internet like any other host; the step holds
  no credential for it.

A network policy is enforced by the cluster's network policy engine, not by the
object, which is why [the isolation proof](#the-isolation-proof) runs before any
step does.

### Workbench identity cutover

Only `memql-engine-workbench` holds the pipeline runner Role. The other engine
accounts cannot create pipeline Jobs or read step Secrets. Before switching a
cloud workbench to this account, prepare the exact new subject in its external
trusts: [OpenAI mapping](auth/openai-federation.md#the-cutover),
[Anthropic prefix](auth/anthropic-federation.md#separate-kubernetes-identities),
and any instance-specific Azure federation. Keep the existing engine subject
for the other nodes. Verify both subjects, then roll out and verify the new
workbench before allowing builds. Local RBAC verification does not establish
that a cloud provider has accepted its token.

### Reading a step on the cluster

Each Job and its Secret carry:

| On | Key | Value |
|---|---|---|
| label | `app.kubernetes.io/managed-by` | `memql-workbench` |
| label | `memql.io/pipelines-run` | the `v1:pipelines:run` id (one that is not a legal label value becomes `r-` and 24 hex) |
| label | `memql.io/attempt` | the step's attempt |
| annotation | `memql.io/step-key` | the step's key, `<stage>.<step>`, with `#<i>` for a shard |
| annotation | `memql.io/work-run` | the `v1:work:run` id |
| annotation | `memql.io/owner-user` | the pipeline's owner |
| annotation | `memql.io/run-deadline` | the agent's absolute run deadline in UTC; authoritative for orphan-Secret retention |
| annotation | `memql.io/run-ceiling-minutes` | on a queued Job only: the run ceiling that deadline was measured against, which the queue's promoter scales its windows by |

The Job's name is `mp-` and 24 hex, derived from the run, the step and the
attempt; its Secret is the same name with `-env`. The runner's own annotations
on the Job say which replica holds it and when it last said so
(`memql.io/runner`, stamped every 10 seconds), how far its log was captured
(`memql.io/log-cursor`), and, once the step has ended, how it ended
(`memql.io/observation`) and its outcome (`memql.io/outcome`). The runner logs
under `component=pipelines.runner`, with the run, the step and the Job's name.

```bash
kubectl get jobs -n memql-pipelines -l memql.io/pipelines-run=<run id>
kubectl logs -n memql-pipelines job/<job name> -c step --follow
```

A Job lasts only until the agent holds its outcome. A Secret no Job came to own
-- its runner went before the Job it made owned it -- is deleted by any
replica's orphan sweep (at startup and every 10 minutes, even with no builds)
once its Job is gone and the stamped run deadline plus the Job TTL has passed,
and, for an attempt that was stopped with its Job creation unanswered, once it
has been stopped for five minutes ([Cancel](#cancel)).
A different workbench ceiling cannot shorten that retention. Legacy Secrets
without a valid deadline use their creation time plus the sweeping workbench's
run ceiling and Job TTL as a bounded fallback.

Each cleanup batch has time, page and deletion limits. It retains an unfinished
page and pagination position, continuing promptly until the scan is complete;
an expired API snapshot starts a fresh scan. Shutdown cancels in-flight API
calls. Deletion includes the observed Secret's UID and resource version, so a
replacement or newly assigned owner invalidates a stale cleanup decision.
Uncertain API responses retain resources for a later pass. This maintenance
only runs where the Kubernetes pipeline runner is configured and creates no
build capacity.

---

## Image builds

An `imageBuild` step exports one OCI archive from a pinned source checkout. DSL
still chooses which builds to run, their order and the later publication policy.
The native runner fixes the builder image, security profile, resource bounds
and output paths. An image build has no registry publication credential.

```yaml
- name: build-edge
  platform: linux/arm64
  memoryMiB: 4096
  caches: []
  timeout: 1h
  imageBuild:
    context: .
    dockerfile: Dockerfile
    args:
      BUILD_TAGS: edge
      SPA_DIST_STAGE: spa-build
```

`context` and `dockerfile` are clean paths relative to the checkout; neither may
resolve outside it. `target` optionally names a Dockerfile stage. `args` holds
at most 64 public arguments: never put secrets there. A step uses the matching
Linux architecture, rather than silently emulating another architecture.
The rootless builder runs each Dockerfile `RUN` in its own process namespace.
Its pod uses a Kubernetes user namespace (`hostUsers: false`), which Kubernetes
requires when the builder requests an unmasked `/proc` for that process sandbox.
Clusters must support pod user namespaces and unmasked `/proc`; on older
feature-gated Kubernetes releases, enable `UserNamespacesSupport` on the API
server and kubelet, and `UserNamespacesPodSecurityStandards` on the API server
when baseline Pod Security admission is enforced. Clusters that cannot run this
pod contract cannot execute typed image builds.

The fixed ID-preparation init container supplies read-only subordinate-ID
files for the builder. Its nested namespace stays inside Kubernetes' default
65,536-ID pod range and maps inner IDs 0–65,534; it excludes the outer root and
the builder's own ID from the subordinate ranges. Images requiring a higher
numeric owner cannot use this profile. The init container sees only its small
scratch volume, with no checkout or credentials.
The runner supplies the pinned commit as `MEMQL_COMMIT` and, for a release
event, the bare release version as `MEMQL_RELEASE`; both names are reserved and
cannot be set in the manifest. Other events receive an empty `MEMQL_RELEASE`.
Artifacts are fixed to `.memql-image-build/image.oci.tar` and
`.memql-image-build/metadata.json`, recovered by the normal collector after the
producer terminates and filed through immutable Library receipts. Publication
must independently verify the OCI contents and required evidence.

Operators explicitly install the optional `pipeline-image-builder` Kubernetes
component, set `MEMQL_PIPELINES_IMAGE_BUILDER=rootless-buildkit-v1`, and choose a
dedicated `MEMQL_PIPELINES_NODE_POOL`. The component's default pool is `builds`;
its selector and toleration must match any configured value. It installs
content-addressed seccomp and AppArmor profiles on those nodes. A missing profile
refuses container startup; there is no permissive fallback. The fixed installer
writes its kubelet seccomp directory in `memql-build-system`. Its separate
AppArmor loader uses the node's `apparmor_parser` through a recursively read-only
host root and a writable AppArmor policy interface, with only `MAC_ADMIN` and
`SYS_CHROOT`. It accepts only the fixed ConfigMap profile, never repository code.
The node must provide an AppArmor parser supporting the `userns` rule. That operator
namespace admits host paths; the untrusted `memql-pipelines` namespace keeps
baseline admission and its service accounts have no grants in the operator
namespace. The installer has no API token or allowed network access.

The ArgoCD project must permit `memql-build-system` as a destination in addition
to the pipeline namespace. Update an existing project's explicit destination
list when installing the component; otherwise ArgoCD refuses its namespace
resources. Keep the installer component pinned to the same engine release as
the instance. Qualify the profile before enabling image execution.

BuildKit runs as UID/GID 1000 with only SETUID/SETGID for its pinned mapping
helpers. The local seccomp profile permits rootless namespaces and mounts but
denies process inspection (`ptrace`, `process_vm_readv`, `process_vm_writev`) and
other privileged kernel APIs. The build has no host mount, Docker socket,
service-account token, shared cache, service sidecar or forwarded secret.
Network isolation and CPU, memory, scratch, duration and collection ceilings
still apply. Clone credentials stay in the separate init container.

The builder uses a content-pinned `Localhost` AppArmor profile: the runtime's
default denies the nested mounts required by rootless BuildKit. The dedicated
profile permits those mounts and user namespaces while denying writes to kernel
settings and the security interface. The operator's profile loader alone uses
`Unconfined`; builder Jobs remain admissible under baseline policy. The pinned
seccomp profile, pod user namespace, Dockerfile process sandbox and network
isolation remain mandatory. Other containers keep their runtime AppArmor defaults.
No node-wide AppArmor or user-namespace setting is changed.

Rootless BuildKit uses the kernel's OverlayFS snapshotter and a process sandbox for every
Dockerfile `RUN`; the untrusted process cannot inspect or signal the builder
daemon through `/proc`. The disposable container PID boundary and complete Pod
deletion also contain failures; builds cannot share a daemon across attempts.
Copy-on-write layers avoid copying the entire accumulated filesystem for each
Dockerfile instruction. The node must support rootless OverlayFS over its pod
volumes; there is no silent full-copy or FUSE fallback.
The profile does not grant BuildKit insecure entitlements. Host user-namespace
and AppArmor policy must support this profile; qualify the actual node runtime
and architecture before opting in. Local ARM64 qualification does not certify
an amd64 cloud node.

The opt-in `TestImageBuildAgainstLocalKubernetes` exercises the actual generated
Job against a disposable local namespace, with an explicit pushed fixture SHA.
Its default `network` mode proves positive and denied network controls; the
`process-sandbox` mode qualifies the builder on a cluster that does not enforce
NetworkPolicy. Both prove process restrictions, pinned checkout, image export,
two independent artifact readers, OCI verification and
foreground Job/Pod cleanup. Runtime profile changes require repeating this proof.

### Qualifying another Kubernetes installation

The selected-cluster tests use the same generated Jobs and controls in fresh,
owned namespaces. They never change existing namespace policies, application
workloads, credentials or shared storage. The older local tests still refuse
non-local API servers. Before running the image case, install the fixed profile
component through the installation's GitOps configuration. These tests may start
a node in the selected pool; include its cost in the qualification budget.

```bash
MEMQL_PIPELINES_QUALIFICATION_CONTEXT=<explicit-context> \
MEMQL_PIPELINES_QUALIFICATION_SERVER=https://<expected-api-server> \
MEMQL_PIPELINES_TEST_NODE_POOL=builds \
MEMQL_PIPELINES_IMAGE_BUILD_TEST_SHA=<pushed-fixture-commit> \
MEMQL_PIPELINES_IMAGE_BUILD_TEST_PLATFORM=linux/amd64 \
  go test ./integrations/pipelinesteps -run '^TestSelectedCluster' -count=1 -v -timeout=45m
```

The API server must match the independently selected HTTPS endpoint. Run the
isolation case from a zero-node pool to measure cold admission; capture the
node count before it starts. It includes positive connectivity, denied egress,
and intentionally broken policy controls inside its own namespace. The image
case requires network controls and verifies process isolation, exact source,
OCI export/read-back and cleanup. A skipped case is not qualification. Namespace
cleanup does not remove the operator's profile installer or shared cache.

## The isolation proof

Before the first step it creates, each workbench replica proves that
`memql-pipelines` is isolated -- that a pod there cannot open a connection to
another pod -- and it creates no step until the proof passes.

- **The probe** is one Indexed Job in the namespace: index 0 listens, index 1
  tests the egress restriction, and index 2 is a positive control. The listener
  admits both connectors through the same ingress rule; only index 2 has a
  narrow egress exception to that listener on TCP 8080. Workbench assigns each
  pod a `memql.io/probe-role` label from its verified Job ownership and index,
  using UID/version guards. The same write releases its scheduling gate, so
  the CNI sees the final role at endpoint creation. Workbench reads the role
  back before arming the connectors.
  Ordinary steps carry
  no probe label and gain no exception. It takes one slot of the ceiling, so it waits for room as a step
  does, bounded by the creating step's run's ceiling.
- **After a 5-second settle** for initial policy programming, the connector makes three
  attempts one second apart, each at the cluster's DNS, which the policy allows,
  and at the listener.
- **The verdict.** Connected on any attempt: not isolated. Isolated requires all of these:
  - every listener attempt was refused or timed out;
  - DNS answered every attempt;
  - the positive control reached the same listener on every attempt;
  - the listener held throughout.

  The listener has held when, read again once the connector has ended, all of
  this is true:
  - it is the same pod, matched by its UID, so a replacement with the same name
    is caught;
  - it is not being deleted, not marked for disruption, and not ended;
  - its container is running and Ready, with no restart;
  - its pod's Ready condition is True;
  - its node's kubelet still answers through the API server (one bounded log
    read, which a lost node cannot answer).

  A policy engine may reject a denied connection rather than drop it, which the
  connector sees as refused; a listener that held would have accepted any
  connection that reached it. Anything else is inconclusive, and inconclusive
  is never a pass.

A successful pod proof cannot establish CIDR exclusions on Cilium: its IP-block
rules treat pod identities separately. Before each create, including when the
pod proof is cached, Workbench reads all additive NetworkPolicies in the step
namespace and refuses IP grants reaching RFC1918, link-local or Azure WireServer
ranges. Missing or unreadable policies, incomplete inventories and unsupported
IP grants refuse execution. This read requires namespace-scoped
`networkpolicies/list`; it grants no write access. Operator-specific network
ranges and provider endpoints still require their own deployment verification.

A pass is trusted for an hour on that replica; its next create after the hour
proves again. A proof that did not pass is not kept: the step that asked for it
is refused `pipeline_isolation_unenforced` -- no Secret and no Job are created,
so nothing ran -- and the replica's next create proves again. The message says
what the proof saw. For a namespace found open, it names the fix. For a proof
that could not decide, it says the proof is tried again before the next step,
and that if this persists the operator should check that the cluster's network
policy engine is running and that cluster DNS (kube-system) answers. Steps
created at the same moment on one
replica share one proof. Adopting a step another replica started creates
nothing new, and never waits on the proof.

It refuses rather than warns because a step is a repository's code: on a cluster
that does not enforce the policy, it could reach the cloud's instance-metadata
endpoint (on AKS, a source of tokens for the node's identity), the mesh's
in-cluster `/metrics` and the database's Service. The positive control proves that listener ingress is open to the restricted
connector as well. Missing egress protection or a missing IP exception list
therefore refuses execution instead of being hidden by ingress denial. A missing
control path is inconclusive and refuses execution.

This is a representative egress check, not a scan of every cluster address or
cloud endpoint. Operators must keep all pod, service, node and metadata ranges
inside the denied ranges when configuring a different cluster network. The
probe uses Indexed Job annotations to derive its own network-policy role labels.
Cilium excludes the native completion-index label from endpoint identities, so
policies must not select that label. See the
[Kubernetes Job contract](https://kubernetes.io/docs/concepts/workloads/controllers/job/)
and [additive network policies](https://kubernetes.io/docs/concepts/services-networking/network-policies/).

The opt-in local regression creates and removes its own namespace, without
replacing the installed engine. It checks the shipped rules, missing egress,
a missing `except` list and a missing listener ingress exception:

```bash
MEMQL_PIPELINES_ISOLATION_TEST_CONTEXT=k3d-memql \
  go test ./integrations/pipelinesteps -run '^TestIsolationProofAgainstLocalNetworkPolicy$' -count=1 -v
```

**On AKS as `azure-provision.sh` creates it, every step is refused.** The script
passes no `--network-policy`, so the cluster runs no network policy engine: the
policy is accepted and changes nothing, the connector connects, and every step
is refused `pipeline_isolation_unenforced` until an operator enables an engine:

```bash
az aks update --resource-group rg-<install> --name aks-<install> --network-policy <engine>
```

Which engines a cluster can take depends on its network plugin, and the update
is an operation on the whole cluster: Microsoft's
[network policies on AKS](https://learn.microsoft.com/en-us/azure/aks/use-network-policies)
says which engine fits and what the change does to the nodes. Provisioning does
not choose one for you; no engine has been measured on AKS for this release. A
local cluster (k3s) enforces network policy as installed, so its proof passes.

---

## The fleet

A fleet step runs on one of the pipeline owner's opted-in machines. The
agent dispatches it through its worker dispatcher as `workerHost.pipeline_step`
under the pipeline purpose: no agent is named, and the gates that ask about an
agent -- per-task approval, standing scope, the classifier -- are not asked,
because there is none. Four other things must hold instead.

1. **The pipeline's owner consented.** The pipeline was connected
   `compute: cluster_and_fleet`. A need on a `cluster` pipeline refuses the run
   when it compiles (`pipeline_fleet_not_consented`), and the executor refuses it
   again.
2. **The machine's owner consented.** The machine reports `pipelines=allowed`,
   which its Cockpit advertises exactly when the `pipelines` block of its
   `policy.yaml` allows pipeline steps:

   ```yaml
   pipelines:
     allow: true
     repos:
       - acme/widgets
     workspace_root: ~/ci
     max_timeout_sec: 3600
   ```

   | Key | Meaning |
   |---|---|
   | `allow` | Whether the machine runs pipeline steps at all. Off unless set |
   | `repos` | When it lists any, only these repositories' steps run there. An empty list accepts any |
   | `workspace_root` | Where each step's checkout is made, and removed again |
   | `max_timeout_sec` | The longest a step may run there, whatever its own timeout |

   Cockpit also reports an action-specific `repositoryScopes` entry in its
   capability descriptor. The router requires an explicit scope accepting the
   requested repository before dispatch. Missing scope metadata is unknown
   consent: upgrade and reconnect older workers before using them for builds.
   It must also report `workerHost.pipeline_step` action contract **5**. An older,
   missing or unknown contract refuses before dispatch; operator labels cannot
   override it. Native OS/architecture comes from the binary descriptor and is
   rechecked on the receiving replica.
   An empty advertised list accepts every repository; a nonempty list matches
   exact names, ignoring case, surrounding whitespace and a `.git` suffix.
   A repository-only policy change triggers re-registration. The worker still
   checks its current policy on arrival, so stale advertisements cannot grant
   execution after a withdrawal.

   **An operator label cannot allow a machine.** The router matches a machine's
   reported and operator labels together, but the replica about to dispatch
   re-reads the machine's live registration and refuses before start, sending
   nothing, a machine whose own report lacks `pipelines=allowed`. Fleet's
   machine page shows the machine's own answer as **Pipeline steps**.
3. **The owner's computer use is on.** The owner's computer-use switch is the
   one control that means "nothing runs on my machines": switched off, every
   fleet step is refused `pipeline_fleet_disabled`, with nothing sent. A switch
   that cannot be read refuses too, as `pipeline_executor_error`: an unread
   switch is never taken as on.
4. **The machine's Host commands are on.** Its owner can switch **Commands and
   files** off in the machine's Fleet settings. The router then skips the
   machine for pipeline steps, naming the setting. A machine switched off after
   it was picked refuses before anything is sent (`worker_feature_disabled`),
   and the step moves on to the next machine. When this is the only thing
   keeping a machine out, MemQL OS says so.

The machine must also offer the need, as a routing label it carries. Labels
match exactly:

| Need | Label required of the machine |
|---|---|
| `display` | `display=true` |
| `docker` | `docker=true`, which a machine carries when its Cockpit reports a Docker runtime |
| `gpu` | `gpu=true` |
| `macos_tooling` | `os=darwin` |
| `user_files` | none: every machine of the owner's holds the owner's files |

**Which machine.** The owner's routing policy orders the candidates, as it does
for an agent's call ([The routing policy](workers-runbook.md#52-the-routing-policy)),
with one difference: a pipeline step always moves on to the next matching
machine when one refuses before starting, whatever the policy's `fallback` says.
A retry can be pinned to the machine the step last ran on, or exclude the
machines it has tried; the driver decides which from the step's journal
([Retries and failover](pipelines.md#retries-and-failover)). Both only narrow
the machines this routing offers, so a pinned machine that no longer qualifies
is refused for its own reason, and a pinned attempt never moves to another
machine.
A refusal before start ran nothing, and a machine whose stream another agent
replica holds is reached over a forward under the owner's authority -- skipped,
never failed, when it cannot be. With no machine that offers the need and allows pipelines, the step is
refused `pipeline_no_machine_for_need`, and nothing ran. An otherwise eligible
worker that is offline can keep admission waiting for its connection; revoked
workers, withdrawn repository consent and incompatible contracts cannot. Under contract 5, policy rejection, busy build capacity and an unavailable
runtime are confirmed pre-execution refusals and permit another candidate.
When the dispatcher confirms that shared build capacity was busy or fenced by
a retained local-build record, an eligible worker is offline, or its connection
disappeared before dispatch, the fleet runner waits and routes again under the
run's wall-clock ceiling, or, for a retry, within the shorter wait the driver
gave it: the longest retry delay, or `fleetWaitSeconds` for a pool step's move
to another machine when the cloud may follow
([When each side gives up](#when-each-side-gives-up)). Every dispatch
rechecks consent and routing. Waiting does not consume
the command's own timeout, but the run ceiling still limits its remaining
execution time. A long wait refreshes the repository clone token and keeps
both the old and new token masked. Cancellation ends the wait promptly.
The retained local-build fence reports its operator recovery instructions while
waiting. Neither the worker nor the engine clears that record automatically.
Other capacity inspection failures remain refusals; waiting on this specific
fence requires an engine and Cockpit that both recognize `pipeline_capacity_fenced`.
Within one attempt, timeouts, disconnects after dispatch, uncertain cleanup and
interrupted prior attempts do not permit another dispatch: a command might
already have performed an external effect. Only a `repeatable` step gets a later
attempt after a disconnect (on a machine it has not tried, first) or after an
interrupted attempt; a timeout and an uncertain cleanup are final. Each
dispatch is recorded like an agent's call, as a
`v1:worker:invocation` of `workerHost.pipeline_step` naming no agent, filed under
the work run and the step.

**Execution is explicit.** `execution: container` uses the exact digest-pinned
Linux image with the declared architecture, even on a Mac. It cannot inherit
host Docker, GPU, display or file access through a `needs` label. Use native
execution for host tools. A container uses dedicated `placement: fleet` or
eligible `placement: pool`, without host needs. Docker must answer a live daemon identity/platform probe;
architecture emulation is refused. Native execution also probes Docker when
`needs: { docker: true }` is declared. Labels alone do not prove daemon health.

The worker admits one pipeline command at a time per OS user across all its
cluster connections, unless the machine's `pipelines.max_concurrent_steps` (1
through 8) names more. With several, each step holds a slot with its own attempt
record, every running step's CPU, memory and disk limits are charged in full
when another is admitted, and an attempt of a step that is still running in
another slot is refused `pipeline_capacity_busy`, so a retry pinned to that
machine never overlaps the attempt it retries. The steps share the host lock,
which is held while any of them runs. The engine needs no change: no slot count is
advertised, and it learns that a machine is full only from that refusal
([Several steps at once](https://github.com/znasllc-io/memql/blob/main/cockpit/docs/pipelines.md#several-steps-at-once)).
Its exclusive host lock also excludes Fleet workbench
execution and guarded local builds for that user. Local model calls take no part
in it: a model call never waits for a step and is never refused because of one,
and a step can start during a call. The memory checks on each side are the only
limit between them. Inference retains a durable activity witness when its runtime
outcome is uncertain, so a process exit cannot make potentially active inference
appear idle. The witness ends at the call's own deadline (one an older Cockpit
wrote, 30 minutes after it was written), and until then it holds back new model
calls, workbenches and guarded local builds, never a step. A machine answers
`pipeline_capacity_unavailable` only for interrupted work it must recover first: a
fleet step, or any later attempt, moves on to another machine, and a pool step's
first attempt waits for the fleet as it does for a busy one. These locks
coordinate admission; they do not impose hard CPU or memory limits on native
commands or coordinate another OS account.

Pipeline attempt records also outlive process death. A replacement worker
reconciles recorded containers and networks only against the same Docker daemon;
unknown daemon identity, uncertain cleanup and interrupted native execution
remain blocked for reconciliation. Container commands apply their declared
CPU and memory limits after installation bounds and available host capacity are
checked. Omitted resource values use the worker's bounded container defaults.

Container steps support up to four digest-pinned services on the declared
platform. Services share `localhost` with the command on a per-attempt bridge,
publish no host ports and receive neither the checkout nor the step's secrets.
Declared readiness probes must succeed before the command starts. Every
container and network name is recorded before creation so cancellation or a
replacement worker can remove the entire attempt without sweeping other work.

Declared Go/npm caches persist on the worker. The engine supplies an opaque
owner/repository/event-trust scope; Cockpit also separates local cluster
enrollments, repository hosts, architectures, images and runtime users. Pull
request writes never enter the trusted push/release cache. Cockpit retains up
to 10 GiB between builds, evicting oldest cache directories; this is not a hard
disk quota while a command runs. Native steps cannot declare services or these
managed caches. Upgrade the engine and Cockpit together for contract 5
([below](#contract-5-switches-in-lockstep)).

Artifacts use the existing authenticated worker stream, in data frames of at
most 256 KiB before the terminal result. The receiver spools to a private file
and checks the terminal byte count and SHA-256 before extraction. Missing,
truncated, oversized or corrupt transfers cannot receive Library receipts.
Cockpit admits at most 1024 files, 256 MiB of file contents and 256 MiB of
compressed archive; the engine's configured artifact quota may be lower.
Output logs remain separate and secret-masked. Older workers are ineligible
until upgraded; there is no fallback to an inline archive.

**What the machine does with the step** -- the clone (the cluster Job's own
clone script, over `https` only), the command using its declared native or
container execution, its output streamed back masked, the artifacts packed,
the checkout removed --
is the Cockpit's, and
[Pipeline steps on this machine](https://github.com/znasllc-io/memql/blob/main/cockpit/docs/pipelines.md)
(`cockpit/docs/pipelines.md` in this repository) says it. On the engine's
side:

- The agent mints the clone token (one repository, contents read). The dispatch
  carries it with the clone URL, the commit, the command, the contract
  environment, the secrets, the artifact paths and the effective timeout.
- A container step uses its declared image, services and worker-local scoped
  caches. A native step uses the machine's own environment and cannot declare
  services or managed caches. Neither shares the cluster's cache volume.
- The dispatch's own deadline is the step's effective timeout plus 5 minutes,
  for the clone before the command and the packing after it.
- The output becomes the step's log through the same capture a cluster step's
  goes through ([Logs](#logs)), and its artifacts are read within the same cap
  ([Artifacts](#artifacts)).

### Contract 5 switches in lockstep

A machine's `workerHost.pipeline_step` contract must equal the engine's. An
engine that requires 5 refuses every contract-4 machine, and a contract-5
Cockpit is not eligible on an engine that requires 4, so there is no window in
which both work. Switch the engine and every opted-in machine's Cockpit
together, behind a global hold ([Operator run admission](pipelines.md#operator-run-admission)):

1. Hold new runs: `allowNewRuns: false`. Held runs stay queued, and their
   clocks do not start.
2. Let the runs in flight finish. Under the engine you are replacing, the hold
   stops only new runs, and a fleet step of a run still going when the engine
   changes finds no eligible machine.
3. Deploy the engine.
4. Upgrade every machine's Cockpit.
5. Release the hold. An allowance admits every queued run, so a hold cannot let
   exactly one through.
6. Watch the first run that takes a fleet step. If it fails, hold again. Under
   the new engine a hold also stops new cloud Jobs of runs already started
   ([Operator run admission](pipelines.md#operator-run-admission)): their
   cluster steps wait, using up their run's ceiling, until the hold is
   released, while their fleet steps go on.

Build the contract-5 Cockpit before the window: a release pipeline whose macOS
steps run on your machines needs them while they still match the engine.

---

## Logs

A step's output goes three places through one capture, the same for a cluster
step and a fleet step. Every line is cleaned once, before it goes anywhere: NUL
bytes dropped, invalid UTF-8 replaced, and every value of four bytes or more
among the step's secrets and clone tokens replaced with `***`.

- **The log store** gets one line per output line, bound to the
  `v1:pipelines:run` as its subject, from component `pipelines.step`, with the
  attributes `stepKey` and `workRunId`: a run's lines read together, and its
  steps' apart. It is a live view, and bounded as one:
  - at most `MEMQL_PIPELINES_LOG_STORE_MAX_LINES` lines a step (2000 by
    default), then one warning line, coded `pipeline_log_capped`, saying the
    live log stops there; the step's result carries the same code as a note;
  - at most 200 lines a second on a node, shared by every step that node is
    running; a line over that pace is missing from the store, and only from the
    store;
  - a line longer than 4096 bytes is stored in pieces.

  Reading the store is an admin-and-above read ([Logs](logs.md)): the Logs app,
  and a run's lines in Deployables' Logs section.
- **The archive** is the record: every line, whole, up to 64 MiB, then one line
  saying how many bytes were dropped. For a cluster step it also holds what the
  store does not show: the clone's last 200 lines, each service's last 50 for a
  failed step, and the runner's own notes. It is filed in the pipeline owner's
  Library as `<step key>.log`, every character outside `A-Z`, `a-z`, `0-9`, `.`,
  `_` and `-` made a dash (`tests.go-tests#2` is `tests.go-tests-2.log`), with
  source `pipeline`, bound to the work run and the step: the full log a run's
  page opens.
- **The tail** is the last 40 lines within 16 KiB: what the check run quotes for
  a failed step.

Two of the runner's notices reach both the store and the archive: the wait for
a free slot under the ceiling, and a re-attach after a replica was lost.

### When a workbench replica is lost

The replica holding a step's Job stamps its claim on the Job every 10 seconds,
with how far it has captured the step's log. A claim 45 seconds without a stamp
is abandoned, and the next replica asked for the step adopts the still-running
Job: it takes the claim, follows the step's log from the start of what the node
still serves, writes the lines up to the previous holder's cursor into the
archive only -- the store has them -- and the rest into both, behind one notice
saying it re-attached and what the archive holds of the step's start. The
kubelet serves only the container's current log file, so once the node has
rotated it, the archive begins where the node's log does, and the notice says so.
A step that ended before the adopter arrived is settled by the end the previous
holder recorded on the Job, when it recorded one. What can be lost or doubled
across a cut is in [Known limitations](#known-limitations).

---

## Artifacts

A step's `artifacts:` are paths or globs relative to the working copy.

- **The paths** must be relative, one word each, with no `.` or `..` segment, no
  glob segment that begins with a dot or a bracket, and no whitespace or shell
  metacharacter (`;`, `&`, `|`, `$`, a backslash, a backtick, a quote of either
  kind, `<`, `>`). Anything else refuses the step `pipeline_job_rejected`
  before it runs. A plain dotfile (`.coverage`) and an ordinary glob
  (`dist/*.js`) are fine.
- **How they leave the pod.** After the command exits, the wrapper uses `tar`
  to export declared files to a separate scratch volume. A credential-free
  collector mounts that export read-only. Workbench checks Job ownership, pod
  UID and producer/collector identities before and after the bounded Kubernetes
  transfer. Artifact bytes never depend on the container log. The collector
  must remain alive through transfer; the Job deadline still bounds it. A
  fleet machine uses its existing packed byte transport and separate caps.
- **The transfer sends no `Accept` header.** It is a WebSocket exec, and from
  Kubernetes 1.36 the API server hands that upgrade to a kubelet that declares
  `ExtendWebSocketsToKubelet` (`.status.declaredFeatures` on the node). That
  kubelet answers HTTP 406 to any `Accept` that does not allow `*/*`. An engine
  through 0.31.9 sends `application/json`, so on such a node its required
  artifacts fail `pipeline_artifact_unavailable`, reading
  `pod file transport refused: HTTP 406`. Measured on k3s; AKS's 1.36 has not
  been measured.
- **What is kept**: regular files under a declared path -- never a link, a
  device or a FIFO, an absolute name or a `..` -- at most 1024 files, and the
  whole archive at most `MEMQL_PIPELINES_ARTIFACT_MAX_BYTES` (64 MiB by default,
  configurable through 2 GiB for streamed Jobs). A missing path, unsafe entry,
  incomplete transfer or storage failure fails required Job artifacts with
  `pipeline_artifact_unavailable`, preserving the command's exit code and any
  earlier command failure. Fleet byte transport additionally caps at 256 MiB;
  its oversized archive fails with `pipeline_artifact_too_large`, while missing
  files and omitted entries retain its existing note behavior.
- **Where they go**: one Library file each, owned by the pipeline's owner, with
  source `pipeline`, bound to the work run and the step (`producedByRunId`,
  `producedByStepKey`), and ready at once. A file is named by its path with every
  `/` made `__` (`out/report.xml` is `out__report.xml`) and carries the content
  type its extension names, else `application/octet-stream`. The Library serves
  every file as an attachment, so a step's `.html` or `.svg` is downloaded, never
  rendered in the OS's origin.
- **Verified Job receipts.** The streamed storage port checks each file's
  length and SHA-256 and retains an independent object ETag receipt. Durable
  upload intent IDs survive Job-outcome trimming and are kept in the work-step
  result metadata. A candidate must resolve those IDs under its exact
  owner/run/step/attempt and verify the pinned object; editable Library file IDs
  alone are not release evidence. See [streamed artifact storage](../build/streamed-artifact-storage.md).
- **Storage limits.** The Library's file limit (`MEMQL_LIBRARY_MAX_UPLOAD_BYTES`)
  and owner quota (`MEMQL_LIBRARY_USER_QUOTA_BYTES`) apply. Missing storage or a
  refused upload fails required Job artifacts. Log archival and the native-host
  byte path retain their existing `pipeline_artifact_missing` notes. Native
  artifact transport does not yet return immutable upload intent references.

---

## Lifecycle

### Recovering an interrupted driver

A replacement driver preserves completed journal receipts and acknowledges
retained resources idempotently. An unfinished intent is sent as `recoverOnly`:
a cluster runner may adopt an existing Job or its stored outcome, but a missing
Job is `pipeline_execution_uncertain`, without creating a replacement or minting
a clone token. Fleet execution currently has no durable remote receipt lookup;
an interrupted fleet intent is also uncertain and is not dispatched again.
`pipeline_execution_uncertain` is an unknown outcome: a `repeatable` step goes
on to a new attempt within its retry limits
([Retries and failover](pipelines.md#retries-and-failover)), and any other step
fails with it. Inspect the original attempt before authorizing new work. A step
whose row shows it between two attempts needs no recovery: the new driver
confirms the ended attempt's resources gone, then starts the next attempt once
the row's `nextAttemptAt` has passed.

A step whose attempt was taken back needs no recovery either. Its row names
the attempt and a `nextAttemptAt`, but its `attempts` list stops at the attempt
before it. The previous driver wrote that when it stopped admitting work, for
example after a cleanup it could not confirm, while the attempt still waited to
be handed to a machine or a Job, so nothing of it ran. The new driver sends that
same attempt again at once, at the place it was sent, as a new effect. It is not
a recovery, which a fleet attempt could only answer as an unknown outcome, and
it does not count as another attempt. An engine older than this behaviour reads
such a row as an attempt in flight and recovers it, as every such step was
handled before. If the take-back itself cannot be written, the row keeps the
attempt in flight and the same recovery applies. Commands that had already
started are never taken back: the drive waits for them before it stops.

The workbench action is `pipelineStepV11` and its receipt acknowledgement is
`pipelineReceiptAckV3`. Older replicas reject these actions instead of ignoring
new execution, recovery or cleanup guarantees. V11 carries the saved run's
head branch beside its event; command environment variables cannot supply it.
It selected release trains' cloud admission until trains were removed
(2026-11-05) and is now recorded for diagnosis only, kept so the action and
every queued attempt's creation fingerprint stay unchanged. Upgrade the
coordinated engine set and drain old drivers before enabling the new protocol.

Job retirement fences delayed creation and confirms owned resource absence.
Streamed upload intents preserve object and file identity across an interrupted
finalization. Physical artifact retention still needs a proven producer fence;
an expired lease or missing reply does not permit deleting an uncertain upload.
A missing receipt is never proof that the external work did not run.

### Cancel

`pipelinesCancel`, or **Cancel** on the run's page, flags the run
([Pipelines](pipelines.md#connecting-a-pipeline)), and the agent driving it stops
the run's steps:

- Every step it has in flight ends. A cluster step's forward is cancelled, and
  the runner holding it deletes its Job and Secret; a fleet step's dispatch is
  cancelled, and the machine stops the command.
- A workbench replica is asked to delete every Job and Secret carrying the run's
  label, which reaches the Jobs other replicas hold. The request is tried up to
  five times; if no replica confirms it, the Jobs end at their deadline and go
  at their TTL. The driver keeps the run unfinished on a cancellation error,
  retaining its durable cancel request for another agent to retry. It does not
  report a completed cancellation to GitHub while that error remains.

A cancelled step reports `pipeline_step_cancelled`, and what it had printed is
still archived to the Library (a cluster step's archive ends with a line saying
it was cancelled). A cancel that arrives after a step's outcome is recorded on
its Job changes nothing: the outcome stands.

A cancel can also land while a step's Job is being created. That request cannot
be recalled, and with its answer lost, a missing Job does not yet prove it will
not arrive. So the attempt gets a stop marker first, which refuses every later
creation and which a runner reads last before each create, and its cleanup is
refused for five minutes from the marker, longer than a request that read no
marker can stay in flight. While that lasts, the driver's cancel stays unconfirmed
and the run stays unfinished, showing `cancelRequested`; recovery asks again, so
the run usually concludes within about ten minutes. A Job that arrives in that
time is deleted like any other. After it, with no Job to find, the step's Secret
is deleted and the cancel is confirmed. The marker stays for its own retention, so
the attempt is never created again. The same wait applies to the receipt of a
step that failed `pipeline_execution_uncertain` because its create went unanswered.

### Cancel-on-push

A new head of a pull request -- delivered by the webhook or seen by the poll --
cancels the pull request's earlier unfinished runs of the same pipeline in
affected mode, each concluded with
`cancelledBy: superseded by <the new run's id>`: a queued run at once, a driven
one through its agent as above. It does so
only when GitHub, asked at that moment, names the new commit as the pull
request's current head. Deliveries are not processed in push order -- two
replicas take them at once, a redelivery arrives late, a poll reads the heads
just before a newer push -- so a late delivery for an older head cancels
nothing, and neither does a head GitHub could not be asked about (no
installation token, a refused read, no head named): the earlier runs run on, and
the log says why. GitHub is asked only when there is something to cancel.

A push to a pull request never cancels a full-mode run -- the merge queue's, a
push to the default branch's, a release's -- or another pull request's run. A
push to the default branch cancels only waiting push runs, and only where the
installation opted into [the push lane](#the-push-lane). A re-run cancels
nothing: it is not a push, and re-running an earlier head must not cancel the
run of the head the pull request shows. Nor does a second sighting of a head (a
redelivered webhook, or the webhook and the poll seeing one head), which opens
nothing. Two pushes to one pull request opened at the same moment may both run,
which costs a runner and nothing else.

**A force-push back to a superseded commit runs it again.** Push X, push Y
(which cancels X's run), force-push back to X: X's next attempt opens and
cancels Y's run -- again only when GitHub names X as the head -- whether X's run
had concluded cancelled or was still stopping. A late redelivery of a
superseded head is answered by the superseded run and changes nothing; so is a
fork's pull request at a superseded commit. A run a person cancelled still
answers its head: a later delivery for that commit does not run it again; re-run
it on purpose.

### The push lane

Every push to the default branch opens a full run, and a run starts the moment an
agent claims it. Without the lane, three pushes in ten minutes start three full
runs at once, and the newest commit's verdict arrives last. Where the installation
opts in (below), a pipeline's pushes run one at a time, and only the newest
waiting push survives. Design: `docs/superpowers/specs/2026-11-05-owner-pushes-main-design.md`, D4.

**Who is in the lane.** A push to the default branch in full mode, opened by the
webhook or the poll, whose own saved policy says it joins. A re-run, a manual
run, a release, a scheduled scan and a pull request's run are never in it. The
answer is the policy the run was opened with, so it holds on every replica and
across retries, whatever the installation decides later.

**Waiting and executing.**

- A lane run *waits* while it is `queued` and no agent has claimed it.
- A push run *holds* the lane while it is `in_progress`, or while it is
  `queued` and claimed under a lease renewed within 120 seconds (an agent is
  starting it). A push run opened before the installation opted in holds the lane
  too, until it finishes.
- A waiting run is not claimed while another run holds the lane. Nothing is
  written: it stays `queued` with no driver, and its
  `MEMQL_PIPELINES_RUN_MAX_MINUTES` ceiling, counted from its start, has not
  begun. Its check run shows *Queued*.
- A run that has started is never held. Another agent takes it over after a
  lost replica as it would any run, and a run asked to stop is never held
  either.

**Superseding.** When a push opens its run, it supersedes each waiting lane run
of the pipeline whose commit GitHub proves a proper ancestor of the new commit.
It does so only when GitHub, asked at that moment, names the new commit as the
default branch's head. A superseded run is concluded `cancelled` on the spot,
with `cancelledBy: superseded by <the new run's id>`. A run an agent claimed in
the meantime is left to finish. The new commit's run tests everything a
superseded commit carried, because the default branch only moves forward.

Nothing is superseded when:

- the delivery is late (the head has moved on); the newer head's own opening
  supersedes;
- the head cannot be known: no installation token, a refused read, no head
  named;
- GitHub does not prove the ancestry: a compare that fails, or one that says the
  commit is not an ancestor.

The log says which. GitHub is asked only when a run is waiting.

**Out of order, and the next run.** Recovery, every minute, supersedes the
waiting runs that a push run at the default branch's head covers. This is how
an older commit's run that opened after the head's is dropped. It needs a run
at the head that nobody asked to stop: a head whose delivery has not opened a
run yet covers nothing. When a lane run concludes, the replica that drove it
starts the next waiting run at once: the run at the head, else the most recently
queued. Recovery does the same within a minute when that replica is gone, and
never starts a waiting run while the lane is held.

**What a superseded run shows.** Its check, `MemQL / <name> / push`, completes
with the conclusion `cancelled`, not `failure`. It is titled *Cancelled*, and
its summary says "No step ran." The commit's push check is therefore cancelled
rather than passed. A notification passes over a superseded run when it decides
whether a pass *recovered*. A person's cancel still counts.

**A force-push back runs a superseded commit again.** If the default branch's
head becomes a superseded commit again, that commit's next attempt opens. The
run it moved away from is superseded only if GitHub proves it an ancestor, which
after a force-push back it is not. The installation's ruleset refuses
force-pushes to the default branch; the engine does not rely on it.

**The lane is soft.** Each claim takes only its own run's gate. Two waiting runs
claimed at the same instant on two replicas can both find the lane free and
both start, which costs a runner and nothing else. A claim and a supersede of
the same run take the same gate, so exactly one of them wins.

**Opting in.** The lane is part of the optional `supersession` delivery-policy
role ([Pipelines](pipelines.md#the-blocks-keys)). The portable
`pipelineSupersessionPolicy` answers no for a push, so nothing changes until an
installation's own supersession template also answers yes for a full push from
a delivery or the poll:

```memql
@template
automation installSupersession {
 args { event string! mode string! previousMode string! trigger string! }
 return (args.event == "pull_request" && args.mode == "affected" && args.previousMode == "affected" && args.trigger != "rerun") || (args.event == "push" && args.mode == "full" && args.previousMode == "full" && (args.trigger == "webhook" || args.trigger == "poll"))
}
```

Name it in the resolver's `supersession` role. Runs opened before the change
keep the answer their own snapshot gives.

### Losing a replica, a node or a machine

Nothing about a running step lives in one process only:

- **The workbench replica running a step goes away.** The agent's forward to it
  is watched: once the replica stops being one the agent would send to, the
  agent forwards the step again, to any replica, and that replica finds the Job
  by its name and adopts it once the old claim is 45 seconds unstamped
  ([When a workbench replica is lost](#when-a-workbench-replica-is-lost)).
- **Beside the watch, the agent reads the step's status every 30 seconds**,
  preferring the replica selected for the active forward. That replica can
  report a queued step before its Job exists. An unavailable replica falls
  back to another, and every replica reads the same Job once it exists. A finished step's outcome is taken
  from the Job, even when the reply to the forward was lost. A holder gone quiet
  while the mesh still counts it healthy is forwarded away from once the live
  forward is 3 minutes old -- an adopting replica may be proving isolation
  first. A Job still absent long after the forward is forwarded again, each time
  after twice the wait before it, because a Job is most often absent while its
  runner waits for a slot.
- **No workbench replica is reachable** (a rolling deploy of the workbench). The
  agent tries again every 2 seconds. A step no replica has taken fails
  `pipeline_runner_unavailable` after 2 minutes of that; a step a replica took
  waits on, because its Job may still be running.
- **The node under a step's pod is drained, or the pod preempted or evicted**:
  `pipeline_node_lost`, unless the step's command had already ended. The outcome
  is unknown, so only a `repeatable` step is retried.
- **The agent replica driving the run goes away.** Another agent replica takes
  the run over once its lease is 120 seconds stale
  ([Who drives a run](pipelines.md#who-drives-a-run)) and hands the step over
  again as the same attempt, so the runner finds the same Job, running or
  finished. A step its row shows between two attempts continues at the next one.
- **The connection to a fleet machine ends before the machine reports**:
  `pipeline_node_lost`, an unknown outcome. Only a `repeatable` step runs again,
  on a machine it has not tried first; any other step fails.

### When each side gives up

Nothing waits forever, and each party waits longer than the one inside it:

| Who | Gives up at | Then |
|---|---|---|
| The step's Job | its `activeDeadlineSeconds`: the lesser of the step's timeout and what was left of the run's ceiling when it was created | the step fails with its deadline code |
| The runner, settling a step that ended | 3 minutes 30 seconds in all: recording how it ended (10 s), reading the log to its end (30 s), the clone's and services' tails (20 s), the Library writes (2 min) and recording the outcome on the Job (30 s), each phase in a window of its own | a Library that does not answer costs the step its files, never the outcome recorded on the Job |
| The agent | while the step's Job does not exist, the run's ceiling plus 4 minutes 30 seconds; once it does, the Job's creation plus the step's timeout plus 4 minutes 30 seconds, never past the run's ceiling plus 4 minutes 30 seconds. The 4 minutes 30 seconds are the runner's settling and one more minute | one last status read decides. A recorded outcome is taken; a Job still held reads as its deadline code; a Job never created (no slot came before the run's ceiling, or the request never reached a runner) reads `pipeline_run_ceiling`; a holder gone quiet, or no answer, reads `pipeline_node_lost`. Whatever it reads, the Job is deleted |
| The seam's driver | the run's ceiling plus 10 minutes | `pipeline_run_ceiling` |
| The driver, between a step's attempts | 8 attempts, the installation's retry limits, or a next attempt that would start with less than a second of the run's ceiling left | the step fails with its last attempt's failure, or, when that attempt only found no free machine, with the one before it |
| A fleet dispatch | the effective timeout plus 5 minutes | by then the machine has stopped the command at the timeout, and the step failed with its deadline code |
| A pool step's first attempt, waiting for the owner's machines | `fleetWaitSeconds` when its installation allows the cloud; without it, the run's ceiling while a machine is busy or offline, and no wait at all when no machine could take the step | with the cloud allowed, the cluster takes the step; without it, a wait that reaches the ceiling fails `pipeline_run_ceiling`, and no machine at all leaves the step to the retry order, which routes once more and then fails it |
| A retry's wait for a busy or offline machine | the longest retry delay, at least one second, for a pinned machine and for a move to another machine; `fleetWaitSeconds`, at least one second, for a pool step's move to another machine when its installation allows the cloud and the step has not yet had its one cluster attempt | nothing ran there; after a move, no other machine is tried for the step, and the cluster follows where the policy allows it, else the step fails |

---

## Retention

Generated files have their own byte-retention policy, authored in
`pipelineArtifactRetentionPolicy` in `dsl/pipelines/automations.memql`:

| Completed run | Keep generated logs and artifacts for |
| --- | --- |
| Successful run other than a release | 48 hours |
| Failed or cancelled run other than a release | 7 days |
| Release | 14 days |

Age starts when the run finishes. Active publication references override these
windows. Filing or labelling a Library entry, changing its title or contents,
retaining another version, or training the file into a knowledge domain also
keeps it. An active or unconfirmed producer never qualifies. Library changes
and the file's retirement take turns on one database lock, whichever replica
makes them: a change above that reaches the database first keeps the file, and
any change to the file that arrives once its retirement has begun is refused
(`pipeline artifact bytes were permanently retired`) and saves nothing.

Each active reference belongs to one consumer, and only that consumer releases it:

| Consumer | Keeps | Releases it when |
| --- | --- | --- |
| A [release candidate](release-candidates.md) | its evidence files and every component artifact | it is retired, which only an unpublished candidate can be, or archived: with a complete publication and a signed catalog, or, with no catalog, once a later catalogued release supersedes it and what it published is read back |
| A SARIF publication | its report | the publication completes, fails or is rejected |
| A repository change | its proposal | the change is applied; one that never applied keeps it |
| An installation's source capture | its capture | the preparation is retired |

A prepared candidate nobody approved keeps its inputs until its owner retires it
with `releaseRetireCandidate(candidateId)`. A candidate with any publication
intent, even a pending one, cannot be retired. An approved candidate that has no
signed catalog, such as one approved before catalogs existed or one a draft
renewal replaced, keeps its inputs until its owner calls
`releaseArchiveWithoutCatalog(candidateId)`, which needs a later or equal
catalogued release of every component it contains and reads back what it
published ([Archive a candidate that has no catalog](release-candidates.md#archive-a-candidate-that-has-no-catalog)).
Once a reference is released, the sweep's next visit to that producer retires
the file, since its window has already passed.

`sweepPipelineArtifacts` runs on the agent cron leader once a minute. Each pass
handles at most 32 files from one producer, with a four-minute time bound. A
durable lease and cursor rotate fairly across producers and allow a replacement
replica to resume. Each file is fenced against late uploads, its storage bytes
are replaced by a permanently leased zero-byte tombstone, and only then are its
Library entries removed. Native receipts and storage fences remain. A provider
failure preserves the journal for retry; it cannot produce a successful cleanup
receipt. Never delete these tombstones or break their leases with a storage
lifecycle rule.

An installation preparation's source captures and their step logs are stored in
the same journal, under the preparation's own run rather than a pipeline run, so
none of the windows above applies to them and the sweep never retires them. The
preparation's cleanup does: cancelling a preparation fences each capture,
releases its reference, retires every file and then removes its Library
entries, and the cancellation is not finished until each removal is confirmed.
A file kept in the Library, as above, is the exception: the cleanup records
that it was kept, leaves its bytes and Library entries, and finishes without
it, so it does not hold up the installation's next update. Nothing asks about
that file again, and the sweep never retires a preparation's files, so it stays
in its owner's Library even after they stop keeping it.
A promoted preparation keeps its captures for its rollback. The sweep visits such
a producer only while a file that cleanup retired still has Library entries,
and removes only those entries, 32 a pass, after confirming each file's
tombstone. That covers preparations cancelled before their cleanup removed the
entries itself.

`pipelinesRetireArtifacts(runId, afterId, dryRun)` applies the same safeguards to
one owner-selected completed run. `dryRun: true` reads a page without changing
anything; the page count is not a promise that every file will qualify. Continue
with the returned `afterId` while `hasMore` is true. A file kept by a publication
or Library edit is reported as retained.

Step logs stored before logs had native receipts (engines before 0.30.5) have
none, so the sweep cannot see them. The migration that creates
`pipeline_legacy_log_enrollment` lists each such file once.
`enrollLegacyPipelineLogs` runs on the agent cron leader once a minute under
its own lease. Each pass leases up to 32 listed files of one producer and
rereads that producer's work journal, pipeline run and step as their owner; all
three must be finished. It then verifies each log's stored bytes against its
Library record and writes the receipt the log would have had. The list names a
file's step from the file's own `producedByRunId` and `producedByStepKey`, so a
log that no version of its step names, such as one stored while its step was
being cancelled, is enrolled too. So is a log whose step's other files were
already retired: their retirement fenced the step against further uploads, and
the fence admits exactly this adoption, a verified receipt for bytes already
stored, and still refuses every upload. From then on the log is an ordinary
receipted file: the sweep retires it at its next visit to that producer.

A failed file is retried on later passes, behind every other producer, and is
recorded `refused`, with its reason, after five failures. A file its owner
filed, labelled or edited is refused at once, because retention would keep it
anyway. A refused file keeps its bytes and rows. A pass that dies leaves its
files to the next pass once the lease lapses, and a receipt it had already
written is found again rather than written twice.
`pipelinesAdoptLegacyLog(runId, stepKey)` enrolls the log one completed step
names straight away, with the same verification. Neither operation uploads,
retires or deletes anything.

The run detail keeps the original execution result after cleanup. It labels a
log or artifact as expired only when `pipelinesExpiredArtifacts(runId, fileIds)`
finds both provider retirement and Library removal receipts for that owner and
run. An absent file or failed availability read is not proof of expiry. Expired
files have no download action; the compact retirement journal remains readable
after the producing work journal is swept.

DSL record TTL is not a substitute for this process: expiring a record alone
does not delete the blob bytes. New logs use the same durable upload journal as
artifacts, and older logs are enrolled into it by the scheduled verification above.

`MEMQL_PIPELINES_RUN_RETENTION_DAYS` (30 by default) is how many days after a
finished run's latest version its records are kept. The nightly operational
retention sweep -- `workJournalRetentionSweep`, 03:40 UTC on the cron leader --
archives them first and deletes them second
([Operational record retention](env-vars.md#operational-record-retention)), in
this order:

1. the pipeline's `v1:work:run` (`triggeredBy: pipeline:<mode>`, at
   `succeeded`, `failed` or `cancelled`), with the steps and closed approvals
   its owner wrote;
2. the `v1:pipelines:run` row, once it is `completed` -- a refused run is
   completed too;
3. the pipeline's `v1:work:goal` (`requestedVia: pipeline`), once no
   `v1:work:run` of it remains. A re-run is a second run of the same goal, so the
   goal goes with its last run.

A work run with model-call or observation detail, a pending approval, a recent
child, or a child with no owner or someone else's, is kept until that clears,
and its goal with it. Pipeline and work journals also remain while their native
artifact receipts still own bytes or await Library cleanup, while one of the run's
step logs still waits in the legacy enrollment list, and while a live release
candidate names the run in its evidence, [reused a step](release-candidates.md#reused-steps)
from it, or the run is an attempt of its release. Nothing is deleted without an archive
the sweep has read back: a cluster with no archive container (`MEMQL_WORK_ARCHIVE_CONTAINER`, else
`MEMQL_AZURE_BLOB_CONTAINER`) deletes nothing.

Not retired by it:

- **The Library files**, which use the separate byte-retention process above.
- **The log store's lines**, which follow the log store's own window,
  `MEMQL_LOGS_RETENTION_DAYS` ([Logs](logs.md)).

---

## Environment variables

Registered in `scripts/secrets/manifest.yaml` under the `pipelines` component.

| Variable | Default | Read by | What it does |
|---|---|---|---|
| `MEMQL_PIPELINES_NAMESPACE` | `memql-pipelines` | workbench | The namespace the runner creates step Jobs and their Secrets in. It must be the one the pipelines component grants the engine's identity Jobs in, `memql-pipelines`: any other value makes every create a 403, and every step fails `pipeline_runner_unavailable`. The component's `memql-pipelines` ConfigMap sets it |
| `MEMQL_PIPELINES_CLONE_IMAGE` | none | workbench | The image `clone` and `cache-prep` run, which needs `git`, `base64` and `tr`. Pin it by digest: it is handed the repository token. Unset, the node cannot run steps, and every step sent to it fails `pipeline_runner_unavailable`. The ConfigMap pins `docker.io/library/buildpack-deps:bookworm-scm` by its multi-arch index digest |
| `MEMQL_PIPELINES_IMAGE_BUILDER` | none | workbench | Explicit opt-in to the operator-installed `rootless-buildkit-v1` profile; requires a dedicated pool and compatible runtime. Unset refuses image builds. |
| `MEMQL_PIPELINES_NODE_POOL` | none | workbench | Select nodes labeled `memql.io/pipeline-pool=<value>` and tolerate only the matching `NoSchedule` taint, for both steps and isolation probes. A lowercase DNS label of at most 63 characters; malformed values refuse execution. Unset means Linux placement without a pool constraint. |
| `MEMQL_PIPELINES_RUN_MAX_MINUTES` | `120` | agent, workbench | A run's wall-clock ceiling, clamped to 5..1440. It bounds how long a step may wait for a slot, and a step's Job is given no more than what is left of it; past it the step fails `pipeline_run_ceiling`. The agent's value sets each run's deadline, stamped on its Job and Secret. Orphan cleanup waits until that deadline plus the Job TTL, regardless of the sweeping workbench's ceiling. The workbench value is only a retention fallback for legacy or malformed Secret metadata |
| `MEMQL_PIPELINES_LOG_STORE_MAX_LINES` | `2000` | workbench (a cluster step), agent (a fleet step) | How many lines of one step reach the log store, clamped to 100..100000, before one `pipeline_log_capped` line. The Library's log keeps every line |
| `MEMQL_PIPELINES_ARTIFACT_MAX_BYTES` | `67108864` (64 MiB) | workbench (a cluster step), agent (a fleet step) | The archive cap, clamped to 1 MiB..2 GiB. Native-host byte transport additionally caps at 256 MiB. Library limits and bounded collection/storage deadlines still apply |
| `MEMQL_PIPELINES_WORKSPACE_LIMIT` | `20Gi` | workbench | The size limit of every step's `/workspace`, a whole number of `Ki`, `Mi`, `Gi` or `Ti`; anything else is the default. It must equal the LimitRange's default ephemeral-storage limit ([Steps at once, and their size](#steps-at-once-and-their-size)), and the component's ConfigMap sets it so in every overlay |
| `MEMQL_PIPELINES_RUN_RETENTION_DAYS` | `30` | the nightly retention sweep | Days after a finished run's latest version before its records are archived and deleted ([Retention](#retention)) |

The execution settings are read when a node starts. A numeric cap that is not a positive whole
number falls back to its default -- never to a bound, and never to no limit --
and a value past a bound is clamped to it; a workspace limit that is not a
whole number of `Ki`, `Mi`, `Gi` or `Ti` is its default. The agent and the
workbench both read the ceiling and the two caps, so set them where both read
them: `memql-secrets`, which every node reads, rather than the
`memql-pipelines` ConfigMap, which only the workbench does. The retention
window reads a stored global variable of the same name when the environment
does not set it, and a value that is not a positive whole number is 30.

---

## Codes

The substrate's codes, in the seam's catalogue beside the ones
[Pipelines](pipelines.md#refusal-codes) lists. A **failure** fails its step and
so its stage; a **note** changes no outcome. Each reaches the step's row, its
run's page and, for a failed step, the check run, with its sentence. A failure
first ends one attempt: whether the step is tried again depends on what the
attempt proves, not on its code alone
([Retries and failover](pipelines.md#retries-and-failover)), and a step tried
more than once lists each attempt's code. The remedies below are for a step that
failed for good.

| Code | Kind | Meaning | What to do |
|---|---|---|---|
| `pipeline_step_timeout` | failure | The step ran past its own timeout, counted from its Job's creation, and was stopped; or nothing reported it by that deadline and the grace past it; or, on a fleet machine, the machine's own `max_timeout_sec` stopped it first, which the message names | Raise the step's `timeout:` (at most `2h`) or split the work. For a fleet step that its machine's cap stopped, raise that machine's `max_timeout_sec` |
| `pipeline_run_ceiling` | failure | The run's wall-clock ceiling bounded the step. It was stopped when the ceiling ran out; or it was not started because the run had used the ceiling; or it was still waiting for a free slot when the run reached it; or nothing reported it by the ceiling and the 10 minutes past it | Shorten the run, run fewer steps at once (a stage wider than the overlay's ceiling waits its turn), or raise `MEMQL_PIPELINES_RUN_MAX_MINUTES` |
| `pipeline_isolation_unenforced` | failure | The workbench replica could not prove `memql-pipelines` isolated, so it created nothing: the step is refused, with what the proof saw | Enable a network policy engine on the cluster (on AKS, `az aks update --network-policy`), then re-run |
| `pipeline_image_pull_failed` | failure | An image of the step's pod -- the step's, a service's, the clone image -- could not be pulled. The pod pulls with no credential, and the first failed pull decides, so a registry's passing error fails the step too | Check the reference, and that the registry allows anonymous pulls (a GHCR package must be public); re-run after a passing error |
| `pipeline_clone_failed` | failure | The commit could not be fetched: the clone exited non-zero, the clone token could not be minted, or a fleet machine's fetch failed. The clone's last lines are in the step's log | Check that the GitHub App's installation still reaches the repository, and that the commit exists |
| `pipeline_service_failed` | failure | A service stopped before the step started: it exited, or its `ready` check kept failing until the kubelet restarted it | Open the full log, which ends with each service's last 50 lines. Fix the service's image, `env` or `ready` |
| `pipeline_job_rejected` | failure | The step could not be made into a safe Job (an artifact path that could leave the working copy, a secret named like a variable the platform sets, an unknown cache, a clone URL that is not plain `https`, no image or command); the cluster refused its Job or Secret; a container could not be created; or the step's cache directory could not be prepared, a cache volume that would not mount within 10 minutes included | The message says which. Fix the manifest when it names the step; for the cache, the pod's events name the mount error |
| `pipeline_job_unschedulable` | failure | The step's pod could not be scheduled within 10 minutes: no node had room, or the cache claim it mounts is Pending (a storage class that does not exist; on AKS, no Blob CSI driver) | Give the steps room -- a dedicated node pool, or lower requests or ceiling in the overlay -- or turn the Blob CSI driver on (`azure-provision.sh` does) |
| `pipeline_step_disk_exceeded` | failure | The kubelet stopped the step for the disk its pod wrote: its working copy past the workspace's size limit, or the pod's or one container's files past the namespace's ephemeral-storage limit. The working copy, what the containers write anywhere in their own filesystems and their logs all count; a declared cache does not. The message quotes the kubelet's sentence | Write less, or declare a cache for what a tool keeps between runs (Go's build cache otherwise lands in the image's home directory); an operator raises the overlay's limit |
| `pipeline_step_memory_exceeded` | failure | The kernel's out-of-memory killer stopped a process of the step's command: the step container passed its memory limit, its own `memoryMiB` or the namespace's default. The kubelet's `OOMKilled` is on the pod alone, which goes with its Job, so the message keeps it, with the exit code (137 when the command itself was killed) and the limit the pod showed | Run fewer processes at once (for Go tests, a lower `-p` or `-parallel`), or reserve more with `memoryMiB`, up to the workbench's maximum (`MEMQL_PIPELINES_STEP_MEMORY_MAX_MIB`, 8192 by default) |
| `pipeline_execution_uncertain` | failure | A prior intent has no recoverable Job or fleet receipt; no replacement effect is started for it, and only a `repeatable` step goes on to a new attempt | Reconcile the original attempt before authorizing new work |
| `pipeline_admission_closed` | failure | The drive running the step stopped admitting new work while the attempt waited to be handed to a machine or a Job, so nothing ran. The driver takes the attempt back instead of recording it, and it is rarely seen | Nothing: the next driver sends the attempt again |
| `pipeline_node_lost` | failure | The cluster stopped the step's pod (a drain, a preemption, an eviction) before its command ended; the pod or Job failed with nothing saying why; the Job was deleted while another replica held it; no workbench replica reported the step within its deadline and the 4 minutes 30 seconds past it; or a fleet machine's connection ended before it reported | Re-run the step |
| `pipeline_step_cancelled` | failure | The step was cancelled: its run was cancelled or superseded, or the drive running it ended | Re-run when ready |
| `pipeline_no_machine_for_need` | failure | No machine of the owner's that offers the need, allows pipeline steps and is online could take the step, and nothing ran; the machine's own pipelines policy refused it; or a retry's wait for a busy or offline machine ran out | Turn on a machine that has the need and allows pipelines in its `policy.yaml` (listing the repository, when `repos` lists any), or drop the need |
| `pipeline_fleet_disabled` | failure | The owner's computer use is switched off, so no step runs on their machines; nothing was sent | Switch computer use back on in Fleet |
| `pipeline_artifact_too_large` | failure | The step's artifacts were over `MEMQL_PIPELINES_ARTIFACT_MAX_BYTES` or the archive's limits (on a fleet machine, the machine's own caps), and none was stored. A command that passed has its step fail; its exit code stays | Narrow the artifact paths, or raise the cap |
| `pipeline_artifact_unavailable` | failure | Required Job artifacts could not be completely collected, verified or stored with matching durable receipts | Inspect the step's collection or storage failure, resolve it, then re-run |
| `pipeline_artifact_missing` | note | A declared path matched no file; the step printed no readable artifact frame (an image without `tar`, `gzip` or `base64`); an entry was refused; or a file, the log included, was not stored: over the Library's per-file limit, over the owner's quota, no object storage on the node, a storage error | Check the path, or the setting the note names |
| `pipeline_log_capped` | note | The live log stopped at `MEMQL_PIPELINES_LOG_STORE_MAX_LINES` lines | Open the full log, which is in the Library |
| `pipeline_timings_unreadable` | note | The step's Go test timings could not be read from its log; its packages keep their earlier weights in the timing table | Nothing |
| `pipeline_outcome_trimmed` | note | Some artifact file ids or Go timings were left out of the step's recorded outcome, which must fit in a Job annotation | Nothing: the files are in the Library, filed under the run and the step |

Two of the seam's codes come from the substrate too:

| Code | Kind | When the substrate reports it | What to do |
|---|---|---|---|
| `pipeline_runner_unavailable` | failure | No runner could take the step: the agent has no route to a workbench replica or no dispatcher for a need; no workbench replica was reachable for 2 minutes; the replica cannot run steps (no clone image, no in-cluster API server, no node id); or the API server refused the engine's identity or did not answer | Set the cluster up as [Where a step runs](#where-a-step-runs) says, then re-run. Nothing in the repository is wrong |
| `pipeline_executor_error` | failure | Something answered that is not a step's outcome: a workbench replica's refusal, an outcome recorded on a Job that cannot be read, the engine's own dispatcher refusing a fleet step before routing it (an unreadable computer-use switch, owner's machines that could not be read), or a machine answering what the engine does not expect | Re-run; if it repeats, the message names the part to look at |

The executor also checks again what the compiler refused first, a need outside
the closed set (`pipeline_need_unknown`) and a need on a `cluster` pipeline
(`pipeline_fleet_not_consented`): it routes neither.

---

## The engine's own pipeline

This repository is a source like any other: its `memql-package.yaml` declares a
pipeline and no apps, and an owner connects it the way any source's is connected
([Connecting a pipeline](pipelines.md#connecting-a-pipeline)); nothing connects
it by itself. The package declares portable checks, tests, security scans,
SARIF delivery, release-file packaging and OCI image builds. Its ordinary
commands run in `linux/amd64` cluster containers; image builds use the fixed
rootless builder, and SARIF delivery is a driver-owned effect. Image builds
retain archives and metadata in the Library. Registry publication is a separate
[verified release-candidate operation](release-candidates.md), which requires
complete evidence and an approved destination. Installed-cluster lifecycle
checks and desktop editor-host matrices still require their own execution
coverage; packaging their binaries does not exercise those hosts.

| Stage | Steps | Runs on |
|---|---|---|
| `checks` | `go-checks` (30 min: build, vet, the env registry, the DSL lint and engine load, and the SDK, concept-snapshot, authoring-surface and proto drift gates), `path-routing`, the five `build-<tag>` passes, `build-clustere2e` (compiles the cluster suite and runs the subtests of `TestPipelinesSubstrate` that read no cluster), `module-boundaries` and `bash32-smoke` | every run |
| `vulnerabilities` | `go-vulnerabilities` (govulncheck) and `npm-vulnerabilities`; on a release they record findings without failing | every event, after a failure too |
| `secrets-current` | `gitleaks` over every new commit since the pinned event base | pull requests, merge groups and pushes, after a failure too |
| `tests` | `go-tests` (affected packages outside the db-gated trees, 4 shards), `db-tests` (the affected db-gated packages, 5 shards, each beside its own Postgres sidecar), `fuzz`, `os-checks` when the change touches the OS bucket, `sdk-ts-typecheck`, `viewkit-checks`, `utcp-conformance`, `proving` and the seven `test-<tag>` passes | every run |
| `gates` | `gate-inputs` | pull requests and manual runs |
| `analysis` | Full-history `gitleaks` (6 hours, 3 CPUs), `codeql-go` (3 hours), `codeql-javascript`, `codeql-python` and `sbom` | weekly audits and manual runs, after a failure too |
| `security-reports` | Journaled publication of the three retained CodeQL SARIF reports | weekly audits and manual runs |
| `fixtures` | Digest-pinned public TimescaleDB snapshot for Linux AMD64 and ARM64, with attached provenance; retains an unpublished OCI index and metadata | manual runs |
| `release-files` | Exact-version documentation bundle, SDK npm archive and five VSIX archives | releases |
| `build-tools` | Unpublished toolchain OCI archive and digest metadata | releases |
| `images` | Unpublished OCI archives and digest metadata for all seven engine node types | releases |

The manifest includes dedicated native Fleet checks, so its connection must
permit `compute: cluster_and_fleet`. Pool placement is a separate opt-in after
the engine capability is deployed; adding consent alone does not reroute cluster steps.
The daily schedule runs the stages that opt into it; the history and CodeQL
stages declare a weekly cadence. A release retains ordinary tests and dependency
vulnerability checks without repeating those weekly scans. PR, merge-group and
push secret checks still inspect every introduced commit.

A release runs both dependency vulnerability checks and keeps their reports, but
a known vulnerability does not fail it: the release's pull request already ran
the same checks on the same tree, and an advisory published since must not
stop the version from shipping (owner decision, 2026-10-29, after the 0.31.8
release failed on an advisory for `vite` 6.4.4 published after its pull request
passed). The step logs a warning and the report under `.memql-security` names
each finding. Only findings are relaxed: govulncheck's exit 3, and
`npm-audit.py --report-only` still failing on a report it cannot read. Pull
requests, pushes, merge groups and scheduled runs fail on findings as before,
so an advisory is fixed in a pull request rather than discovered by a release.

An npm advisory with no fixed release can be waived until a date in
`scripts/ci/npm-audit-exceptions.json` (owner decision, 2026-11-17). The waiver
applies only while its entry names that advisory and package, its `expires`
date has not arrived, and every install path of the package is a development
dependency in the lockfile. The step logs each waiver as a warning and records
it in `summary.json`; every other finding fails as before.

The longest audit steps outlast the default 2-hour run ceiling. Operators must
budget the complete run, including queue time, and configure both agent and
Workbench consistently. `components/pipelines-long-runs` offers an explicit
8-hour profile; installation overlays may supply another bounded value. The
step timeouts and the pool's concurrent-Job limit remain independent limits.
`memql_package_manifest_test.go` holds three of its copies to their originals
-- `select.dbGated` to `scripts/ci/db-gated-packages.sh`, the gate packages to
`ci.yml`'s `GATE_PACKAGES`, the Postgres service's image and credentials to
`ci.yml`'s db-tests service -- and `memql_pipeline_portable_coverage_test.go`
holds the commands of the portable lanes (the SDK, view-kit, conformance and
proving lanes, the tag builds and tests, the cluster-e2e build and the Bash
image). Nothing holds the rest: the bucket globs, the shard counts and the fuzz
targets are hand copies of `ci.yml`, and a change there is made here too. The
Postgres sidecar differs from `ci.yml`'s on purpose: it runs without fsync,
synchronous commit or full-page writes, because a throwaway database never
needs to survive a crash, and a commit then never waits on the disk the run's
builds share.

On a local cluster whose build node has 16 CPUs and 40 GB of a 24-core amd64
workstation, a manual run, which selects every package, takes about 5 hours 30
minutes: the full-history secret scan about 3 hours 25 minutes, `codeql-go`
about 90 minutes, and the stages a pull request runs about 40 minutes.

What a run of it costs, and where it falls short of `ci.yml`: every step clones
the commit on its own (10 to 76 seconds a step for this repository, measured on
a local cluster); every Go step fetches the standalone Tailwind CLI into the
checkout to build the identity stylesheet, which no declared cache holds; and
`go-checks`' authoring-surface gate uses `MEMQL_BASE_SHA`, which carries the
saved event base across executor replicas. It fetches that pinned commit when
needed instead of trusting a baseline edited by the same PR. An event without
a predecessor falls back explicitly to the committed baseline.

PR, merge-group and push secret scans inventory every commit reachable from
the tested head but not the saved base. They therefore detect secrets removed
before the final commit as well as secrets still present. An unreadable base or
incomplete fetch fails the scan. With no predecessor, the scan explicitly falls
back to full history; its ordinary 30-minute budget may then require an operator
rerun with a suitable budget. Full-history and CodeQL work shares one stage, so admitted Jobs can overlap
instead of adding their longest durations. It runs weekly and for release
qualification. Daily dependency vulnerability checks remain enabled.

### The toolchain image

`ghcr.io/znasllc-io/memql-toolchain` is what the engine's pipeline runs in.
The native release step `build-tools.toolchain` builds the `verified` target
in `deploy/toolchain-image/Dockerfile`, which runs the full smoke suite before
exporting an OCI archive. Reviewed release publication verifies and publishes
that artifact under an immutable version. The shipped manifest builds
`linux/amd64`; another platform requires its own native qualification. It carries:

- Go 1.27.4 (`go.work`'s toolchain line), Node 22, protoc 33.4 and kubectl
  1.32.13 (the minor of the local cluster's k3s); a test holds Go, protoc and
  kubectl's minor to the repository's own pins;
- the Docker client 29.8.2, and no daemon -- here or anywhere in a step's pod --
  so `docker build` and `docker run` cannot work;
- git, make, bash, curl, tar, gzip, unzip, jq, python3 with PyYAML, coreutils,
  ca-certificates and the PostgreSQL client (`psql`, `pg_isready`);
- uid 1000 (`memql`), never root, with git trusting `/workspace`.

`memql-package.yaml` names the image by its verified publication digest.
A rebuild takes a new version and a new pin: the
manifest's test fails on any reference that is not a digest of this
repository. When `go.work`'s toolchain line moves, the image is rebuilt and
re-pinned; an image whose Go lags it makes every step download a toolchain.

---

## Owner actions

- [ ] **Make the `ci-timescaledb` GHCR package public**: the engine
  pipeline's Postgres sidecar (`memql-toolchain` is public already). A step's
  pod pulls every image with no
  registry credential -- its ServiceAccount carries no pull secret -- so a
  private package fails every step that uses it `pipeline_image_pull_failed`.
  On GitHub: the organization's packages, the package, Package settings, Change
  visibility.
- [ ] **On AKS, enable a network policy engine**
  ([The isolation proof](#the-isolation-proof)). Until then every step is
  refused `pipeline_isolation_unenforced`.
- [ ] **Give the nodes the Library's blob storage**: `MEMQL_AZURE_BLOB_CONTAINER`
  and `MEMQL_AZURE_STORAGE_CONNECTION_STRING`. A step's log and artifacts are
  filed by the workbench (a cluster step) and the agent (a fleet step) with the
  storage the bff's Library uses. No cloud overlay declares either key: put both
  in `memql-secrets`, which every node reads. Without storage, required Job
  artifacts fail the step. Log archival and native-host byte uploads record
  `pipeline_artifact_missing` notes instead of Library files. A local cluster
  has both keys for its in-cluster Azurite.
- [ ] **Bring a cluster that predates the substrate onto it**: an install whose
  Argo CD runs its own AppProject adds `memql-pipelines` as a destination before
  it syncs a revision carrying the pipelines component (the repository's `memql`
  AppProject permits it); on AKS, re-run `azure-provision.sh`, which turns on
  the Blob CSI driver the cloud cache's storage class needs.
- [ ] **For a step that names a need**: a machine of the owner's whose Cockpit
  carries the `pipelines` policy, allowed in its `policy.yaml`
  ([The fleet](#the-fleet)), and the pipeline connected
  `compute: cluster_and_fleet`.

---

## Known limitations

Each of these is understood, and accepted for this release.

- **The log follower's one-second window.** When a stream of a step's log
  drops, the runner opens it again from the earliest line it saw cut, or one
  second before the latest line it fed whole, whichever is earlier, and keeps
  every line exactly once within that window. A line it has no record of --
  written after a stream ended, or cut inside its timestamp -- that is stamped
  more than a second before the latest line fed is never served again, and is
  lost: the window covers the milliseconds by which stdout's and stderr's stamps
  disagree, not a clock that jumps. Further back than the window, a line can be
  captured twice. After an adoption, the store can hold up to one stamp's worth
  (10 seconds) of lines twice: those the old holder captured after its last
  stamp, which the adopter captures again from the cursor. And a line the old
  holder never captured, written after its cursor's line but stamped before it,
  reaches the archive only.
- **Two pull requests that share a head commit.** A run is keyed by repository,
  commit, mode and event, not by pull request, so that commit's run carries the
  first pull request's number, and a push to the first pull request can cancel
  it while it is still the other pull request's head. The other pull request then
  shows a cancelled check until someone re-runs it (`pipelinesRerun`, or
  GitHub's re-run).
- **A force-push back in a narrow window.** A force-push back to a superseded
  commit that is delivered in the milliseconds between the newer head's read of
  GitHub and its cancelling of the older run is answered by the superseded run,
  which is then cancelled. Re-run it.
- **A superseded run's check run reads only "Cancelled".** The reason -- the
  newer run that superseded it -- is on the run row (`cancelledBy`) and its page
  in MemQL OS, not on GitHub (memql#5814).
- **GitHub may briefly show the superseded attempt.** After a force-push back,
  the newer attempt's check run is created before the superseded attempt's is
  concluded cancelled, so a pull request showing the latest-completed check run
  can read cancelled until the newer attempt completes.
- **The clone's umask.** The checkout is world-writable inside the pod
  ([The checkout](#the-checkout)): a tool that refuses a configuration file
  others can write -- `ssh -F`, `mysql --defaults-file` -- needs `chmod go-w` on
  that file in the step.
- **The cluster-e2e leg runs the substrate in its test process.**
  The native `installer-lifecycle.pipelines` leg installs the cluster from source
  and runs `TestPipelinesSubstrate` (`test/clustere2e`): the real executor, its
  fleet half and two workbench runners in the test process, talking to the
  cluster's real API server as `memql-engine-workbench`, under the deployed Role, quota,
  limits, cache claim, network policy and ConfigMap, cloning a public repository
  anonymously at a pinned commit. GitHub there is a test server whose check runs
  are held to recorded fixtures, and the fleet's dispatcher is a stand-in with no
  machine. It does not cover the deployed agent and workbench wiring -- the
  app's adapter, the node mesh's streams, the dispatcher -- which unit and
  in-process hop tests cover. The subtests that read no cluster, the fork's
  refused opening and its check run among them, also run on every pull request:
  `checks.build-clustere2e` runs the test with no cluster named, so it runs those
  and then skips. The rest runs only on the leg. The isolated lifecycle fixtures
  run weekly and on demand, while affected PRs retain the no-cluster installer
  smoke. A change to substrate code alone does not run the full lifecycle. Live
  qualification uses real native pipeline runs and retained GitHub check
  receipts; the unused Actions placeholder has been removed.
- **That leg's Kubernetes is the local pin, 1.32.** So it never meets what a
  newer cluster changes, such as the kubelet-proxied exec of
  [Artifacts](#artifacts). `TestPodFileExecDialPassesAServerRefusingJSON` holds
  the one header that path refused, against a fake. The whole read was proved by
  hand on k3s v1.36.4 (2026-10-30), not by a lane.
- **Per-workbench readiness has not yet been verified in an installed release.**
  Settings -> Pipelines separates step-dispatcher installation from reports for
  each known workbench. The report path asks each replica for its own runner
  availability and last isolation result; a missing answer stays unknown. The
  observed local installation had no workbench readiness report (#5803), so
  dispatcher presence does not establish that cluster steps can run. Reading
  the page does not run an isolation probe: a step proves isolation before it
  starts, or again after its prior proof expires.
- **A repeatable step can run twice after an agent replica loses a run's lease
  mid-step.** When the step's Job is gone by the time the new driver hands the
  same attempt over again, nothing says how it ended: a `repeatable` step starts
  its next attempt, and any other fails `pipeline_execution_uncertain`. The
  answer is the second run's; the cost is a runner.
- **A repeatable cluster step's earlier attempt may have run in part.** The
  runner reports a pull, service or scheduling failure while the step's Job is
  still alive, and the cluster can still start the command until the Job is
  deleted. The driver confirms the Job gone before the next attempt, so two
  attempts never run at once.
- **A machine that needs recovery fails a step that is not repeatable.** The
  Cockpit answers `pipeline_recovery_required` before a command and after one,
  so the outcome is unknown: that machine is not tried again for the step, a
  `repeatable` step moves to another machine, and any other step fails.
- **An unknown outcome on the only eligible machine cannot fail over.** A macOS
  step with one Mac allowing pipelines fails as it does without retries.
- **A step waiting between attempts keeps its stage's slot**, and each machine
  runs one pipeline step at a time unless its owner's `max_concurrent_steps`
  names more.
- **The cloud cache on Azure Blob NFS is unmeasured.** Two things are untested
  (memql#5813):
  - cache-prep, which runs as root with every capability dropped, creates the
    cache's directory and sets mode 1777 on it, and nobody has checked that
    Blob NFS allows either. If it does not, every cloud step that declares a
    cache fails at cache-prep. (On any class, cache-prep cannot open a claim
    root that another user owns and keeps closed to others.)
  - Blob NFS has no NLM locking, while concurrent steps of one repository and
    trust on two nodes share one Go build and module cache.
- **A multi-line secret's short lines are not masked one by one.** Masking
  covers each secret whole, trimmed, and each of its lines, trimmed. Like the
  check run's masking, it drops any form shorter than 4 bytes. So a secret
  printed one short line at a time is masked only where its longer lines appear.
- **A partition can leave an old queued request alive.** Status reads prefer
  the active forward's replica, avoiding duplicate waits during ordinary quota
  pressure. A replacement after a lost route can still overlap a surviving old
  request; deterministic Job naming makes them converge on one Job (#5821).
- **A cancel can miss a step still waiting for a slot.** A cancel deletes every
  Job the run has and stops every step its agent has in flight. A step still
  waiting for a slot on a workbench replica, forwarded by an agent replica that
  has since gone away, can create its Job after the cancel and run until its
  deadline; its outcome reaches nobody, and the Job's TTL collects it.

---

## Related

- [Pipelines](pipelines.md) -- the manifest's `pipeline:` block, runs and their
  plan, secrets, and the check run
- [Workers](workers-runbook.md) -- the fleet a step that names a need runs on:
  machines, labels and the routing policy
- [Logs](logs.md) -- the log store a step's lines stream into, and its retention
- [Library](library.md) -- where a step's log and artifacts are filed
- [Environment variables](env-vars.md) -- the registry, and operational record
  retention
- [Workbench](workbench-runbook.md) -- the workbench node, which also holds the
  pipelines runner

### Recovery keeps the original execution definition

A pipeline records a digest of each complete compiled step and its immutable
run inputs before execution. Recovery restores the recorded package selection,
then verifies the command, image, services, placement, dependencies, step order,
source commit, driver engine revision and cluster domain. A changed definition,
missing proof or unknown/dirty engine revision stops recovery. Finished receipts
are preserved; an explicit new attempt can run a newly reviewed definition.
A failed-only rerun reuses earlier success only when that definition matches.
This does not yet pin the transitive definitions of arbitrary DSL automations.


## Reclaiming a bounded cache

Compiled Go objects can fill a shared cache long before its downloaded modules
expire. A full cache is a failed step, even if earlier tests passed. Increasing
the disk is not necessary for ordinary turnover.

On a filesystem with working file locks across every cache-using pod, set
`MEMQL_PIPELINES_CACHE_GC_PERCENT=70` in the workbench configuration. Zero, the
default, leaves reclamation disabled. Do not enable it on Azure Blob NFS, whose
locking contract does not satisfy this requirement. A single-node managed CSI
disk with `ReadWriteOnce` is the production installation's supported choice;
keep its Jobs on the same bounded build pool. A cached command image must
provide `flock`; the pinned toolchain smoke check verifies it.

Before first enabling this setting, stop new Job admission, allow existing
cached Jobs to finish, verify there are no old cache users, then roll out every
workbench replica with the same setting and restore the existing Job limit.
Changing between enabled and disabled also requires this drain. Old wrappers
do not participate in the locks. Do not replace the PVC or its lock files
under running Jobs.

Each cached step holds a shared kernel lease through command execution and
artifact export. When byte or inode usage reaches the configured threshold,
the fixed initializer blocks new cache users and waits for current users to
finish. It removes disposable Go build caches first, retaining downloaded
modules and npm content where space allows. If usage remains above the
threshold, it clears the remaining disposable cache contents. It preserves
scope directories and lock inodes, and does not follow cache symlinks. Only
this initializer can see all cache scopes; commands retain their owner,
repository and trust isolation.

Reclamation happens during an already-requested step. It creates no scheduled
Job and does not wake an idle build node. The existing Job deadline bounds a
wait for active users. The disk and Job limits remain the hard capacity
bounds: unusually large concurrent writes can still exhaust the reserve and
fail explicitly. Retained logs, published artifacts and user workbench files
are not on this cache volume and are never removed by this operation.
