package recoverybundle

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Opening a bundle into the files a restore applies (design record section 7,
// "Restoring: open and check"). OpenToDir does, in order, each step only after
// the one before it succeeded:
//
//  1. Check the options, the key's form, and --out: absent, or an empty
//     directory that is not a mount point. Anything else is refused before
//     the bundle is decrypted.
//  2. Open the bundle (format.go: the fingerprint, then the authenticated
//     decryption) and decode its payload with UseNumber, so a large integer
//     in an object is not rounded on the way and its fingerprint is the one
//     taken at seal time.
//  3. Check every object against the fingerprint it was sealed with, and
//     write the master key back into every withheld place (ReinsertMasterKey:
//     byte for byte, with the whitespace that was around it).
//  4. Render every file in memory, each manifest read back and checked against
//     what it must hold (renderManifest), so nothing touches the disk until
//     every file is known to be exact.
//  5. Write the tree into a new directory beside --out and rename it into
//     place, so --out either does not exist or holds the whole tree.
//
// Steps 3 and 4 are renderOpened, which the night's proof runs as well, so a
// bundle the proof passes is one open can render: a name no file system can
// hold, say, fails the night that sealed it rather than the restore.
//
// A failed open writes nothing: before step 5 nothing is on disk, and a
// failure inside step 5 removes the directory it was writing. Only a process
// killed during step 5 (SIGKILL, a power cut) can leave that directory
// behind: it is named .<--out's name>.opening-<random>, beside --out, at 0700,
// and holds Secrets in the clear. Files are not fsynced; after a crash, open
// again into a new directory.
//
// Nothing an open returns carries a Secret value or the key: errors name
// places (a Secret by namespace and name, an object by kind and name, a file
// by its path in the tree).

// OpenOptions says where open writes and, optionally, the moment its recovery
// Clusters stop at.
type OpenOptions struct {
	// OutDir is the directory open writes. It must not exist, or must be an
	// empty directory, which the finished tree replaces. Its parent must exist.
	OutDir string
	// TargetTime, RFC 3339 with a zone, stops every recovery Cluster at that
	// moment (bootstrap.recovery.recoveryTarget.targetTime). Empty recovers to
	// the latest point the archive holds.
	TargetTime string
}

// OpenReport is what an open wrote: the fingerprint of the key the bundle was
// sealed with, the number of files, and the number of places the master key
// was written back into.
type OpenReport struct {
	KeyFingerprint string
	Files          int
	Withheld       int
}

// Validate refuses options open cannot use, as a *FlagError naming the
// subcommand's flag and never quoting its value. An OutDir holding a master
// key's form (holdsKeyForm) is refused because the subcommand prints --out.
// An OutDir that is the current directory, a parent or the root is refused
// too: the tree is written beside OutDir and renamed onto it, which those
// cannot be.
func (o OpenOptions) Validate() error {
	if o.OutDir == "" {
		return flagError("out", "--out is required: the directory to write, which must not exist or must be empty")
	}
	if holdsKeyForm(o.OutDir) {
		return keyFormRefusal("out")
	}
	if base := filepath.Base(filepath.Clean(o.OutDir)); base == "." || base == ".." || base == string(filepath.Separator) {
		return flagError("out", "--out names the current directory, a parent or the root: name the directory to write (it may be an existing empty one)")
	}
	if o.TargetTime != "" {
		if _, err := time.Parse(time.RFC3339, o.TargetTime); err != nil {
			return flagError("target-time", "--target-time is not an RFC 3339 time with a zone, such as 2026-11-25T02:30:00Z")
		}
	}
	return nil
}

// referenceHeader opens every reference/ file: those objects are kept for
// reading, and one of them, the database Cluster as it ran, would re-enable
// archiving into the old server name if it were applied.
const referenceHeader = "# A reference copy, as it ran when the bundle was sealed: never apply it. RESTORE.md names what to apply.\n"

// OpenToDir opens file with the master key and writes the restore tree into
// opts.OutDir (see the file comment for the order and what a failure leaves):
//
//	RESTORE.md                               the checklist (RenderChecklist)
//	manifest.json                            the payload without values (Payload.Manifest), indented
//	secrets/<class>/<ns>/<name>.yaml         v1 Secrets, data in base64, the master key written back
//	objects/<group>/<kind>/<ns>/<name>.yaml  what a restore applies, as captured (no status)
//	reference/<group>/<kind>/<ns>/<name>.yaml  kept for reading, status as captured
//	database/<ns>/<cluster>/recovery-cluster.yaml  one per archiving Cluster (RecoveryCluster)
//	database/<ns>/<cluster>/objectstore.yaml       the ObjectStore its archiver names, without status
//
// File names are FileName's (<ns> is _cluster at cluster scope, <group> core
// for the core group). Directories are created 0700 and files 0600, never
// chmod'ed after. A payload with no archiving Cluster writes no database/
// directory, and RESTORE.md says why.
//
// Errors: a *FlagError for options Validate refuses and for a key that is not
// one (naming key-file, never the key or its length); a *RefusedError for an
// --out that exists and is not an empty directory or is a mount point, and for
// an object that does not match its fingerprint; Open's errors as they are
// (ErrWrongKey, ErrTampered, ErrTooLarge, ErrNotABundle, ErrUnsupported);
// ErrUnsupported for a payload this engine does not read; a *renderError for a
// file of the tree that cannot be made; anything else for a file that cannot
// be read or written.
func OpenToDir(file []byte, masterKeyHex string, opts OpenOptions) (OpenReport, error) {
	if err := opts.Validate(); err != nil {
		return OpenReport{}, err
	}
	if _, err := ParseMasterKey(masterKeyHex); err != nil {
		// ParseMasterKey's own message names the length, which is not passed on.
		return OpenReport{}, flagError("key-file", "the master key is not 64 hex characters (surrounding whitespace is allowed)")
	}
	out := filepath.Clean(opts.OutDir)
	replace, err := checkOutDir(out)
	if err != nil {
		return OpenReport{}, err
	}

	header, plain, err := Open(file, masterKeyHex)
	if err != nil {
		return OpenReport{}, err
	}
	p, err := DecodePayload(plain)
	if err != nil {
		// A decoder's error can quote the input it failed on.
		return OpenReport{}, fmt.Errorf("%w: the opened payload does not decode as format 1", ErrUnsupported)
	}
	var files []restoreFile
	if err := renderOpened(p, masterKeyHex, opts.TargetTime, func(f restoreFile) error {
		files = append(files, f)
		return nil
	}); err != nil {
		return OpenReport{}, err
	}
	slices.SortFunc(files, func(a, b restoreFile) int { return strings.Compare(a.path, b.path) })
	if err := writeTree(out, replace, files); err != nil {
		return OpenReport{}, err
	}
	return OpenReport{KeyFingerprint: header.KeyFingerprint, Files: len(files), Withheld: len(p.MasterKey.Withheld)}, nil
}

// renderOpened is every step open takes on an opened payload before it writes
// (steps 3 and 4 of the file comment), handing each file of the tree to emit:
// the format, every object against its sealed fingerprint, the master key back
// into its places, then renderTree. It is ALSO the night's proof (seal.go,
// proveBack: a bundle the proof passes must open), which emits to
// nothing, so the proof and open can never disagree about what opens. p's
// Secrets hold the master key afterwards.
func renderOpened(p *Payload, masterKeyHex, targetTime string, emit func(restoreFile) error) error {
	if p.Format != 1 {
		return fmt.Errorf("%w: payload format %d", ErrUnsupported, p.Format)
	}
	if err := verifyObjects(p.Objects); err != nil {
		return err
	}
	if err := ReinsertMasterKey(p.Secrets, p.MasterKey.Withheld, masterKeyHex); err != nil {
		return &renderError{what: "writing the master key back", secret: true, err: err}
	}
	return renderTree(p, targetTime, emit)
}

// renderError is one file of the tree, or the master key's places, that could
// not be made. what names the file by its path (or says what failed); secret
// says the path or the reason names a Secret, which the night's record must
// not (design record section 9: it names no Secret a list discovered), so the
// proof reports such a failure without it (proofFailureText).
type renderError struct {
	what   string
	secret bool
	err    error
}

func (e *renderError) Error() string { return e.what + ": " + e.err.Error() }
func (e *renderError) Unwrap() error { return e.err }

// deviceOf is statDevice, a variable so a test can stand in a mount point.
var deviceOf = statDevice

// checkOutDir says whether out is absent (false) or an empty directory the
// finished tree replaces (true), and refuses anything else. Lstat, so a
// symbolic link is refused rather than followed: the tree is written beside
// out and renamed onto it, and a link would be replaced, not written through.
// Its parent must be a directory, checked here so a typo is reported before
// the bundle is decrypted.
//
// A mount point is refused too, on its device differing from its parent's: an
// encrypted volume mounted as --out is how a restorer keeps the opened Secrets
// off an unencrypted disk, and the tree written BESIDE --out would land on the
// parent's volume, in the clear, before the rename onto the mount point failed
// (EBUSY). The fix is a new directory inside the volume, which this says.
func checkOutDir(out string) (replace bool, err error) {
	parent, err := os.Stat(filepath.Dir(out))
	if err != nil || !parent.IsDir() {
		return false, errors.New("the directory --out is in does not exist or is not a directory")
	}
	fi, err := os.Lstat(out)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("--out cannot be examined: %w", err)
	case !fi.IsDir():
		return false, &RefusedError{Why: "--out exists and is not a directory (a symbolic link is refused too); open writes only into a new or an empty directory"}
	}
	if dev, ok := deviceOf(out); ok {
		if parentDev, ok := deviceOf(filepath.Dir(out)); ok && dev != parentDev {
			return false, &RefusedError{Why: "--out is a mount point, a volume of its own: open writes the tree beside --out and renames it into place, which would put the Secrets on the volume --out is mounted in first; " +
				"give a new directory inside the volume instead, such as --out=/Volumes/Vault/restore"}
		}
	}
	empty, err := dirIsEmpty(out)
	if err != nil {
		return false, fmt.Errorf("--out cannot be read: %w", err)
	}
	if !empty {
		return false, &RefusedError{Why: "--out is a directory that is not empty; open writes only into a new or an empty directory, so nothing is mixed with or written over"}
	}
	return true, nil
}

