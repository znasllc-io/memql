package recoverybundle

import (
	"errors"
	"maps"
	"path"
	"sort"
)

// Which Secrets a bundle holds, which it leaves out and why, and the restore
// class of each (design record 2026-11-25, section 2 "Secrets"). Pure logic
// over values: the caller reads the cluster. Nothing here logs or returns a
// Secret value other than the Data it was handed, which each entry holds in a
// map of its own (the values themselves are shared): withholding the master
// key deletes from an entry's Data, and the caller's RawSecret keeps its own.

// RawSecret is one Secret as the cluster holds it.
type RawSecret struct {
	Namespace, Name, Type string
	Labels, Annotations   map[string]string
	Data                  map[string][]byte
	Owners                []OwnerRef
}

// OwnerRef is one ownerReference.
type OwnerRef struct {
	Kind, Name string
	Controller bool
}

// ExternalSecretRef is the part of an ExternalSecret that says which Secret it
// feeds and which keys come from where.
type ExternalSecretRef struct {
	Namespace, Name, Target, CreationPolicy string
	Keys                                    []ExternalKey
}

// ExternalKey is one key an ExternalSecret writes: from a vault entry, or
// rendered by the ExternalSecret's template (FromTemplate, no VaultEntry).
type ExternalKey struct {
	SecretKey, VaultEntry string
	FromTemplate          bool
}

// SelectOptions carries the installation's own exclusions, each entry
// "<namespace>/<glob>" matched with path.Match.
type SelectOptions struct {
	Exclude []string
}

const (
	reasonMinted    = "minted-by-the-cluster"
	reasonExcluded  = "excluded-by-installation"
	reasonRecreated = "recreated-by-its-owner:"

	lastApplied   = "kubectl.kubernetes.io/last-applied-configuration"
	certAnnotated = "cert-manager.io/certificate-name"
)

// ParseExternalSecret reads the fields shared by external-secrets.io/v1 and
// v1beta1. An ExternalSecret using only dataFrom contributes no per-key
// sources: its keys are unknown until it syncs, and recording a guess would
// make a restore trust a source that may not feed the key.
func ParseExternalSecret(obj map[string]any) (ExternalSecretRef, error) {
	meta, _ := obj["metadata"].(map[string]any)
	spec, _ := obj["spec"].(map[string]any)
	ref := ExternalSecretRef{}
	ref.Name, _ = meta["name"].(string)
	ref.Namespace, _ = meta["namespace"].(string)
	if ref.Name == "" {
		return ref, errors.New("ExternalSecret has no metadata.name")
	}
	target, _ := spec["target"].(map[string]any)
	ref.Target, _ = target["name"].(string)
	if ref.Target == "" {
		// External Secrets names the Secret after the ExternalSecret by default.
		ref.Target = ref.Name
	}
	ref.CreationPolicy, _ = target["creationPolicy"].(string)
	if data, ok := spec["data"].([]any); ok {
		for _, d := range data {
			m, _ := d.(map[string]any)
			sk, _ := m["secretKey"].(string)
			if sk == "" {
				continue
			}
			rr, _ := m["remoteRef"].(map[string]any)
			vk, _ := rr["key"].(string)
			if vk == "" {
				// No vault entry is named, so there is nothing a restorer could
				// refill by; a KeySource with an empty entry would read as one.
				continue
			}
			ref.Keys = append(ref.Keys, ExternalKey{SecretKey: sk, VaultEntry: vk})
		}
	}
	if tpl, ok := target["template"].(map[string]any); ok {
		if td, ok := tpl["data"].(map[string]any); ok {
			names := make([]string, 0, len(td))
			for k := range td {
				names = append(names, k)
			}
			sort.Strings(names)
			for _, k := range names {
				ref.Keys = append(ref.Keys, ExternalKey{SecretKey: k, FromTemplate: true})
			}
		}
	}
	return ref, nil
}

