package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/znasllc-io/memql/component/deploycontrol"
	"github.com/znasllc-io/memql/component/recoverybundle"
)

// `memql recovery-bundle` -- the recovery bundle's verbs: `seal`, the nightly
// run of deploy/k8s/components/recovery-bundle's CronJob; `open`, which turns a
// bundle and the master key into the files a restore applies and its
// checklist; `check`, which compares a rebuilt cluster's Secrets with the
// digests open wrote; and `key-fingerprint`, which checks an offline copy of
// the master key against the fingerprint the night reports. What a bundle holds, how it
// is sealed and opened and how a night runs: component/recoverybundle; the
// design record is docs/superpowers/specs/2026-11-25-recovery-bundle-design.md.
//
// AVAILABLE ON EVERY NODE BINARY, with no build tag and no database, mesh or
// node boot, for the reason pipeline-deadline-priority and dsl-fetch are: it
// needs nothing a node boots. The CronJob runs the engine image an installation
// already pins, and the restore verbs must run from any public image (design
// record section 7: `docker run ... memql-bff:<version> recovery-bundle open`).
//
// OUTPUT IS THE CAPABILITY-SCRIPT CONVENTION: exactly one JSON line on stdout
// for every run (help aside), human lines on stderr, exit 0 ok, 2 bad flag, 3
// refused, 4 prerequisite missing, 5 the operation failed (check adds exit 1,
// a comparison that ran and did not pass). No line quotes a
// flag's value: a master key pasted into the wrong flag would otherwise reach
// the job's log, so every refusal names the flag instead. For the same reason
// no flag ever carries a key: `seal` reads the master key through the
// Kubernetes API, `open` and `key-fingerprint` read it from a file or stdin,
// and `check` needs none.

// keyFileLimit bounds what open and key-fingerprint read as a key: a key file
// is 64 hex characters and a line ending, so anything longer is not one.
const keyFileLimit = 4 << 10

// refusedFlagBudget bounds the status write of a seal its flags stopped.
const refusedFlagBudget = 30 * time.Second

// newAPIFunc builds the client for the Kubernetes API the job runs under. It is
// a parameter so that no test can reach the cluster a test binary may itself
// run in: a CI step in a pod has a ServiceAccount, and a refused flag writes
// the status record.
type newAPIFunc func() (recoverybundle.API, error)

// inClusterAPI is the production newAPIFunc: the pod's own ServiceAccount.
func inClusterAPI() (recoverybundle.API, error) {
	api, err := deploycontrol.NewClusterAPI()
	if err != nil {
		return nil, err
	}
	return api, nil
}

func runRecoveryBundleSubcommand(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runRecoveryBundle(ctx, args, os.Stdin, os.Stdout, os.Stderr, os.Getenv, inClusterAPI)
}

// runRecoveryBundle is the subcommand with its streams, environment and API
// client as parameters.
func runRecoveryBundle(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, env func(string) string, newAPI newAPIFunc) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "recovery-bundle: no verb; the verbs are seal, open, check and key-fingerprint")
		printRecoveryBundleUsage(stderr)
		return writeVerbRefusal(stdout, "no verb")
	}
	switch args[0] {
	case "seal":
		return runRecoveryBundleSeal(ctx, args[1:], stdout, stderr, env, newAPI)
	case "open":
		return runRecoveryBundleOpen(args[1:], stdin, stdout, stderr)
	case "check":
		return runRecoveryBundleCheck(ctx, args[1:], stdout, stderr, newAPI)
	case "key-fingerprint":
		return runRecoveryBundleKeyFingerprint(args[1:], stdin, stdout, stderr)
	case "-h", "--help", "help":
		printRecoveryBundleUsage(stderr)
		return 0
	}
	// The verb is not quoted: it is whatever was typed first, a key included.
	fmt.Fprintln(stderr, "recovery-bundle: unknown verb; the verbs are seal, open, check and key-fingerprint")
	printRecoveryBundleUsage(stderr)
	return writeVerbRefusal(stdout, "unknown verb")
}

// writeVerbRefusal is the one JSON line of a run with no verb it knows: exit 2.
func writeVerbRefusal(stdout io.Writer, why string) int {
	_ = json.NewEncoder(stdout).Encode(struct {
		OK      bool   `json:"ok"`
		Outcome string `json:"outcome"`
		Error   string `json:"error"`
	}{Outcome: recoverybundle.OutcomeRefused, Error: why})
	return 2
}