func dirIsEmpty(dir string) (bool, error) {
	f, err := os.Open(dir)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Readdirnames(1); errors.Is(err, io.EOF) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	return false, nil
}

// verifyObjects is the open-side half of the object fingerprints (design
// record section 7): every object must still be what was fingerprinted at
// seal time, or the files written from it could not be shown to be what was
// sealed. ObjectFingerprint is identical on both sides because both decode
// with UseNumber (a float64 would round a large integer, and the two
// fingerprints would differ for an object that did not change).
func verifyObjects(objects []ObjectEntry) error {
	for _, o := range objects {
		if fp, err := ObjectFingerprint(o.Object); err != nil || fp != o.Fingerprint {
			return &RefusedError{Why: objectPlace(o.Kind, o.Namespace, o.Name) +
				" does not match the fingerprint it was sealed with, so the files written from it could not be shown to be what was sealed"}
		}
	}
	return nil
}

// restoreFile is one file of the tree: its path, slash-separated and relative
// to the output directory, and its bytes.
type restoreFile struct {
	path string
	data []byte
}

// The fixed reasons renderTree gives for a path it will not write.
var (
	errNotLocal      = errors.New("is not a path a file system takes inside the tree (an empty, dot or dot-dot part, one over 255 bytes, a backslash or a NUL)")
	errDuplicatePath = errors.New("would be written twice, by two entries of the bundle")
)

