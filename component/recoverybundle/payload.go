package recoverybundle

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Class says where a Secret's value can come from again, which decides how a
// restore treats it.
type Class string

const (
	ClassClusterOnly Class = "cluster-only"
	ClassKeyVault    Class = "key-vault"
	ClassCertificate Class = "certificate"
)

// ObjectSet says whether an object is applied by a restore or only kept for
// reference.
type ObjectSet string

const (
	SetApply     ObjectSet = "apply"
	SetReference ObjectSet = "reference"
)

// Payload is the document a sealed bundle carries. Format is always 1.
type Payload struct {
	Format        int             `json:"format"`
	CreatedAt     time.Time       `json:"createdAt"`
	EngineVersion string          `json:"engineVersion"`
	Installation  Installation    `json:"installation"`
	MasterKey     MasterKeyInfo   `json:"masterKey"`
	Backup        Pairing         `json:"backup"`
	Secrets       []SecretEntry   `json:"secrets"`
	LeftOut       []LeftOutSecret `json:"leftOut"`
	Objects       []ObjectEntry   `json:"objects"`
	// KindsNotInstalled are the captured kinds the cluster did not serve when
	// the bundle was sealed, as "Kind (group)": recorded as absent rather than
	// failing the night, so a reader can tell "none existed" from "not read".
	KindsNotInstalled []string  `json:"kindsNotInstalled"`
	Inventory         Inventory `json:"inventory"`
}

type Installation struct {
	Namespace         string `json:"namespace"`
	Domain            string `json:"domain"`
	KubernetesVersion string `json:"kubernetesVersion"`
}

type MasterKeyInfo struct {
	Fingerprint string          `json:"fingerprint"`
	Withheld    []WithheldPlace `json:"withheld,omitempty"`
}

// WithheldPlace names a Secret key whose value held the master key and was
// therefore left out. Prefix and Suffix are the whitespace around the key, so
// a restore can write the original bytes back exactly.
type WithheldPlace struct {
	Namespace string `json:"namespace"`
	Secret    string `json:"secret"`
	Key       string `json:"key"`
	Prefix    []byte `json:"prefix,omitempty"`
	Suffix    []byte `json:"suffix,omitempty"`
	// Form is "hex-lower" or "hex-upper": the case the key was stored in, so
	// a restore writes the original bytes back. Never a case pattern.
	Form string `json:"form"`
}

// SecretEntry holds Data as []byte, which JSON carries as base64: values can
// be DER keys, keystores or empty, and none of those survive a string field.
type SecretEntry struct {
	Namespace   string               `json:"namespace"`
	Name        string               `json:"name"`
	Type        string               `json:"type"`
	Class       Class                `json:"class"`
	Labels      map[string]string    `json:"labels,omitempty"`
	Annotations map[string]string    `json:"annotations,omitempty"`
	Data        map[string][]byte    `json:"data"`
	Keys        map[string]KeySource `json:"keys,omitempty"`
}

type KeySource struct {
	VaultEntry     string `json:"vaultEntry,omitempty"`
	FromTemplate   bool   `json:"fromTemplate,omitempty"`
	ExternalSecret string `json:"externalSecret,omitempty"`
}

type LeftOutSecret struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Reason    string `json:"reason"`
}

type ObjectEntry struct {
	Group       string         `json:"group"`
	Version     string         `json:"version"`
	Kind        string         `json:"kind"`
	Namespace   string         `json:"namespace"`
	Name        string         `json:"name"`
	Set         ObjectSet      `json:"set"`
	Object      map[string]any `json:"object"`
	Fingerprint string         `json:"fingerprint"`
}

// Pairing records the database backup this bundle belongs with.
type Pairing struct {
	Backup         string         `json:"backup"`
	BackupID       string         `json:"backupId"`
	Phase          string         `json:"phase"`
	StartedAt      *time.Time     `json:"startedAt,omitempty"`
	StoppedAt      *time.Time     `json:"stoppedAt,omitempty"`
	ClusterUID     string         `json:"clusterUid"`
	ServerName     string         `json:"serverName"`
	ObjectStore    string         `json:"objectStore"`
	RecoveryWindow map[string]any `json:"recoveryWindow,omitempty"`
	Flags          []string       `json:"flags,omitempty"`
}

type Inventory struct {
	Nodes        []NodeInfo     `json:"nodes"`
	Workloads    []WorkloadInfo `json:"workloads"`
	Applications []AppPin       `json:"applications"`
}

type NodeInfo struct {
	Name         string `json:"name"`
	Pool         string `json:"pool"`
	InstanceType string `json:"instanceType"`
	Zone         string `json:"zone"`
	Kubelet      string `json:"kubelet"`
}

