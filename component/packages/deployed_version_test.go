package packages

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/memql"
)

// The source's deployed version is decided from what its apps serve
// (deployed_version.go; design record
// docs/superpowers/specs/2026-12-06-promoted-candidate-deployed-version-design.md).
// These cases are the rule, one clause each; deployed_version_db_test.go runs a
// promotion and a rollback over real rows on two replicas.

func versionRun(id, status, version, startedAt string, outcomes ...map[string]any) map[string]any {
	deployables := make([]any, 0, len(outcomes))
	for _, o := range outcomes {
		deployables = append(deployables, o)
	}
	return map[string]any{
		"id":            "v1:platform:packageDeployment:" + id,
		"status":        status,
		"sourceVersion": version,
		"startedAt":     startedAt,
		"deployables":   deployables,
	}
}

func servedOutcome(app, ref string) map[string]any {
	return map[string]any{"name": app, "siteId": "v1:platform:site:" + app, "bundleRef": ref}
}

func candidateOutcome(app, ref string) map[string]any {
	return map[string]any{"name": app, "siteId": "v1:platform:site:" + app, "candidateRef": ref}
}

func versionSite(app, bundleRef string) map[string]any {
	return map[string]any{"id": "v1:platform:site:" + app, "packageId": "v1:platform:package:abc", "bundleRef": bundleRef}
}

func versionPackage(deployed, known string) map[string]any {
	return map[string]any{
		"id":                 "v1:platform:package:abc",
		"status":             "active",
		"deployedVersion":    deployed,
		"latestKnownVersion": known,
		"createdAt":          "2026-12-06T10:00:00.000001Z",
	}
}

func withBaseline(run map[string]any, baseline string) map[string]any {
	run["report"] = map[string]any{"upstreamBaseline": baseline}
	return run
}

const (
	day1 = "2026-12-01T10:00:00Z"
	day2 = "2026-12-02T10:00:00Z"
	day3 = "2026-12-03T10:00:00Z"
)

