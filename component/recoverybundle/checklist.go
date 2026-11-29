package recoverybundle

import (
	"cmp"
	_ "embed"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
	"text/template"
	"time"
	"unicode"
)

// RESTORE.md: the restore checklist open writes beside the files, the six
// steps of design record section 7 filled in with one bundle's own values.
// The steps' order is the restore's: Secrets before the database (the
// recovery Cluster reads its owner's credentials from a restored Secret), and
// the database, with a NEW archive generation recorded, before any GitOps
// sync, because a sync first would attach the archiver under the old server
// name (the September 15 outage the design record names).
//
// It holds names, versions, images, identifiers, hosts and fingerprints, and
// never a Secret value: everything it prints comes from fields the seal-side
// scans (WithholdMasterKey and finalKeyGuard) looked through for the master
// key, and no Data value is read. Text from the cluster is put on one line and
// kept out of code spans' backticks (mdText), so a value cannot break the
// checklist's layout.

//go:embed checklist.md.tmpl
var checklistTemplate string

// checklist is parsed on first use, not at package init: this package links
// into every node binary, and a template that failed to parse must fail an
// open, never a node's start.
var checklist = sync.OnceValues(func() (*template.Template, error) {
	return template.New("RESTORE.md").Option("missingkey=error").Parse(checklistTemplate)
})

// RenderChecklist is RESTORE.md for p, with no target time.
func RenderChecklist(p *Payload) (string, error) {
	if p == nil {
		return "", errors.New("no payload to render a checklist for")
	}
	return renderChecklist(p, "", databaseTargets(p))
}

// renderChecklist is RESTORE.md for p as OpenToDir writes it: targets are the
// database files it wrote, and targetTime the moment they stop at.
func renderChecklist(p *Payload, targetTime string, targets []databaseTarget) (string, error) {
	t, err := checklist()
	if err != nil {
		return "", fmt.Errorf("the RESTORE.md template does not parse: %w", err)
	}
	var b strings.Builder
	if err := t.Execute(&b, newChecklistView(p, targetTime, targets)); err != nil {
		// A template's error names the template and a field, never data.
		return "", fmt.Errorf("rendering RESTORE.md: %w", err)
	}
	return b.String(), nil
}

// The annotation and label a restore checklist reads.
const (
	// workloadIdentityClientID names the managed identity a ServiceAccount is
	// federated to (Azure Workload Identity), which a rebuilt cluster's OIDC
	// issuer must be federated to again.
	workloadIdentityClientID = "azure.workload.identity/client-id"
	// argoSecretType marks the Secrets Argo CD reads repository access from.
	argoSecretType = "argocd.argoproj.io/secret-type"
)

// operatorRule is one operator a rebuilt cluster needs at its recorded
// version, recognised in the inventory by its image's own name: the last path
// segment of the repository, the registry and the owner aside, because owners
// are shared (cloudnative-pg owns both CloudNativePG's image and the Barman
// Cloud plugin's). ingress-nginx is the exception: its controller image is
// named controller, under an ingress-nginx path segment.
type operatorRule struct {
	name  string
	match func(segments []string) bool
}

func lastIs(name string) func([]string) bool {
	return func(s []string) bool { return s[len(s)-1] == name }
}

func lastHasPrefix(prefix string) func([]string) bool {
	return func(s []string) bool { return strings.HasPrefix(s[len(s)-1], prefix) }
}

func anySegmentIs(name string) func([]string) bool {
	return func(s []string) bool { return slices.Contains(s, name) }
}

// restoreOperators are design record section 2's ("Inventory"), in the order
// a rebuild installs them.
var restoreOperators = []operatorRule{
	{"Argo CD", lastIs("argocd")},
	{"cert-manager", lastHasPrefix("cert-manager")},
	{"External Secrets", lastIs("external-secrets")},
	{"CloudNativePG", lastIs("cloudnative-pg")},
	{"Barman Cloud plugin", lastHasPrefix("plugin-barman-cloud")},
	{"ingress-nginx", anySegmentIs("ingress-nginx")},
	{"Kueue", lastIs("kueue")},
}