func printRecoveryBundleUsage(w io.Writer) {
	fmt.Fprint(w, `usage: memql recovery-bundle <verb> [flags]

The recovery bundle is a nightly sealed copy of an installation's Secrets and
restore configuration, written beside its database backups. Only the master
key (MEMQL_MASTER_KEY) opens it, and the master key itself is never in one.

Verbs:
  seal              the nightly run: wait for the night's backup, read the
                    cluster, seal, write, prove, prune, copy off-site weekly,
                    and record the night in ConfigMap memql-recovery-bundle-status
  open              open a bundle with the master key into apply-ready files
                    and a restore checklist, RESTORE.md
  check             compare a rebuilt cluster's Secrets with the digests open
                    wrote into manifest.json, by name only (run in the cluster)
  key-fingerprint   print a master key's fingerprint, to check an offline copy
                    against the one the night reports

Run "memql recovery-bundle <verb> --help" for a verb's flags.
`)
}

func printRecoveryBundleSealUsage(w io.Writer) {
	fmt.Fprintf(w, `usage: memql recovery-bundle seal [flags]

One night: waits for the night's database backup (reading no Secret until it
ends), reads the captured namespaces' Secrets and restore objects, seals them
under the master key, writes the bundle beside the backups, reads it back and
opens it, deletes bundles past retention, copies the newest off-site once a
week when configured, and records the night. Prints one JSON line.

Flags:
  --namespace=<name>                the installation's namespace (default $POD_NAMESPACE)
  --namespaces=<a,b,...>            namespaces whose Secrets and objects are captured,
                                    the installation's first (default --namespace)
  --cluster=<name>                  the database Cluster whose backup the bundle pairs
                                    with (default %s)
  --container=<name>                the blob container bundles go to (default %s)
  --master-key=<ns>/<secret>/<key>  where the master key is kept, read through the API
                                    (default <namespace>/%s/%s)
  --exclude=<namespace>/<glob>      leave out the Secrets whose name matches; repeatable
  --offsite-secret=<name>           the Secret holding the weekly off-site copy's settings
                                    (none: no copy)
  --expect-key-fingerprint=<hex>    the fingerprint of the master key the owner holds
                                    offline, 16 hex (key-fingerprint prints it)
  --retention=<n><d|w|m>            how long bundles are kept (default the ObjectStore's
                                    spec.retentionPolicy)
  --wait=<duration>                 how long to wait for the night's backup (default 2h)
  --engine-version=<version>        recorded in the bundle (default this binary's)

A flag given an empty value is refused: leave a flag out to take its default.
No flag takes a key, and one holding a key's form is refused unprinted.

The run ends itself 20 minutes after the wait, so the CronJob's
activeDeadlineSeconds must allow --wait plus 20 minutes and the status write.

Exit codes:
  0  sealed, written and proven
  2  bad flags (recorded in the status as bad-flag:<flag> where its namespace is valid)
  3  refused: the master key inside a value, an unsupported backend, a payload over 64 MiB
  4  prerequisite missing: a permission, the ObjectStore, the master key, the container
  5  the operation failed: a write, the read-back or the open
`, recoverybundle.DefaultCluster, recoverybundle.DefaultContainer,
		recoverybundle.DefaultMasterKeySecret, recoverybundle.DefaultMasterKeyKey)
}

func printRecoveryBundleKeyFingerprintUsage(w io.Writer) {
	fmt.Fprint(w, `usage: memql recovery-bundle key-fingerprint --key-file=<path|->

Prints {"keyFingerprint":"<16 hex>"}: the fingerprint a bundle's header names
and the night records, for checking an offline copy of the master key. The key
is read from a file, or from stdin with --key-file=-, never from a flag, which
would land in shell history and the process list.

Exit codes:
  0  printed
  2  bad flags, or the input is not a master key (64 hex characters)
  4  the key file cannot be read
`)
}

// sealFlagError is a refused seal flag. flag is the flag's name, for the
// bad-flag issue; namespace is --namespace as parsed (POD_NAMESPACE when it was
// not given), the first place the refusal is recorded, which
// recoverybundle.RecordRefusedFlag judges before using. The text names the
// flag and never a value.
type sealFlagError struct {
	flag, namespace string
	err             error
}

func (e *sealFlagError) Error() string { return e.err.Error() }
func (e *sealFlagError) Unwrap() error { return e.err }

// flagParseError rewords an error of the flag package, which quotes what was
// typed: a malformed argument whole ("bad flag syntax: --=<anything>"), an
// unknown flag by its name. A name is kept when it has a flag name's shape
// (recoverybundle.SafeFlagName), which is what makes a misspelt flag findable;
// anything else is dropped. It returns the name the bad-flag issue uses.
func flagParseError(err error) (string, error) {
	msg := err.Error()
	for _, prefix := range []string{"flag provided but not defined: -", "flag needs an argument: -"} {
		if name, ok := strings.CutPrefix(msg, prefix); ok {
			if safe := recoverybundle.SafeFlagName(name); safe == name {
				return safe, errors.New(msg)
			}
			return recoverybundle.UnknownFlag, errors.New(strings.TrimSuffix(prefix, ": -") + " (a name no flag has)")
		}
	}
	return recoverybundle.UnknownFlag, errors.New("a flag is malformed")
}

// stringList collects a repeatable flag.
type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ",") }
func (l *stringList) Set(v string) error {
	*l = append(*l, v)
	return nil
}