// renderTree renders every file of the tree, each manifest read back against
// what it must hold (renderManifest), and hands each to emit in the order it is
// made. p's Secrets must hold the master key again (renderOpened), so
// manifest.json fingerprints every value as written and check --strict
// matches the withheld place too. Every path is checked before it is emitted:
// inside the tree, each part a file name a file system takes (localPath), and
// no path twice.
func renderTree(p *Payload, targetTime string, emit func(restoreFile) error) error {
	seen := map[string]bool{}
	put := func(path string, secret bool, data []byte) error {
		if !localPath(path) {
			return &renderError{what: strconv.Quote(path), secret: secret, err: errNotLocal}
		}
		if seen[path] {
			return &renderError{what: path, secret: secret, err: errDuplicatePath}
		}
		seen[path] = true
		return emit(restoreFile{path: path, data: data})
	}
	add := func(path string, secret bool, v any, want, header string) error {
		b, err := renderManifest(v, want, header)
		if err != nil {
			return &renderError{what: path, secret: secret, err: err}
		}
		return put(path, secret, b)
	}
	// What open makes itself is checked against its own JSON form.
	addMade := func(path string, secret bool, v any) error {
		want, err := fingerprintOf(v)
		if err != nil {
			return &renderError{what: path, secret: secret, err: err}
		}
		return add(path, secret, v, want, "")
	}

	for _, s := range p.Secrets {
		if err := addMade(s.FileName(), true, secretManifestOf(s)); err != nil {
			return err
		}
	}
	for _, o := range p.Objects {
		header := ""
		if o.Set == SetReference {
			header = referenceHeader
		}
		if err := add(o.FileName(), false, o.Object, o.Fingerprint, header); err != nil {
			return err
		}
	}
	targets := databaseTargets(p)
	for _, d := range targets {
		if d.Note != "" {
			continue
		}
		rc, err := RecoveryCluster(d.Cluster, d.ObjectStore, d.ServerName, targetTime)
		if err != nil {
			return &renderError{what: "the recovery Cluster for " + d.Namespace + "/" + d.Name, err: err}
		}
		if err := addMade(d.Dir()+"recovery-cluster.yaml", false, rc); err != nil {
			return err
		}
		if d.Store != nil {
			// Apply-ready: the status was kept for reference/ only.
			if err := addMade(d.Dir()+"objectstore.yaml", false, CleanObject(d.Store, false)); err != nil {
				return err
			}
		}
	}

	manifest, err := json.MarshalIndent(p.Manifest(), "", "  ")
	if err != nil {
		return &renderError{what: "manifest.json", err: errNoJSONForm}
	}
	if err := put("manifest.json", false, append(manifest, '\n')); err != nil {
		return err
	}
	text, err := renderChecklist(p, targetTime, targets)
	if err != nil {
		return &renderError{what: "RESTORE.md", err: err}
	}
	return put("RESTORE.md", false, []byte(text))
}

