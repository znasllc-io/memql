package recoverybundle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/deploycontrol"
)

// The night (design record section 4, "The nightly run"): the one function the
// CronJob's `memql recovery-bundle seal` runs. In order, each step only after
// the one before it succeeded:
//
//  1. Wait for the night's backup (WaitForBackup). No Secret is read before it
//     ends, so values spend the seal's seconds in memory, not the backup's
//     minutes.
//  2. Read the ObjectStore the backups go to (ReadObjectStore), and take the
//     destination and the credential mode from it.
//  3. Open the store and make sure its container is there (exit 4 naming the
//     setup step when it is not and cannot be made), before the cluster is
//     read. Opening reads one Secret in connection-string mode, the one the
//     ObjectStore names; with workload identity it reads none.
//  4. Read the cluster (Collect), the master key withheld.
//  5. Compare the cluster's key with the one the owner holds offline.
//  6. Scan the whole payload for the key once more, section by section
//     (finalKeyGuard: the fields WithholdMasterKey never sees), then seal it.
//  7. Write it under a name nobody has used (attempts 1 to 5).
//  8. Prove it: read it back, compare the bytes, open it with the same key,
//     check every fingerprint and count against what was sealed, and render,
//     in memory, the restore tree open would write from it (renderOpened, the
//     function open runs, so a bundle the proof passes is one open can write). A
//     bundle that fails its proof is deleted, best effort.
//  9. Delete bundles past retention, which runs only once a bundle is proven.
//  10. Copy it off-site when the weekly copy is due.
//  11. Record the night (status.go), whatever the outcome, last. Options that
//     Validate refuses are recorded too, as bad-flag:<flag>, wherever the
//     record's namespace is itself valid.
//
// Exit codes (the capability-script convention, design record section 4): 0
// sealed and proven; 2 bad options; 3 refused (*EmbeddedKeyError, which the
// final guard also returns, *RefusedError, a payload over MaxPayloadBytes); 4
// a prerequisite missing (*PrerequisiteError, an Entra ID refusal from the
// store among them); 5 anything else. What does not fail a night: a backup
// that failed, ran long or cannot be found (its flag is an issue), the cluster
// key not being the owner's (an issue, and retention keeps the owner's
// bundles), retention that cannot run, an off-site copy that fails, and a
// status record that cannot be written (each reported, the exit code
// unchanged).
//
// Nothing a night prints, logs or records carries a Secret value, a value's
// length, an API answer's body or a credential: counts, names of what was left
// out and why, issues, the bundle's name, size and SHA-256, and key
// fingerprints. Errors come from steps whose own errors are built that way
// (kube.go, store_azure.go, offsite.go, masterkey.go), and the few this file
// makes name places, never values.

// The outcomes an Envelope reports.
const (
	OutcomeSealed  = "sealed"
	OutcomeRefused = "refused"
	OutcomeFailed  = "failed"
)

// The states of the night's off-site copy (OffsiteResult.State).
const (
	// OffsiteCopied: the proven bundle was uploaded.
	OffsiteCopied = "copied"
	// OffsiteNotDue: configured, and the last copy is less than six days old.
	OffsiteNotDue = "not-due"
	// OffsiteOff: no copy was attempted: none is configured, its settings
	// Secret does not exist (an issue too), or the night ended before a bundle
	// was proven.
	OffsiteOff = "off"
	// OffsiteFailed: the copy, or the read of its settings, failed (an issue).
	OffsiteFailed = "failed"
)

// The issues a night records besides the pairing flags (pairing.go) and its
// own failure. None of them fails the night.
const (
	// IssueKeyNotExpected: the cluster's master key is not the one whose
	// fingerprint --expect-key-fingerprint names. The bundle is sealed with
	// the cluster's key anyway (it may be the right one), and retention keeps
	// the newest seven bundles of the expected key whatever their age.
	IssueKeyNotExpected = "master-key-not-the-expected-one"
	// IssueExpectedKeyUnset: no expected fingerprint is configured, so nothing
	// says whether the owner's offline key opens tonight's bundle.
	IssueExpectedKeyUnset = "expected-key-fingerprint-unset"
	// IssueOffsiteCopyFailed: the weekly copy, or the read of its settings,
	// failed; the status record's offsiteLastError says why.
	IssueOffsiteCopyFailed = "offsite-copy-failed"
	// IssueOffsiteSettingsMissing: --offsite-secret names a Secret that does
	// not exist, so the copy is off. The design record (section 6) has the
	// status say so: a copy configured and silently off is how an ExternalSecret
	// that failed to sync would look otherwise.
	IssueOffsiteSettingsMissing = "offsite-settings-secret-missing"
	// IssueRetentionUnparseable: the retention (--retention, else the
	// ObjectStore's spec.retentionPolicy) is not barman's form, so nothing was
	// deleted (design record section 4: a typo never shortens what is kept).
	IssueRetentionUnparseable = "retention-unparseable"
	// IssueRetentionFailed: listing or deleting old bundles failed; the next
	// night tries again.
	IssueRetentionFailed = "retention-failed"
	// IssueStatusNotWritten: the status record could not be read or written.
	// It is in the envelope only: the record cannot say it was not written.
	IssueStatusNotWritten = "status-not-written"
	// IssueUnprovenDeleted: the night's bundle failed its proof, or its write
	// ended without the service's answer (it may have been stored all the
	// same), and was deleted, so an unproven file never takes one of the
	// places retention keeps for the newest seven. After a write with no
	// answer it says the name is gone, not that it had been written. The
	// night still fails, with the proof's or the write's exit code (5, or 4
	// for a store that refused this credential the read-back).
	IssueUnprovenDeleted = "unproven-bundle-deleted"
	// IssueUnprovenLeft: an unproven bundle (as above) could not be deleted; it
	// stays in the container until retention ages it out.
	IssueUnprovenLeft = "unproven-bundle-left"
	// IssueBadFlagPrefix starts the issue an option Validate refused records:
	// bad-flag:<flag name>, the name only and never the value (BadFlagIssue).
	IssueBadFlagPrefix = "bad-flag:"
)

// The names a bad-flag issue uses where no flag of a flag's shape is at fault.
const (
	// UnknownFlag: a flag with no such name, or a name that may be a value.
	UnknownFlag = "unknown"
	// ArgumentsFlag: an argument given where only flags belong.
	ArgumentsFlag = "arguments"
)

// The subcommand's defaults (design record sections 2 and 4), which RunSeal
// also applies to options left empty.
const (
	DefaultCluster         = "memql-db"
	DefaultContainer       = "memql-recovery-bundles"
	DefaultMasterKeySecret = "memql-secrets"
	DefaultMasterKeyKey    = "MEMQL_MASTER_KEY"
)

