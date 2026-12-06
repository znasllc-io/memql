package memql

// authoring_promote_durable_test.go -- coverage for the DB-persisted,
// reviewable, restart-durable promote (memql#1557, approach (b)).
//
// Internal (package memql) test so it can drive the unexported promoteStore /
// promoteRehydrateStore seams with fakes + the REAL engine compile/promote
// logic -- no live DB. It asserts the acceptance properties:
//
//   - promote persists a bundle/construct row pair AND registers the construct
//     into the shared registry (callable by a fresh session via the overlay);
//   - a non-owner (empty owner) cannot promote;
//   - a promoted construct does not shadow a core construct;
//   - a simulated restart (re-run the boot re-hydration against the persisted
//     rows on a fresh engine) restores callability.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
)

// fakePromoteStore records the bundle/construct rows the durable promote
// persisted, so the test can assert the reviewable record exists.
type fakePromoteStore struct {
	bundles    []AuthoringBundleRow
	constructs []AuthoringConstructRow
}

func (s *fakePromoteStore) CreatePromoteBundle(_ context.Context, bundleId, title, summary string) error {
	s.bundles = append(s.bundles, AuthoringBundleRow{Id: bundleId, Title: title, Summary: summary, Status: BundleDraft})
	return nil
}

func (s *fakePromoteStore) ActivatePromoteBundle(_ context.Context, bundleId string) error {
	for i := range s.bundles {
		if s.bundles[i].Id == bundleId {
			s.bundles[i].Status = BundleActive
		}
	}
	return nil
}

// CreatePromoteConstruct records the row, INCLUDING the status it was written
// at. The status is what tells a promote from a stage (memql#3930) -- the two
// paths write the identical row through this one call -- so a fake that dropped
// it could not tell the tiers apart, which is the only thing a staged test is
// asking about.
//
// The owner comes off the context because that is where it comes from in
// production: the caller stamps the author's envelope and the #954 mutation
// reads actor.userId. Recording it here keeps the fake's rows usable by the
// owner-filtering walks the staged transitions run.
func (s *fakePromoteStore) CreatePromoteConstruct(ctx context.Context, constructId, bundleId, kind, name, targetNamespace, source, origin, status string) error {
	owner := ""
	if ac, ok := auth.AccessFromContext(ctx); ok && ac != nil {
		owner = ac.UserId
	}
	s.constructs = append(s.constructs, AuthoringConstructRow{
		Id: constructId, OwnerUserId: owner, BundleId: bundleId, Kind: kind, Name: name,
		TargetNamespace: targetNamespace, Source: source, Origin: origin, Status: status,
	})
	for i := range s.bundles {
		if s.bundles[i].Id == bundleId {
			s.bundles[i].OwnerUserId = owner
		}
	}
	return nil
}

// StageConstructConceptData records the memql#3974 staged-DATA stamp against the
// row it names, so a test can assert BOTH halves of the tier -- the in-memory
// marker and the durable flag the boot fold actually reads. A fake that only
// counted the call could not tell "stamped the right row" from "stamped a row",
// and the row is what a restart resolves the concept's visibility from.
func (s *fakePromoteStore) StageConstructConceptData(_ context.Context, constructId string) error {
	for i := range s.constructs {
		if s.constructs[i].Id == constructId {
			s.constructs[i].ConceptDataStaged = true
			return nil
		}
	}
	return fmt.Errorf("fakePromoteStore: no construct row %q to stamp", constructId)
}

// authorOneSpec authors a single session spec into reg under owner and returns
// the compiled construct, so the durable-promote path has a real compiled form.
func authorOneSpec(t *testing.T, reg *AuthoredRuntimeRegistry, owner string) *AuthoredConstruct {
	t.Helper()
	if _, err := AuthorSessionBundle(reg, owner, sessionSpecSrc, "trainingns/concepts.memql"); err != nil {
		t.Fatalf("author session spec: %v", err)
	}
	c, ok := reg.Lookup(owner, "spec", "utcpSessSpec")
	if !ok {
		t.Fatal("session spec not registered")
	}
	return c
}