// localPath says whether a FileName stays inside the tree and can be written:
// no empty, "." or ".." part, nothing a path would read as another separator,
// and no part longer than a file system takes (maxFileNameBytes; FileName
// shortens a long name, yamlFileName, so a Kubernetes name cannot reach it).
// The payload is authenticated and Kubernetes names cannot break this; the
// check makes the guarantee local rather than inherited, and the night's proof
// runs it too, so a bundle with a path open could not write is never proven.
func localPath(rel string) bool {
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." || seg == ".." || len(seg) > maxFileNameBytes || strings.ContainsAny(seg, "\\\x00") {
			return false
		}
	}
	return filepath.IsLocal(filepath.FromSlash(rel))
}

// writeTree writes files into a new directory beside out (the same parent, so
// the rename is atomic) and renames it onto out, which is first removed when
// it is the empty directory checkOutDir accepted. On any failure the new
// directory is removed: a failed open leaves no partial tree. A rename that
// fails after an empty out was removed leaves out absent.
func writeTree(out string, replace bool, files []restoreFile) (err error) {
	tmp, err := os.MkdirTemp(filepath.Dir(out), "."+filepath.Base(out)+".opening-")
	if err != nil {
		return fmt.Errorf("creating the directory the tree is written in, beside --out: %w", err)
	}
	defer func() {
		if err != nil {
			// Best effort, and the error that ended the write is the one returned:
			// the directory holds Secrets in the clear.
			_ = os.RemoveAll(tmp)
		}
	}()
	for _, f := range files {
		if err := writeRestoreFile(tmp, f); err != nil {
			return err
		}
	}
	if replace {
		if empty, err := dirIsEmpty(out); err != nil || !empty {
			return &RefusedError{Why: "--out was an empty directory when it was checked and is not one now"}
		}
		if err := os.Remove(out); err != nil {
			// A mount point that shares its parent's device number (a bind mount
			// of the same file system) passes checkOutDir and stops here.
			return fmt.Errorf("removing the empty --out the tree replaces (when --out is a mount point, give a new directory inside it): %w", err)
		}
	}
	if err := os.Rename(tmp, out); err != nil {
		return fmt.Errorf("moving the written tree to --out: %w", err)
	}
	return nil
}

