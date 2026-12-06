package packages

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/identity/githubconnect"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/logger"
)

// deployed_version.go -- which version a source is deployed at, decided from
// what its apps serve (design record
// docs/superpowers/specs/2026-12-06-promoted-candidate-deployed-version-design.md,
// the owner's option (b), 2026-12-06).
//
// WHY IT MOVED OUT OF THE RUN. Until this change the end of a run wrote
// deployedVersion and skipped it for a run that published only candidates
// (memql#5601), and promoting a candidate re-points a site and nothing else. Every
// deploy the OS confirms and every automatic run publishes candidates, so no deploy
// moved any source's version, and the Deployables list said "Update available" on
// every source for good, a source whose live app served its newest build included
// (Callkey, 2026-12-06).
//
// THE RULE. A source is deployed at a version once everything one deploy of that
// version published is live. A deploy is a succeeded run; what it published is
// each outcome naming a serving or a candidate version. An outcome is live while
// its site serves that version, or serves a version a NEWER run published to that
// site (the app moved on; the deploy was not undone). The newest such deploy, by
// startedAt among the newest fifty runs packageDeployments returns, names the
// version. A partial promotion therefore moves nothing until the deploy's last app
// is promoted, and a rollback, of the whole source or of one app from Versions,
// moves the version back -- both accepted by the owner with the rule.
//
// DECIDED FROM STATE, NEVER FROM THE EVENT THAT ASKED. A site write, a run's end
// and a rollback each ask again, in whatever order they arrive and on whichever
// replica, and every answer is computed from what the rows say now. So a missed
// or repeated ask costs one more decision, never a wrong one, and the last ask
// after the last change sees that change.
//
// WHO ASKS (reconcileDeployedVersion's callers): the end of every run, after its
// row is closed (pipeline.go); a whole-source rollback (rollback.go); and the
// notePackageVersionOnSiteChange automation on every update of a site that names
// a package (dsl/platform/automations.memql), which is the only seam that sees a
// person promote a candidate or roll one app back. The update feeds write
// updateAvailable too, so they take the same lock and read the deployed version
// fresh (feeds.go).
//
// REGRESSIONS: deployed_version_test.go (the rule, case by case),
// deployed_version_db_test.go (a promotion on one replica read by the reconcile on
// another, and a rollback moving the version back).

// deployedVersionActor names the deployment in the reconcile's reads: every run
// and every site of the source, whoever's event asked. An automation runs as a
// reader, and a run's own context is its caller's or its owner's, and neither is
// guaranteed to read every run of a source somebody else deployed.
const deployedVersionActor = "packages-deployed-version"

// deployedVersionGateKey is the advisory lock every read-modify-write of
// deployedVersion and updateAvailable holds, one per package, keyed on the bare id
// so the two spellings of one package are one lock.
func deployedVersionGateKey(packageID string) string {
	return "package-deployed-version:" + memql.BareShortId(packageID)
}

// deployedVersionDecision is what decideDeployedVersion found.
type deployedVersionDecision struct {
	// Found is false when nothing could be decided: no deploy in the window
	// qualifies, or a run is publishing. The recorded fields then stand.
	Found           bool
	Version         string
	UpdateAvailable bool
	// DeploymentId is the deploy the version was read from, for the log line.
	DeploymentId string
}

// decideDeployedVersion applies the rule to a package, its runs (any order) and
// the sites that name it. Pure: every caller hands it rows it read.
func decideDeployedVersion(pkg map[string]any, runs, sites []map[string]any) deployedVersionDecision {
	ordered := make([]map[string]any, 0, len(runs))
	for _, run := range runs {
		if run != nil {
			ordered = append(ordered, run)
		}
	}
	sort.SliceStable(ordered, func(i, j int) bool { return runIsNewer(ordered[i], ordered[j]) })

	// A RUN IN ITS PUBLISH STAGE HOLDS EVERY DECISION. It writes sites before
	// its row records what it published, so a site can serve a version no
	// recorded run published, and every deploy that published to that site would
	// read as undone: the newest deploy that did not touch it would then win, an
	// OLDER version than the one recorded, for the width of the publish. The run
	// asks again once its row is closed (executeDeployment); a run whose node
	// died there holds until the abandoned sweep closes it and the next run or
	// site write asks.
	for _, run := range ordered {
		if rowString(run, "status") == StatusPublishing {
			return deployedVersionDecision{}
		}
	}

	serving := map[string]string{}
	for _, site := range sites {
		if id := memql.BareShortId(rowString(site, "id")); id != "" {
			serving[id] = rowString(site, "bundleRef")
		}
	}

	// newestPublisher[site][ref] is the position, in ordered, of the newest run
	// that published ref to the site, whatever that run's status. A failed run
	// that published an app before failing still moved that app on.
	newestPublisher := map[string]map[string]int{}
	published := make([][]publication, len(ordered))
	for i, run := range ordered {
		published[i] = publications(run)
		for _, p := range published[i] {
			refs := newestPublisher[p.site]
			if refs == nil {
				refs = map[string]int{}
				newestPublisher[p.site] = refs
			}
			if _, seen := refs[p.ref]; !seen {
				refs[p.ref] = i
			}
		}
	}

	for i, run := range ordered {
		if rowString(run, "status") != StatusSucceeded {
			continue
		}
		if !allLive(published[i], i, serving, newestPublisher) {
			continue
		}
		version := rowString(run, "sourceVersion")
		if version == "" {
			// A succeeded run always records its version. One that did not cannot
			// say what is deployed, and passing over it would name an OLDER
			// deploy as current, so nothing is decided.
			return deployedVersionDecision{}
		}
		return deployedVersionDecision{
			Found:           true,
			Version:         version,
			UpdateAvailable: updateAvailableAt(pkg, version, reportFromRow(run)),
			DeploymentId:    rowString(run, "id"),
		}
	}
	return deployedVersionDecision{}
}