const (
	// sealBudget is what a night may take beyond its backup wait. RunSeal ends
	// itself at Wait + sealBudget, inside the CronJob's activeDeadlineSeconds
	// (9000 s against the 2 h default wait plus 20 min), so a stuck API
	// server still leaves the envelope and the status write.
	sealBudget = 20 * time.Minute
	// statusBudget bounds the status write, which runs on a context of its own:
	// the night's may have just ended, and that is exactly the night whose
	// record matters most. Deleting an unproven bundle (dropUnproven) gets the
	// same bound, also on a context of its own, so the worst night is
	// Wait + sealBudget + two statusBudgets, still inside the CronJob's deadline.
	statusBudget = 30 * time.Second
	// maxPutAttempts is how many names one night tries (BlobName's attempt
	// suffix): a second run the same night, or a retry whose first attempt
	// landed, writes beside a bundle and never over it.
	maxPutAttempts = 5
	// statusWriteAttempts: a status write that crossed another run's (a 409 on
	// the write of a merge, see updateStatus) is merged once more from a fresh
	// read; a second crossing is reported as IssueStatusNotWritten.
	statusWriteAttempts = 2
)

// SealOptions is one night's configuration, the subcommand's flags. Empty
// Cluster, Container, MasterKey and Namespaces take the defaults above (the
// captured namespaces default to Namespace alone); zero Wait and Poll are
// WaitForBackup's defaults; nil Now is the wall clock.
type SealOptions struct {
	// Namespace is the installation's own: its Cluster, the default master
	// key's Secret, the status record. It must be the first captured one.
	Namespace, Cluster, Container string
	// OffsiteSecret names the weekly off-site copy's settings Secret in
	// Namespace; empty means no copy.
	OffsiteSecret string
	// ExpectKeyFingerprint is the fingerprint of the master key the owner holds
	// offline: 16 lower-case hex characters, or empty.
	ExpectKeyFingerprint string
	// Retention overrides the ObjectStore's spec.retentionPolicy (barman's
	// form, such as 30d).
	Retention           string
	Namespaces, Exclude []string
	MasterKey           SecretKeyRef
	Wait                time.Duration
	Poll                time.Duration
	EngineVersion       string
	Now                 func() time.Time
}

// SealDeps are what a night reaches the world through. Nil NewStore is
// NewAzureStore for Namespace and Container; nil HTTP is a client with no
// timeout of its own (PutOffsite bounds its request); nil Sleep is a sleep that
// ends with its context; nil Logger is slog.Default(). The logger receives
// counts, names, issues, fingerprints and the bundle's name, size and digest,
// never a value: a test runs a night with a buffer for a logger and finds no
// fixture value in it.
type SealDeps struct {
	API      API
	NewStore func(ctx context.Context, dest Destination, mode CredentialMode) (Store, error)
	HTTP     *http.Client
	Sleep    func(context.Context, time.Duration) error
	Logger   *slog.Logger
}

// Envelope is the night's one JSON line on stdout. OK is true exactly when
// the exit code is 0. Destination names the storage account as its endpoint
// and account name, never the ObjectStore's raw destinationPath, which could
// carry a SAS or user info pasted into it. Issues are the status record's,
// plus IssueStatusNotWritten when the record could not be written.
type Envelope struct {
	OK          bool            `json:"ok"`
	Outcome     string          `json:"outcome"`
	Bundle      *BundleRef      `json:"bundle,omitempty"`
	Destination *DestinationRef `json:"destination,omitempty"`
	Pairing     *Pairing        `json:"pairing,omitempty"`
	Counts      Counts          `json:"counts"`
	Issues      []string        `json:"issues"`
	Offsite     OffsiteResult   `json:"offsite"`
	Error       string          `json:"error,omitempty"`
}

// BundleRef is the bundle the night wrote. It is set once the write succeeds;
// when the proof then fails, the issues say whether that blob was deleted
// (IssueUnprovenDeleted) or is still there (IssueUnprovenLeft).
type BundleRef struct {
	Name           string `json:"name"`
	Bytes          int64  `json:"bytes"`
	SHA256         string `json:"sha256"`
	KeyFingerprint string `json:"keyFingerprint"`
}

// DestinationRef is where bundles are written: the storage account, its blob
// endpoint and the container.
type DestinationRef struct {
	Account    string `json:"account"`
	ServiceURL string `json:"serviceUrl"`
	Container  string `json:"container"`
}

// Counts are the bundle's: Secrets included, left out, withheld master key
// places, objects.
type Counts struct {
	Secrets  int `json:"secrets"`
	LeftOut  int `json:"leftOut"`
	Withheld int `json:"withheld"`
	Objects  int `json:"objects"`
}

// OffsiteResult is the night's off-site copy: State (OffsiteCopied, ...), the
// object key it wrote, or why it failed.
type OffsiteResult struct {
	State  string `json:"state"`
	Object string `json:"object,omitempty"`
	Error  string `json:"error,omitempty"`
}

// expectedFingerprint is the form --expect-key-fingerprint must take: what
// backup.KeyFingerprint (KeyFingerprintOf) prints.
var expectedFingerprint = regexp.MustCompile(`^[0-9a-f]{16}$`)

// FlagError is an option Validate refuses: Flag is the subcommand flag's name,
// without dashes, and Why says what is wrong. Why never quotes the value: a
// key pasted into the wrong flag would otherwise reach the job's log and the
// status record.
type FlagError struct {
	Flag, Why string
}

func (e *FlagError) Error() string { return e.Why }

func flagError(flag, why string) error { return &FlagError{Flag: flag, Why: why} }

// flagNameShape is what a flag's name looks like: a word of lower-case
// letters, digits and hyphens, far shorter than a master key's 64 characters.
var flagNameShape = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)

// SafeFlagName is name when it has a flag name's shape, else UnknownFlag. A
// flag's name can be what somebody typed, which may be a value, a key
// included, and it reaches the log and the status record.
func SafeFlagName(name string) string {
	if flagNameShape.MatchString(name) {
		return name
	}
	return UnknownFlag
}

// BadFlagIssue is the issue a refused flag records: bad-flag:<flag name>.
func BadFlagIssue(flag string) string { return IssueBadFlagPrefix + SafeFlagName(flag) }

// hexRun is 64 hex characters in a row: the master key's hex spelling, whole or
// inside a longer value, which is the form a pasted key takes. It is also the
// only spelling a namespace, an object name or a container name can hold:
// base64 needs upper case, '+', '/', '_' or '='. A Secret key may hold upper
// case and '_', so an unpadded base64 spelling would pass as the key part of
// --master-key; that cannot be told from an ordinary key name without the key
// itself, which is not read until the reference has been used.
var hexRun = regexp.MustCompile(`[0-9a-fA-F]{64}`)

