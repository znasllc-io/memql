# recovery-bundle

The nightly recovery bundle: a CronJob that runs `memql recovery-bundle seal`
ten minutes after the database backup. One run waits for that night's backup,
reads every Secret of the captured namespaces and the configuration a rebuild
needs, seals it so that only the master key (`MEMQL_MASTER_KEY`) opens it,
writes it beside the backups in its own blob container, reads it back and
opens it, deletes bundles past the backups' retention, copies the newest one
to a second provider once a week when configured, and records the night in
the ConfigMap `memql-recovery-bundle-status`.

The operator guide is [`docs/public/operate/recovery-bundle.md`](../../../../docs/public/operate/recovery-bundle.md):
what a bundle holds, restoring with `open` and `check`, rotation and the
known limits. The design record is
[`2026-11-25-recovery-bundle-design.md`](../../../../docs/superpowers/specs/2026-11-25-recovery-bundle-design.md).
What one run does, step by step, is the comment at the top of
`component/recoverybundle/seal.go`.

The local overlay composes it, right after `cnpg-db`, whose backup it pairs
with. The cloud overlays do not, and must not: they deploy under the shared
AppProject (`deploy/argocd/apps/project.yaml`), which admits no ClusterRole or
ClusterRoleBinding, so Argo CD would refuse their whole sync
(`TestTheSharedAppProjectAllowsEveryClusterScopedKindTheCloudOverlaysRender`
holds that). A cloud installation composes it in its own layer (below). A
MemQL Cloud tenant does not compose it at all (see Limits).

## What it ships

| Object | Why |
|---|---|
| ServiceAccount `memql-recovery-bundle` | its own identity, which nothing else mounts. `automountServiceAccountToken: false`; the CronJob's pod turns it on, so it is the only pod carrying a token that reads every Secret |
| ClusterRole `memql-recovery-bundle-read` + RoleBinding `memql-recovery-bundle-read` (one per captured namespace) | the reads of one captured namespace, below. A ClusterRole so one definition serves every namespace, bound only by RoleBindings, so it grants nothing outside them |
| ClusterRole + ClusterRoleBinding `memql-recovery-bundle-inventory` | the inventory a restorer reads: lists only, and no Secret |
| Role + RoleBinding `memql-recovery-bundle-status` | the one object the job writes in the cluster |
| CronJob `memql-recovery-bundle` | the night: `10 3 * * *`, `timeZone: Etc/UTC` |

### Every grant, and why

`memql-recovery-bundle-read`, in each captured namespace:

| Group | Resources | Verbs | Why |
|---|---|---|---|
| core | `secrets` | get, list | every Secret is the bundle's content; the master key, the storage connection string and the off-site settings are read by name |
| core | `serviceaccounts` | get, list | their `azure.workload.identity/client-id` annotations are the identities the restore checklist lists |
| core | `namespaces` | get | the namespace itself, read by name first: a Secrets list in a namespace that does not exist answers empty rather than 404, so only this read tells a typo from an empty namespace. The API server authorizes `GET /api/v1/namespaces/<ns>` inside `<ns>`, so the RoleBinding there is enough |
| core | `configmaps` named `memql-domain` | get | the installation's domain |
| `external-secrets.io` | `secretstores`, `externalsecrets` | get, list | which vault entry feeds which Secret key |
| `postgresql.cnpg.io` | `clusters`, `databases`, `scheduledbackups`, `poolers`, `backups` | get, list | the database as it ran, the backup the bundle pairs with, and the recovery Cluster `open` generates |
| `barmancloud.cnpg.io` | `objectstores` | get, list | the backup store: where bundles are written, with which credential, how long they are kept, and the recovery window |
| `argoproj.io` | `applications`, `appprojects`, `applicationsets` | get, list | the GitOps Applications and the revisions they pin |
| `cert-manager.io` | `certificates`, `issuers` | get, list | the custom-domain certificates, created at runtime |
| `networking.k8s.io` | `ingresses` | get, list | the runtime custom-domain hosts, for reference |

`memql-recovery-bundle-inventory`, cluster-wide:

| Group | Resources | Verbs | Why |
|---|---|---|---|
| core | `nodes` | list | name, pool, instance type, zone and kubelet version of every node |
| `apps` | `deployments`, `statefulsets`, `daemonsets` | list | every workload's images: the operators' versions and every engine digest |
| `batch` | `cronjobs` | list | the same, for CronJobs |
| `cert-manager.io` | `clusterissuers` | list | a ClusterIssuer is cluster-scoped and can exist in no repository |
| `external-secrets.io` | `clustersecretstores` | list | the same, for the vault's cluster-wide stores |
| non-resource | `/version` | get | the Kubernetes version the bundle records |

`memql-recovery-bundle-status`, in the installation's namespace:

| Resources | Verbs | Why |
|---|---|---|
| `configmaps` | create | the first night creates the record; create cannot be narrowed by name, because the object does not exist yet |
| `configmaps` named `memql-recovery-bundle-status` | get, update | every later night reads and updates that record, by name only |

Nothing in it writes a Secret, changes an object it reads, or deletes anything
in the cluster; no rule names a wildcard; no Secret is readable at cluster
scope. `component_test.go` fails the build if the rendered grants differ from
these tables.

API discovery (`GET /apis/<group>`, how the job learns which kinds are
installed) needs no rule: the `system:discovery` ClusterRole grants it to every
authenticated client.

## The pod

- The engine image the installation pins for the bff, from the same `images:`
  entry (`acrmemql.azurecr.io/memql-bff`), so a release moves both and nothing
  new is pinned. The tag in `cronjob.yaml` is a placeholder.
- User 65532, `RuntimeDefault` seccomp, a read-only root filesystem, every
  capability dropped, no privilege escalation, no volumes, no `envFrom`. Every
  value stays in process memory. The master key is read through the API, never
  through an environment variable or a mount, so nothing in the pod spec shows
  it.
- `POD_NAMESPACE` comes from the downward API (`metadata.namespace`) and is the
  default for `--namespace`. The subcommand reads it through an injected getter,
  which the environment-variable scanner (`cmd/envscan`) does not see, so it is
  documented here rather than in the generated env-var reference.
- Requests 20m and 64Mi, limits 500m and 512Mi, `GOMEMLIMIT` 400MiB: during the
  proof the sealed file, its read-back, the opened payload and its decoded form
  are live at once, which near the 64 MiB payload cap is several times the
  payload. Measured on 2026-11-28, a night sealing 59 MiB of incompressible
  values (the worst case: real values compress) held about 290 MiB live at its
  peak, which puts the full cap near 320 MiB, inside both limits. An
  installation's bundles are far smaller (tens of kilobytes to a few
  megabytes).
- `concurrencyPolicy: Forbid`, `backoffLimit: 0`, `activeDeadlineSeconds: 9000`:
  the subcommand waits at most `--wait` (2h) for the backup and ends itself 20
  minutes after that, so the deadline leaves room for its status write.

## Composing it on a cloud installation

In the installation's own layer, beside the `images:` block that pins its
bff, the way `pipelines-capacity` is composed, pinned at the engine commit the
bff image was built from:

```yaml
components:
  - https://github.com/<engine repository>//deploy/k8s/components/recovery-bundle?ref=<that commit>&timeout=120s&submodules=false
```

- **Never ahead of the bff image, never behind the first release that carries
  `memql recovery-bundle`.** The CronJob runs the bff image with this
  component's flags: an image from before the subcommand existed does not
  route it at all, and an image older than a flag the component passes refuses
  that flag every night (exit 2). Move this ref with the bff digest, in the
  same change.
- **The installation's AppProject must admit `ClusterRole` and
  `ClusterRoleBinding`**, and every namespace a RoleBinding is added in.
- **Everything else an installation adds is a `target:` patch** (below), so it
  can land before the component does and matches nothing until then.

## What an installation adds

Every addition is a patch in the layer that composes the component, written
with a `target:` so that it matches nothing until the engine release carrying
the component is pinned. Quote a value that holds a comma: in a flow mapping
the comma ends the value, and `--namespaces=memql,argocd` written bare captures
`memql` alone.

### Another namespace

A RoleBinding in that namespace, and the namespace in `--namespaces` (the
installation's own namespace first: the status record and the domain are read
there):

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: memql-recovery-bundle-read
  namespace: argocd
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: memql-recovery-bundle-read
subjects:
  - kind: ServiceAccount
    name: memql-recovery-bundle
    namespace: memql