// publication is one version a run published to one site.
type publication struct {
	site, ref string
}

// publications is what a run published: each outcome naming a site and a serving
// or candidate version. A refused or skipped app published nothing. A run whose
// recorded outcomes cannot be read published nothing this decision can see,
// which reads as a deploy of no app; the row's own reader (deployableOutcomes)
// says why wherever the row is shown.
func publications(run map[string]any) []publication {
	outcomes, err := deployableOutcomes(run)
	if err != nil {
		return nil
	}
	var out []publication
	for _, o := range outcomes {
		ref := strings.TrimSpace(o.BundleRef)
		if ref == "" {
			ref = strings.TrimSpace(o.CandidateRef)
		}
		site := memql.BareShortId(strings.TrimSpace(o.SiteId))
		if ref == "" || site == "" {
			continue
		}
		out = append(out, publication{site: site, ref: ref})
	}
	return out
}

// allLive reports whether everything the run at position i published is live.
//
// A SITE NO LONGER IN THE SOURCE IS IGNORED: deleted with its app, or unbound
// from the source. Its version is nothing a visitor of this source is served,
// and counting it as undone would hold the source at an older deploy forever. A
// deploy whose every app is gone is then a deploy that published no app, live
// once it succeeded, as a MemQL-only deploy always was.
func allLive(pubs []publication, i int, serving map[string]string, newestPublisher map[string]map[string]int) bool {
	for _, p := range pubs {
		current, present := serving[p.site]
		if !present || current == p.ref {
			continue
		}
		// Moved on: the site serves what a NEWER run published there. A
		// version an older run published (a rollback) or one no run in the
		// window published (an upload, or a build older than the window) means
		// this deploy is not what the site serves.
		if j, ok := newestPublisher[p.site][current]; ok && j < i {
			continue
		}
		return false
	}
	return true
}

// updateAvailableAt is the update cue against a deployed version: the newest
// version a feed noticed differs from it and from the observation the deploy's
// fetch recorded (Report.UpstreamBaseline). A poll can lag a fresh fetch, so a
// known version equal to that baseline is not newer than what was fetched; a
// report with no baseline is read conservatively.
func updateAvailableAt(pkg map[string]any, version string, rep *Report) bool {
	known := rowString(pkg, "latestKnownVersion")
	if known == "" || known == version {
		return false
	}
	return rep == nil || rep.UpstreamBaseline == nil || known != strings.TrimSpace(*rep.UpstreamBaseline)
}

// runIsNewer orders runs newest first: startedAt, then the row's own time, then
// the id, so the order is total and the same on every replica.
func runIsNewer(a, b map[string]any) bool {
	at, bt := rowTime(a, "startedAt"), rowTime(b, "startedAt")
	if at.IsZero() {
		at = rowTime(a, "createdAt")
	}
	if bt.IsZero() {
		bt = rowTime(b, "createdAt")
	}
	if !at.Equal(bt) {
		return at.After(bt)
	}
	return rowString(a, "id") > rowString(b, "id")
}

// rowTime reads a timestamp field, in either spelling a read hands back.
func rowTime(row map[string]any, key string) time.Time {
	switch v := row[key].(type) {
	case time.Time:
		return v
	case string:
		if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(v)); err == nil {
			return t
		}
	}
	return time.Time{}
}

// withDeployedVersionGate runs fn holding the package's deployed-version lock.
// Injectable for offline tests, as the opening gate is; production uses the
// cross-replica advisory lock and refuses without a database.
func (s *store) withDeployedVersionGate(ctx context.Context, packageID string, fn func(context.Context) error) error {
	key := deployedVersionGateKey(packageID)
	if s.deploymentGate != nil {
		return s.deploymentGate(ctx, key, fn)
	}
	var db *sql.DB
	if s.directDB != nil {
		db = s.directDB()
	}
	return githubconnect.WithGate(ctx, db, key, fn)
}