// holdsKeyForm says whether a name-valued option holds the master key's form:
// the whole value (ParseMasterKey accepts it) or 64 hex characters inside it,
// which none of the names an option takes needs. Validate asks it of every
// name before any other check, because a name that passes reaches a request
// path and the errors about it: a Cluster that is not there is reported as
// "the database Cluster <namespace>/<name> does not exist", in the envelope,
// the status record and the log. DNS-1123 subdomains allow 253 characters, so
// a lower-case hex key is a valid Cluster or Secret name.
func holdsKeyForm(v string) bool {
	if _, err := ParseMasterKey(v); err == nil {
		return true
	}
	return hexRun.MatchString(v)
}

func keyFormRefusal(flag string) error {
	return flagError(flag, "--"+flag+" holds the form of a master key (64 hex characters): a key never goes in a flag, so the value is refused and not printed")
}

// withDefaults fills what was left empty (see SealOptions).
func (o SealOptions) withDefaults() SealOptions {
	if len(o.Namespaces) == 0 && o.Namespace != "" {
		o.Namespaces = []string{o.Namespace}
	}
	if o.Cluster == "" {
		o.Cluster = DefaultCluster
	}
	if o.Container == "" {
		o.Container = DefaultContainer
	}
	if o.MasterKey == (SecretKeyRef{}) {
		o.MasterKey = SecretKeyRef{Namespace: o.Namespace, Secret: DefaultMasterKeySecret, Key: DefaultMasterKeyKey}
	}
	if o.Wait <= 0 {
		o.Wait = DefaultBackupDeadline
	}
	if o.Poll <= 0 {
		o.Poll = DefaultBackupPoll
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return o
}

// Validate refuses options that cannot work, so a typo never fails open: every
// name that reaches an API path or a blob URL, each exclusion, and the expected
// fingerprint. Every refusal is a *FlagError naming the flag, and none quotes
// a value; a name holding a master key's form is refused before anything else
// is asked of it (holdsKeyForm). Empty Cluster, Container, MasterKey and
// Namespaces are checked as their defaults.
func (o SealOptions) Validate() error {
	d := o.withDefaults()
	names := []struct{ flag, value string }{
		{"namespace", o.Namespace},
		{"cluster", d.Cluster},
		{"container", d.Container},
		{"offsite-secret", o.OffsiteSecret},
		{"retention", o.Retention},
		{"engine-version", o.EngineVersion},
		{"master-key", d.MasterKey.Namespace},
		{"master-key", d.MasterKey.Secret},
		{"master-key", d.MasterKey.Key},
	}
	for _, ns := range d.Namespaces {
		names = append(names, struct{ flag, value string }{"namespaces", ns})
	}
	for _, e := range o.Exclude {
		names = append(names, struct{ flag, value string }{"exclude", e})
	}
	for _, n := range names {
		if holdsKeyForm(n.value) {
			return keyFormRefusal(n.flag)
		}
	}

	if !validNamespace(o.Namespace) {
		return flagError("namespace", "the installation's namespace (--namespace, default $POD_NAMESPACE) is not a namespace name (lower-case letters, digits and '-', at most 63)")
	}
	for i, ns := range d.Namespaces {
		if !validNamespace(ns) {
			return flagError("namespaces", fmt.Sprintf("captured namespace %d of %d (--namespaces) is not a namespace name (lower-case letters, digits and '-', at most 63)", i+1, len(d.Namespaces)))
		}
	}
	if d.Namespaces[0] != d.Namespace {
		return flagError("namespaces", "the captured namespaces (--namespaces) must begin with the installation's own namespace (--namespace), whose Secrets, master key and domain a bundle is built around")
	}
	if !validName(d.Cluster) {
		return flagError("cluster", "the database Cluster (--cluster) is not an object name (lower-case letters, digits, '-' and '.', at most 253)")
	}
	if !validContainer(d.Container) {
		return flagError("container", "the container (--container) is not a name Azure accepts (3 to 63 lower-case letters, digits and single hyphens, beginning and ending with a letter or digit)")
	}
	if err := d.MasterKey.check(); err != nil {
		return flagError("master-key", "the master key reference (--master-key): "+err.Error())
	}
	if o.OffsiteSecret != "" && !validName(o.OffsiteSecret) {
		return flagError("offsite-secret", "the off-site settings Secret (--offsite-secret) is not a Secret name (lower-case letters, digits, '-' and '.', at most 253)")
	}
	for i, e := range o.Exclude {
		if err := checkExclude(e, d.Namespaces); err != nil {
			return flagError("exclude", fmt.Sprintf("exclusion %d of %d (--exclude) %s", i+1, len(o.Exclude), err))
		}
	}
	if o.ExpectKeyFingerprint != "" && !expectedFingerprint.MatchString(o.ExpectKeyFingerprint) {
		if _, err := ParseMasterKey(o.ExpectKeyFingerprint); err == nil {
			return flagError("expect-key-fingerprint", "the expected key fingerprint (--expect-key-fingerprint) has the form of a master key: give the key's fingerprint, which `memql recovery-bundle key-fingerprint` prints, never the key")
		}
		return flagError("expect-key-fingerprint", "the expected key fingerprint (--expect-key-fingerprint) is not 16 lower-case hex characters, the form `memql recovery-bundle key-fingerprint` prints")
	}
	if o.Wait < 0 {
		return flagError("wait", "the backup wait (--wait) must not be negative")
	}
	if o.Poll < 0 {
		return flagError("poll", "the backup wait's poll interval must not be negative")
	}
	return nil
}

// checkExclude reads one --exclude: <namespace>/<glob>, the namespace one that
// is captured (an exclusion anywhere else matches nothing, which is a typo),
// the glob one path.Match accepts and with no '/' in it. SelectSecrets cuts an
// exclusion at its first '/' and matches the rest against a Secret's name,
// which holds no '/', so a glob with one matches nothing either.
// path.Match reports a malformed pattern even when the name does not match, so
// matching the empty name checks it.
func checkExclude(e string, captured []string) error {
	ns, glob, ok := strings.Cut(e, "/")
	switch {
	case !ok || !validNamespace(ns):
		return errors.New("is not <namespace>/<glob>")
	case glob == "":
		return errors.New("names no glob after its namespace")
	case strings.Contains(glob, "/"):
		return errors.New("has a '/' in its glob, which no Secret name can match")
	case !slices.Contains(captured, ns):
		return errors.New("names a namespace that is not captured (--namespaces), so it would leave nothing out")
	}
	if _, err := path.Match(glob, ""); err != nil {
		return errors.New("has a glob path.Match cannot read")
	}
	return nil
}

// RecordRefusedFlag records a night that a refused option stopped before it
// read anything (design record section 9: the record is written whatever the
// outcome): lastAttemptAt and the one issue bad-flag:<flag>, every other field
// as it was, lastSuccessAt included. It goes into the first of namespaces that
// is a namespace name and holds no key's form (the subcommand passes --namespace
// as given, then $POD_NAMESPACE); with none of them, or no API, nothing is
// written and written is false.
func RecordRefusedFlag(ctx context.Context, api API, namespaces []string, flag string, at time.Time) (written bool, err error) {
	ns := ""
	for _, c := range namespaces {
		if validNamespace(c) && !holdsKeyForm(c) {
			ns = c
			break
		}
	}
	if ns == "" || api == nil {
		return false, nil
	}
	issue, attemptAt := BadFlagIssue(flag), at.UTC()
	change := func(prev Status, _ bool) Status {
		prev.LastAttemptAt = &attemptAt
		prev.Issues = []string{issue}
		return prev
	}
	for attempt := 1; attempt <= statusWriteAttempts; attempt++ {
		if err = updateStatus(ctx, api, ns, change); err == nil {
			return true, nil
		}
		if !deploycontrol.IsConflict(err) {
			break
		}
	}
	return false, err
}

// RunSeal is one night (see the file comment) and its exit code. It always
// returns an envelope and always tries to record the night. Options Validate
// refuses (exit 2) reach nothing but that record: bad-flag:<flag> in
// opts.Namespace when that namespace is itself valid.
func RunSeal(ctx context.Context, deps SealDeps, opts SealOptions) (Envelope, int) {
	log := deps.Logger
	if log == nil {
		log = slog.Default()
	}
	if err := opts.Validate(); err != nil {
		log.Error("recovery bundle: the options cannot work", "error", err.Error())
		flag := UnknownFlag
		var fe *FlagError
		if errors.As(err, &fe) {
			flag = fe.Flag
		}
		now := time.Now
		if opts.Now != nil {
			now = opts.Now
		}
		e := Envelope{Outcome: OutcomeRefused, Issues: []string{BadFlagIssue(flag)}, Offsite: OffsiteResult{State: OffsiteOff}, Error: err.Error()}
		statusCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), statusBudget)
		defer cancel()
		written, werr := RecordRefusedFlag(statusCtx, deps.API, []string{opts.Namespace}, flag, now())
		if werr != nil {
			log.Error("recovery bundle: the status record was not written", "error", werr.Error())
		}
		if !written {
			e.Issues = append(e.Issues, IssueStatusNotWritten)
		}
		return e, 2
	}
	if deps.API == nil {
		const missing = "recovery bundle: prerequisite missing: no Kubernetes API to read the cluster through"
		log.Error(missing)
		return Envelope{Outcome: OutcomeFailed, Issues: []string{}, Offsite: OffsiteResult{State: OffsiteOff}, Error: missing}, 4
	}
	opts = opts.withDefaults()
	sleep := deps.Sleep
	if sleep == nil {
		sleep = sleepContext
	}
	deps.API = retryingReads{api: deps.API, sleep: sleep}
	n := &night{deps: deps, opts: opts, log: log, started: opts.Now().UTC(), offsite: OffsiteResult{State: OffsiteOff}}
	if n.deps.HTTP == nil {
		n.deps.HTTP = &http.Client{}
	}
	if n.deps.NewStore == nil {
		n.deps.NewStore = func(ctx context.Context, dest Destination, mode CredentialMode) (Store, error) {
			return NewAzureStore(ctx, deps.API, opts.Namespace, dest, mode, opts.Container)
		}
	}

	runCtx, cancel := context.WithTimeout(ctx, opts.Wait+sealBudget)
	code := n.run(runCtx)
	cancel()

	statusCtx, cancelStatus := context.WithTimeout(context.WithoutCancel(ctx), statusBudget)
	defer cancelStatus()
	n.record(statusCtx, code)
	return n.envelope(code), code
}