// parseSealFlags reads seal's flags into options, the defaults filled and every
// option checked (recoverybundle.SealOptions.Validate), so a typo is exit 2
// before the night touches anything. --help returns flag.ErrHelp; every other
// error is a *sealFlagError naming the flag, and none quotes a value. Every
// flag is a string, parsed here, because the flag package's own message for a
// value it cannot parse quotes that value.
func parseSealFlags(args []string, env func(string) string) (recoverybundle.SealOptions, error) {
	fs := flag.NewFlagSet("recovery-bundle seal", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	namespace := fs.String("namespace", env("POD_NAMESPACE"), "")
	namespaces := fs.String("namespaces", "", "")
	cluster := fs.String("cluster", recoverybundle.DefaultCluster, "")
	container := fs.String("container", recoverybundle.DefaultContainer, "")
	masterKey := fs.String("master-key", "", "")
	var exclude stringList
	fs.Var(&exclude, "exclude", "")
	offsite := fs.String("offsite-secret", "", "")
	expect := fs.String("expect-key-fingerprint", "", "")
	retention := fs.String("retention", "", "")
	wait := fs.String("wait", "2h", "")
	engineVersion := fs.String("engine-version", resolveVersionFn(), "")
	refuse := func(flagName string, err error) (recoverybundle.SealOptions, error) {
		return recoverybundle.SealOptions{}, &sealFlagError{flag: flagName, namespace: *namespace, err: err}
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return recoverybundle.SealOptions{}, err
		}
		name, reworded := flagParseError(err)
		return refuse(name, reworded)
	}
	if fs.NArg() != 0 {
		return refuse(recoverybundle.ArgumentsFlag, errors.New("seal takes flags only, no arguments"))
	}
	// A flag GIVEN an empty value is refused, never read as left out: a
	// template that rendered nothing (--namespaces=$EXTRA, --cluster=$DB) would
	// otherwise fail open, capturing less than the installation meant or
	// running on a default nobody chose. fs.Visit sees only the flags given.
	empty := ""
	fs.Visit(func(f *flag.Flag) {
		if empty == "" && f.Name != "exclude" && strings.TrimSpace(f.Value.String()) == "" {
			empty = f.Name
		}
	})
	if empty == "" && slices.ContainsFunc(exclude, func(e string) bool { return strings.TrimSpace(e) == "" }) {
		empty = "exclude"
	}
	if empty != "" {
		return refuse(empty, fmt.Errorf("--%s is set to an empty value; leave the flag out to take its default", empty))
	}
	opts := recoverybundle.SealOptions{
		Namespace:            *namespace,
		Cluster:              *cluster,
		Container:            *container,
		OffsiteSecret:        *offsite,
		ExpectKeyFingerprint: *expect,
		Retention:            *retention,
		Exclude:              exclude,
		EngineVersion:        *engineVersion,
	}
	if opts.Namespace == "" {
		return refuse("namespace", errors.New("no namespace: give --namespace, or run where POD_NAMESPACE is set"))
	}
	opts.Namespaces = []string{opts.Namespace}
	if *namespaces != "" {
		opts.Namespaces = nil
		for i, ns := range strings.Split(*namespaces, ",") {
			if ns = strings.TrimSpace(ns); ns == "" {
				return refuse("namespaces", fmt.Errorf("--namespaces: entry %d is empty", i+1))
			}
			opts.Namespaces = append(opts.Namespaces, ns)
		}
	}
	if *masterKey != "" {
		key, err := recoverybundle.ParseSecretKeyRef(*masterKey)
		if err != nil {
			return refuse("master-key", fmt.Errorf("--master-key: %w", err))
		}
		opts.MasterKey = key
	}
	d, err := time.ParseDuration(*wait)
	if err != nil || d <= 0 {
		return refuse("wait", errors.New("--wait is not a positive duration such as 2h or 90m"))
	}
	opts.Wait = d
	// Validate checks the namespace before the master key reference, which it
	// checks as its default when none was given, so a bad --namespace is
	// refused as itself and not as the reference built from it.
	if err := opts.Validate(); err != nil {
		name := recoverybundle.UnknownFlag
		var fe *recoverybundle.FlagError
		if errors.As(err, &fe) {
			name = fe.Flag
		}
		return refuse(name, err)
	}
	if opts.MasterKey == (recoverybundle.SecretKeyRef{}) {
		opts.MasterKey = recoverybundle.SecretKeyRef{
			Namespace: opts.Namespace, Secret: recoverybundle.DefaultMasterKeySecret, Key: recoverybundle.DefaultMasterKeyKey,
		}
	}
	return opts, nil
}