func TestTheDeployedVersionIsTheNewestDeployWhoseAppsAreAllLive(t *testing.T) {
	cases := []struct {
		name       string
		pkg        map[string]any
		runs       []map[string]any
		sites      []map[string]any
		found      bool
		version    string
		update     bool
		deployment string
	}{
		{
			name: "a serving deploy whose app serves it",
			pkg:  versionPackage("v1", "v2"),
			runs: []map[string]any{
				versionRun("r2", StatusSucceeded, "v2", day2, servedOutcome("web", "b2")),
				versionRun("r1", StatusSucceeded, "v1", day1, servedOutcome("web", "b1")),
			},
			sites: []map[string]any{versionSite("web", "b2")},
			found: true, version: "v2", deployment: "r2",
		},
		{
			name: "a candidate nobody promoted leaves the deploy before it",
			pkg:  versionPackage("v1", "v2"),
			runs: []map[string]any{
				versionRun("r2", StatusSucceeded, "v2", day2, candidateOutcome("web", "b2")),
				versionRun("r1", StatusSucceeded, "v1", day1, servedOutcome("web", "b1")),
			},
			sites: []map[string]any{versionSite("web", "b1")},
			found: true, version: "v1", update: true, deployment: "r1",
		},
		{
			name: "a promoted candidate of the newest version is current",
			pkg:  versionPackage("v1", "v2"),
			runs: []map[string]any{
				versionRun("r2", StatusSucceeded, "v2", day2, candidateOutcome("web", "b2")),
				versionRun("r1", StatusSucceeded, "v1", day1, servedOutcome("web", "b1")),
			},
			sites: []map[string]any{versionSite("web", "b2")},
			found: true, version: "v2", deployment: "r2",
		},
		{
			name: "a two-app deploy waits for its last app",
			pkg:  versionPackage("v1", "v2"),
			runs: []map[string]any{
				versionRun("r2", StatusSucceeded, "v2", day2, candidateOutcome("web", "b2w"), candidateOutcome("api", "b2a")),
				versionRun("r1", StatusSucceeded, "v1", day1, servedOutcome("web", "b1w"), servedOutcome("api", "b1a")),
			},
			sites: []map[string]any{versionSite("web", "b2w"), versionSite("api", "b1a")},
			found: true, version: "v1", update: true, deployment: "r1",
		},
		{
			name: "a two-app deploy is current once both are promoted",
			pkg:  versionPackage("v1", "v2"),
			runs: []map[string]any{
				versionRun("r2", StatusSucceeded, "v2", day2, candidateOutcome("web", "b2w"), candidateOutcome("api", "b2a")),
				versionRun("r1", StatusSucceeded, "v1", day1, servedOutcome("web", "b1w"), servedOutcome("api", "b1a")),
			},
			sites: []map[string]any{versionSite("web", "b2w"), versionSite("api", "b2a")},
			found: true, version: "v2", deployment: "r2",
		},
		{
			name: "an app a newer run moved on does not undo the older deploy",
			pkg:  versionPackage("v2", "v3"),
			runs: []map[string]any{
				versionRun("r3", StatusFailed, "v3", day3, servedOutcome("web", "b3")),
				versionRun("r2", StatusSucceeded, "v2", day2, servedOutcome("web", "b2"), servedOutcome("api", "b2a")),
			},
			sites: []map[string]any{versionSite("web", "b3"), versionSite("api", "b2a")},
			found: true, version: "v2", update: true, deployment: "r2",
		},
		{
			name: "a rollback moves the version back and the update shows again",
			pkg:  versionPackage("v2", "v2"),
			runs: []map[string]any{
				versionRun("r2", StatusSucceeded, "v2", day2, servedOutcome("web", "b2")),
				versionRun("r1", StatusSucceeded, "v1", day1, servedOutcome("web", "b1")),
			},
			sites: []map[string]any{versionSite("web", "b1")},
			found: true, version: "v1", update: true, deployment: "r1",
		},
		{
			name: "a deploy that published no app is live once it succeeded",
			pkg:  versionPackage("v1", ""),
			runs: []map[string]any{
				versionRun("r2", StatusSucceeded, "v2", day2),
				versionRun("r1", StatusSucceeded, "v1", day1, servedOutcome("web", "b1")),
			},
			sites: []map[string]any{versionSite("web", "b1")},
			found: true, version: "v2", deployment: "r2",
		},
		{
			name: "an app no longer in the source is ignored",
			pkg:  versionPackage("v1", ""),
			runs: []map[string]any{
				versionRun("r2", StatusSucceeded, "v2", day2, servedOutcome("gone", "b2")),
				versionRun("r1", StatusSucceeded, "v1", day1, servedOutcome("web", "b1")),
			},
			sites: []map[string]any{versionSite("web", "b1")},
			found: true, version: "v2", deployment: "r2",
		},
		{
			name: "only a succeeded run names the version",
			pkg:  versionPackage("v1", ""),
			runs: []map[string]any{
				versionRun("r4", StatusCancelled, "v4", "2026-12-04T10:00:00Z"),
				versionRun("r3", StatusRefused, "v3", day3),
				versionRun("r2", StatusFailed, "v2", day2),
				versionRun("r1", StatusSucceeded, "v1", day1),
			},
			found: true, version: "v1", deployment: "r1",
		},
		{
			name: "the observation the deploy's fetch recorded is not an update",
			pkg:  versionPackage("v0", "older-polled-head"),
			runs: []map[string]any{
				withBaseline(versionRun("r1", StatusSucceeded, "v1", day1), "older-polled-head"),
			},
			found: true, version: "v1", deployment: "r1",
		},
		{
			name: "a version noticed after the deploy's fetch is an update",
			pkg:  versionPackage("v0", "newer-head"),
			runs: []map[string]any{
				withBaseline(versionRun("r1", StatusSucceeded, "v1", day1), "older-polled-head"),
			},
			found: true, version: "v1", update: true, deployment: "r1",
		},
		{
			name: "a deploy that recorded no baseline reads conservatively",
			pkg:  versionPackage("v0", "older-polled-head"),
			runs: []map[string]any{
				versionRun("r1", StatusSucceeded, "v1", day1),
			},
			found: true, version: "v1", update: true, deployment: "r1",
		},
		{
			name: "either spelling of a site id is the same site",
			pkg:  versionPackage("v1", ""),
			runs: []map[string]any{
				versionRun("r2", StatusSucceeded, "v2", day2, map[string]any{"name": "web", "siteId": "web", "candidateRef": "b2"}),
				versionRun("r1", StatusSucceeded, "v1", day1, servedOutcome("web", "b1")),
			},
			sites: []map[string]any{versionSite("web", "b1")},
			found: true, version: "v1", deployment: "r1",
		},
		{
			name: "runs are ordered by when they started, not as listed",
			pkg:  versionPackage("v1", ""),
			runs: []map[string]any{
				versionRun("r1", StatusSucceeded, "v1", day1, servedOutcome("web", "b1")),
				versionRun("r2", StatusSucceeded, "v2", day2, servedOutcome("web", "b2")),
			},
			sites: []map[string]any{versionSite("web", "b2")},
			found: true, version: "v2", deployment: "r2",
		},
		{
			// The run has written its sites and not yet its outcomes, so the
			// site serves a version no recorded run published, and without the
			// hold r1 (published nothing) would win over r2: an older version.
			name: "a run in its publish stage holds every decision",
			pkg:  versionPackage("v2", ""),
			runs: []map[string]any{
				versionRun("r3", StatusPublishing, "v3", day3),
				versionRun("r2", StatusSucceeded, "v2", day2, servedOutcome("web", "b2")),
				versionRun("r1", StatusSucceeded, "v1", day1),
			},
			sites: []map[string]any{versionSite("web", "b3")},
			found: false,
		},
		{
			// The stated limit: an upload, or a build older than the window,
			// is no deploy's, so the deploys that published to that app are
			// held back and the newest one that did not touch it decides.
			name: "a version no run published holds back the deploys that published there",
			pkg:  versionPackage("v2", ""),
			runs: []map[string]any{
				versionRun("r2", StatusSucceeded, "v2", day2, servedOutcome("web", "b2")),
				versionRun("r1", StatusSucceeded, "v1", day1),
			},
			sites: []map[string]any{versionSite("web", "uploaded")},
			found: true, version: "v1", deployment: "r1",
		},
		{
			// Two runs that published the same bytes: the site serving them
			// is the newer run's, so the run between them was moved on.
			name: "the same bundle published twice belongs to its newest publisher",
			pkg:  versionPackage("v1", ""),
			runs: []map[string]any{
				versionRun("r3", StatusSucceeded, "v3", day3, candidateOutcome("web", "bx"), candidateOutcome("api", "b3a")),
				versionRun("r2", StatusSucceeded, "v2", day2, servedOutcome("web", "by"), servedOutcome("api", "b2a")),
				versionRun("r1", StatusSucceeded, "v1", day1, servedOutcome("web", "bx")),
			},
			sites: []map[string]any{versionSite("web", "bx"), versionSite("api", "b2a")},
			found: true, version: "v2", deployment: "r2",
		},
		{
			name: "a succeeded run that recorded no version decides nothing",
			pkg:  versionPackage("v1", ""),
			runs: []map[string]any{
				versionRun("r2", StatusSucceeded, "", day2, servedOutcome("web", "b2")),
				versionRun("r1", StatusSucceeded, "v1", day1, servedOutcome("web", "b1")),
			},
			sites: []map[string]any{versionSite("web", "b2")},
			found: false,
		},
		{
			name:  "a source with no runs decides nothing",
			pkg:   versionPackage("", ""),
			found: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := decideDeployedVersion(tc.pkg, tc.runs, tc.sites)
			if got.Found != tc.found {
				t.Fatalf("found = %v, want %v (%+v)", got.Found, tc.found, got)
			}
			if !tc.found {
				return
			}
			if got.Version != tc.version || got.UpdateAvailable != tc.update {
				t.Fatalf("decided %q with update %v, want %q with update %v", got.Version, got.UpdateAvailable, tc.version, tc.update)
			}
			if want := "v1:platform:packageDeployment:" + tc.deployment; got.DeploymentId != want {
				t.Fatalf("decided from %q, want %q", got.DeploymentId, want)
			}
		})
	}
}