// night is one run's state: what each step learned, for the envelope and the
// status record.
type night struct {
	deps    SealDeps
	opts    SealOptions
	log     *slog.Logger
	started time.Time

	// scanner is the master key's, once the key is read, so outputs built
	// from cluster data can be checked before they are printed.
	scanner        *keyScanner
	pairing        *Pairing
	destination    *DestinationRef
	keyFingerprint string
	counts         Counts
	bundle         *BundleRef
	issues         []string
	offsite        OffsiteResult
	offsiteAt      *time.Time
	succeededAt    *time.Time
	err            string
	statusIssue    string
}

func (n *night) issue(s string) {
	if s = oneLine(s); s != "" {
		n.issues = append(n.issues, s)
	}
}

// fail ends the night on err: exit 3 for a refusal, 4 for a missing
// prerequisite, 5 for anything else. The typed errors say what is wrong in
// their own words, which are their place-only messages; any other error is
// prefixed with the step it ended. The text becomes the envelope's error and
// the night's issue.
func (n *night) fail(step string, err error) int {
	code := 5
	var ek *EmbeddedKeyError
	var re *RefusedError
	var pe *PrerequisiteError
	switch {
	case errors.As(err, &ek), errors.As(err, &re):
		code = 3
	case errors.As(err, &pe):
		code = 4
	}
	text := err.Error()
	if code == 5 {
		text = step + ": " + text
	}
	return n.failText(code, text)
}

func (n *night) failText(code int, text string) int {
	n.err = oneLine(text)
	n.issue(text)
	n.log.Error("recovery bundle: the night ended without a proven bundle", "exitCode", code, "error", n.err)
	return code
}