func runRecoveryBundleSeal(ctx context.Context, args []string, stdout, stderr io.Writer, env func(string) string, newAPI newAPIFunc) int {
	opts, err := parseSealFlags(args, env)
	if errors.Is(err, flag.ErrHelp) {
		printRecoveryBundleSealUsage(stderr)
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "recovery-bundle seal: %s (see --help)\n", err)
		return writeSealEnvelope(stdout, stderr, recordRefusedFlags(ctx, err, stderr, env, newAPI), 2)
	}
	api, err := newAPI()
	if err != nil {
		// Not in a pod: no ServiceAccount, no API server to read or record to.
		msg := "recovery bundle: prerequisite missing: no Kubernetes API in this process (" + err.Error() + ")"
		fmt.Fprintln(stderr, msg)
		return writeSealEnvelope(stdout, stderr, recoverybundle.Envelope{
			Outcome: recoverybundle.OutcomeFailed, Issues: []string{},
			Offsite: recoverybundle.OffsiteResult{State: recoverybundle.OffsiteOff}, Error: msg,
		}, 4)
	}
	logger := slog.New(slog.NewTextHandler(stderr, nil))
	envelope, code := recoverybundle.RunSeal(ctx, recoverybundle.SealDeps{API: api, Logger: logger}, opts)
	return writeSealEnvelope(stdout, stderr, envelope, code)
}

// recordRefusedFlags records a seal its flags stopped and returns its envelope.
// The night is recorded whatever its outcome (design record section 9), here
// as bad-flag:<flag>, the flag's name only, every other field as it was: in
// --namespace when that is a valid namespace, else in $POD_NAMESPACE when that
// is, else nowhere (recoverybundle.RecordRefusedFlag judges both). A record not
// written, an API that cannot be built outside a pod included, is
// status-not-written in the envelope.
func recordRefusedFlags(ctx context.Context, err error, stderr io.Writer, env func(string) string, newAPI newAPIFunc) recoverybundle.Envelope {
	name, namespace := recoverybundle.UnknownFlag, ""
	var fe *sealFlagError
	if errors.As(err, &fe) {
		name, namespace = fe.flag, fe.namespace
	}
	e := recoverybundle.Envelope{
		Outcome: recoverybundle.OutcomeRefused, Issues: []string{recoverybundle.BadFlagIssue(name)},
		Offsite: recoverybundle.OffsiteResult{State: recoverybundle.OffsiteOff}, Error: err.Error(),
	}
	written := false
	if api, aerr := newAPI(); aerr == nil {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refusedFlagBudget)
		defer cancel()
		ok, werr := recoverybundle.RecordRefusedFlag(rctx, api, []string{namespace, env("POD_NAMESPACE")}, name, time.Now())
		if werr != nil {
			fmt.Fprintf(stderr, "recovery-bundle seal: the status record was not written: %s\n", werr)
		}
		written = ok
	}
	if !written {
		e.Issues = append(e.Issues, recoverybundle.IssueStatusNotWritten)
	}
	return e
}

// writeSealEnvelope prints the one JSON line and returns code; a line that
// cannot be written fails a night that had succeeded.
func writeSealEnvelope(stdout, stderr io.Writer, e recoverybundle.Envelope, code int) int {
	if err := json.NewEncoder(stdout).Encode(e); err != nil {
		fmt.Fprintf(stderr, "recovery-bundle seal: writing the envelope: %s\n", err)
		if code == 0 {
			return 5
		}
	}
	return code
}

func runRecoveryBundleKeyFingerprint(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fail := func(code int, message string) int {
		fmt.Fprintf(stderr, "recovery-bundle key-fingerprint: %s\n", message)
		_ = json.NewEncoder(stdout).Encode(map[string]string{"error": message})
		return code
	}
	fs := flag.NewFlagSet("recovery-bundle key-fingerprint", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	keyFile := fs.String("key-file", "", "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printRecoveryBundleKeyFingerprintUsage(stderr)
			return 0
		}
		_, reworded := flagParseError(err)
		return fail(2, reworded.Error())
	}
	if fs.NArg() != 0 {
		return fail(2, "takes flags only, no arguments: the key is read from --key-file, never from the command line")
	}
	if *keyFile == "" {
		return fail(2, "--key-file is required: a file holding the master key, or - for stdin")
	}
	key, err := readKeyFile(*keyFile, stdin)
	switch {
	case errors.Is(err, errKeyFileUnreadable):
		return fail(4, err.Error())
	case err != nil:
		return fail(2, err.Error())
	}
	fingerprint, err := recoverybundle.KeyFingerprintOf(key)
	if err != nil {
		return fail(2, errNotAKey.Error())
	}
	if err := json.NewEncoder(stdout).Encode(map[string]string{"keyFingerprint": fingerprint}); err != nil {
		fmt.Fprintf(stderr, "recovery-bundle key-fingerprint: writing the fingerprint: %s\n", err)
		return 5
	}
	return 0
}

// readKeyFile's two failures. Neither says what was read or how much of it:
// ParseMasterKey's own error names the length, which is not printed either.
var (
	errKeyFileUnreadable = errors.New("the key file cannot be read")
	errNotAKey           = errors.New("the key file does not hold a master key (64 hex characters; surrounding whitespace is allowed)")
)