// imageSegments is an image reference's repository path, lower-cased, split
// on "/", with the digest and the tag removed.
func imageSegments(image string) []string {
	ref := strings.ToLower(image)
	if at := strings.IndexByte(ref, '@'); at >= 0 {
		ref = ref[:at]
	}
	segs := strings.Split(ref, "/")
	last := segs[len(segs)-1]
	if c := strings.IndexByte(last, ':'); c >= 0 {
		segs[len(segs)-1] = last[:c]
	}
	return segs
}

// The view the template reads. Every string in it has been through mdText.
type checklistView struct {
	Namespace, Domain, KubernetesVersion    string
	SealedAt, EngineVersion, KeyFingerprint string
	Pairing                                 pairingView
	ClusterOnly, Certificate, KeyVault      int
	LeftOut, Objects, Withheld              int
	Operators                               []operatorView
	Identities                              []identityView
	Hosts                                   []string
	HasNamespaces, HasExternalSecrets       bool
	HasClusterIssuers                       bool
	VaultKeys                               []vaultKeyView
	RepositorySecrets                       []string
	Databases                               []databaseView
	DatabaseNotes                           []string
	TargetTime                              string
	ArgoDirs                                []string
	Applications                            []applicationView
	KindsNotInstalled                       []string
}

type pairingView struct {
	Backup, BackupID, Phase, StartedAt, StoppedAt string
	ClusterUID, ServerName, ObjectStore           string
	Window, Flags                                 []string
}

type operatorView struct {
	Name          string
	Images, Where []string
}

type identityView struct {
	What, Subject, ClientID string
}

type vaultKeyView struct {
	Secret, Key, Source string
}

type databaseView struct {
	Namespace, Name, ServerName, ObjectStore, Image, Dir string
	HasObjectStore                                       bool
	ClusterUID                                           string
}

type applicationView struct {
	Name, Repo, Path, Target, Synced string
	Images                           []string
	// Sources are a multi-source Application's, each with its synced
	// revision; the single-source fields above are then empty.
	Sources []sourceView
}

type sourceView struct {
	Repo, Path, Target, Synced string
}