// run is steps 1 to 10.
func (n *night) run(ctx context.Context) int {
	api, opts := n.deps.API, n.opts
	n.log.Info("recovery bundle: the night begins", "namespace", opts.Namespace, "cluster", opts.Cluster,
		"namespaces", strings.Join(opts.Namespaces, ","), "container", opts.Container)

	// 1. The backup. Its flags are issues, never failures.
	pairing, err := WaitForBackup(ctx, api, WaitOptions{
		Namespace: opts.Namespace, Cluster: opts.Cluster, Poll: opts.Poll, Deadline: opts.Wait,
		Now: opts.Now, Sleep: n.deps.Sleep, Logger: n.log,
	})
	if err != nil {
		return n.fail("waiting for the night's backup", err)
	}
	n.pairing = &pairing
	for _, f := range pairing.Flags {
		n.issue(f)
	}

	// 2. Where the bundle goes, read from the ObjectStore the backups go to.
	destinationPath, mode, retention, err := ReadObjectStore(ctx, api, opts.Namespace, pairing.ObjectStore)
	if err != nil {
		return n.fail("reading the ObjectStore", err)
	}
	dest, err := ParseDestination(destinationPath)
	if err != nil {
		return n.fail("reading the ObjectStore's destination", err)
	}
	n.destination = &DestinationRef{Account: dest.Account, ServiceURL: dest.ServiceURL, Container: opts.Container}
	n.log.Info("recovery bundle: the destination", "account", dest.Account, "serviceUrl", dest.ServiceURL,
		"container", opts.Container, "emulator", dest.Emulator)

	// 3. The store, before the cluster is read: a container that is not there
	// and cannot be made stops the night here. In connection-string mode
	// opening it reads the one Secret the ObjectStore names; what holds
	// throughout is that no Secret is read before the backup wait ends.
	store, err := n.deps.NewStore(ctx, dest, mode)
	if err != nil {
		return n.fail("opening the bundle store", err)
	}
	if err := store.EnsureContainer(ctx); err != nil {
		return n.fail("checking the container", err)
	}

	// 4. The cluster.
	payload, keyHex, err := Collect(ctx, api, CollectOptions{
		Namespaces: opts.Namespaces, MasterKey: opts.MasterKey, Exclude: opts.Exclude,
		EngineVersion: opts.EngineVersion, Logger: n.log,
	})
	if err != nil {
		return n.fail("reading the cluster", err)
	}
	if n.scanner, err = newKeyScanner(keyHex); err != nil {
		// Collect returned a key ParseMasterKey accepted; this cannot happen,
		// and its text (which names a length) is not passed on.
		return n.failText(5, "the master key read from the cluster cannot be scanned for")
	}
	n.keyFingerprint = payload.MasterKey.Fingerprint
	n.counts = Counts{
		Secrets: len(payload.Secrets), LeftOut: len(payload.LeftOut),
		Withheld: len(payload.MasterKey.Withheld), Objects: len(payload.Objects),
	}

	// 5. Is the cluster's key the one the owner holds?
	n.checkExpectedKey()

	// 6. The last look for the key, then the seal.
	sealedAt := opts.Now().UTC()
	payload.CreatedAt = sealedAt
	payload.Backup = pairing
	if err := finalKeyGuard(n.scanner, payload); err != nil {
		return n.fail("scanning the payload for the master key", err)
	}
	for _, l := range payload.LeftOut {
		n.log.Info("recovery bundle: left out", "namespace", l.Namespace, "secret", red(n.scanner, l.Name), "reason", l.Reason)
	}
	// From here on only the sealed file and the summary of what it holds are
	// kept: nothing below reads payload, so it is garbage once seal returns.
	file, header, sealed, code := n.seal(payload, keyHex, sealedAt)
	if code != 0 {
		return code
	}

	// 7. The write, never over an earlier bundle.
	name, code := n.put(ctx, store, file, header, pairing)
	if code != 0 {
		return code
	}
	sum := sha256.Sum256(file)
	n.bundle = &BundleRef{Name: name, Bytes: int64(len(file)), SHA256: hex.EncodeToString(sum[:]), KeyFingerprint: header.KeyFingerprint}
	n.log.Info("recovery bundle: wrote the bundle", "blob", name, "bytes", len(file), "sha256", n.bundle.SHA256,
		"keyFingerprint", header.KeyFingerprint, "account", dest.Account, "container", opts.Container)

	// 8. The proof. Only a bundle read back, opened and checked is a success.
	if code := n.prove(ctx, store, name, file, keyHex, sealed); code != 0 {
		return code
	}
	n.log.Info("recovery bundle: proved the bundle", "blob", name)

	// 9. Retention, once a bundle is proven.
	n.retain(ctx, store, retention, name)

	// 10. The weekly copy, of the bundle just proven.
	n.copyOffsite(ctx, name, file)

	at := opts.Now().UTC()
	n.succeededAt = &at
	return 0
}

func (n *night) checkExpectedKey() {
	expected := n.opts.ExpectKeyFingerprint
	switch {
	case expected == "":
		n.issue(IssueExpectedKeyUnset)
		n.log.Warn("recovery bundle: no expected key fingerprint is configured; nothing says the owner's offline key opens this bundle",
			"keyFingerprint", n.keyFingerprint)
	case expected != n.keyFingerprint:
		n.issue(IssueKeyNotExpected)
		n.log.Warn("recovery bundle: the cluster's master key is not the one the owner holds; sealing with the cluster's key, and keeping the newest bundles of the owner's",
			"keyFingerprint", n.keyFingerprint, "expectedKeyFingerprint", expected)
	default:
		n.log.Info("recovery bundle: the cluster's master key is the expected one", "keyFingerprint", n.keyFingerprint)
	}
}

// sealedSummary is what the proof compares an opened bundle with: every
// fingerprint and count of the payload that was sealed and none of its values,
// so the payload can be let go before the bundle is written and read back (a
// payload near MaxPayloadBytes, its JSON, the sealed file, the file read back
// and the opened copy would not fit together under the CronJob's memory limit).
type sealedSummary struct {
	counts         Counts
	keyFingerprint string
	// values maps "<namespace>\x00<secret>\x00<key>" to ValueFingerprint.
	values map[string]string
	// objects are the objects' fingerprints and, for messages, their kinds and
	// names, in payload order.
	objects     []string
	objectNames []string
}

func summarize(p *Payload, counts Counts) sealedSummary {
	s := sealedSummary{counts: counts, keyFingerprint: p.MasterKey.Fingerprint, values: map[string]string{}}
	for _, sec := range p.Secrets {
		for k, v := range sec.Data {
			s.values[sec.Namespace+"\x00"+sec.Name+"\x00"+k] = ValueFingerprint(v)
		}
	}
	for _, o := range p.Objects {
		s.objects = append(s.objects, o.Fingerprint)
		s.objectNames = append(s.objectNames, objectPlace(o.Kind, o.Namespace, o.Name))
	}
	return s
}

// seal is step 6's second half: the payload marshalled and sealed under the
// key. A payload over MaxPayloadBytes is refused (exit 3): a bundle open would
// refuse is worse than none.
func (n *night) seal(p *Payload, keyHex string, at time.Time) ([]byte, Header, sealedSummary, int) {
	summary := summarize(p, n.counts)
	plain, err := json.Marshal(p)
	if err != nil {
		// A marshal error can quote the value it failed on; this one is not
		// passed on.
		return nil, Header{}, sealedSummary{}, n.failText(5, "sealing: the payload has no JSON form")
	}
	file, header, err := Seal(keyHex, plain, at)
	if errors.Is(err, ErrTooLarge) {
		return nil, Header{}, sealedSummary{}, n.failText(3, err.Error()+"; a bundle that large could not be opened, so none is written")
	}
	if err != nil {
		// Seal's other errors are a key it would not parse (whose message names
		// a length) and the system's randomness failing.
		return nil, Header{}, sealedSummary{}, n.failText(5, "sealing: the payload could not be sealed")
	}
	n.log.Info("recovery bundle: sealed the payload", "payloadBytes", len(plain), "bundleBytes", len(file), "keyFingerprint", header.KeyFingerprint)
	return file, header, summary, 0
}

