package recoverybundle

import (
	"errors"
	"strings"
	"time"
)

// The recovery Cluster (design record section 7, "The recovery Cluster", and
// docs/internal/ops/dr-runbook.md section 3): the database Cluster a restore
// applies, GENERATED from the Cluster as it ran, never copied. Copied, it would
// bring back two things a recovery must not have:
//
//   - its WAL archiver. A recovered database given the Barman plugin as its
//     archiver writes its own timeline into the store it was restored from,
//     and the damage shows only at the NEXT recovery, which can pick the wrong
//     timeline. The dr-runbook's warning; here enforced by construction
//     (plugins: [], always) and by TestRecoveryClusterNeverArchivesIntoTheOldServerName.
//     The archiver comes back through GitOps once a new archive generation (a
//     new serverName) is recorded, which the restore checklist orders before
//     any sync.
//   - its bootstrap. initdb would create an empty database, and an older
//     recovery's source names an archive generation that is not the one to
//     read now.

const (
	// barmanPluginName is the Barman Cloud plugin, the only archive this
	// package recovers from: the archiver pairingFromCluster reads at seal
	// time, and the reader a recovery's externalClusters names.
	barmanPluginName = "barman-cloud.cloudnative-pg.io"
	// recoverySource is the externalClusters entry the recovery reads, the
	// dr-runbook's name for it.
	recoverySource = "origin"
)

// recoveryClusterFields are the spec fields a recovery keeps from the Cluster
// as it ran, and nothing else of its spec: the design record's list (section
// 7, "The recovery Cluster"), plus inheritedMetadata, imagePullSecrets and
// tablespaces.
//
//   - imageName: the same image, digest included. The data files belong to
//     one PostgreSQL major and one TimescaleDB build, and a recovery onto
//     another image loses the TSL-only objects (the dr-runbook's restore drill
//     checks the continuous aggregates for exactly this).
//   - instances, storage, walStorage (sizes and storage classes), postgresql
//     (several parameters must be at least the primary's for a recovery to
//     start), resources, affinity (the dedicated node pool and its
//     tolerations), enablePDB (a single instance must keep it off, or a node
//     drain blocks forever; deploy/k8s/components/cnpg-db/cluster.yaml).
//   - serviceAccountTemplate and inheritedMetadata: the workload identity the
//     Barman plugin reads the archive with when the ObjectStore inherits from
//     Azure AD. The first carries the identity's client id on the
//     ServiceAccount; the second the pod label azure.workload.identity/use,
//     without which the webhook never injects a token and the recovery job
//     cannot read one byte of the archive (memql#4460: 618 failed WAL archives
//     and zero blobs, deploy/k8s/overlays/cloud/kustomization.yaml). The
//     design record lists the first only; without the second the first is
//     inert, so a recovery in the cloud would fail at the moment it is needed.
//   - imagePullSecrets: the same image from a private registry; without them
//     every instance waits in ImagePullBackOff. The Secrets they name are
//     restored before the database (RESTORE.md step 3).
//   - tablespaces: CloudNativePG restores a backup that holds tablespaces only
//     into a Cluster that declares them.
//
// Dropped with the rest: monitoring, update strategies, timeouts, superuser
// and certificate settings, managed roles and services. The instance
// repository's Cluster restores them at the first GitOps sync, after the new
// archive generation is recorded.
var recoveryClusterFields = []string{
	"imageName", "imagePullSecrets", "instances", "storage", "walStorage", "tablespaces",
	"postgresql", "resources", "affinity", "serviceAccountTemplate", "enablePDB", "inheritedMetadata",
}

// bootstrapForms are CloudNativePG's three bootstrap methods, in the order the
// owner's credentials are looked for.
var bootstrapForms = []string{"initdb", "recovery", "pg_basebackup"}