// versionEngine is a recording engine answering the reconcile's three reads.
func versionEngine(pkg map[string]any, runs, sites []map[string]any) *recordingEngine {
	return &recordingEngine{rows: map[string][]map[string]any{
		"query packageById":         {pkg},
		"query packageDeployments(": runs,
		"query sitesForPackage(":    sites,
	}}
}

// THE RECONCILE READS AS THE DEPLOYMENT, FRESH, UNDER THE PACKAGE'S LOCK, AND
// WRITES A CHANGE ONCE. The three halves memql#5431 measured, each asserted: a
// read from this replica's cache, a read under a caller who cannot see every
// run, or a write stamped before the row it read would each decide or record
// the wrong version.
func TestTheReconcileReadsAsTheDeploymentFreshUnderTheLockAndWritesAChangeOnce(t *testing.T) {
	pkg := versionPackage("v1", "v2")
	engine := versionEngine(pkg,
		[]map[string]any{
			versionRun("r2", StatusSucceeded, "v2", day2, candidateOutcome("web", "b2")),
			versionRun("r1", StatusSucceeded, "v1", day1, servedOutcome("web", "b1")),
		},
		[]map[string]any{versionSite("web", "b2")})
	var keys []string
	held := false
	s := &store{engine: engine, deploymentGate: func(ctx context.Context, key string, fn func(context.Context) error) error {
		keys = append(keys, key)
		held = true
		defer func() { held = false }()
		return fn(ctx)
	}}
	observed := &lockObservingEngine{inner: engine, held: &held}
	s.engine = observed

	decision, written, err := s.reconcileDeployedVersion(context.Background(), "v1:platform:package:abc")
	if err != nil || !written || decision.Version != "v2" || decision.UpdateAvailable {
		t.Fatalf("reconcile = %+v written %v err %v, want v2 written with no update", decision, written, err)
	}
	if len(keys) != 1 || keys[0] != "package-deployed-version:abc" {
		t.Fatalf("gate keys %v, want the package's deployed-version lock by its bare id", keys)
	}
	if observed.outside > 0 {
		t.Fatalf("%d statements ran outside the lock", observed.outside)
	}
	for _, read := range []string{"query packageById", "query packageDeployments(", "query sitesForPackage("} {
		who, ok := engine.ranAsFor(read)
		if !ok || who.userId != "system:"+deployedVersionActor || !who.fresh {
			t.Fatalf("%s ran as %+v, want the deployment, read fresh", read, who)
		}
	}
	write := ""
	for _, q := range engine.statements() {
		if strings.HasPrefix(q, "mutation recordPackageDeployedVersion(") {
			write = q
		}
	}
	if !strings.HasPrefix(write, `mutation recordPackageDeployedVersion(packageId: "v1:platform:package:abc", deployedVersion: "v2", updateAvailable: false, versionTime: "`) {
		t.Fatalf("wrote %q", write)
	}
	stamp, _ := statementArg(write, "versionTime").(string)
	at, perr := time.Parse(time.RFC3339Nano, stamp)
	if perr != nil || !at.After(rowTime(pkg, "createdAt")) {
		t.Fatalf("versionTime %q is not after the row it read (%v)", stamp, perr)
	}
	if who, _ := engine.ranAsFor("mutation recordPackageDeployedVersion"); !who.internal || who.userId != "system:"+deployedVersionActor {
		t.Fatalf("the write ran as %+v, want the deployment with internal origin", who)
	}

	// The row now says what was decided: asking again writes nothing.
	pkg["deployedVersion"], pkg["updateAvailable"] = "v2", false
	before := len(engine.statements())
	if _, written, err := s.reconcileDeployedVersion(context.Background(), "v1:platform:package:abc"); err != nil || written {
		t.Fatalf("an unchanged answer wrote (%v, %v)", written, err)
	}
	for _, q := range engine.statements()[before:] {
		if strings.HasPrefix(q, "mutation ") {
			t.Fatalf("an unchanged answer wrote %s", q)
		}
	}
}

