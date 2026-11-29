package recoverybundle

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/znasllc-io/memql/core/num"
)

// Collect reads what a bundle holds (design record section 2): every Secret in
// the captured namespaces, each left-out one named with its reason, the restore
// objects of capturedKinds, and an inventory of the cluster; then it withholds
// the master key. It never waits. The caller waits for the night's backup
// first (WaitForBackup), so Secrets are read only after the wait and spend the
// seal's seconds in memory, not the backup's minutes.
//
// What is fatal and what is recorded follows one question: would the bundle
// silently miss what a rebuild needs?
//   - A captured namespace that does not exist or may not be read, its Secrets
//     list answering 403 or 404, the master key missing, and a 403 on any
//     captured kind's list: fatal (*PrerequisiteError, exit 4), before
//     anything is sealed. Missing restore configuration without a word is the
//     failure this feature exists to prevent.
//   - A kind the cluster does not serve (404 on its group or its list):
//     recorded as absent in the log. A cluster without External Secrets has no
//     ExternalSecrets to lose.
//   - An inventory list, the server version or the domain ConfigMap answering
//     403 or 404: logged and left empty. The inventory is read by the person
//     restoring and is not applied, and a bundle without it still restores.
// Every other API failure ends the run without a payload (exit 5).

// SecretKeyRef names one key of one Secret.
type SecretKeyRef struct {
	Namespace, Secret, Key string
}

func (r SecretKeyRef) String() string { return r.Namespace + "/" + r.Secret + "/" + r.Key }

// ParseSecretKeyRef reads "<namespace>/<secret>/<key>". Its errors never quote
// the input: a key pasted where its location belongs would otherwise reach
// stderr and the status record.
func ParseSecretKeyRef(s string) (SecretKeyRef, error) {
	parts := strings.Split(s, "/")
	if len(parts) != 3 {
		return SecretKeyRef{}, fmt.Errorf("a Secret key reference is <namespace>/<secret>/<key>, three parts; this one has %d", len(parts))
	}
	r := SecretKeyRef{Namespace: parts[0], Secret: parts[1], Key: parts[2]}
	if err := r.check(); err != nil {
		return SecretKeyRef{}, err
	}
	return r, nil
}

// check refuses a reference that cannot name a Secret key, without quoting it.
// A part with the master key's form is refused first and by itself, so that no
// later message (a prerequisite naming the place, say) could print a key.
func (r SecretKeyRef) check() error {
	for _, p := range []string{r.Namespace, r.Secret, r.Key} {
		if _, err := ParseMasterKey(p); err == nil {
			return errors.New("a Secret key reference names where a value is kept, <namespace>/<secret>/<key>, and a part of this one has the form of a master key")
		}
	}
	switch {
	case !validNamespace(r.Namespace):
		return errors.New("the namespace part of a Secret key reference is not a namespace name (lower-case letters, digits and '-', at most 63)")
	case !validName(r.Secret):
		return errors.New("the Secret part of a Secret key reference is not a Secret name (lower-case letters, digits, '-' and '.', at most 253)")
	case !validDataKey(r.Key):
		return errors.New("the key part of a Secret key reference is not a Secret key (letters, digits, '-', '_' and '.', at most 253)")
	}
	return nil
}

// CollectOptions says what to read. Namespaces are the captured namespaces in
// order; the first is the installation's own (Installation.Namespace and the
// memql-domain ConfigMap). A namespace given twice is read once.
type CollectOptions struct {
	Namespaces    []string
	MasterKey     SecretKeyRef
	Exclude       []string
	EngineVersion string
	// Logger receives counts, kinds, namespaces and API paths, never a value
	// or a Secret's name. nil is slog.Default().
	Logger *slog.Logger
}

// kindSpec is one kind a bundle captures. Set says whether a restore applies
// it or keeps it for reference; KeepStatus keeps status where it carries what
// a person restoring needs; Newest > 0 keeps that many, newest first by
// creation, in each namespace.
type kindSpec struct {
	Group, Plural, Kind    string
	Namespaced, KeepStatus bool
	Set                    ObjectSet
	Newest                 int
}