// readKeyFile reads a master key from path, or from stdin when path is "-",
// at most keyFileLimit bytes, and checks its form. The key is returned as
// read, surrounding whitespace included: every function that takes it trims.
func readKeyFile(path string, stdin io.Reader) (string, error) {
	in := stdin
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return "", errKeyFileUnreadable
		}
		defer func() { _ = f.Close() }()
		in = f
	}
	raw, err := io.ReadAll(io.LimitReader(in, keyFileLimit+1))
	if err != nil {
		return "", errKeyFileUnreadable
	}
	if len(raw) > keyFileLimit {
		return "", errNotAKey
	}
	if _, err := recoverybundle.ParseMasterKey(string(raw)); err != nil {
		return "", errNotAKey
	}
	return string(raw), nil
}

func printRecoveryBundleOpenUsage(w io.Writer) {
	fmt.Fprintf(w, `usage: memql recovery-bundle open --in=<bundle> --key-file=<path|-> --out=<dir> [--target-time=<time>]

Opens a recovery bundle with the master key and writes what a restore applies
into a new directory: RESTORE.md (the restore checklist, filled in with this
bundle's values), manifest.json (every name and digest, no value), secrets/,
objects/, reference/ (kept for reading, never applied) and database/ (a
recovery Cluster with no WAL archiver, and the ObjectStore it reads). Before
decrypting it prints the fingerprint of the key the bundle needs and of the key
given. Prints one JSON line.

From any machine with Docker, with the engine image of this release or a later
one:

  docker run --rm -i --user "$(id -u):$(id -g)" -v "$PWD:/work" \
    <registry>/memql-bff:<version> recovery-bundle open \
    --in=/work/<bundle>.mrb --key-file=/work/master.key --out=/work/restore

Flags:
  --in=<path>            the bundle file
  --key-file=<path|->    a file holding the master key, or - for stdin; never
                         the key itself, which would land in shell history
  --out=<dir>            the directory to write: it must not exist, or must be
                         an empty directory, and its parent must exist; on an
                         encrypted volume, a new directory inside it
                         (--out=/Volumes/Vault/restore), never the mount point
  --target-time=<time>   recover the database to this moment, RFC 3339 with a
                         zone (2026-11-25T02:30:00Z), instead of the latest

The directory holds the installation's Secrets in the clear: keep it on
encrypted storage, and delete it once the restore is done. A failed open writes
nothing; an open killed while writing can leave .<dir>.opening-* beside --out,
which holds Secrets too.

Exit codes:
  0  opened and written
  2  bad flags, or --key-file does not hold a master key
  3  refused: the key is not the one the bundle was sealed with; the bundle is
     damaged, altered, over %d MiB or not a bundle this engine reads; --out is
     not empty or is a mount point; an object does not match the fingerprint
     it was sealed with
  4  prerequisite missing: --key-file or --in cannot be read
  5  the operation failed: the tree cannot be made or written
`, recoverybundle.MaxFileBytes>>20)
}

// openFlags are open's flags as given.
type openFlags struct {
	in, keyFile, out, targetTime string
}

// parseOpenFlags reads open's flags, each a string checked here: the flag
// package's own message for a value it cannot parse quotes the value. --help
// returns flag.ErrHelp; every other error names the flag and quotes nothing.
// A flag given an empty value is refused, as seal refuses one, and a path flag
// holding a whole master key is refused before it is used as a path: that is
// the key pasted where its file belongs. --out is checked by
// recoverybundle.OpenOptions.Validate, which refuses one holding a key's form
// anywhere, because --out is printed.
func parseOpenFlags(args []string) (openFlags, error) {
	fs := flag.NewFlagSet("recovery-bundle open", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var f openFlags
	fs.StringVar(&f.in, "in", "", "")
	fs.StringVar(&f.keyFile, "key-file", "", "")
	fs.StringVar(&f.out, "out", "", "")
	fs.StringVar(&f.targetTime, "target-time", "", "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return openFlags{}, err
		}
		_, reworded := flagParseError(err)
		return openFlags{}, reworded
	}
	if fs.NArg() != 0 {
		return openFlags{}, errors.New("open takes flags only, no arguments: the key is read from --key-file, never from the command line")
	}
	empty := ""
	fs.Visit(func(fl *flag.Flag) {
		if empty == "" && strings.TrimSpace(fl.Value.String()) == "" {
			empty = fl.Name
		}
	})
	if empty != "" {
		return openFlags{}, fmt.Errorf("--%s is set to an empty value: give it one, or leave the flag out", empty)
	}
	for _, p := range []struct{ name, value string }{{"in", f.in}, {"key-file", f.keyFile}} {
		if _, err := recoverybundle.ParseMasterKey(p.value); err == nil {
			return openFlags{}, fmt.Errorf("--%s names a file, and this one has the form of a master key: a key never goes in a flag, so it is refused and not printed", p.name)
		}
	}
	switch {
	case f.in == "":
		return openFlags{}, errors.New("--in is required: the bundle file to open")
	case f.in == "-":
		return openFlags{}, errors.New("--in names the bundle file; stdin (-) is for --key-file")
	case f.keyFile == "":
		return openFlags{}, errors.New("--key-file is required: a file holding the master key, or - for stdin")
	}
	if err := (recoverybundle.OpenOptions{OutDir: f.out, TargetTime: f.targetTime}).Validate(); err != nil {
		return openFlags{}, err
	}
	return f, nil
}