// blobBackupID is what a blob's backupid metadata says: the backup id as
// BlobName writes it into the name (nameSafe), and "none" for a night paired
// with no backup, never an empty value.
func blobBackupID(id string) string {
	if s := nameSafe(id); s != "" {
		return s
	}
	return unpaired
}

// put is step 7: the sealed file under BlobName's first free name, attempts 1
// to maxPutAttempts. A taken name (ErrExists) is left as it is.
func (n *night) put(ctx context.Context, store Store, file []byte, header Header, p Pairing) (string, int) {
	meta := map[string]string{
		MetadataKeyFingerprint: header.KeyFingerprint,
		MetadataBackupID:       blobBackupID(p.BackupID),
		MetadataCreatedAt:      header.CreatedAt.UTC().Format(time.RFC3339),
	}
	for attempt := 1; attempt <= maxPutAttempts; attempt++ {
		name := BlobName(header.CreatedAt, p.BackupID, attempt)
		err := store.Put(ctx, name, file, meta)
		if err == nil {
			return name, 0
		}
		if !errors.Is(err, ErrExists) {
			code := n.fail("writing the bundle", err)
			if writeMayHaveLanded(err) {
				// No answer, or a 5xx: the service may have stored the whole
				// file before the answer was lost. Never read back, it would be
				// an unproven bundle among the newest seven.
				n.dropUnproven(ctx, store, name)
			}
			return "", code
		}
		n.log.Warn("recovery bundle: the name is taken; trying the next attempt's", "blob", name, "attempt", attempt)
	}
	return "", n.failText(5, "writing the bundle: the names of attempts 1 to "+strconv.Itoa(maxPutAttempts)+
		" are all taken in container "+n.opts.Container+"; nothing was overwritten")
}

// writeMayHaveLanded says whether a write that failed may have been stored
// anyway: it got no answer (a refused or dropped connection, a deadline), or a
// 5xx, which a service can give after committing. A 4xx is the service's
// considered refusal, after which nothing was written.
func writeMayHaveLanded(err error) bool {
	var be *blobError
	if errors.As(err, &be) {
		return be.status == 0 || be.status >= 500
	}
	return !errors.As(err, new(*PrerequisiteError)) && !errors.As(err, new(*RefusedError))
}

// prove is step 8, and a bundle that fails it is deleted (dropUnproven).
func (n *night) prove(ctx context.Context, store Store, name string, file []byte, keyHex string, sealed sealedSummary) int {
	code := n.proveBack(ctx, store, name, file, keyHex, sealed)
	if code != 0 {
		n.dropUnproven(ctx, store, name)
	}
	return code
}

// dropUnproven deletes the night's bundle after its proof failed, best effort,
// on a context of its own (the night's may be what ended the proof). Left in
// the container, an unproven file would be the newest bundle sealed with the
// cluster's key and take one of the seven places retention keeps, pushing a
// proven bundle out of them. The exit code is the proof's either way; the issue
// says whether the file is gone.
func (n *night) dropUnproven(ctx context.Context, store Store, name string) {
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), statusBudget)
	defer cancel()
	if err := store.Delete(dctx, name); err != nil {
		n.issue(IssueUnprovenLeft)
		n.log.Warn("recovery bundle: the unproven bundle could not be deleted; it stays until retention ages it out",
			"blob", name, "error", err.Error())
		return
	}
	n.issue(IssueUnprovenDeleted)
	n.log.Info("recovery bundle: deleted the unproven bundle", "blob", name)
}

// proveBack is the proof: the blob read back must be the bytes sent, open
// under the key that sealed it, hold every fingerprint and count that was
// sealed, and render into the restore tree open writes (renderOpened, writing
// nothing: the master key goes back into the opened copy, every file is made
// and read back, and each is let go as soon as it is checked, so the proof
// holds one file of the tree at a time). The read is the store's like any
// other (an Entra ID refusal is still a prerequisite, exit 4); a bundle that
// comes back different, does not open, does not match or does not render is
// exit 5, whatever error said so.
func (n *night) proveBack(ctx context.Context, store Store, name string, file []byte, keyHex string, sealed sealedSummary) int {
	back, err := store.Get(ctx, name)
	if err != nil {
		return n.fail("reading the bundle back", err)
	}
	if !bytes.Equal(back, file) {
		return n.failText(5, "proving the bundle: the blob read back from "+n.opts.Container+"/"+name+" differs from what was written")
	}
	_, plain, err := Open(back, keyHex)
	if err != nil {
		// Open's errors are fixed sentences (format.go).
		return n.failText(5, "proving the bundle: it does not open with the key that sealed it: "+err.Error())
	}
	opened, err := DecodePayload(plain)
	if err != nil {
		// A decoder's error can quote the input it failed on.
		return n.failText(5, "proving the bundle: its payload does not decode")
	}
	if err := sealed.check(opened); err != nil {
		return n.failText(5, "proving the bundle: "+err.Error())
	}
	if err := renderOpened(opened, keyHex, "", func(restoreFile) error { return nil }); err != nil {
		return n.failText(5, "proving the bundle: "+proofFailureText(err))
	}
	return 0
}

// proofFailureText says why the proof could not render the restore tree. A
// failure that concerns a Secret (its file, or the master key's places) is
// said without its path or reason: both name the Secret, and the night's
// record names no Secret it found by listing (design record section 9). The
// bundle itself is deleted (dropUnproven); the same cluster fails the same way
// every night, so the cause is found from the cluster, not from that file.
func proofFailureText(err error) string {
	var re *renderError
	if errors.As(err, &re) && re.secret {
		return "it opens, but open could not make the restore tree's file of one of its Secrets, or write the master key back into it"
	}
	return "it opens, but open could not make its restore tree: " + err.Error()
}