// lockObservingEngine counts statements made while the gate was not held.
type lockObservingEngine struct {
	inner   *recordingEngine
	held    *bool
	outside int
}

func (e *lockObservingEngine) Execute(ctx context.Context, query string) (*memql.ExecuteResult, error) {
	if !*e.held {
		e.outside++
	}
	return e.inner.Execute(ctx, query)
}

// A REPLICA WHOSE CLOCK LAGS stamps its write after the row it read, not at its
// own now: a write stamped before the version it replaces would leave that
// version the row's newest.
func TestTheVersionWriteIsStampedAfterTheRowItRead(t *testing.T) {
	pkg := versionPackage("v1", "")
	future := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	pkg["createdAt"] = future.Format(time.RFC3339Nano)
	engine := versionEngine(pkg, []map[string]any{versionRun("r2", StatusSucceeded, "v2", day2)}, nil)
	s := &store{engine: engine, deploymentGate: offlineDeploymentGate}
	if _, written, err := s.reconcileDeployedVersion(context.Background(), "v1:platform:package:abc"); err != nil || !written {
		t.Fatalf("reconcile wrote %v, err %v", written, err)
	}
	for _, q := range engine.statements() {
		if strings.HasPrefix(q, "mutation recordPackageDeployedVersion(") {
			stamp, _ := statementArg(q, "versionTime").(string)
			if want := future.Add(time.Microsecond).Format(time.RFC3339Nano); stamp != want {
				t.Fatalf("versionTime %q, want %q", stamp, want)
			}
			return
		}
	}
	t.Fatal("nothing was written")
}