// openEnvelope is open's one JSON line. Out is set only on success, after the
// flags passed (OpenOptions.Validate refuses an --out holding a key's form);
// KeyFingerprint is the bundle's, once its header has been read.
type openEnvelope struct {
	OK             bool   `json:"ok"`
	Out            string `json:"out,omitempty"`
	Files          int    `json:"files"`
	KeyFingerprint string `json:"keyFingerprint,omitempty"`
	Withheld       int    `json:"withheld"`
	Error          string `json:"error,omitempty"`
}

// headerFingerprintShape is what a header's keyFingerprint must look like to
// be printed: the header is read before anything has authenticated it.
var headerFingerprintShape = regexp.MustCompile(`^[0-9a-f]{16}$`)

// runRecoveryBundleOpen is the open verb (design record section 7): the flags,
// the key, the bundle within its size limit, both fingerprints printed before
// decrypting (a mismatch is exit 3 naming both, so a restorer holding several
// retired keys knows which one to use), then recoverybundle.OpenToDir.
func runRecoveryBundleOpen(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var e openEnvelope
	fail := func(code int, msg string) int {
		fmt.Fprintf(stderr, "recovery-bundle open: %s\n", msg)
		e.Error = msg
		return writeOpenEnvelope(stdout, stderr, e, code)
	}
	f, err := parseOpenFlags(args)
	if errors.Is(err, flag.ErrHelp) {
		printRecoveryBundleOpenUsage(stderr)
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "recovery-bundle open: %s (see --help)\n", err)
		e.Error = err.Error()
		return writeOpenEnvelope(stdout, stderr, e, 2)
	}

	// A file that cannot be read is a prerequisite missing (exit 4), as in
	// key-fingerprint: the person's input is not there, not an operation that
	// failed.
	key, err := readKeyFile(f.keyFile, stdin)
	switch {
	case errors.Is(err, errKeyFileUnreadable):
		return fail(4, "--key-file: "+err.Error())
	case err != nil:
		return fail(2, "--key-file: "+err.Error())
	}
	file, code, msg := readBundleFile(f.in)
	if code != 0 {
		return fail(code, msg)
	}
	header, err := recoverybundle.ReadHeader(file)
	if err != nil {
		return fail(3, err.Error()+"; nothing was written")
	}
	if !headerFingerprintShape.MatchString(header.KeyFingerprint) {
		return fail(3, "the bundle's header names no key fingerprint of 16 hex characters, so it is not a bundle this engine opens; nothing was written")
	}
	e.KeyFingerprint = header.KeyFingerprint
	given, err := recoverybundle.KeyFingerprintOf(key)
	if err != nil {
		return fail(2, "--key-file: "+errNotAKey.Error())
	}
	sealedAt := "an unrecorded time"
	if !header.CreatedAt.IsZero() {
		sealedAt = header.CreatedAt.UTC().Format(time.RFC3339)
	}
	fmt.Fprintf(stderr, "recovery-bundle open: the bundle was sealed at %s with the master key whose fingerprint is %s\n", sealedAt, header.KeyFingerprint)
	fmt.Fprintf(stderr, "recovery-bundle open: the key in --key-file has fingerprint %s\n", given)
	if given != header.KeyFingerprint {
		return fail(3, "the key in --key-file has fingerprint "+given+", and this bundle was sealed with the key whose fingerprint is "+
			header.KeyFingerprint+": open it with that key (`memql recovery-bundle key-fingerprint --key-file=<file>` prints a key's fingerprint); nothing was written")
	}

	out := filepath.Clean(f.out)
	report, err := recoverybundle.OpenToDir(file, key, recoverybundle.OpenOptions{OutDir: out, TargetTime: f.targetTime})
	if err != nil {
		return fail(openExitCode(err), err.Error()+"; nothing was written")
	}
	e.OK, e.Out, e.Files, e.Withheld = true, out, report.Files, report.Withheld
	fmt.Fprintf(stderr, "recovery-bundle open: wrote %d files to %s; the master key is written back into %d withheld place(s)\n", report.Files, out, report.Withheld)
	fmt.Fprintf(stderr, "recovery-bundle open: %s holds the installation's Secrets in the clear: keep it on encrypted storage, and delete it once the restore is done\n", out)
	fmt.Fprintf(stderr, "recovery-bundle open: next, follow %s\n", filepath.Join(out, "RESTORE.md"))
	return writeOpenEnvelope(stdout, stderr, e, 0)
}