// TestPromoteConstructDurable_PersistsAndRegisters: a durable promote persists a
// bundle + construct row pair AND registers the construct into the shared
// registry so it is callable by every session.
func TestPromoteConstructDurable_PersistsAndRegisters(t *testing.T) {
	e := &MemQLEngine{specs: newSpecRegistry(), shapes: coreShapesForTest(t)}
	reg := NewAuthoredRuntimeRegistry()
	c := authorOneSpec(t, reg, "owner-1")

	store := &fakePromoteStore{}
	if err := e.promoteConstructDurableWithStore(context.Background(), store, nil, "owner-1", c); err != nil {
		t.Fatalf("durable promote: %v", err)
	}

	// Persisted: exactly one bundle + one construct row, the construct capturing
	// kind + name + source.
	if len(store.bundles) != 1 {
		t.Fatalf("expected 1 persisted bundle, got %d", len(store.bundles))
	}
	if !strings.HasPrefix(store.bundles[0].Id, durablePromoteBundlePrefix) {
		t.Errorf("bundle id %q missing durable-promote prefix", store.bundles[0].Id)
	}
	if len(store.constructs) != 1 {
		t.Fatalf("expected 1 persisted construct, got %d", len(store.constructs))
	}
	row := store.constructs[0]
	if row.Kind != "spec" || row.Name != "utcpSessSpec" || strings.TrimSpace(row.Source) == "" {
		t.Errorf("persisted construct row not captured correctly: %+v", row)
	}

	// Registered into the shared registry: callable by all sessions.
	if _, ok := e.specs.Lookup("utcpSessSpec"); !ok {
		t.Error("promoted spec not in the shared spec registry")
	}
}

// TestPromoteConstructDurable_PromotedFunctionCallableInFreshSession: a promoted
// FUNCTION lands in the shared function registry, so it is resolvable by a FRESH
// session (a different owner, empty registry) through the core-first overlay --
// the "callable by all" acceptance.
func TestPromoteConstructDurable_PromotedFunctionCallableInFreshSession(t *testing.T) {
	e := &MemQLEngine{functions: newFunctionRegistry(), specs: newSpecRegistry(), shapes: coreShapesForTest(t)}

	// A net-new authored function (compiled form supplied directly, mirroring the
	// session author path) durably promotes into the shared function registry.
	c := &AuthoredConstruct{OwnerUserId: "owner-1", Kind: "query", Name: "promotedDurableQuery", Status: AuthoredActive,
		Source:   `query promotedDurableQuery { }`,
		Origin:   "trainingns/concepts.memql",
		Compiled: &Function{Name: "promotedDurableQuery", FunctionKind: "query", Enabled: true}}
	if err := e.promoteConstructDurableWithStore(context.Background(), &fakePromoteStore{}, nil, "owner-1", c); err != nil {
		t.Fatalf("durable promote: %v", err)
	}

	// A FRESH session (a different owner, empty registry) sees the promoted
	// construct through the core-first overlay -- it is in the shared registry.
	freshReg := NewAuthoredRuntimeRegistry()
	overlay := e.buildAuthoredFunctionOverlay("owner-2", nil, freshReg)
	if got, _ := overlay.Get("promotedDurableQuery"); got == nil {
		t.Error("promoted construct not callable by a fresh session")
	}
}

// TestPromoteConstructDurable_RejectsNonOwner: an empty owner (no authenticated
// identity) cannot promote -- nothing is registered or persisted.
func TestPromoteConstructDurable_RejectsNonOwner(t *testing.T) {
	e := &MemQLEngine{specs: newSpecRegistry(), shapes: coreShapesForTest(t)}
	reg := NewAuthoredRuntimeRegistry()
	c := authorOneSpec(t, reg, "owner-1")

	store := &fakePromoteStore{}
	if err := e.promoteConstructDurableWithStore(context.Background(), store, nil, "  ", c); err == nil {
		t.Fatal("expected an error promoting with no authenticated owner")
	}
	if len(store.bundles) != 0 || len(store.constructs) != 0 {
		t.Error("a refused promote must persist nothing")
	}
	if _, ok := e.specs.Lookup("utcpSessSpec"); ok {
		t.Error("a refused promote must register nothing")
	}
}

// TestPromoteConstructDurable_DoesNotShadowCore: a durable promote whose name a
// CORE construct owns is refused and persists nothing (registration is the
// authoritative gate and runs first).
func TestPromoteConstructDurable_DoesNotShadowCore(t *testing.T) {
	e := &MemQLEngine{functions: newFunctionRegistry()}
	core := &Function{Name: "coreOwned", FunctionKind: "query", Enabled: true, ExprSource: "core"}
	if err := e.functions.Upsert(core); err != nil {
		t.Fatalf("seed core: %v", err)
	}
	shadow := &AuthoredConstruct{OwnerUserId: "owner-1", Kind: "query", Name: "coreOwned", Status: AuthoredActive,
		Compiled: &Function{Name: "coreOwned", FunctionKind: "query", Enabled: true, ExprSource: "authored"}}

	store := &fakePromoteStore{}
	if err := e.promoteConstructDurableWithStore(context.Background(), store, nil, "owner-1", shadow); err == nil {
		t.Fatal("durable promote must refuse to shadow a core construct")
	}
	if len(store.bundles) != 0 || len(store.constructs) != 0 {
		t.Error("a refused (core-shadow) promote must persist nothing")
	}
	if got, _ := e.functions.Get("coreOwned"); got == nil || got.ExprSource != "core" {
		t.Errorf("core construct was overwritten: %+v", got)
	}
}