// writeRestoreFile creates one file and its directories inside root,
// directories 0700 and the file 0600 from the start. O_EXCL: the directory is
// new and ours, so a file already there is a bug, never something to write
// through.
func writeRestoreFile(root string, f restoreFile) error {
	full := filepath.Join(root, filepath.FromSlash(f.path))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		return fmt.Errorf("writing %s: %w", f.path, err)
	}
	fh, err := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("writing %s: %w", f.path, err)
	}
	if _, err := fh.Write(f.data); err != nil {
		_ = fh.Close()
		return fmt.Errorf("writing %s: %w", f.path, err)
	}
	if err := fh.Close(); err != nil {
		return fmt.Errorf("writing %s: %w", f.path, err)
	}
	return nil
}

// secretManifest is a Secret as open writes it, in kubectl's usual order.
// Every value is in data, base64 (standard, padded): the one form that carries
// any bytes through YAML, a value that is not UTF-8 and an empty one included.
type secretManifest struct {
	APIVersion string            `json:"apiVersion" yaml:"apiVersion"`
	Kind       string            `json:"kind" yaml:"kind"`
	Metadata   secretMetadata    `json:"metadata" yaml:"metadata"`
	Type       string            `json:"type,omitempty" yaml:"type,omitempty"`
	Data       map[string]string `json:"data" yaml:"data"`
}

type secretMetadata struct {
	Name        string            `json:"name" yaml:"name"`
	Namespace   string            `json:"namespace" yaml:"namespace"`
	Labels      map[string]string `json:"labels,omitempty" yaml:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty" yaml:"annotations,omitempty"`
}

func secretManifestOf(s SecretEntry) secretManifest {
	data := make(map[string]string, len(s.Data))
	for k, v := range s.Data {
		data[k] = base64.StdEncoding.EncodeToString(v)
	}
	return secretManifest{
		APIVersion: "v1", Kind: "Secret",
		Metadata: secretMetadata{Name: s.Name, Namespace: s.Namespace, Labels: s.Labels, Annotations: s.Annotations},
		Type:     s.Type, Data: data,
	}
}

// The fixed errors renderManifest returns: the text of a marshal or decode
// error can quote the value it failed on, so none is passed on.
var (
	errNoJSONForm  = errors.New("it has no JSON form")
	errNotExact    = errors.New("neither its YAML nor its JSON reads back as what it must hold")
	errYAMLShape   = errors.New("its YAML reads back as something JSON cannot hold")
	errYAMLDocs    = errors.New("its YAML is not exactly one document")
	errNotAnObject = errors.New("it does not read back as one object")
)

// renderManifest is v written as a manifest whose content reads back with
// fingerprint want: YAML (header first, a comment) when the YAML reads back
// exactly, else JSON, which kubectl reads as well (a manifest opening with a
// brace is decoded as JSON) and which reads back exactly by construction.
//
// Why the check and the second form: what open writes is what a restore
// applies, so "the files are what was sealed" must hold of the bytes on disk,
// not of the tree they were made from. yaml.v3 does not write every string
// exactly: a string that begins with a line break loses it, and "<<" is
// written bare and reads back as a merge key (TestOpenWritesEveryObjectExactly
// holds both). Rather than refuse such an object, which would stop a restore
// over one annotation, it is written as JSON.
//
// A reference copy keeps its never-apply header in that case too: the header
// is a YAML comment, and the JSON after it is a YAML flow document, so the
// pair is kept when it reads back exactly (it is then read as YAML, which
// takes JSON's double-quoted strings and numbers as written). Should it not,
// the file is the JSON alone; RESTORE.md still says never to apply reference/.
func renderManifest(v any, want, header string) ([]byte, error) {
	if y, err := encodeYAML(v); err == nil {
		y = append([]byte(header), y...)
		if got, err := manifestFingerprint(y); err == nil && got == want {
			return y, nil
		}
	}
	j, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, errNoJSONForm
	}
	j = append(j, '\n')
	if header != "" {
		withHeader := append([]byte(header), j...)
		if got, err := manifestFingerprint(withHeader); err == nil && got == want {
			return withHeader, nil
		}
	}
	if got, err := manifestFingerprint(j); err != nil || got != want {
		return nil, errNotExact
	}
	return j, nil
}