// check compares an opened payload with what was sealed. Messages name
// objects and counts, never a Secret.
func (s sealedSummary) check(p *Payload) error {
	if p.Format != 1 {
		return errors.New("the opened payload is not format 1")
	}
	if p.MasterKey.Fingerprint != s.keyFingerprint {
		return errors.New("the opened payload names another master key fingerprint")
	}
	got := Counts{Secrets: len(p.Secrets), LeftOut: len(p.LeftOut), Withheld: len(p.MasterKey.Withheld), Objects: len(p.Objects)}
	if got != s.counts {
		return fmt.Errorf("the opened payload holds %d Secrets, %d left out, %d withheld places and %d objects; %d, %d, %d and %d were sealed",
			got.Secrets, got.LeftOut, got.Withheld, got.Objects, s.counts.Secrets, s.counts.LeftOut, s.counts.Withheld, s.counts.Objects)
	}
	keys, differ := 0, 0
	for _, sec := range p.Secrets {
		for k, v := range sec.Data {
			keys++
			if want, ok := s.values[sec.Namespace+"\x00"+sec.Name+"\x00"+k]; !ok || want != ValueFingerprint(v) {
				differ++
			}
		}
	}
	if keys != len(s.values) || differ != 0 {
		return fmt.Errorf("%d of the %d Secret values sealed are missing or differ in the opened payload", differ+max(len(s.values)-keys, 0), len(s.values))
	}
	for i, o := range p.Objects {
		fp, err := ObjectFingerprint(o.Object)
		if err != nil || fp != o.Fingerprint || fp != s.objects[i] {
			return errors.New("the opened " + s.objectNames[i] + " does not match its fingerprint")
		}
	}
	return nil
}

// retain is step 9: bundles past retention, less the floors PlanRetention
// keeps. It never fails the night: a retention it cannot read deletes nothing,
// and a list or delete that fails is retried by the next night.
func (n *night) retain(ctx context.Context, store Store, objectStoreRetention, justWritten string) {
	text, source := n.opts.Retention, "--retention"
	if text == "" {
		text, source = objectStoreRetention, "the ObjectStore's spec.retentionPolicy"
	}
	if text == "" {
		n.log.Info("recovery bundle: no retention is set, as for the backups; no bundle is deleted")
		return
	}
	window, err := ParseRetention(text)
	if err != nil {
		// ParseRetention's error quotes the value; this message names its source.
		n.issue(IssueRetentionUnparseable)
		n.log.Warn("recovery bundle: the retention is not barman's form (^[1-9][0-9]*[dwm]$); no bundle is deleted", "source", source)
		return
	}
	blobs, err := store.List(ctx)
	if err != nil {
		n.issue(IssueRetentionFailed)
		n.log.Warn("recovery bundle: listing the container for retention failed; no bundle is deleted", "error", err.Error())
		return
	}
	failed := false
	deleted := 0
	for _, name := range PlanRetention(blobs, n.opts.Now(), window, n.opts.ExpectKeyFingerprint, justWritten) {
		if err := store.Delete(ctx, name); err != nil {
			failed = true
			n.log.Warn("recovery bundle: deleting a bundle past retention failed", "blob", name, "error", err.Error())
			continue
		}
		deleted++
		n.log.Info("recovery bundle: deleted a bundle past retention", "blob", name)
	}
	if failed {
		n.issue(IssueRetentionFailed)
	}
	n.log.Info("recovery bundle: retention", "window", text, "source", source, "deleted", deleted)
}

// copyOffsite is step 10 (design record section 6). The settings are read
// every night the copy is configured, so a settings Secret that broke is
// reported the next night rather than the next time a copy is due. A failure
// is an issue, never the night's.
func (n *night) copyOffsite(ctx context.Context, name string, file []byte) {
	if n.opts.OffsiteSecret == "" {
		n.offsite = OffsiteResult{State: OffsiteOff}
		n.log.Info("recovery bundle: no off-site copy is configured")
		return
	}
	target, err := ReadOffsiteTarget(ctx, n.deps.API, n.opts.Namespace, n.opts.OffsiteSecret)
	if err != nil {
		n.offsiteFailed(err)
		return
	}
	if target == nil {
		n.offsite = OffsiteResult{State: OffsiteOff}
		n.issue(IssueOffsiteSettingsMissing)
		n.log.Warn("recovery bundle: the off-site settings Secret does not exist, so the copy is off",
			"secret", n.opts.Namespace+"/"+n.opts.OffsiteSecret)
		return
	}
	prev, _, err := ReadStatus(ctx, n.deps.API, n.opts.Namespace)
	if err != nil {
		// When the last copy is unknown, copying again is the safe answer: the
		// bucket's key can only add, and its lifecycle rule prunes.
		n.log.Warn("recovery bundle: the status record cannot be read; the off-site copy is treated as due", "error", err.Error())
	}
	now := n.opts.Now()
	if !OffsiteDue(prev.OffsiteLastCopiedAt, now) {
		n.offsite = OffsiteResult{State: OffsiteNotDue}
		n.log.Info("recovery bundle: the off-site copy is not due", "lastCopiedAt", formatStatusTime(prev.OffsiteLastCopiedAt))
		return
	}
	key, err := PutOffsite(ctx, n.deps.HTTP, *target, name, file, now)
	if err != nil {
		n.offsiteFailed(err)
		return
	}
	at := n.opts.Now().UTC()
	n.offsiteAt = &at
	n.offsite = OffsiteResult{State: OffsiteCopied, Object: key}
	n.log.Info("recovery bundle: copied the bundle off-site", "object", key, "bucket", target.Bucket)
}

func (n *night) offsiteFailed(err error) {
	text := oneLine(err.Error()) // already without credentials (offsite.go)
	n.offsite = OffsiteResult{State: OffsiteFailed, Error: text}
	n.issue(IssueOffsiteCopyFailed)
	n.log.Warn("recovery bundle: the off-site copy failed; the bundle in the container is not affected", "error", text)
}

// record is step 11: the status record, merged into the one there (the fields
// this night did not set keep their values, see Status) within one read: the
// write carries that read's resourceVersion (updateStatus), so a 409 means
// another run wrote in between, and the merge is done once more from a fresh
// read before IssueStatusNotWritten is reported. A record that cannot be read
// is not written over, since that would erase the last success. Neither
// changes the exit code.
func (n *night) record(ctx context.Context, code int) {
	where := n.opts.Namespace + "/" + StatusConfigMap
	change := func(prev Status, _ bool) Status { return n.status(prev, code) }
	var err error
	for attempt := 1; attempt <= statusWriteAttempts; attempt++ {
		if err = updateStatus(ctx, n.deps.API, n.opts.Namespace, change); err == nil {
			n.log.Info("recovery bundle: recorded the night", "record", where, "issues", strings.Join(n.issues, ","))
			return
		}
		if !deploycontrol.IsConflict(err) {
			break
		}
	}
	n.statusIssue = IssueStatusNotWritten
	n.log.Error("recovery bundle: the status record was not written", "record", where, "error", err.Error())
}