// namespaceKind is the one cluster-scoped kind read by name, a GET per
// captured namespace: listing namespaces would capture the whole cluster's.
var namespaceKind = kindSpec{Plural: "namespaces", Kind: "Namespace", Set: SetApply}

// capturedKinds is design record section 2, "Objects". The recovery-bundle
// component's ClusterRoles (deploy/k8s/components/recovery-bundle) grant
// exactly these reads; a kind added here needs its grant there, or every run
// stops on the 403.
var capturedKinds = []kindSpec{
	{Group: groupExternalSecrets, Plural: "secretstores", Kind: "SecretStore", Namespaced: true, Set: SetApply},
	{Group: groupExternalSecrets, Plural: "externalsecrets", Kind: "ExternalSecret", Namespaced: true, Set: SetApply},
	{Group: groupExternalSecrets, Plural: "clustersecretstores", Kind: "ClusterSecretStore", Set: SetApply},
	{Group: groupCNPG, Plural: "clusters", Kind: "Cluster", Namespaced: true, Set: SetReference},
	{Group: groupCNPG, Plural: "databases", Kind: "Database", Namespaced: true, Set: SetReference},
	{Group: groupCNPG, Plural: "scheduledbackups", Kind: "ScheduledBackup", Namespaced: true, Set: SetReference},
	{Group: groupCNPG, Plural: "poolers", Kind: "Pooler", Namespaced: true, Set: SetReference},
	// What exists to restore from, so status (phase, backupId) is the point.
	{Group: groupCNPG, Plural: "backups", Kind: "Backup", Namespaced: true, KeepStatus: true, Set: SetReference, Newest: 3},
	// status.serverRecoveryWindow, per server name.
	{Group: groupBarman, Plural: "objectstores", Kind: "ObjectStore", Namespaced: true, KeepStatus: true, Set: SetReference},
	// Applications are applied without status; the versions they pin go to
	// Inventory.Applications, read before cleaning.
	{Group: groupArgo, Plural: "applications", Kind: "Application", Namespaced: true, Set: SetApply},
	{Group: groupArgo, Plural: "appprojects", Kind: "AppProject", Namespaced: true, Set: SetApply},
	{Group: groupArgo, Plural: "applicationsets", Kind: "ApplicationSet", Namespaced: true, Set: SetApply},
	{Group: "cert-manager.io", Plural: "clusterissuers", Kind: "ClusterIssuer", Set: SetApply},
	{Group: "cert-manager.io", Plural: "certificates", Kind: "Certificate", Namespaced: true, Set: SetReference},
	{Group: "cert-manager.io", Plural: "issuers", Kind: "Issuer", Namespaced: true, Set: SetReference},
	{Group: "networking.k8s.io", Plural: "ingresses", Kind: "Ingress", Namespaced: true, Set: SetReference},
	// Their azure.workload.identity/client-id annotations are what the restore
	// checklist lists.
	{Plural: "serviceaccounts", Kind: "ServiceAccount", Namespaced: true, Set: SetReference},
	namespaceKind,
}

const (
	domainConfigMap = "memql-domain"
	domainKey       = "MEMQL_DOMAIN"
)