// AN ARCHIVED SOURCE IS LEFT ALONE: nothing deploys it, and its cue is not shown.
func TestTheReconcileLeavesAnArchivedSourceAlone(t *testing.T) {
	pkg := versionPackage("v1", "")
	pkg["status"] = "archived"
	engine := versionEngine(pkg, []map[string]any{versionRun("r2", StatusSucceeded, "v2", day2)}, nil)
	s := &store{engine: engine, deploymentGate: offlineDeploymentGate}
	if _, written, err := s.reconcileDeployedVersion(context.Background(), "v1:platform:package:abc"); err != nil || written {
		t.Fatalf("an archived source was written (%v, %v)", written, err)
	}
	if engine.sawStatement("mutation ") || engine.sawStatement("query packageDeployments(") {
		t.Fatalf("an archived source read its runs or wrote: %v", engine.statements())
	}
}

// A GATE THAT CANNOT BE TAKEN DECIDES NOTHING. Production has no injected gate
// and no database here, so the advisory lock refuses, and nothing is read or
// written without it.
func TestTheReconcileRefusesWithoutItsLock(t *testing.T) {
	engine := versionEngine(versionPackage("v1", ""), []map[string]any{versionRun("r2", StatusSucceeded, "v2", day2)}, nil)
	s := &store{engine: engine}
	if _, written, err := s.reconcileDeployedVersion(context.Background(), "v1:platform:package:abc"); err == nil || written {
		t.Fatalf("reconcile without its lock = (%v, %v), want a refusal", written, err)
	}
	if len(engine.statements()) != 0 {
		t.Fatalf("statements ran without the lock: %v", engine.statements())
	}
}

func versionIntegration(engine *recordingEngine) *Integration {
	i := NewIntegration(engine, discardLogger())
	i.depsOnce.Do(func() {
		i.deps = &Deps{Store: &store{engine: engine, deploymentGate: offlineDeploymentGate}, Logger: discardLogger()}
	})
	return i
}

// THE SITE-CHANGE BUILTIN IS THE AUTOMATION'S ALONE. Any signed-in client's query
// can name a builtin, so a call without internal origin is refused before
// anything is read; with it, the package the site names is decided again.
func TestTheSiteChangeBuiltinRefusesAClientBeforeReadingAnything(t *testing.T) {
	engine := versionEngine(versionPackage("v1", ""), []map[string]any{versionRun("r2", StatusSucceeded, "v2", day2)}, nil)
	i := versionIntegration(engine)
	args := map[string]any{"packageId": "v1:platform:package:abc", "siteId": "v1:platform:site:web"}

	if _, err := i.handleReconcileDeployedVersion(context.Background(), args, 0); !errors.Is(err, errDeployedVersionClientOrigin) {
		t.Fatalf("a client call answered %v, want the origin refusal", err)
	}
	if len(engine.statements()) != 0 {
		t.Fatalf("a client call read or wrote: %v", engine.statements())
	}

	if _, err := i.handleReconcileDeployedVersion(automationCtx(), map[string]any{"siteId": "v1:platform:site:web"}, 0); err != nil {
		t.Fatalf("a site naming no package: %v", err)
	}
	if len(engine.statements()) != 0 {
		t.Fatalf("a site naming no package read or wrote: %v", engine.statements())
	}

	if _, err := i.handleReconcileDeployedVersion(automationCtx(), args, 0); err != nil {
		t.Fatalf("the automation's call: %v", err)
	}
	if !engine.sawStatement(`mutation recordPackageDeployedVersion(packageId: "v1:platform:package:abc", deployedVersion: "v2"`) {
		t.Fatalf("the automation's call decided nothing: %v", engine.statements())
	}
	if who, _ := engine.ranAsFor("query packageDeployments("); who.userId != "system:"+deployedVersionActor || !who.fresh {
		t.Fatalf("the runs were read as %+v, want the deployment, fresh", who)
	}
}