// status is the record after this night (see Status for which night sets
// which field).
func (n *night) status(prev Status, code int) Status {
	s := prev
	started := n.started
	s.LastAttemptAt = &started
	s.ExpectedKeyFingerprint = n.opts.ExpectKeyFingerprint
	s.Issues = slices.Clone(n.issues)
	if n.keyFingerprint != "" {
		s.KeyFingerprint = n.keyFingerprint
	}
	if code == 0 {
		s.LastSuccessAt = n.succeededAt
		s.LastBundle, s.LastBundleSha256, s.LastBundleBytes = n.bundle.Name, n.bundle.SHA256, n.bundle.Bytes
		s.PairedBackup = n.pairing.Backup
		s.SecretsIncluded, s.SecretsLeftOut = n.counts.Secrets, n.counts.LeftOut
	}
	switch n.offsite.State {
	case OffsiteCopied:
		s.OffsiteLastCopiedAt, s.OffsiteLastObject, s.OffsiteLastError = n.offsiteAt, n.offsite.Object, ""
	case OffsiteNotDue:
		s.OffsiteLastError = ""
	case OffsiteFailed:
		s.OffsiteLastError = n.offsite.Error
	}
	return s
}

// envelope is the night's one JSON line. The pairing comes from the Cluster
// and its Backups, which anyone who may write those can fill; once the key is
// known it is printed only if it does not hold the key.
func (n *night) envelope(code int) Envelope {
	e := Envelope{
		OK: code == 0, Outcome: OutcomeFailed, Bundle: n.bundle, Destination: n.destination,
		Counts: n.counts, Issues: slices.Clone(n.issues), Offsite: n.offsite, Error: n.err,
	}
	switch code {
	case 0:
		e.Outcome = OutcomeSealed
	case 2, 3:
		e.Outcome = OutcomeRefused
	}
	if n.pairing != nil {
		if b, err := json.Marshal(n.pairing); err == nil && (n.scanner == nil || !n.scanner.contains(b)) {
			e.Pairing = n.pairing
		}
	}
	if e.Issues == nil {
		e.Issues = []string{}
	}
	if n.statusIssue != "" {
		e.Issues = append(e.Issues, n.statusIssue)
	}
	return e
}

// objectPlace names an object in a message: "object <Kind> <ns>/<name>", or
// "object <Kind> <name>" at cluster scope.
func objectPlace(kind, namespace, name string) string {
	if namespace == "" {
		return "object " + kind + " " + name
	}
	return "object " + kind + " " + namespace + "/" + name
}

// finalKeyGuard is the master key looked for once more in the whole
// payload, after Collect and before Seal, so a copy in a field WithholdMasterKey
// never sees (a Secret's type or its key sources, a left-out Secret's name, the
// pairing, the installation, the inventory) stops the night like any other
// (exit 3).
//
// SECTION BY SECTION, never the whole marshalled payload at once: one
// keyScanner.contains call allocates about 4.5 times its input, and a payload
// near the 64 MiB limit scanned whole would pass the CronJob's 256Mi memory
// limit. Each Secret entry is marshalled alone, Data included (its base64 then
// carries any copy of the key's bytes as one of the scanner's base64 cores);
// each object is walked as a decoded tree, as WithholdMasterKey walks one, so no
// JSON escaping stands between the scanner and its strings.
//
// A hit is an *EmbeddedKeyError naming the section's kind and its name, the
// name redacted when it holds key material itself; never a value.
func finalKeyGuard(sc *keyScanner, p *Payload) error {
	look := func(place string, v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return errors.New(place + " has no JSON form, so it cannot be scanned for the master key")
		}
		if sc.contains(b) {
			return &EmbeddedKeyError{Place: place}
		}
		return nil
	}
	name := func(ns, n string) string {
		if ns == "" {
			return red(sc, n)
		}
		return red(sc, ns) + "/" + red(sc, n)
	}
	for _, s := range p.Secrets {
		if err := look("secret "+name(s.Namespace, s.Name), s); err != nil {
			return err
		}
	}
	for _, l := range p.LeftOut {
		if err := look("left-out secret "+name(l.Namespace, l.Name), l); err != nil {
			return err
		}
	}
	for _, section := range []struct {
		place string
		v     any
	}{
		{"the backup pairing", p.Backup},
		{"the installation", p.Installation},
		{"the master key record", p.MasterKey},
		{"the engine version", p.EngineVersion},
		{"the kinds not installed", p.KindsNotInstalled},
	} {
		if err := look(section.place, section.v); err != nil {
			return err
		}
	}
	for _, node := range p.Inventory.Nodes {
		if err := look("inventory node "+name("", node.Name), node); err != nil {
			return err
		}
	}
	for _, w := range p.Inventory.Workloads {
		if err := look("inventory workload "+name(w.Namespace, w.Name), w); err != nil {
			return err
		}
	}
	for _, a := range p.Inventory.Applications {
		if err := look("inventory application "+name(a.Namespace, a.Name), a); err != nil {
			return err
		}
	}
	for _, o := range p.Objects {
		place := objectPlace(red(sc, o.Kind), red(sc, o.Namespace), red(sc, o.Name))
		hit, err := sc.containsTree(o, 1)
		if err != nil {
			// errTreeTooDeep or errTreeNoJSON, both fixed texts.
			return fmt.Errorf("%s cannot be scanned for the master key: %w", place, err)
		}
		if hit {
			return &EmbeddedKeyError{Place: place}
		}
	}
	return nil
}

// readRetryDelays are the pauses before a read that failed in a way that can
// pass is asked again: twice, after 5 and then 15 seconds.
var readRetryDelays = []time.Duration{5 * time.Second, 15 * time.Second}

// retryingReads is the night's API with every GET that failed in a way that
// can pass (no answer at all, a 429 or a 5xx) asked again, after
// readRetryDelays. One bad answer from the API server would otherwise end the
// night (the Cluster or the schedule list read before the wait, the ObjectStore
// after it, any read of the cluster), and the owner's alert would fire for a
// blip the next night does not repeat. A 4xx other than 429 is the server's
// considered answer (a 403 is a grant, a 404 a kind or an object that is not
// there) and is returned at once; so is a context that ended. Writes are never
// retried here: the status write handles its own conflicts, and a create is not
// safe to repeat blindly. The wait polls through failures of its own, so a
// poll's read retrying first only makes each poll surer.
type retryingReads struct {
	api   API
	sleep func(context.Context, time.Duration) error
}

func (r retryingReads) Do(ctx context.Context, method, path, contentType string, body []byte) ([]byte, error) {
	b, err := r.api.Do(ctx, method, path, contentType, body)
	if method != http.MethodGet {
		return b, err
	}
	for _, d := range readRetryDelays {
		if err == nil || !mayPass(err) || ctx.Err() != nil {
			return b, err
		}
		if r.sleep(ctx, d) != nil {
			return b, err
		}
		b, err = r.api.Do(ctx, method, path, contentType, body)
	}
	return b, err
}

// mayPass says whether a failed request may succeed when asked again: no
// answer at all (refused, reset, timed out), a 429, or a 5xx.
func mayPass(err error) bool {
	code := statusCode(err)
	return code == 0 || code == http.StatusTooManyRequests || code >= 500
}