// Collect returns the payload with the master key already withheld, and the
// master key (trimmed hex) for sealing. Payload.Backup and Payload.CreatedAt
// are the caller's. Every error comes back without a payload, and
// WithholdMasterKey's errors (an *EmbeddedKeyError among them) come back
// unchanged. A master key that changed while the cluster was read is a
// *PrerequisiteError (the next night reads both again): it is read before the
// Secrets and once more after them, and the two reads must agree.
func Collect(ctx context.Context, api API, opts CollectOptions) (*Payload, string, error) {
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	namespaces, err := uniqueNamespaces(opts.Namespaces)
	if err != nil {
		return nil, "", err
	}
	if err := opts.MasterKey.check(); err != nil {
		return nil, "", fmt.Errorf("the master key reference: %w", err)
	}
	c := &collector{api: api, log: log, versions: map[string]groupState{}}
	log.Info("recovery bundle: reading the cluster", "namespaces", strings.Join(namespaces, ","))

	// The namespaces first: one that does not exist lists as an empty
	// collection, so only its own GET tells a typo from an empty namespace.
	var objects []ObjectEntry
	for _, ns := range namespaces {
		o, err := c.namespace(ctx, ns)
		if err != nil {
			return nil, "", err
		}
		objects = append(objects, o)
	}
	keyHex, err := c.masterKey(ctx, opts.MasterKey)
	if err != nil {
		return nil, "", err
	}
	var raw []RawSecret
	for _, ns := range namespaces {
		s, err := c.secrets(ctx, ns)
		if err != nil {
			return nil, "", err
		}
		raw = append(raw, s...)
	}
	// The key once more, after the last Secrets list. WithholdMasterKey looks
	// for the value read first, so a key rotated between that read and a list
	// would be kept in the clear wherever a copy of the new one sits, in any
	// captured namespace. Two reads that agree bracket every list: a rotation
	// after the second read came after the lists too, which then hold the key
	// the first read returned.
	again, err := c.masterKey(ctx, opts.MasterKey)
	if err != nil {
		return nil, "", err
	}
	if again != keyHex {
		return nil, "", &PrerequisiteError{What: "the master key at " + opts.MasterKey.String() +
			" changed while the cluster was read (the two reads around the Secrets lists differ), so it cannot be withheld; the next run will retry"}
	}
	captured, err := c.objects(ctx, namespaces)
	if err != nil {
		return nil, "", err
	}
	objects = append(objects, captured...)
	slices.SortStableFunc(objects, func(a, b ObjectEntry) int {
		return cmp.Or(cmp.Compare(a.Group, b.Group), cmp.Compare(a.Kind, b.Kind),
			cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	inventory, err := c.inventory(ctx)
	if err != nil {
		return nil, "", err
	}
	installation, err := c.installation(ctx, namespaces[0])
	if err != nil {
		return nil, "", err
	}

	secrets, leftOut := SelectSecrets(raw, c.externals, SelectOptions{Exclude: opts.Exclude})
	withheld, err := WithholdMasterKey(keyHex, secrets, objects)
	if err != nil {
		return nil, "", err
	}
	if err := keyHeldStill(opts.MasterKey, namespaces, secrets, withheld); err != nil {
		return nil, "", err
	}
	fingerprint, err := KeyFingerprintOf(keyHex)
	if err != nil {
		return nil, "", err
	}
	if secrets == nil {
		secrets = []SecretEntry{}
	}
	if leftOut == nil {
		leftOut = []LeftOutSecret{}
	}
	log.Info("recovery bundle: read the cluster",
		"secrets", len(secrets), "leftOut", len(leftOut), "withheld", len(withheld), "objects", len(objects),
		"nodes", len(inventory.Nodes), "workloads", len(inventory.Workloads), "applications", len(inventory.Applications))
	absent := slices.Compact(slices.Sorted(slices.Values(c.absent)))
	if absent == nil {
		absent = []string{}
	}
	return &Payload{
		Format:            1,
		EngineVersion:     opts.EngineVersion,
		Installation:      installation,
		MasterKey:         MasterKeyInfo{Fingerprint: fingerprint, Withheld: withheld},
		Secrets:           secrets,
		LeftOut:           leftOut,
		Objects:           objects,
		KindsNotInstalled: absent,
		Inventory:         inventory,
	}, keyHex, nil
}

// keyHeldStill refuses a run whose master key changed between its own GET and
// the list of its Secret's namespace. WithholdMasterKey looks for the value
// the GET returned, so a key rotated in between would be listed, kept and
// sealed in the clear. When the bundle holds the key's own Secret (its
// namespace captured, the Secret kept), the key's place must be among the
// withheld ones; a key removed in between is refused the same way. The
// message names only the place, and the next run reads both again.
func keyHeldStill(ref SecretKeyRef, namespaces []string, secrets []SecretEntry, withheld []WithheldPlace) error {
	if !slices.Contains(namespaces, ref.Namespace) {
		return nil
	}
	if !slices.ContainsFunc(secrets, func(s SecretEntry) bool { return s.Namespace == ref.Namespace && s.Name == ref.Secret }) {
		return nil
	}
	if slices.ContainsFunc(withheld, func(w WithheldPlace) bool {
		return w.Namespace == ref.Namespace && w.Secret == ref.Secret && w.Key == ref.Key
	}) {
		return nil
	}
	return &PrerequisiteError{What: "the master key at " + ref.String() +
		" changed while the cluster was read (the value listed is not the one read a moment before), so it cannot be withheld; the next run will retry"}
}

// uniqueNamespaces drops repeats, keeping first-seen order: WithholdMasterKey
// refuses two Secrets with one namespace and name, so a namespace given twice
// would otherwise stop every night. A bad name is refused by its
// position, never quoted.
func uniqueNamespaces(in []string) ([]string, error) {
	if len(in) == 0 {
		return nil, errors.New("no namespace to capture")
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for i, ns := range in {
		if !validNamespace(ns) {
			return nil, fmt.Errorf("captured namespace %d of %d is not a namespace name (lower-case letters, digits and '-', at most 63)", i+1, len(in))
		}
		if !seen[ns] {
			seen[ns] = true
			out = append(out, ns)
		}
	}
	return out, nil
}

type groupState struct {
	version   string
	installed bool
}

type collector struct {
	api      API
	log      *slog.Logger
	versions map[string]groupState
	// Read from the raw objects, before cleaning: SelectSecrets needs the
	// ExternalSecrets' specs, the inventory the Applications' status.
	externals    []ExternalSecretRef
	applications []map[string]any
	// absent is every captured kind the cluster does not serve, as
	// "Kind (group)", for the payload's kindsNotInstalled.
	absent []string
}

func (c *collector) namespace(ctx context.Context, ns string) (ObjectEntry, error) {
	obj, err := getObject(ctx, c.api, "/api/v1/namespaces/"+ns)
	if err != nil {
		return ObjectEntry{}, prerequisite(err,
			"namespace "+ns+" does not exist",
			"namespace "+ns+" cannot be read (403 Forbidden): bind ClusterRole memql-recovery-bundle-read there with RoleBinding memql-recovery-bundle-read")
	}
	return objectEntry(namespaceKind, "v1", obj, "")
}

// masterKey reads the master key through the API, from the Secret the
// installation names, and nowhere else: not an environment variable, not a
// mount, so nothing in the pod spec shows it. Messages name the place and
// nothing about the value, not even its length: a reference that names a
// password by mistake would otherwise send that much of it to stderr, the
// status record and the owner's alert.
func (c *collector) masterKey(ctx context.Context, ref SecretKeyRef) (string, error) {
	secret := ref.Namespace + "/" + ref.Secret
	obj, err := getObject(ctx, c.api, "/api/v1/namespaces/"+ref.Namespace+"/secrets/"+ref.Secret)
	if err != nil {
		return "", prerequisite(err,
			"the master key Secret "+secret+" does not exist",
			"the master key Secret "+secret+" cannot be read (403 Forbidden): bind ClusterRole memql-recovery-bundle-read in namespace "+ref.Namespace)
	}
	enc, ok := mapOf(obj["data"])[ref.Key].(string)
	if !ok {
		return "", &PrerequisiteError{What: "the master key Secret " + secret + " has no key " + ref.Key}
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return "", &PrerequisiteError{What: ref.String() + " is not valid base64 in the API's answer"}
	}
	key := strings.TrimSpace(string(raw))
	if _, err := ParseMasterKey(key); err != nil {
		return "", &PrerequisiteError{What: ref.String() + " is not a 64-hex-character master key"}
	}
	return key, nil
}

func (c *collector) secrets(ctx context.Context, ns string) ([]RawSecret, error) {
	items, err := listAll(ctx, c.api, "/api/v1/namespaces/"+ns+"/secrets")
	if err != nil {
		return nil, prerequisite(err,
			"the Secrets of namespace "+ns+" cannot be listed: the API answers 404 Not Found",
			"the Secrets of namespace "+ns+" cannot be listed (403 Forbidden): bind ClusterRole memql-recovery-bundle-read there with RoleBinding memql-recovery-bundle-read")
	}
	out := make([]RawSecret, 0, len(items))
	for _, it := range items {
		s, err := rawSecret(it, ns)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	c.log.Info("recovery bundle: read Secrets", "namespace", ns, "count", len(out))
	return out, nil
}

// rawSecret decodes one listed Secret. Its errors name the namespace only: they
// come before WithholdMasterKey has scanned the names.
func rawSecret(item map[string]any, ns string) (RawSecret, error) {
	meta := mapOf(item["metadata"])
	s := RawSecret{
		Namespace:   str(meta["namespace"]),
		Name:        str(meta["name"]),
		Type:        str(item["type"]),
		Labels:      stringMap(meta["labels"]),
		Annotations: stringMap(meta["annotations"]),
		Data:        map[string][]byte{},
	}
	if s.Namespace == "" {
		s.Namespace = ns
	}
	if s.Name == "" {
		return RawSecret{}, fmt.Errorf("a Secret in namespace %s has no metadata.name", ns)
	}
	for _, o := range listOf(meta["ownerReferences"]) {
		ref := mapOf(o)
		controller, _ := ref["controller"].(bool)
		s.Owners = append(s.Owners, OwnerRef{Kind: str(ref["kind"]), Name: str(ref["name"]), Controller: controller})
	}
	data, ok := item["data"].(map[string]any)
	if !ok && item["data"] != nil {
		return RawSecret{}, fmt.Errorf("a Secret in namespace %s has a data field that is not an object", ns)
	}
	for k, v := range data {
		enc, ok := v.(string)
		if !ok {
			return RawSecret{}, fmt.Errorf("a Secret in namespace %s has a data value that is not a string", ns)
		}
		b, err := base64.StdEncoding.DecodeString(enc)
		if err != nil {
			return RawSecret{}, fmt.Errorf("a Secret in namespace %s has a data value that is not base64", ns)
		}
		s.Data[k] = b
	}
	return s, nil
}

// version is preferredVersion, asked once per group.
func (c *collector) version(ctx context.Context, group string) (groupState, error) {
	if g, ok := c.versions[group]; ok {
		return g, nil
	}
	v, installed, err := preferredVersion(ctx, c.api, group)
	if err != nil {
		if statusCode(err) == http.StatusForbidden {
			return groupState{}, &PrerequisiteError{What: "API group " + group +
				" cannot be read (403 Forbidden), so whether its kinds are installed is unknown"}
		}
		return groupState{}, err
	}
	g := groupState{version: v, installed: installed}
	c.versions[group] = g
	return g, nil
}

func (c *collector) objects(ctx context.Context, namespaces []string) ([]ObjectEntry, error) {
	var out []ObjectEntry
	for _, k := range capturedKinds {
		if k == namespaceKind {
			continue // read by name, in Collect
		}
		g, err := c.version(ctx, k.Group)
		if err != nil {
			return nil, err
		}
		if !g.installed {
			c.log.Info("recovery bundle: kind not installed; recorded as absent", "group", k.Group, "kind", k.Kind)
			c.absent = append(c.absent, k.Kind+" ("+groupLabel(k.Group)+")")
			continue
		}
		scopes := namespaces
		if !k.Namespaced {
			scopes = []string{""}
		}
		for _, ns := range scopes {
			items, err := listAll(ctx, c.api, collectionPath(k.Group, g.version, k.Plural, ns))
			if statusCode(err) == http.StatusNotFound {
				// The group is served without this kind (Argo Rollouts installs
				// argoproj.io without Argo CD's kinds, for one). That answer is
				// the same in every namespace.
				c.log.Info("recovery bundle: kind not served; recorded as absent", "group", k.Group, "kind", k.Kind)
				c.absent = append(c.absent, k.Kind+" ("+groupLabel(k.Group)+")")
				break
			}
			if err != nil {
				return nil, prerequisite(err, "", forbiddenKind(k, ns))
			}
			if k.Newest > 0 {
				items = newestWithCompleted(items, k.Newest)
			}
			for _, it := range items {
				if err := c.remember(k, it); err != nil {
					return nil, err
				}
				e, err := objectEntry(k, g.version, it, ns)
				if err != nil {
					return nil, err
				}
				out = append(out, e)
			}
		}
	}
	return out, nil
}

func forbiddenKind(k kindSpec, ns string) string {
	if ns == "" {
		return fmt.Sprintf("%s (%s) at cluster scope cannot be listed (403 Forbidden): ClusterRole memql-recovery-bundle-inventory must grant list on %s",
			k.Kind, groupLabel(k.Group), k.Plural)
	}
	return fmt.Sprintf("%s (%s) in namespace %s cannot be listed (403 Forbidden): ClusterRole memql-recovery-bundle-read must grant list on %s and be bound there",
		k.Kind, groupLabel(k.Group), ns, k.Plural)
}

func groupLabel(g string) string {
	if g == "" {
		return "core"
	}
	return g
}

// remember keeps what other sections need from an object before cleaning
// strips it.
func (c *collector) remember(k kindSpec, raw map[string]any) error {
	switch {
	case k.Group == groupExternalSecrets && k.Kind == "ExternalSecret":
		ref, err := ParseExternalSecret(raw)
		if err != nil {
			return err
		}
		c.externals = append(c.externals, ref)
	case k.Group == groupArgo && k.Kind == "Application":
		c.applications = append(c.applications, raw)
	}
	return nil
}

// objectEntry cleans one object into an apply-ready manifest. A list's items
// carry no apiVersion or kind for the built-in kinds, so both are set from the
// kind read. An Application's top-level operation is a sync someone asked
// for and that had not finished; applied in a restore it would start that sync
// at once, before the database is back (the restore checklist, design record
// section 7, restores the database before any GitOps sync), so it is dropped.
// Errors name the kind and the namespace only: they come before
// WithholdMasterKey has scanned the object.
func objectEntry(k kindSpec, version string, raw map[string]any, ns string) (ObjectEntry, error) {
	obj := CleanObject(raw, k.KeepStatus)
	obj["apiVersion"] = groupVersion(k.Group, version)
	obj["kind"] = k.Kind
	if k.Group == groupArgo && k.Kind == "Application" {
		delete(obj, "operation")
	}
	meta := mapOf(obj["metadata"])
	where := "cluster scope"
	if ns != "" {
		where = "namespace " + ns
	}
	name := str(meta["name"])
	if name == "" {
		return ObjectEntry{}, fmt.Errorf("a %s at %s has no metadata.name", k.Kind, where)
	}
	objNS := ""
	if k.Namespaced {
		if objNS = str(meta["namespace"]); objNS == "" {
			objNS = ns
		}
	}
	fp, err := ObjectFingerprint(obj)
	if err != nil {
		// A marshal error can quote the value it failed on; this one never says it.
		return ObjectEntry{}, fmt.Errorf("a %s at %s has no JSON form", k.Kind, where)
	}
	return ObjectEntry{
		Group: k.Group, Version: version, Kind: k.Kind, Namespace: objNS, Name: name,
		Set: k.Set, Object: obj, Fingerprint: fp,
	}, nil
}

// newest keeps the n most recently created items, newest first, ties broken
// by name. It reads creationTimestamp, which CleanObject removes, so it runs
// on the raw items.
// newestWithCompleted is newest, plus the newest completed one when none of
// those is: the newest three Backups can all be failed ones, and the reference
// copy is there to say what exists to restore from.
func newestWithCompleted(items []map[string]any, n int) []map[string]any {
	out := newest(items, n)
	if slices.ContainsFunc(out, completedBackup) {
		return out
	}
	for _, it := range newest(items, len(items)) {
		if completedBackup(it) {
			return append(out, it)
		}
	}
	return out
}

func completedBackup(item map[string]any) bool {
	return strings.EqualFold(str(field(item, "status", "phase")), "completed")
}

func newest(items []map[string]any, n int) []map[string]any {
	sorted := slices.Clone(items)
	slices.SortStableFunc(sorted, func(a, b map[string]any) int {
		ta, _ := timeOf(field(a, "metadata", "creationTimestamp"))
		tb, _ := timeOf(field(b, "metadata", "creationTimestamp"))
		if c := tb.Compare(ta); c != 0 {
			return c
		}
		return cmp.Compare(str(field(b, "metadata", "name")), str(field(a, "metadata", "name")))
	})
	if len(sorted) > n {
		sorted = sorted[:n]
	}
	return sorted
}

// workloadLists are the inventory's cluster-wide workload reads.
var workloadLists = []struct{ kind, path string }{
	{"Deployment", "/apis/apps/v1/deployments"},
	{"StatefulSet", "/apis/apps/v1/statefulsets"},
	{"DaemonSet", "/apis/apps/v1/daemonsets"},
	{"CronJob", "/apis/batch/v1/cronjobs"},
}

func (c *collector) inventory(ctx context.Context) (Inventory, error) {
	inv := Inventory{Nodes: []NodeInfo{}, Workloads: []WorkloadInfo{}, Applications: []AppPin{}}
	nodes, err := c.inventoryList(ctx, "/api/v1/nodes")
	if err != nil {
		return Inventory{}, err
	}
	for _, n := range nodes {
		inv.Nodes = append(inv.Nodes, nodeInfo(n))
	}
	for _, w := range workloadLists {
		items, err := c.inventoryList(ctx, w.path)
		if err != nil {
			return Inventory{}, err
		}
		for _, it := range items {
			inv.Workloads = append(inv.Workloads, workloadInfo(w.kind, it))
		}
	}
	for _, a := range c.applications {
		inv.Applications = append(inv.Applications, appPin(a))
	}
	slices.SortStableFunc(inv.Nodes, func(a, b NodeInfo) int { return cmp.Compare(a.Name, b.Name) })
	slices.SortStableFunc(inv.Workloads, func(a, b WorkloadInfo) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name))
	})
	slices.SortStableFunc(inv.Applications, func(a, b AppPin) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	return inv, nil
}

// inventoryList reads one cluster-wide inventory list. A 403 or 404 leaves
// that part of the inventory empty and says so in the log.
func (c *collector) inventoryList(ctx context.Context, path string) ([]map[string]any, error) {
	items, err := listAll(ctx, c.api, path)
	if code := statusCode(err); code == http.StatusForbidden || code == http.StatusNotFound {
		c.log.Warn("recovery bundle: inventory list not readable; that part of the inventory is left empty", "path", path, "status", code)
		return nil, nil
	}
	return items, err
}

// The labels a node's pool, instance type and zone are read from, first match
// wins: the well-known label, then its older or provider-specific spelling.
var (
	nodePoolLabels = []string{"kubernetes.azure.com/agentpool", "agentpool", "cloud.google.com/gke-nodepool", "eks.amazonaws.com/nodegroup", "karpenter.sh/nodepool"}
	nodeTypeLabels = []string{"node.kubernetes.io/instance-type", "beta.kubernetes.io/instance-type"}
	nodeZoneLabels = []string{"topology.kubernetes.io/zone", "failure-domain.beta.kubernetes.io/zone"}
)

func nodeInfo(item map[string]any) NodeInfo {
	labels := stringMap(field(item, "metadata", "labels"))
	first := func(keys []string) string {
		for _, k := range keys {
			if v := labels[k]; v != "" {
				return v
			}
		}
		return ""
	}
	return NodeInfo{
		Name:         str(field(item, "metadata", "name")),
		Pool:         first(nodePoolLabels),
		InstanceType: first(nodeTypeLabels),
		Zone:         first(nodeZoneLabels),
		Kubelet:      str(field(item, "status", "nodeInfo", "kubeletVersion")),
	}
}

func workloadInfo(kind string, item map[string]any) WorkloadInfo {
	w := WorkloadInfo{
		Namespace: str(field(item, "metadata", "namespace")),
		Kind:      kind,
		Name:      str(field(item, "metadata", "name")),
	}
	pod := field(item, "spec", "template", "spec")
	switch kind {
	case "Deployment", "StatefulSet":
		w.Replicas = wholeNumber(field(item, "spec", "replicas"))
	case "CronJob":
		pod = field(item, "spec", "jobTemplate", "spec", "template", "spec")
	}
	seen := map[string]bool{}
	for _, list := range []string{"initContainers", "containers"} {
		for _, ctr := range listOf(mapOf(pod)[list]) {
			if img := str(mapOf(ctr)["image"]); img != "" && !seen[img] {
				seen[img] = true
				w.Images = append(w.Images, img)
			}
		}
	}
	return w
}

// wholeNumber reads a JSON integer, decoded as json.Number; nil when the field
// is absent or not an integer. core/num saturates it: a replica count is a
// magnitude, and saturating keeps its order.
func wholeNumber(v any) *int {
	n, ok := v.(json.Number)
	if !ok {
		return nil
	}
	i, err := n.Int64()
	if err != nil {
		return nil
	}
	r := num.ClampInt64(i)
	return &r
}

// appPin is where an Application points (spec.source) and what it last synced
// (status.sync.revision and the images it deployed). A multi-source
// Application records each of spec.sources in Sources (see below).
func appPin(item map[string]any) AppPin {
	src := mapOf(field(item, "spec", "source"))
	p := AppPin{
		Namespace:      str(field(item, "metadata", "namespace")),
		Name:           str(field(item, "metadata", "name")),
		RepoURL:        str(src["repoURL"]),
		Path:           str(src["path"]),
		TargetRevision: str(src["targetRevision"]),
		SyncedRevision: str(field(item, "status", "sync", "revision")),
	}
	// A multi-source Application names its sources in spec.sources and its
	// synced revisions, one per source in the same order, in
	// status.sync.revisions.
	for _, s := range listOf(field(item, "spec", "sources")) {
		m := mapOf(s)
		p.Sources = append(p.Sources, AppSource{
			RepoURL: str(m["repoURL"]), Path: str(m["path"]), Chart: str(m["chart"]), TargetRevision: str(m["targetRevision"]),
		})
	}
	for _, r := range listOf(field(item, "status", "sync", "revisions")) {
		p.SyncedRevisions = append(p.SyncedRevisions, str(r))
	}
	for _, img := range listOf(field(item, "status", "summary", "images")) {
		if s := str(img); s != "" {
			p.Images = append(p.Images, s)
		}
	}
	return p
}

// installation reads the server version and the installation's domain. Either
// one unreadable (403 or 404) stays empty; a ConfigMap that is absent is an
// installation without one, which is not worth a warning.
func (c *collector) installation(ctx context.Context, ns string) (Installation, error) {
	inst := Installation{Namespace: ns}
	obj, err := getObject(ctx, c.api, "/version")
	switch code := statusCode(err); {
	case err == nil:
		inst.KubernetesVersion = str(obj["gitVersion"])
	case code == http.StatusForbidden || code == http.StatusNotFound:
		c.log.Warn("recovery bundle: the server version is not readable; it is left empty", "status", code)
	default:
		return Installation{}, err
	}
	obj, err = getObject(ctx, c.api, "/api/v1/namespaces/"+ns+"/configmaps/"+domainConfigMap)
	switch code := statusCode(err); {
	case err == nil:
		inst.Domain = str(mapOf(obj["data"])[domainKey])
	case code == http.StatusNotFound:
	case code == http.StatusForbidden:
		c.log.Warn("recovery bundle: ConfigMap "+domainConfigMap+" is not readable; the domain is left empty", "namespace", ns, "status", code)
	default:
		return Installation{}, err
	}
	return inst, nil
}
