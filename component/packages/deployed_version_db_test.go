package packages

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	concept "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/edge"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/packs/anchor"
)

// deployed_version_db_test.go -- the source's deployed version over real rows on
// two replicas (deployed_version.go; design record
// docs/superpowers/specs/2026-12-06-promoted-candidate-deployed-version-design.md).
//
// deployed_version_test.go holds the rule case by case over fakes. This holds the
// path a person takes, through the real pipeline, the real site mutations and the
// real advisory lock: a deploy of the source's newest version publishes its app as
// the candidate, and the source still reads as deployed at the version its app
// serves; somebody promotes the candidate on one replica, and the reconcile the
// site write asks for runs on the other replica, whose cached reads have not heard
// of the promotion, and names the newest version; rolling the app back from
// Versions, or the whole source from its attempt list, moves the version back.
//
// Postgres-gated like its neighbours; MEMQL_REQUIRE_DB=1 turns the skip into a
// failure.

// versionedFetcher is the fixture fetch with a version the test chooses, so two
// deploys are two versions of one source.
type versionedFetcher struct {
	*fakeFetcher
	version string
}

func (f *versionedFetcher) FetchRepo(ctx context.Context, src RepoSource, limits Limits) (*SourceSnapshot, error) {
	snapshot, err := f.fakeFetcher.FetchRepo(ctx, src, limits)
	if snapshot != nil {
		snapshot.Version = f.version
	}
	return snapshot, err
}

// versionedBuilder builds the version into the bundle. Versions are
// content-addressed (component/edge/publish.go), so two versions built from one
// tree would be one ref, and a candidate would read as served the moment it was
// published.
type versionedBuilder struct{}

func (versionedBuilder) Build(_ context.Context, _ BuildRun, snapshot *SourceSnapshot, _ DeployableReport) (BuildResult, error) {
	return BuildResult{
		Bundle:  edge.Bundle{"index.html": []byte("<!doctype html><p>" + snapshot.Version + "</p>")},
		BuiltOn: BuiltOn{Surface: SurfaceWorkbench},
	}, nil
}

// snapshotsInMemory is the engine publisher with the source snapshot kept in
// memory. The real one lands it in the Library's blob storage, which this test has
// none of, and the snapshot is not what is under test.
type snapshotsInMemory struct {
	*enginePublisher
	kept *fakePublisher
}

func (p snapshotsInMemory) StoreSnapshot(ctx context.Context, packageId, version string, raw []byte) (string, error) {
	return p.kept.StoreSnapshot(ctx, packageId, version, raw)
}

func (p snapshotsInMemory) ReadSnapshot(ctx context.Context, ref string) ([]byte, error) {
	return p.kept.ReadSnapshot(ctx, ref)
}

// staleReplica answers this replica's CACHED reads of the statements it holds
// with what they said before another replica's write, which is the window a
// sibling's asynchronous cache eviction leaves open (memql#5431). A fresh read
// goes to the database. Held open here rather than waited for, as
// confirmationCancellationCache does, so the case never depends on cache
// admission timing.
type staleReplica struct {
	Engine
	before map[string]*memql.ExecuteResult
}

func (e staleReplica) Execute(ctx context.Context, q string) (*memql.ExecuteResult, error) {
	if cached, ok := e.before[q]; ok && !memql.FreshReadFromContext(ctx) {
		return cached, nil
	}
	return e.Engine.Execute(ctx, q)
}