// reconcileDeployedVersion decides the source's deployed version and writes the
// two fields when the decision differs from the row. It reports the decision and
// whether it wrote.
//
// THE THREE HALVES memql#5431 MEASURED, together: the lock serialises every
// writer of the two fields, the reads are answered by the database
// (ContextWithFreshRead: the previous holder's write may not have evicted this
// replica's cache yet), and the write is stamped a version after the row it read,
// so a replica whose clock lags cannot put its write behind the one it read.
//
// WRITES NOTHING WHEN NOTHING CHANGED. The automation asks on every write of every
// package site; a write that repeats the row would broadcast it and re-fire the
// OS's cue for news nobody made.
//
// An archived source is left alone: nothing deploys it and its cue is not shown.
func (s *store) reconcileDeployedVersion(ctx context.Context, packageID string) (deployedVersionDecision, bool, error) {
	var decision deployedVersionDecision
	written := false
	err := s.withDeployedVersionGate(ctx, packageID, func(gated context.Context) error {
		// The deployment reads, fresh, and writes with internal origin
		// (writeInternal): the write is a @serverOnly pipeline mutation.
		asDeployment := memql.ContextWithFreshRead(auth.ContextWithSystemActor(gated, deployedVersionActor))
		pkg, err := s.packageById(asDeployment, packageID)
		if err != nil {
			return err
		}
		if pkg == nil || rowString(pkg, "status") != "active" {
			return nil
		}
		runs, err := s.deploymentsForPackage(asDeployment, packageID)
		if err != nil {
			return err
		}
		sites, err := s.sitesForPackage(asDeployment, packageID)
		if err != nil {
			return err
		}
		decision = decideDeployedVersion(pkg, runs, sites)
		if !decision.Found {
			return nil
		}
		if rowString(pkg, "deployedVersion") == decision.Version && rowBool(pkg, "updateAvailable") == decision.UpdateAvailable {
			return nil
		}
		if err := s.recordDeployedVersion(asDeployment, packageID, decision.Version, decision.UpdateAvailable, rowTime(pkg, "createdAt")); err != nil {
			return err
		}
		written = true
		return nil
	})
	return decision, written, err
}

// reconcileDeployedVersion is the pipeline's and the rollback's ask: on a context
// no caller can end, because it runs after the work it describes has finished,
// and logged rather than returned, because the run's or the rollback's outcome is
// already decided and a failure to record a version must not rewrite it. The next
// run or site write asks again.
func (d *Deps) reconcileDeployedVersion(ctx context.Context, packageID, deploymentID string) {
	if strings.TrimSpace(packageID) == "" {
		return
	}
	askCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	decision, written, err := d.Store.reconcileDeployedVersion(askCtx, packageID)
	subject := logger.Subject(packageDeploymentConcept, memql.BareShortId(deploymentID))
	if err != nil {
		d.log().Warn("packages: could not decide the source's deployed version; the next run or app change decides it again",
			"component", "packages.version", subject, "package", packageID, "deployment", deploymentID, "err", err)
		return
	}
	if written {
		d.log().Info("packages: recorded the source's deployed version",
			"component", "packages.version", subject, "package", packageID, "deployment", deploymentID,
			"version", decision.Version, "from", decision.DeploymentId, "updateAvailable", decision.UpdateAvailable)
	}
}

// errDeployedVersionClientOrigin is the site-change ask reached by anything but
// the shipped automation.
var errDeployedVersionClientOrigin = errors.New("packages: the deployed-version check is driven by the engine's own automation and refuses a call from a client")

// handleReconcileDeployedVersion is the notePackageVersionOnSiteChange
// automation's builtin: a site that names a package changed, so the package's
// deployed version is decided again.
//
// INTERNAL ORIGIN FIRST, before anything is read, for the reason the webhook feed
// gives (feeds.go): a builtin is nameable by any signed-in client's query, and
// this one writes a package's update cue. The automation hands it the package the
// changed site names, from the site row as written (a deleted site still names
// it, and siteById no longer reads it), and the decision reads the package, its
// runs and its sites itself, so nothing an argument says is believed beyond which
// package to look at. Asking about a package that did not change decides the
// answer it already has and writes nothing.
func (i *Integration) handleReconcileDeployedVersion(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	if !auth.OriginFromContext(ctx).IsInternal() {
		return nil, errDeployedVersionClientOrigin
	}
	deps, err := i.resolve()
	if err != nil {
		return nil, err
	}
	packageID := strings.TrimSpace(stringArg(args, "packageId"))
	siteID := strings.TrimSpace(stringArg(args, "siteId"))
	if packageID == "" {
		return resultNode(map[string]any{"siteId": siteID, "skipped": "the site names no package"}), nil
	}
	decision, written, err := deps.Store.reconcileDeployedVersion(ctx, packageID)
	if err != nil {
		return nil, err
	}
	if written {
		deps.log().Info("packages: recorded the source's deployed version after an app changed",
			"component", "packages.version", "package", packageID, "site", siteID,
			"version", decision.Version, "from", decision.DeploymentId, "updateAvailable", decision.UpdateAvailable)
	}
	return resultNode(map[string]any{
		"siteId":          siteID,
		"packageId":       packageID,
		"decided":         decision.Found,
		"deployedVersion": decision.Version,
		"updateAvailable": decision.UpdateAvailable,
		"written":         written,
	}), nil
}