// SelectSecrets applies the rules in order: minted, owner-recreated, excluded,
// then the class. Output is sorted by namespace, then name.
func SelectSecrets(raw []RawSecret, externals []ExternalSecretRef, opts SelectOptions) ([]SecretEntry, []LeftOutSecret) {
	var kept []SecretEntry
	var left []LeftOutSecret
	for _, r := range raw {
		out := func(reason string) {
			left = append(left, LeftOutSecret{Namespace: r.Namespace, Name: r.Name, Reason: reason})
		}
		switch r.Type {
		case "kubernetes.io/service-account-token", "bootstrap.kubernetes.io/token", "helm.sh/release.v1":
			out(reasonMinted)
			continue
		}
		var esOwner *OwnerRef
		recreated := ""
		for i, o := range r.Owners {
			if !o.Controller {
				continue
			}
			if o.Kind == "ExternalSecret" {
				esOwner = &r.Owners[i]
				continue
			}
			if recreated == "" {
				recreated = reasonRecreated + o.Kind + "/" + o.Name
			}
		}
		if recreated != "" {
			out(recreated)
			continue
		}
		if excluded(opts.Exclude, r.Namespace, r.Name) {
			out(reasonExcluded)
			continue
		}

		e := SecretEntry{
			Namespace: r.Namespace, Name: r.Name, Type: r.Type,
			Labels: maps.Clone(r.Labels), Data: maps.Clone(r.Data),
		}
		if e.Data == nil {
			e.Data = map[string][]byte{}
		}
		for k, v := range r.Annotations {
			if k == lastApplied {
				continue
			}
			if e.Annotations == nil {
				e.Annotations = map[string]string{}
			}
			e.Annotations[k] = v
		}

		// Externals feeding this Secret, in input order: the owner, plus every
		// Merge ExternalSecret that targets it in the same namespace.
		var feeders []ExternalSecretRef
		for _, x := range externals {
			if x.Namespace != r.Namespace {
				continue
			}
			isOwner := esOwner != nil && esOwner.Name == x.Name
			if isOwner || (x.CreationPolicy == "Merge" && x.Target == r.Name) {
				feeders = append(feeders, x)
			}
		}
		switch {
		case esOwner != nil || len(feeders) > 0:
			e.Class = ClassKeyVault
			if len(feeders) > 0 {
				e.Keys = map[string]KeySource{}
				// Two ExternalSecrets feeding one key: the later in input order
				// wins, as External Secrets applies them in turn. Deterministic.
				// A key the Secret does not hold (one External Secrets has not
				// written yet) gets no source: the bundle has no value for it,
				// so a refill list naming it would promise a value it lacks.
				for _, f := range feeders {
					for _, k := range f.Keys {
						if _, held := r.Data[k.SecretKey]; !held {
							continue
						}
						e.Keys[k.SecretKey] = KeySource{VaultEntry: k.VaultEntry, FromTemplate: k.FromTemplate, ExternalSecret: f.Name}
					}
				}
				if len(e.Keys) == 0 {
					e.Keys = nil
				}
			}
		case hasKey(r.Annotations, certAnnotated):
			e.Class = ClassCertificate
		default:
			e.Class = ClassClusterOnly
		}
		kept = append(kept, e)
	}
	sort.SliceStable(kept, func(i, j int) bool {
		if kept[i].Namespace != kept[j].Namespace {
			return kept[i].Namespace < kept[j].Namespace
		}
		return kept[i].Name < kept[j].Name
	})
	sort.SliceStable(left, func(i, j int) bool {
		if left[i].Namespace != left[j].Namespace {
			return left[i].Namespace < left[j].Namespace
		}
		return left[i].Name < left[j].Name
	})
	return kept, left
}

func hasKey(m map[string]string, k string) bool { _, ok := m[k]; return ok }

func excluded(patterns []string, ns, name string) bool {
	for _, p := range patterns {
		i := -1
		for j := 0; j < len(p); j++ {
			if p[j] == '/' {
				i = j
				break
			}
		}
		if i < 0 || p[:i] != ns {
			continue
		}
		if ok, err := path.Match(p[i+1:], name); err == nil && ok {
			return true
		}
	}
	return false
}