func TestAPromotedCandidateOfTheNewestVersionIsTheSourcesDeployedVersion(t *testing.T) {
	t.Setenv("MEMQL_DOMAIN", "example.test")
	// Production boot order before either replica loads strict DSL, as the
	// confirmation fixture explains.
	anchor.Storefront()
	if _, err := memql.LoadUnifiedConcepts(nil); err != nil {
		t.Fatal(err)
	}
	first, db := dbEngine(t)
	second, err := memql.New(db)
	if err != nil {
		t.Fatal(err)
	}
	second.Logger = discardLogger()
	if err := second.Init(concept.DefaultRegistry()); err != nil {
		t.Fatal(err)
	}

	q := langparser.QuoteString
	suffix := fmt.Sprintf("deployed-version-%d", time.Now().UnixNano())
	owner := "v1:identity:user:" + suffix
	pkg := "v1:platform:package:" + suffix
	account := "account-" + suffix
	hostname := "dv-" + suffix + ".example.test"
	seedTiePrincipal(t, first, owner, auth.RoleOwner)
	ctx := tieActorCtx(owner, auth.RoleOwner)
	mustExecute(t, first, ctx, fmt.Sprintf(`mutation createClientAccount(accountId: %s, name: "Deployed version test")`, q(account)))
	mustExecute(t, first, ctx, fmt.Sprintf(`mutation createPackage(packageId: %s, name: "acme", sourceKind: "repo", accountId: %s, repoUrl: %s)`, q(pkg), q(account), q("https://github.com/test/"+suffix)))
	// The site's id is the engine's own; its hostname carries the suffix.
	t.Cleanup(func() {
		pattern := "%" + suffix + "%"
		_, _ = db.NewDelete().Model((*concept.MemoryNode)(nil)).
			Where("id LIKE ? OR (concept = 'v1:platform:site' AND payload::text LIKE ?)", pattern, pattern).
			Exec(context.Background())
	})

	h := newHarness(t, spaOnlyPackage(), ownerPackage())
	fetch := &versionedFetcher{fakeFetcher: h.fetcher}
	stores := [2]*store{
		{engine: first, directDB: func() *sql.DB { return db.DB }},
		{engine: second, directDB: func() *sql.DB { return db.DB }},
	}
	n := 0
	h.deps.Store = stores[0]
	h.deps.Fetcher = fetch
	h.deps.Builder = versionedBuilder{}
	h.deps.Publisher = snapshotsInMemory{
		enginePublisher: &enginePublisher{engine: first, store: stores[0], blobs: &servingBlobs{objects: map[string][]byte{}}, logger: discardLogger()},
		kept:            h.publisher,
	}
	h.deps.Now = time.Now
	h.deps.NewId = func(prefix string) string {
		n++
		return fmt.Sprintf("%s:%s-%d", prefix, suffix, n)
	}

	// The other replica, with the packages integration registered as on every
	// node: the automation's builtin is answered here.
	other := *h.deps
	other.Store = stores[1]
	otherIntegration := NewIntegration(second, discardLogger())
	otherIntegration.depsOnce.Do(func() { otherIntegration.deps = &other })
	if err := second.RegisterIntegration(otherIntegration); err != nil {
		t.Fatal(err)
	}

	deploy := func(version string, target edge.Target) (*DeployOutcome, DeployableOutcome) {
		t.Helper()
		fetch.version = version
		out, err := Deploy(ctx, h.deps, DeployRequest{
			PackageId: pkg,
			Actor:     actorFromContext(ctx),
			Confirmed: true,
			Placements: map[string]Placement{
				"storefront": {Skip: true},
				"docs":       {Hostname: hostname, Target: target},
			},
		})
		if err != nil || out == nil || out.Status != StatusSucceeded {
			t.Fatalf("deploying %s: %+v %v", version, out, err)
		}
		for _, o := range out.Deployables {
			if o.Name == "docs" {
				return out, o
			}
		}
		t.Fatalf("deploying %s published no docs app: %+v", version, out.Deployables)
		return nil, DeployableOutcome{}
	}
	recorded := func() (string, bool) {
		t.Helper()
		row, err := stores[0].packageById(memql.ContextWithFreshRead(ctx), pkg)
		if err != nil || row == nil {
			t.Fatalf("reading the package: %+v %v", row, err)
		}
		return rowString(row, "deployedVersion"), rowBool(row, "updateAvailable")
	}
	expect := func(when, version string, update bool) {
		t.Helper()
		if got, available := recorded(); got != version || available != update {
			t.Fatalf("%s: the source reads deployed at %q with updateAvailable %v, want %q and %v", when, got, available, version, update)
		}
	}
	// siteChanged is the step notePackageVersionOnSiteChange runs for an update
	// of the site, on the other replica: the builtin with internal origin, handed
	// the site's id and the packageId its row names.
	automation := auth.ContextWithInternalOrigin(auth.ContextWithSystemActor(context.Background(), "notePackageVersionOnSiteChange"))
	siteChanged := func(siteId string) map[string]any {
		t.Helper()
		site, err := stores[0].siteById(memql.ContextWithFreshRead(ctx), siteId)
		if err != nil || site == nil {
			t.Fatalf("reading the site: %+v %v", site, err)
		}
		res, err := second.Execute(automation, fmt.Sprintf("builtin packageReconcileDeployedVersion(packageId: %s, siteId: %s)", q(rowString(site, "packageId")), q(siteId)))
		if err != nil {
			t.Fatalf("the automation's step: %v", err)
		}
		nodes, _ := res.OutputPayload().(map[string]concept.MemoryNode)
		for _, node := range nodes {
			return replyPayload(t, []concept.MemoryNode{node})
		}
		t.Fatal("the automation's step answered nothing")
		return nil
	}

	// 1. The first deploy serves its app: deployed at it, nothing newer known.
	firstRun, served := deploy("sha-one", edge.TargetServing)
	expect("after the first deploy", "sha-one", false)

	// 2. The feed notices a newer commit: the cue goes up.
	row, err := stores[0].packageById(memql.ContextWithFreshRead(ctx), pkg)
	if err != nil || row == nil {
		t.Fatalf("reading the package for the feed: %v", err)
	}
	if _, err := notePackageUpstream(ctx, h.deps, row, "sha-two"); err != nil {
		t.Fatalf("the feed: %v", err)
	}
	expect("after the feed noticed sha-two", "sha-one", true)

	// 3. The newest version deployed as the CANDIDATE. Nobody is served it yet,
	// so the source is still deployed at sha-one with an update waiting.
	_, candidate := deploy("sha-two", edge.TargetCandidate)
	if candidate.SiteId != served.SiteId || candidate.CandidateRef == "" || candidate.CandidateRef == served.BundleRef {
		t.Fatalf("the candidate deploy recorded %+v against the served %+v", candidate, served)
	}
	expect("after the candidate deploy", "sha-one", true)

	// 4. The other replica holds every read the reconcile makes in its cache, as
	// they stood before the promotion it is about to be asked about.
	asDeployment := auth.ContextWithSystemActor(context.Background(), deployedVersionActor)
	before := map[string]*memql.ExecuteResult{}
	for _, statement := range []string{
		fmt.Sprintf("query packageById(packageId: %s)", q(pkg)),
		fmt.Sprintf("query packageDeployments(packageId: %s)", q(pkg)),
		fmt.Sprintf("query sitesForPackage(packageId: %s)", q(pkg)),
	} {
		res, err := second.Execute(memql.ContextWithFreshRead(asDeployment), statement)
		if err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
		before[statement] = res
	}
	stores[1].engine = staleReplica{Engine: second, before: before}
	if stale, _ := stores[1].sitesForPackage(asDeployment, pkg); len(stale) != 1 || rowString(stale[0], "bundleRef") != served.BundleRef {
		t.Fatalf("the other replica's cache must still hold the served version: %+v", stale)
	}

	// 5. A person promotes the candidate on the first replica, and the site write
	// asks the other replica: the source is deployed at its newest version, with
	// no update left.
	mustExecute(t, first, ctx, fmt.Sprintf(`mutation promoteSiteCandidate(siteId: %s, candidateRef: %s)`, q(served.SiteId), q(candidate.CandidateRef)))
	reply := siteChanged(served.SiteId)
	if reply["decided"] != true || reply["deployedVersion"] != "sha-two" || reply["updateAvailable"] != false || reply["written"] != true {
		t.Fatalf("the step after the promotion answered %+v", reply)
	}
	expect("after the promotion", "sha-two", false)
	// Asked again with nothing changed, it writes nothing: a heartbeat is not news.
	if again := siteChanged(served.SiteId); again["written"] != false || again["deployedVersion"] != "sha-two" {
		t.Fatalf("a second ask with nothing changed answered %+v", again)
	}

	// A person's own call of the builtin is refused before it reads anything.
	if _, err := second.Execute(ctx, fmt.Sprintf("builtin packageReconcileDeployedVersion(packageId: %s)", q(pkg))); err == nil {
		t.Fatal("a signed-in person's call of the automation's builtin was answered")
	}

	// 6. Rolling the app back from its Versions moves the version back, and the
	// update is waiting again.
	mustExecute(t, first, ctx, fmt.Sprintf(`mutation updateSiteBundle(siteId: %s, bundleRef: %s)`, q(served.SiteId), q(served.BundleRef)))
	siteChanged(served.SiteId)
	expect("after the app was rolled back", "sha-one", true)

	// 7. Pointed at the newest version again, then the whole source rolled back
	// to the first deploy: the rollback asks itself, with no site event needed.
	mustExecute(t, first, ctx, fmt.Sprintf(`mutation updateSiteBundle(siteId: %s, bundleRef: %s)`, q(served.SiteId), q(candidate.CandidateRef)))
	siteChanged(served.SiteId)
	expect("after the app served the newest version again", "sha-two", false)
	if _, err := Rollback(ctx, h.deps, RollbackRequest{PackageId: memql.BareShortId(pkg), DeploymentId: memql.BareShortId(firstRun.DeploymentId), Actor: actorFromContext(ctx)}); err != nil {
		t.Fatalf("the whole-source rollback: %v", err)
	}
	expect("after the source was rolled back", "sha-one", true)
}