func newChecklistView(p *Payload, targetTime string, targets []databaseTarget) checklistView {
	v := checklistView{
		Namespace:         mdText(p.Installation.Namespace),
		Domain:            mdText(p.Installation.Domain),
		KubernetesVersion: mdText(p.Installation.KubernetesVersion),
		SealedAt:          "an unrecorded time",
		EngineVersion:     mdText(p.EngineVersion),
		KeyFingerprint:    mdText(p.MasterKey.Fingerprint),
		LeftOut:           len(p.LeftOut),
		Objects:           len(p.Objects),
		Withheld:          len(p.MasterKey.Withheld),
		TargetTime:        mdText(targetTime),
	}
	if !p.CreatedAt.IsZero() {
		v.SealedAt = p.CreatedAt.UTC().Format(time.RFC3339)
	}
	if v.EngineVersion == "" {
		v.EngineVersion = "an unrecorded version"
	}
	v.Pairing = newPairingView(p.Backup)

	withheld := map[[2]string][]string{}
	for _, w := range p.MasterKey.Withheld {
		k := [2]string{w.Namespace, w.Secret}
		withheld[k] = append(withheld[k], w.Key)
	}
	for _, s := range p.Secrets {
		switch s.Class {
		case ClassClusterOnly:
			v.ClusterOnly++
		case ClassCertificate:
			v.Certificate++
		case ClassKeyVault:
			v.KeyVault++
			v.VaultKeys = append(v.VaultKeys, vaultKeys(s, withheld[[2]string{s.Namespace, s.Name}])...)
		}
		if _, ok := s.Labels[argoSecretType]; ok {
			v.RepositorySecrets = append(v.RepositorySecrets, mdText(s.FileName()))
		}
	}

	hosts := map[string]bool{}
	for _, o := range p.Objects {
		switch {
		case o.Group == "" && o.Kind == "Namespace":
			v.HasNamespaces = true
		case o.Group == groupExternalSecrets && o.Set == SetApply:
			v.HasExternalSecrets = true
		case o.Group == "cert-manager.io" && o.Kind == "ClusterIssuer":
			v.HasClusterIssuers = true
		case o.Group == "networking.k8s.io" && o.Kind == "Ingress":
			for _, r := range listOf(field(o.Object, "spec", "rules")) {
				if h := str(mapOf(r)["host"]); h != "" {
					hosts[mdText(h)] = true
				}
			}
			for _, tls := range listOf(field(o.Object, "spec", "tls")) {
				for _, h := range listOf(mapOf(tls)["hosts"]) {
					if s := str(h); s != "" {
						hosts[mdText(s)] = true
					}
				}
			}
		case o.Group == "" && o.Kind == "ServiceAccount":
			if id := str(mapOf(field(o.Object, "metadata", "annotations"))[workloadIdentityClientID]); id != "" {
				v.Identities = append(v.Identities, identityView{
					What:     mdText("ServiceAccount " + o.Namespace + "/" + o.Name),
					Subject:  mdText("system:serviceaccount:" + o.Namespace + ":" + o.Name),
					ClientID: mdText(id),
				})
			}
		case o.Group == groupCNPG && o.Kind == "Cluster":
			// CloudNativePG names a Cluster's ServiceAccount after the Cluster
			// and gives it the template's annotations.
			if id := str(mapOf(field(o.Object, "spec", "serviceAccountTemplate", "metadata", "annotations"))[workloadIdentityClientID]); id != "" {
				v.Identities = append(v.Identities, identityView{
					What:     mdText("the ServiceAccount CloudNativePG makes for Cluster " + o.Namespace + "/" + o.Name + " (its serviceAccountTemplate)"),
					Subject:  mdText("system:serviceaccount:" + o.Namespace + ":" + o.Name),
					ClientID: mdText(id),
				})
			}
		}
	}
	v.Hosts = slices.Sorted(maps.Keys(hosts))

	for _, kind := range []string{"appproject", "application", "applicationset"} {
		if slices.ContainsFunc(p.Objects, func(o ObjectEntry) bool {
			return o.Group == groupArgo && o.Set == SetApply && strings.ToLower(o.Kind) == kind
		}) {
			v.ArgoDirs = append(v.ArgoDirs, "objects/"+groupArgo+"/"+kind+"/")
		}
	}

	v.Operators = operatorViews(p.Inventory.Workloads)
	for _, d := range targets {
		if d.Note != "" {
			v.DatabaseNotes = append(v.DatabaseNotes, mdText(d.Note))
			continue
		}
		dv := databaseView{
			Namespace: mdText(d.Namespace), Name: mdText(d.Name),
			ServerName: mdText(d.ServerName), ObjectStore: mdText(d.ObjectStore),
			Image: mdText(str(field(d.Cluster, "spec", "imageName"))), Dir: mdText(d.Dir()),
			HasObjectStore: d.Store != nil,
		}
		// The pairing names the paired Cluster by its archive, not its name.
		if p.Backup.ServerName == d.ServerName && p.Backup.ObjectStore == d.ObjectStore {
			dv.ClusterUID = mdText(p.Backup.ClusterUID)
		}
		v.Databases = append(v.Databases, dv)
	}
	for _, k := range p.KindsNotInstalled {
		v.KindsNotInstalled = append(v.KindsNotInstalled, mdText(k))
	}
	for _, a := range p.Inventory.Applications {
		av := applicationView{
			Name: mdText(a.Namespace + "/" + a.Name), Repo: mdText(withoutUserinfo(a.RepoURL)),
			Path: mdText(a.Path), Target: mdText(a.TargetRevision), Synced: mdText(a.SyncedRevision),
		}
		for _, img := range a.Images {
			av.Images = append(av.Images, mdText(img))
		}
		for i, src := range a.Sources {
			sv := sourceView{Repo: mdText(withoutUserinfo(src.RepoURL)), Path: mdText(cmp.Or(src.Path, src.Chart)), Target: mdText(src.TargetRevision)}
			if i < len(a.SyncedRevisions) {
				sv.Synced = mdText(a.SyncedRevisions[i])
			}
			av.Sources = append(av.Sources, sv)
		}
		v.Applications = append(v.Applications, av)
	}
	return v
}