type WorkloadInfo struct {
	Namespace string   `json:"namespace"`
	Kind      string   `json:"kind"`
	Name      string   `json:"name"`
	Replicas  *int     `json:"replicas,omitempty"`
	Images    []string `json:"images,omitempty"`
}

type AppPin struct {
	Namespace      string   `json:"namespace"`
	Name           string   `json:"name"`
	RepoURL        string   `json:"repoUrl"`
	Path           string   `json:"path"`
	TargetRevision string   `json:"targetRevision"`
	SyncedRevision string   `json:"syncedRevision"`
	Images         []string `json:"images,omitempty"`
	// Sources and SyncedRevisions are a multi-source Application's
	// (spec.sources, status.sync.revisions), one entry per source in order;
	// the single-source fields above are then empty.
	Sources         []AppSource `json:"sources,omitempty"`
	SyncedRevisions []string    `json:"syncedRevisions,omitempty"`
}

type AppSource struct {
	RepoURL        string `json:"repoUrl"`
	Path           string `json:"path,omitempty"`
	Chart          string `json:"chart,omitempty"`
	TargetRevision string `json:"targetRevision"`
}

// ValueFingerprint is the digest recorded for a Secret value.
func ValueFingerprint(v []byte) string {
	sum := sha256.Sum256(v)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ObjectFingerprint hashes the object's JSON. encoding/json sorts map keys, so
// the bytes are canonical. Numbers must have been decoded with UseNumber (see
// DecodeObject): a float64 would round large integers and the fingerprint
// taken at open time would differ from the one taken at seal time.
func ObjectFingerprint(obj map[string]any) (string, error) {
	b, err := json.Marshal(obj)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// DecodePayload decodes a whole payload keeping every number in
// ObjectEntry.Object as json.Number (a plain json.Unmarshal would turn them
// into float64 and break the fingerprint check at open time). It refuses
// trailing data.
func DecodePayload(data []byte) (*Payload, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var p Payload
	if err := dec.Decode(&p); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data after JSON payload")
	}
	return &p, nil
}

// DecodeObject decodes one JSON object keeping numbers as json.Number, and
// refuses trailing data and a JSON null: null decodes into a nil map, which
// every caller would otherwise read as an object with no fields. Every
// Kubernetes object and opened payload goes through it so fingerprints agree
// on both sides.
func DecodeObject(data []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, err
	}
	if obj == nil {
		return nil, errors.New("the JSON is null, not an object")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data after JSON object")
	}
	return obj, nil
}

// FileName is where a Secret is written (one directory level per part, so
// names containing "--" cannot collide) by open and named by the manifest. The
// last part is yamlFileName's.
func (s SecretEntry) FileName() string {
	return "secrets/" + string(s.Class) + "/" + s.Namespace + "/" + yamlFileName(s.Name)
}

// FileName is where an object is written by open and named by the manifest.
// The last part is yamlFileName's.
func (o ObjectEntry) FileName() string {
	dir := "objects"
	if o.Set == SetReference {
		dir = "reference"
	}
	group := o.Group
	if group == "" {
		group = "core"
	}
	// "_cluster" cannot be a namespace name (underscore is not allowed), and
	// Kubernetes names never contain "/", so one directory level per part
	// leaves no two objects with the same path.
	ns := o.Namespace
	if ns == "" {
		ns = "_cluster"
	}
	return dir + "/" + group + "/" + strings.ToLower(o.Kind) + "/" + ns + "/" + yamlFileName(o.Name)
}

const (
	// maxFileNameBytes is the longest file name, one path part, that Linux
	// and macOS file systems take (NAME_MAX).
	maxFileNameBytes = 255
	// fileNameKeepBytes is how much of an over-long name its file name keeps.
	fileNameKeepBytes = 200
)

// yamlFileName is name + ".yaml" while that fits in maxFileNameBytes. A longer
// one, which a Kubernetes name of 251 to 253 characters makes, is the first
// fileNameKeepBytes bytes of name (fewer when a character would be cut, which
// no Kubernetes name has), a hyphen, the first 16 hex characters of the
// SHA-256 of the whole name, and ".yaml": 222 bytes. Without it such a name
// sealed, proved and could never be opened (ENAMETOOLONG).
//
// Still collision-free: a name that fits keeps its own spelling, so it meets a
// shortened one only by being that exact 217-character spelling, and two
// shortened names meet only if their first 200 bytes agree and their SHA-256
// agree in its first 64 bits. Open refuses a second file on one path rather
// than write over the first (renderTree), so even that fails loudly.
func yamlFileName(name string) string {
	if len(name)+len(".yaml") <= maxFileNameBytes {
		return name + ".yaml"
	}
	keep := fileNameKeepBytes
	for keep > 0 && !utf8.RuneStart(name[keep]) {
		keep--
	}
	sum := sha256.Sum256([]byte(name))
	return name[:keep] + "-" + hex.EncodeToString(sum[:])[:16] + ".yaml"
}