// RecoveryCluster generates the Cluster that recovers captured from its
// archive: objectStore is the Barman ObjectStore its archiver wrote to and
// serverName the server name it wrote under. targetTime, RFC 3339, stops the
// recovery at that moment; empty recovers to the latest point the archive
// holds.
//
// It keeps the captured Cluster's name and namespace (the restored DSNs name
// its Services) and the spec fields of recoveryClusterFields, and replaces the
// rest:
//
//	bootstrap:        { recovery: { source: origin, [recoveryTarget: { targetTime }],
//	                    database, owner, secret } }
//	externalClusters: [{ name: origin, plugin: { name: barman-cloud.cloudnative-pg.io,
//	                    parameters: { barmanObjectName, serverName } } }]
//	plugins:          []
//
// database, owner and secret come from the captured bootstrap, initdb first:
// with them CNPG sets the owner's password from the restored
// app-credentials Secret, the password every restored DSN carries, instead of
// minting a new one that no DSN holds. A Cluster created by an earlier recovery
// or by pg_basebackup names the same three fields there, so those forms are
// read too, in bootstrapForms' order; a Cluster with none of them keeps CNPG's
// defaults. Every other bootstrap form and every captured externalClusters
// entry is dropped.
//
// captured is not changed, and the result shares nothing with it. Errors name
// what is missing, never a value.
func RecoveryCluster(captured map[string]any, objectStore, serverName, targetTime string) (map[string]any, error) {
	if captured == nil {
		return nil, errors.New("no Cluster to recover")
	}
	group, _, _ := strings.Cut(str(captured["apiVersion"]), "/")
	if group != groupCNPG || str(captured["kind"]) != "Cluster" {
		return nil, errors.New("the object to recover is not a CloudNativePG Cluster")
	}
	meta := mapOf(captured["metadata"])
	name := str(meta["name"])
	if name == "" {
		return nil, errors.New("the Cluster to recover has no metadata.name")
	}
	if !validName(objectStore) {
		return nil, errors.New("the Cluster's archive names no ObjectStore, or one that is not an object name")
	}
	if serverName == "" {
		return nil, errors.New("the Cluster's archive names no server name")
	}
	if targetTime != "" {
		if _, err := time.Parse(time.RFC3339, targetTime); err != nil {
			return nil, errors.New("the target time is not an RFC 3339 time with a zone, such as 2026-11-25T02:30:00Z")
		}
	}

	metadata := map[string]any{"name": name}
	if ns := str(meta["namespace"]); ns != "" {
		metadata["namespace"] = ns
	}
	captSpec := mapOf(captured["spec"])
	spec := map[string]any{}
	for _, k := range recoveryClusterFields {
		if v, ok := captSpec[k]; ok {
			spec[k] = deepCopy(v)
		}
	}

	recovery := map[string]any{"source": recoverySource}
	bootstrap := mapOf(captSpec["bootstrap"])
	for _, form := range bootstrapForms {
		b := mapOf(bootstrap[form])
		if b == nil {
			continue
		}
		for _, k := range []string{"database", "owner", "secret"} {
			if v, ok := b[k]; ok {
				recovery[k] = deepCopy(v)
			}
		}
		break
	}
	if targetTime != "" {
		recovery["recoveryTarget"] = map[string]any{"targetTime": targetTime}
	}
	spec["bootstrap"] = map[string]any{"recovery": recovery}
	spec["externalClusters"] = []any{map[string]any{
		"name": recoverySource,
		"plugin": map[string]any{
			"name":       barmanPluginName,
			"parameters": map[string]any{"barmanObjectName": objectStore, "serverName": serverName},
		},
	}}
	spec["plugins"] = []any{}

	apiVersion := str(captured["apiVersion"])
	return map[string]any{
		"apiVersion": apiVersion,
		"kind":       "Cluster",
		"metadata":   metadata,
		"spec":       spec,
	}, nil
}

// databaseTarget is one captured CloudNativePG Cluster and what open makes of
// it. A Cluster open can recover has its archiver's ObjectStore and server
// name, and Store is the captured ObjectStore of that name in its namespace
// (nil when the bundle holds none). One it cannot has a Note saying why, and
// gets no files.
type databaseTarget struct {
	Namespace, Name         string
	ObjectStore, ServerName string
	Cluster                 map[string]any
	Store                   map[string]any
	Note                    string
}

// Dir is where its files go: database/<namespace>/<name>/, one level per
// part, as FileName lays out the rest, so two Clusters of one name in two
// namespaces cannot share a directory.
func (d databaseTarget) Dir() string { return "database/" + d.Namespace + "/" + d.Name + "/" }

// databaseTargets finds every captured CloudNativePG Cluster, in payload order
// (Collect sorts objects by group, kind, namespace and name). A Cluster is
// recoverable when it has a WAL archiver plugin that is the Barman Cloud
// plugin and names a valid ObjectStore; its server name is the plugin's
// serverName, which defaults to the Cluster's name (the plugin's own default,
// and pairingFromCluster's). The first archiver decides, as at seal time.
func databaseTargets(p *Payload) []databaseTarget {
	var out []databaseTarget
	for _, o := range p.Objects {
		if o.Group != groupCNPG || o.Kind != "Cluster" {
			continue
		}
		d := databaseTarget{Namespace: o.Namespace, Name: o.Name, Cluster: o.Object}
		var archiver map[string]any
		for _, pl := range listOf(field(o.Object, "spec", "plugins")) {
			if is, _ := mapOf(pl)["isWALArchiver"].(bool); is {
				archiver = mapOf(pl)
				break
			}
		}
		params := mapOf(archiver["parameters"])
		switch {
		case archiver == nil:
			d.Note = "Cluster " + o.Namespace + "/" + o.Name + " has no WAL archiver, so no backup of it is in an object store to recover from; open writes no recovery Cluster for it"
		case str(archiver["name"]) != barmanPluginName:
			d.Note = "Cluster " + o.Namespace + "/" + o.Name + "'s WAL archiver is not the Barman Cloud plugin (" + barmanPluginName + "), the only archive open recovers from; open writes no recovery Cluster for it"
		case !validName(str(params["barmanObjectName"])):
			d.Note = "Cluster " + o.Namespace + "/" + o.Name + "'s WAL archiver names no ObjectStore that is an object name; open writes no recovery Cluster for it"
		default:
			d.ObjectStore = str(params["barmanObjectName"])
			if d.ServerName = str(params["serverName"]); d.ServerName == "" {
				d.ServerName = o.Name
			}
			for _, s := range p.Objects {
				if s.Group == groupBarman && s.Kind == "ObjectStore" && s.Namespace == o.Namespace && s.Name == d.ObjectStore {
					d.Store = s.Object
					break
				}
			}
		}
		out = append(out, d)
	}
	return out
}