func newPairingView(b Pairing) pairingView {
	pv := pairingView{
		Backup: mdText(b.Backup), BackupID: mdText(b.BackupID), Phase: mdText(b.Phase),
		ClusterUID: mdText(b.ClusterUID), ServerName: mdText(b.ServerName), ObjectStore: mdText(b.ObjectStore),
	}
	if b.StartedAt != nil {
		pv.StartedAt = b.StartedAt.UTC().Format(time.RFC3339)
	}
	if b.StoppedAt != nil {
		pv.StoppedAt = b.StoppedAt.UTC().Format(time.RFC3339)
	}
	for _, k := range slices.Sorted(maps.Keys(b.RecoveryWindow)) {
		pv.Window = append(pv.Window, mdText(k+" "+fmt.Sprint(b.RecoveryWindow[k])))
	}
	for _, f := range b.Flags {
		pv.Flags = append(pv.Flags, mdText(f))
	}
	return pv
}

// vaultKeys lists where each key of a key-vault Secret comes from, the
// withheld master key's place among them: the vault entry to refill when the
// vault is lost, or the template in git that renders it.
func vaultKeys(s SecretEntry, withheld []string) []vaultKeyView {
	keys := map[string]bool{}
	for k := range s.Data {
		keys[k] = true
	}
	for k := range s.Keys {
		keys[k] = true
	}
	for _, k := range withheld {
		keys[k] = true
	}
	var out []vaultKeyView
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		src, ok := s.Keys[k]
		var text string
		switch {
		case ok && src.VaultEntry != "":
			text = "vault entry `" + mdText(src.VaultEntry) + "`"
		case ok && src.FromTemplate:
			text = "rendered from a template in git, no vault entry"
		default:
			text = "no recorded source (its ExternalSecret maps it by dataFrom, or not at all)"
		}
		if ok && src.ExternalSecret != "" {
			text += ", ExternalSecret `" + mdText(src.ExternalSecret) + "`"
		}
		out = append(out, vaultKeyView{Secret: mdText(s.Namespace + "/" + s.Name), Key: mdText(k), Source: text})
	}
	return out
}

func operatorViews(workloads []WorkloadInfo) []operatorView {
	out := make([]operatorView, 0, len(restoreOperators))
	for _, rule := range restoreOperators {
		images, where := map[string]bool{}, map[string]bool{}
		for _, w := range workloads {
			for _, img := range w.Images {
				if img != "" && rule.match(imageSegments(img)) {
					images[mdText(img)] = true
					where[mdText(w.Namespace+"/"+w.Kind+"/"+w.Name)] = true
				}
			}
		}
		out = append(out, operatorView{Name: rule.name, Images: slices.Sorted(maps.Keys(images)), Where: slices.Sorted(maps.Keys(where))})
	}
	return out
}

// withoutUserinfo drops user info from a URL, which an Application's
// repoURL can carry (a token pasted into it) and the checklist must not
// print. A string that does not parse as a URL with a scheme is kept as it is
// (scp-like git addresses name a user, never a secret).
func withoutUserinfo(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" || u.User == nil {
		return s
	}
	u.User = nil
	return u.String()
}

// mdText is s on one line, every run of white space and control characters
// one space, and every backtick a quote, so text from the cluster stays in its
// list item and its code span.
func mdText(s string) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		switch {
		case unicode.IsSpace(r) || unicode.IsControl(r):
			space = true
			continue
		case r == '`':
			r = '\''
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
		}
		space = false
		b.WriteRune(r)
	}
	return b.String()
}