// encodeYAML writes one YAML document, two-space indented, every json.Number
// as a YAML number with the same digits (yamlValue). Strings are encoded as Go
// strings, so yaml.v3 quotes any that a reader would take for something else,
// YAML 1.1's yes and on included, which kubectl's reader still takes for
// booleans.
func encodeYAML(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if err := enc.Encode(yamlValue(v)); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// yamlNumber is a JSON number written as a bare YAML scalar with the digits
// the JSON had. yaml.v3 would write a json.Number, a string type, as a quoted
// string, which an API server refuses for an integer field.
type yamlNumber json.Number

func (n yamlNumber) MarshalYAML() (any, error) {
	return &yaml.Node{Kind: yaml.ScalarNode, Value: string(n)}, nil
}

// yamlValue is v with every json.Number in its maps and lists made a
// yamlNumber. The trees are DecodeObject's and RecoveryCluster's, bounded in
// depth by the seal-side scan (maxTreeDepth).
func yamlValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = yamlValue(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = yamlValue(e)
		}
		return out
	case json.Number:
		return yamlNumber(x)
	default:
		return v
	}
}

// fingerprintOf is ObjectFingerprint of v's JSON form, for what open
// generates (Secrets, the recovery Cluster and its ObjectStore): the value a
// file written from v must read back with.
func fingerprintOf(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", errNoJSONForm
	}
	obj, err := DecodeObject(b)
	if err != nil {
		return "", errNotAnObject
	}
	return ObjectFingerprint(obj)
}

// manifestFingerprint reads a written manifest the way it will be applied, as
// JSON when it opens with a brace and as one YAML document otherwise, into the
// tree DecodeObject would give (every number a json.Number holding the digits
// written), and fingerprints it.
func manifestFingerprint(b []byte) (string, error) {
	if t := bytes.TrimLeft(b, " \t\r\n"); len(t) > 0 && t[0] == '{' {
		obj, err := DecodeObject(b)
		if err != nil {
			return "", errNotAnObject
		}
		return ObjectFingerprint(obj)
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		return "", errYAMLDocs
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return "", errYAMLDocs
	}
	tree, err := yamlTree(&doc, 1)
	if err != nil {
		return "", err
	}
	obj, ok := tree.(map[string]any)
	if !ok {
		return "", errNotAnObject
	}
	return ObjectFingerprint(obj)
}

// yamlTree is a parsed YAML node as the JSON tree it stands for: mappings
// with string keys, sequences, strings, numbers (json.Number of the text
// written), booleans and null. Anything else (an alias, a merge key, a
// timestamp, a binary scalar, a key that is not a string) has no place in a
// manifest open wrote, and is an error, which renderManifest answers by
// writing JSON.
func yamlTree(n *yaml.Node, level int) (any, error) {
	if level > maxTreeDepth {
		return nil, errTreeTooDeep
	}
	switch n.Kind {
	case yaml.DocumentNode:
		if len(n.Content) != 1 {
			return nil, errYAMLShape
		}
		return yamlTree(n.Content[0], level)
	case yaml.MappingNode:
		if len(n.Content)%2 != 0 {
			return nil, errYAMLShape
		}
		m := make(map[string]any, len(n.Content)/2)
		for i := 0; i < len(n.Content); i += 2 {
			k := n.Content[i]
			if k.Kind != yaml.ScalarNode || k.ShortTag() != "!!str" {
				return nil, errYAMLShape
			}
			if _, dup := m[k.Value]; dup {
				return nil, errYAMLShape
			}
			v, err := yamlTree(n.Content[i+1], level+1)
			if err != nil {
				return nil, err
			}
			m[k.Value] = v
		}
		return m, nil
	case yaml.SequenceNode:
		l := make([]any, 0, len(n.Content))
		for _, c := range n.Content {
			v, err := yamlTree(c, level+1)
			if err != nil {
				return nil, err
			}
			l = append(l, v)
		}
		return l, nil
	case yaml.ScalarNode:
		switch n.ShortTag() {
		case "!!str":
			return n.Value, nil
		case "!!int", "!!float":
			return json.Number(n.Value), nil
		case "!!bool":
			switch n.Value {
			case "true":
				return true, nil
			case "false":
				return false, nil
			}
		case "!!null":
			return nil, nil
		}
	}
	return nil, errYAMLShape
}
