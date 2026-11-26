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
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/znasllc-io/memql/component/deploycontrol"
	"github.com/znasllc-io/memql/component/recoverybundle"
)

// `memql recovery-bundle` -- the recovery bundle's verbs: `seal`, the nightly
// run of deploy/k8s/components/recovery-bundle's CronJob, and `key-fingerprint`,
// which checks an offline copy of the master key against the fingerprint the
// night reports. What a bundle holds, how it is sealed and how a night runs:
// component/recoverybundle; the design record is
// docs/superpowers/specs/2026-11-25-recovery-bundle-design.md.
//
// AVAILABLE ON EVERY NODE BINARY, with no build tag and no database, mesh or
// node boot, for the reason pipeline-deadline-priority and dsl-fetch are: it
// needs nothing a node boots. The CronJob runs the engine image an installation
// already pins, and the restore verbs must run from any public image.
//
// OUTPUT IS THE CAPABILITY-SCRIPT CONVENTION: exactly one JSON line on stdout
// for every run (help aside), human lines on stderr, exit 0 ok, 2 bad flag, 3
// refused, 4 prerequisite missing, 5 the operation failed. No line quotes a
// flag's value: a master key pasted into the wrong flag would otherwise reach
// the job's log, so every refusal names the flag instead. For the same reason
// no flag ever carries a key: `seal` reads the master key through the
// Kubernetes API, and `key-fingerprint` reads it from a file or stdin.

// keyFileLimit bounds what key-fingerprint reads: a key file is 64 hex
// characters and a line ending, so anything longer is not one.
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
		fmt.Fprintln(stderr, "recovery-bundle: no verb; the verbs are seal and key-fingerprint")
		printRecoveryBundleUsage(stderr)
		return writeVerbRefusal(stdout, "no verb")
	}
	switch args[0] {
	case "seal":
		return runRecoveryBundleSeal(ctx, args[1:], stdout, stderr, env, newAPI)
	case "key-fingerprint":
		return runRecoveryBundleKeyFingerprint(args[1:], stdin, stdout, stderr)
	case "-h", "--help", "help":
		printRecoveryBundleUsage(stderr)
		return 0
	}
	// The verb is not quoted: it is whatever was typed first, a key included.
	fmt.Fprintln(stderr, "recovery-bundle: unknown verb; the verbs are seal and key-fingerprint")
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
	in := stdin
	if *keyFile != "-" {
		f, err := os.Open(*keyFile)
		if err != nil {
			return fail(4, "the key file cannot be read")
		}
		defer func() { _ = f.Close() }()
		in = f
	}
	raw, err := io.ReadAll(io.LimitReader(in, keyFileLimit+1))
	if err != nil {
		return fail(4, "the key file cannot be read")
	}
	// Neither message says what was read or how much of it: ParseMasterKey's
	// own error names the length, which is not printed either.
	const notAKey = "the key file does not hold a master key (64 hex characters; surrounding whitespace is allowed)"
	if len(raw) > keyFileLimit {
		return fail(2, notAKey)
	}
	fingerprint, err := recoverybundle.KeyFingerprintOf(string(raw))
	if err != nil {
		return fail(2, notAKey)
	}
	if err := json.NewEncoder(stdout).Encode(map[string]string{"keyFingerprint": fingerprint}); err != nil {
		fmt.Fprintf(stderr, "recovery-bundle key-fingerprint: writing the fingerprint: %s\n", err)
		return 5
	}
	return 0
}