```

```yaml
patches:
  - target: {kind: CronJob, name: memql-recovery-bundle}
    patch: |-
      - {op: add, path: /spec/jobTemplate/spec/template/spec/containers/0/args/-, value: "--namespaces=memql,argocd"}
```

A namespace listed without its RoleBinding stops every night with exit 4,
naming the namespace and the binding to add.

### The storage credential

The job writes to the container `--container` (default
`memql-recovery-bundles`) in the storage account of the ObjectStore the
database archives to, with the ObjectStore's own credential mode:

- `azureCredentials.connectionString` (the local cluster's emulator): the job
  reads the named Secret key through the API and creates the container on its
  first night.
- `azureCredentials.inheritFromAzureAD: true`: the job uses the workload
  identity of its own ServiceAccount, which needs its own managed identity,
  federated to `system:serviceaccount:<namespace>:memql-recovery-bundle` and
  granted `Storage Blob Data Contributor` on that one container
  (`scripts/deploy/recovery-bundle-azure.sh` does all of it and prints the
  client id). Then:

```yaml
patches:
  - target: {kind: ServiceAccount, name: memql-recovery-bundle}
    patch: |-
      - {op: add, path: /metadata/annotations, value: {azure.workload.identity/client-id: <client id>}}
  - target: {kind: CronJob, name: memql-recovery-bundle}
    patch: |-
      - {op: add, path: /spec/jobTemplate/spec/template/metadata/labels/azure.workload.identity~1use, value: "true"}
```

The database's own identity is not touched, and this one cannot reach the
backups' container.

### Other flags

Appended to `args` the same way:

| Flag | What it sets |
|---|---|
| `--offsite-secret=<name>` | the Secret holding the weekly off-site copy's settings (`endpoint`, `region`, `bucket`, `accessKeyId`, `secretAccessKey`, optional `prefix`); a Secret that does not exist turns the copy off |
| `--expect-key-fingerprint=<16 hex>` | the fingerprint of the master key the owner holds offline (`memql recovery-bundle key-fingerprint --key-file=-` prints it). Until it is set the status says `expected-key-fingerprint-unset` |
| `--exclude=<namespace>/<glob>` | Secrets an installation leaves out on purpose, recorded by name |
| `--retention=<n><d\|w\|m>` | overrides the ObjectStore's `spec.retentionPolicy` |
| `--master-key=<ns>/<secret>/<key>` | where the master key is kept (default `<namespace>/memql-secrets/MEMQL_MASTER_KEY`) |

A pool is a `nodeSelector` patch on the pod, and another schedule a patch of
`/spec/schedule` beside the installation's ScheduledBackup.

## Running a night on demand

```bash
kubectl -n memql create job --from=cronjob/memql-recovery-bundle rb-$(date -u +%Y%m%d%H%M)
kubectl -n memql wait --for=condition=complete job/rb-<...> --timeout=3h
kubectl -n memql logs job/rb-<...> | grep '^{'   # the one JSON envelope
kubectl -n memql get configmap memql-recovery-bundle-status -o yaml
```

The log holds the job's stderr lines and its one JSON envelope, which names
the bundle, its size, SHA-256 and key fingerprint, the pairing, the counts and
the issues, and never a value. `kubectl logs` interleaves a container's two
streams in no fixed order, so a stderr line can follow the envelope; find it by
its shape, not by its place. A second run the same night writes under a name of
its own and overwrites nothing.

## Limits

- **One installation per cluster.** The cluster-scoped objects have fixed
  names, and the inventory reads the whole cluster. MemQL Cloud tenants
  (`deploy/k8s/components/tenant/`, several namespaces under one Argo CD) do
  not compose this component, and `component_test.go` holds that: a tenant
  version needs per-tenant names, an inventory narrowed to the tenant's
  namespaces, and a decision on who holds a tenant's key offline.
- **Azure Blob only** for the primary copy. Any other ObjectStore backend
  stops the night with exit 3, named.
- **The job needs egress** to the API server, the blob endpoint, Entra ID's
  token endpoint (workload identity) and the off-site endpoint when one is
  configured.