// readBundleFile reads --in within MaxFileBytes, refusing a larger file
// before reading it when its size is known (a regular file) and while reading
// it otherwise, so the 128 MiB limit holds before anything is decrypted. It
// returns the exit code and message of a failure, or 0: 4 for a file that
// cannot be read (a prerequisite, as for --key-file), 3 for one too large.
func readBundleFile(path string) ([]byte, int, string) {
	const unreadable = "the bundle file (--in) cannot be read"
	tooLarge := fmt.Sprintf("the bundle file (--in) is over %d MiB, larger than any bundle, so it is refused before it is read further; nothing was written",
		recoverybundle.MaxFileBytes>>20)
	fh, err := os.Open(path)
	if err != nil {
		return nil, 4, unreadable
	}
	defer func() { _ = fh.Close() }()
	if fi, err := fh.Stat(); err == nil && fi.Mode().IsRegular() && fi.Size() > recoverybundle.MaxFileBytes {
		return nil, 3, tooLarge
	}
	file, err := io.ReadAll(io.LimitReader(fh, recoverybundle.MaxFileBytes+1))
	if err != nil {
		return nil, 4, unreadable
	}
	if len(file) > recoverybundle.MaxFileBytes {
		return nil, 3, tooLarge
	}
	return file, 0, ""
}

// openExitCode is the exit code of an OpenToDir error, as the usage lists.
func openExitCode(err error) int {
	var fe *recoverybundle.FlagError
	var re *recoverybundle.RefusedError
	switch {
	case errors.As(err, &fe):
		return 2
	case errors.As(err, &re),
		errors.Is(err, recoverybundle.ErrWrongKey), errors.Is(err, recoverybundle.ErrTampered),
		errors.Is(err, recoverybundle.ErrTooLarge), errors.Is(err, recoverybundle.ErrNotABundle),
		errors.Is(err, recoverybundle.ErrUnsupported):
		return 3
	}
	return 5
}

// writeOpenEnvelope prints the one JSON line and returns code; a line that
// cannot be written fails an open that had succeeded.
func writeOpenEnvelope(stdout, stderr io.Writer, e openEnvelope, code int) int {
	if err := json.NewEncoder(stdout).Encode(e); err != nil {
		fmt.Fprintf(stderr, "recovery-bundle open: writing the JSON line: %s\n", err)
		if code == 0 {
			return 5
		}
	}
	return code
}

// checkBudget bounds one check, so a stuck API server still leaves the Job its
// one JSON line rather than a deadline kill with nothing said.
const checkBudget = 10 * time.Minute

func printRecoveryBundleCheckUsage(w io.Writer) {
	fmt.Fprint(w, `usage: memql recovery-bundle check --manifest=<manifest.json> [--strict]

Compares the Secrets of a rebuilt cluster with the digests open wrote into
manifest.json, Secret by Secret and key by key, and prints whether each
matches, differs or is missing, by name only: no value and no digest is
printed. It reads each Secret the manifest names with one GET, so it runs in
the cluster as a one-off Job whose ServiceAccount may get Secrets in the
captured namespaces, and nothing else. Prints one JSON line,
{"pass":...,"failures":N,"results":[...]}.

Flags:
  --manifest=<path>   the manifest.json open wrote
  --strict            for a restore test, where every Secret was created from
                      the bundle: any captured Secret or key that is missing
                      or different fails, in every class. Without it, for a
                      real rebuild, only a cluster-only one fails: a
                      certificate may be re-issued and Key Vault may hold a
                      newer value. Keys the bundle does not have pass in both.

Exit codes:
  0  every compared Secret passes
  1  the comparison ran and did not pass
  2  bad flags
  3  --manifest is not a manifest this engine reads
  4  prerequisite missing: --manifest cannot be read, no Kubernetes API, or a
     Secret cannot be read (403)
  5  the comparison could not finish: the API server failed to answer
`)
}

// checkEnvelope is check's one JSON line: the report, or a failure with its
// reason and pass false.
type checkEnvelope struct {
	recoverybundle.CheckReport
	Error string `json:"error,omitempty"`
}