// Manifest is the payload without values: it can be shown and checked without
// the key.
type Manifest struct {
	Format        int              `json:"format"`
	CreatedAt     time.Time        `json:"createdAt"`
	EngineVersion string           `json:"engineVersion"`
	Installation  Installation     `json:"installation"`
	MasterKey     MasterKeyInfo    `json:"masterKey"`
	Backup        Pairing          `json:"backup"`
	Secrets       []ManifestSecret `json:"secrets"`
	LeftOut       []LeftOutSecret  `json:"leftOut"`
	Objects       []ManifestObject `json:"objects"`
	// KindsNotInstalled is the payload's, as sealed.
	KindsNotInstalled []string  `json:"kindsNotInstalled"`
	Inventory         Inventory `json:"inventory"`
}

type ManifestSecret struct {
	Namespace string                 `json:"namespace"`
	Name      string                 `json:"name"`
	Type      string                 `json:"type"`
	Class     Class                  `json:"class"`
	File      string                 `json:"file"`
	Keys      map[string]ManifestKey `json:"keys"`
}

type ManifestKey struct {
	Fingerprint string     `json:"fingerprint"`
	Source      *KeySource `json:"source,omitempty"`
}

type ManifestObject struct {
	Group       string    `json:"group"`
	Kind        string    `json:"kind"`
	Namespace   string    `json:"namespace"`
	Name        string    `json:"name"`
	Set         ObjectSet `json:"set"`
	File        string    `json:"file"`
	Fingerprint string    `json:"fingerprint"`
}

// Manifest replaces every value with its fingerprint and every object with
// its fingerprint and file. It shares no slice or map with the payload, so a
// change to one is never a change to the other, and every list it holds is a
// list, empty rather than null, so a reader of manifest.json meets one shape.
func (p *Payload) Manifest() Manifest {
	backup := p.Backup
	backup.Flags = slices.Clone(p.Backup.Flags)
	backup.RecoveryWindow = deepCopyMap(p.Backup.RecoveryWindow)
	m := Manifest{
		Format: p.Format, CreatedAt: p.CreatedAt, EngineVersion: p.EngineVersion,
		Installation: p.Installation, Backup: backup,
		MasterKey:         MasterKeyInfo{Fingerprint: p.MasterKey.Fingerprint, Withheld: clonePlaces(p.MasterKey.Withheld)},
		LeftOut:           orEmpty(slices.Clone(p.LeftOut)),
		KindsNotInstalled: orEmpty(slices.Clone(p.KindsNotInstalled)),
		Inventory: Inventory{
			Nodes:        orEmpty(slices.Clone(p.Inventory.Nodes)),
			Workloads:    orEmpty(cloneWorkloads(p.Inventory.Workloads)),
			Applications: orEmpty(cloneApps(p.Inventory.Applications)),
		},
		Secrets: []ManifestSecret{}, Objects: []ManifestObject{},
	}
	for _, s := range p.Secrets {
		ms := ManifestSecret{
			Namespace: s.Namespace, Name: s.Name, Type: s.Type, Class: s.Class,
			File: s.FileName(), Keys: map[string]ManifestKey{},
		}
		for k, v := range s.Data {
			mk := ManifestKey{Fingerprint: ValueFingerprint(v)}
			if src, ok := s.Keys[k]; ok {
				src := src
				mk.Source = &src
			}
			ms.Keys[k] = mk
		}
		m.Secrets = append(m.Secrets, ms)
	}
	for _, o := range p.Objects {
		m.Objects = append(m.Objects, ManifestObject{
			Group: o.Group, Kind: o.Kind, Namespace: o.Namespace, Name: o.Name,
			Set: o.Set, File: o.FileName(), Fingerprint: o.Fingerprint,
		})
	}
	return m
}

// orEmpty is s, or an empty slice when s is nil, which JSON writes as [].
func orEmpty[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func clonePlaces(in []WithheldPlace) []WithheldPlace {
	out := slices.Clone(in)
	for i := range out {
		out[i].Prefix = bytes.Clone(out[i].Prefix)
		out[i].Suffix = bytes.Clone(out[i].Suffix)
	}
	return out
}

func cloneWorkloads(in []WorkloadInfo) []WorkloadInfo {
	out := slices.Clone(in)
	for i := range out {
		if out[i].Replicas != nil {
			n := *out[i].Replicas
			out[i].Replicas = &n
		}
		out[i].Images = slices.Clone(out[i].Images)
	}
	return out
}

func cloneApps(in []AppPin) []AppPin {
	out := slices.Clone(in)
	for i := range out {
		out[i].Images = slices.Clone(out[i].Images)
		out[i].Sources = slices.Clone(out[i].Sources)
		out[i].SyncedRevisions = slices.Clone(out[i].SyncedRevisions)
	}
	return out
}