// fakeRehydrateStore stands in for the persisted graph at boot: the promoted
// bundles + their member constructs.
type fakeRehydrateStore struct {
	bundles    []AuthoringBundleRow
	constructs map[string][]AuthoringConstructRow // bundleId -> constructs
}

func (s *fakeRehydrateStore) LoadPromotedBundles(_ context.Context) ([]AuthoringBundleRow, error) {
	return s.bundles, nil
}

func (s *fakeRehydrateStore) LoadConstructsForBundle(_ context.Context, _, bundleId string) ([]AuthoringConstructRow, error) {
	return s.constructs[bundleId], nil
}

// TestRehydratePromotedConstructs_RestoresCallabilityAfterRestart: a simulated
// restart -- a FRESH engine with empty registries -- re-hydrates the persisted
// promoted rows and the construct becomes callable again (shared registry).
func TestRehydratePromotedConstructs_RestoresCallabilityAfterRestart(t *testing.T) {
	// 1. Author + durably promote a context-spec on the "old" engine, capturing
	// the persisted rows. A context-spec recompiles standalone (it binds only to
	// the actor envelope, no concept/shape deps) -- the durably-promotable shape
	// the re-hydration recompiles core-first.
	old := &MemQLEngine{specs: newSpecRegistry(), shapes: coreShapesForTest(t)}
	authorReg := NewAuthoredRuntimeRegistry()
	c := authorOneSpec(t, authorReg, "owner-1")
	persist := &fakePromoteStore{}
	if err := old.promoteConstructDurableWithStore(context.Background(), persist, nil, "owner-1", c); err != nil {
		t.Fatalf("durable promote: %v", err)
	}

	// 2. Simulate a restart: a fresh engine with EMPTY registries, fed the
	// persisted rows. The construct is gone until re-hydration runs.
	fresh := &MemQLEngine{specs: newSpecRegistry(), shapes: coreShapesForTest(t)}
	if _, ok := fresh.specs.Lookup("utcpSessSpec"); ok {
		t.Fatal("fresh engine should not have the promoted construct before re-hydration")
	}

	// Build the boot-time store from the persisted rows. The construct row needs
	// its ownerUserId (the persist fake doesn't stamp it; set it as the graph would).
	persisted := persist.constructs[0]
	persisted.OwnerUserId = "owner-1"
	store := &fakeRehydrateStore{
		bundles:    []AuthoringBundleRow{{Id: persist.bundles[0].Id, OwnerUserId: "owner-1", Status: BundleActive}},
		constructs: map[string][]AuthoringConstructRow{persist.bundles[0].Id: {persisted}},
	}

	res, err := fresh.rehydratePromotedNow(context.Background(), store)
	if err != nil {
		t.Fatalf("re-hydrate: %v", err)
	}
	if res.Rehydrated != 1 || res.Seen != 1 || len(res.Failed) != 0 {
		t.Fatalf("re-hydrate result = %+v, want seen=1 rehydrated=1 failed=0", res)
	}

	// 3. Callable again on the fresh engine (shared spec registry).
	if _, ok := fresh.specs.Lookup("utcpSessSpec"); !ok {
		t.Error("promoted construct not restored after restart re-hydration")
	}
}

// TestRehydratePromotedConstructs_Idempotent: running the re-hydration twice on
// the same engine is a no-op-equivalent (no error, still callable).
func TestRehydratePromotedConstructs_Idempotent(t *testing.T) {
	e := &MemQLEngine{specs: newSpecRegistry(), shapes: coreShapesForTest(t)}
	store := &fakeRehydrateStore{
		bundles: []AuthoringBundleRow{{Id: durablePromoteBundlePrefix + "b1", OwnerUserId: "owner-1", Status: BundleActive}},
		constructs: map[string][]AuthoringConstructRow{
			durablePromoteBundlePrefix + "b1": {{
				Id: "c1", OwnerUserId: "owner-1", BundleId: durablePromoteBundlePrefix + "b1",
				Kind: "spec", Name: "utcpSessSpec", Source: sessionSpecSrc,
			}},
		},
	}
	if _, err := e.rehydratePromotedNow(context.Background(), store); err != nil {
		t.Fatalf("first re-hydrate: %v", err)
	}
	if _, err := e.rehydratePromotedNow(context.Background(), store); err != nil {
		t.Fatalf("second re-hydrate (should be idempotent): %v", err)
	}
	if _, ok := e.specs.Lookup("utcpSessSpec"); !ok {
		t.Error("idempotent re-hydrate lost the construct")
	}
}