// runRecoveryBundleCheck is the check verb (design record section 7): the
// flags, the manifest, the API the Job runs under, then recoverybundle.Check.
// stderr says, for each result that fails, which Secret and key and how, so a
// Job's log reads as a list; it never prints a value or a digest.
func runRecoveryBundleCheck(ctx context.Context, args []string, stdout, stderr io.Writer, newAPI newAPIFunc) int {
	fail := func(code int, msg string) int {
		fmt.Fprintf(stderr, "recovery-bundle check: %s\n", msg)
		return writeCheckEnvelope(stdout, stderr, checkEnvelope{
			CheckReport: recoverybundle.CheckReport{Results: []recoverybundle.CheckResult{}}, Error: msg,
		}, code)
	}
	manifestPath, strict, err := parseCheckFlags(args)
	if errors.Is(err, flag.ErrHelp) {
		printRecoveryBundleCheckUsage(stderr)
		return 0
	}
	if err != nil {
		return fail(2, err.Error()+" (see --help)")
	}
	data, err := readManifestFile(manifestPath)
	if err != nil {
		return fail(4, err.Error())
	}
	m, err := recoverybundle.ReadManifest(data)
	if err != nil {
		return fail(3, err.Error())
	}
	api, err := newAPI()
	if err != nil {
		// check reads the cluster it runs in; outside a pod there is none.
		return fail(4, "prerequisite missing: no Kubernetes API in this process ("+err.Error()+"); run check as a Job in the rebuilt cluster")
	}
	cctx, cancel := context.WithTimeout(ctx, checkBudget)
	defer cancel()
	report, err := recoverybundle.Check(cctx, api, m, strict)
	if err != nil {
		var pe *recoverybundle.PrerequisiteError
		if errors.As(err, &pe) {
			return fail(4, err.Error())
		}
		return fail(5, err.Error())
	}
	mode := "default (a real rebuild: only cluster-only Secrets must match)"
	if strict {
		mode = "strict (every captured Secret must match)"
	}
	fmt.Fprintf(stderr, "recovery-bundle check: %d result(s) for %d Secret(s), mode %s\n", len(report.Results), len(m.Secrets), mode)
	for _, r := range report.Results {
		if r.State == recoverybundle.CheckMatch {
			continue
		}
		verdict := "reported, passes"
		if r.Fails {
			verdict = "FAILS"
		}
		key := r.Key
		if key == "" {
			key = "(the Secret)"
		}
		fmt.Fprintf(stderr, "recovery-bundle check: %s/%s %s: %s (%s, %s)\n", r.Namespace, r.Secret, key, r.State, r.Class, verdict)
	}
	code := 0
	if !report.Pass {
		code = 1
		fmt.Fprintf(stderr, "recovery-bundle check: FAILED: %d result(s) fail\n", report.Failures)
	} else {
		fmt.Fprintln(stderr, "recovery-bundle check: PASSED")
	}
	return writeCheckEnvelope(stdout, stderr, checkEnvelope{CheckReport: report}, code)
}

// parseCheckFlags reads check's flags. Like open's, a path flag given an empty
// value or holding a whole master key is refused unprinted, and the flag
// package's own messages, which quote what was typed, are reworded.
func parseCheckFlags(args []string) (manifest string, strict bool, err error) {
	fs := flag.NewFlagSet("recovery-bundle check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&manifest, "manifest", "", "")
	fs.BoolVar(&strict, "strict", false, "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return "", false, err
		}
		_, reworded := flagParseError(err)
		return "", false, reworded
	}
	if fs.NArg() != 0 {
		return "", false, errors.New("check takes flags only, no arguments")
	}
	set := false
	fs.Visit(func(fl *flag.Flag) { set = set || fl.Name == "manifest" })
	switch {
	case set && strings.TrimSpace(manifest) == "":
		return "", false, errors.New("--manifest is set to an empty value: give it the manifest.json open wrote")
	case manifest == "":
		return "", false, errors.New("--manifest is required: the manifest.json open wrote")
	}
	if _, err := recoverybundle.ParseMasterKey(manifest); err == nil {
		return "", false, errors.New("--manifest names a file, and this one has the form of a master key: a key never goes in a flag, so it is refused and not printed")
	}
	return manifest, strict, nil
}

// readManifestFile reads --manifest within the payload's own limit: a
// manifest holds less than the payload it was made from.
func readManifestFile(path string) ([]byte, error) {
	unreadable := errors.New("the manifest (--manifest) cannot be read")
	fh, err := os.Open(path)
	if err != nil {
		return nil, unreadable
	}
	defer func() { _ = fh.Close() }()
	data, err := io.ReadAll(io.LimitReader(fh, recoverybundle.MaxPayloadBytes+1))
	if err != nil {
		return nil, unreadable
	}
	if len(data) > recoverybundle.MaxPayloadBytes {
		return nil, fmt.Errorf("the manifest (--manifest) is over %d MiB, larger than any manifest open writes", recoverybundle.MaxPayloadBytes>>20)
	}
	return data, nil
}

// writeCheckEnvelope prints the one JSON line and returns code; a line that
// cannot be written fails a check that had passed.
func writeCheckEnvelope(stdout, stderr io.Writer, e checkEnvelope, code int) int {
	if err := json.NewEncoder(stdout).Encode(e); err != nil {
		fmt.Fprintf(stderr, "recovery-bundle check: writing the JSON line: %s\n", err)
		if code == 0 {
			return 5
		}
	}
	return code
}
