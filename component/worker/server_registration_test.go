package worker

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	memqlengine "github.com/znasllc-io/memql/component/memql"
)

// fakeRegistrationStore is a Store double for the upsert path. It
// records every persistence call so tests can assert on exactly what
// the server wrote for new vs. existing registrations.
type fakeRegistrationStore struct {
	permissionUpdates []map[string]any
	permissionErr     error

	existing *RegistrationRow
	// byUser is scanned for machine-key reclaim when identity lookup misses.
	byUser []RegistrationRow

	created     []RegistrationRow
	refreshed   []RegistrationRow
	lastSeen    []string
	lastSeenAts []time.Time
	lastSeenErr error

	// lastSeenFlushes records the whole flush argument list, not just the
	// registration id -- connectedNodeId and activeCount are the fields
	// memql#4350 added and the ones a regression would drop silently.
	lastSeenFlushes []HeartbeatFlush
	// cleared records ClearConnectedNode calls; clearedOwners is checked
	// alongside because an unstamped owner is refused by the write guard.
	cleared       []string
	clearedOwners []string
	// clearedExpectations records the COMPARE half of each clear (epic
	// memql#5327, design D8): the node id the caller expected to still hold
	// the row. Empty means unconditional, which only the sweep may pass.
	clearedExpectations []string
	// The design D3 / D9 / D5 recorders.
	identityLookups   []string
	identity          *WorkerIdentity
	identityErr       error
	revokedIdentities []string
	revokeIdentityErr error
	rotations         []string
	rotatedToken      string
	rotatedExpiry     time.Time
	rotateErr         error
	// lookupOwners records the owner each WorkerByIdentityId was asked
	// under. An empty one means the real store would have read zero rows.
	lookupOwners []string

	// appUpdates records UpdateApps calls (memql#4359).
	appUpdates []appUpdate
	appsErr    error

	hardwareUpdates []hardwareUpdate
	hardwareErr     error
}

func (s *fakeRegistrationStore) ReadOwnerFeaturePolicy(context.Context, string, string) (OwnerFeaturePolicy, error) {
	return OwnerFeaturePolicy{Features: OwnerFeaturesFromRow(nil), Version: time.Unix(1, 0)}, nil
}

// appUpdate records one UpdateApps call WHOLE -- the labels matter as
// much as the inventory, because they are what routing reads.
type appUpdate struct {
	registrationId string
	ownerUserId    string
	apps           []AppInfo
	labels         map[string]string
	at             time.Time
}

// The recorded flush is the PRODUCTION struct (worker.HeartbeatFlush), not a
// mirror of it. It used to be a hand-written copy of UpdateLastSeen's argument
// list, which is a shape that drifts silently: a field added to the write and
// not to the copy is simply never asserted, and the test keeps passing.

// hardwareUpdate is one UpdateHardware call: the material path, which does not
// wait for the throttle.
type hardwareUpdate struct {
	registrationId string
	ownerUserId    string
	hardware       map[string]any
	labels         map[string]string
	at             time.Time
}

var _ Store = (*fakeRegistrationStore)(nil)

func (f *fakeRegistrationStore) CreateRegistration(ctx context.Context, row RegistrationRow) error {
	f.created = append(f.created, row)
	return nil
}

func (f *fakeRegistrationStore) RefreshRegistration(ctx context.Context, row RegistrationRow) error {
	f.refreshed = append(f.refreshed, row)
	return nil
}

func (f *fakeRegistrationStore) UpdateApps(ctx context.Context, registrationId, ownerUserId string, apps []AppInfo, labels map[string]string, at time.Time, sourceIP string) error {
	if f.appsErr != nil {
		return f.appsErr
	}
	f.appUpdates = append(f.appUpdates, appUpdate{
		registrationId: registrationId,
		ownerUserId:    ownerUserId,
		apps:           apps,
		labels:         labels,
		at:             at,
	})
	return nil
}

func (f *fakeRegistrationStore) UpdateHardware(ctx context.Context, registrationId, ownerUserId string, hardware map[string]any, labels map[string]string, at time.Time, sourceIP string) error {
	if f.hardwareErr != nil {
		return f.hardwareErr
	}
	f.hardwareUpdates = append(f.hardwareUpdates, hardwareUpdate{
		registrationId: registrationId,
		ownerUserId:    ownerUserId,
		hardware:       hardware,
		labels:         labels,
		at:             at,
	})
	return nil
}

func (f *fakeRegistrationStore) UpdateLastSeen(ctx context.Context, flush HeartbeatFlush) error {
	if f.lastSeenErr != nil {
		return f.lastSeenErr
	}
	f.lastSeen = append(f.lastSeen, flush.RegistrationId)
	f.lastSeenAts = append(f.lastSeenAts, flush.LastSeenAt)
	f.lastSeenFlushes = append(f.lastSeenFlushes, flush)
	return nil
}

func (f *fakeRegistrationStore) ClearConnectedNode(ctx context.Context, registrationId, ownerUserId, expectedNodeId string) error {
	f.cleared = append(f.cleared, registrationId)
	f.clearedOwners = append(f.clearedOwners, ownerUserId)
	f.clearedExpectations = append(f.clearedExpectations, expectedNodeId)
	return nil
}

func (f *fakeRegistrationStore) WorkerByIdentityId(ctx context.Context, identityId, ownerUserId string) (*RegistrationRow, error) {
	f.lookupOwners = append(f.lookupOwners, ownerUserId)
	if f.existing != nil && f.existing.IdentityId == identityId {
		cp := *f.existing
		return &cp, nil
	}
	return nil, nil
}

func (f *fakeRegistrationStore) WorkersForUser(ctx context.Context, ownerUserId string) ([]RegistrationRow, error) {
	out := make([]RegistrationRow, 0, len(f.byUser))
	for _, row := range f.byUser {
		if row.OwnerUserId == ownerUserId {
			out = append(out, row)
		}
	}
	return out, nil
}

func (f *fakeRegistrationStore) CreateInvocation(ctx context.Context, row InvocationRow) error {
	return nil
}

func (f *fakeRegistrationStore) IdentityByTokenHash(ctx context.Context, tokenHash string) (*WorkerIdentity, error) {
	return nil, nil
}

// identity, identityErr and revokedIdentities are the design D1/D3/D9 surface:
// what the live re-check reads back, whether that read fails, and which
// credentials the reclaim path revoked.
func (f *fakeRegistrationStore) IdentityById(ctx context.Context, identityId, ownerUserId string) (*WorkerIdentity, error) {
	f.identityLookups = append(f.identityLookups, identityId)
	if f.identityErr != nil {
		return nil, f.identityErr
	}
	if f.identity == nil {
		return nil, nil
	}
	cp := *f.identity
	return &cp, nil
}

func (f *fakeRegistrationStore) RevokeIdentity(ctx context.Context, identityId string) error {
	f.revokedIdentities = append(f.revokedIdentities, identityId)
	return f.revokeIdentityErr
}

func (f *fakeRegistrationStore) RotateIdentity(ctx context.Context, identityId, ownerUserId string) (string, time.Time, error) {
	f.rotations = append(f.rotations, identityId)
	if f.rotateErr != nil {
		return "", time.Time{}, f.rotateErr
	}
	return f.rotatedToken, f.rotatedExpiry, nil
}

// testNodeId is the MEMQL_NODE_ID the test servers claim. Named rather than
// inlined so an assertion reads as "the node that held the stream" instead of
// as a matching string literal.
const testNodeId = "agent-7"

func newUpsertTestServer(store Store, now time.Time) *server {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return newServer(logger, store, NewRegistry(nil, func() time.Time { return now }), nil, func() time.Time { return now }, testNodeId)
}

func upsertTestIdentity() *WorkerIdentity {
	return &WorkerIdentity{
		IdentityId:  "ident-1",
		OwnerUserId: "user-1",
		Active:      true,
	}
}

func mustDescriptor(t *testing.T, raw string) *CapabilityDescriptor {
	t.Helper()
	d, err := ParseCapabilityDescriptor(raw)
	if err != nil {
		t.Fatalf("parse descriptor: %v", err)
	}
	return d
}

func runUpsert(t *testing.T, store *fakeRegistrationStore, register *memqlv1.Register) RegistrationRow {
	t.Helper()
	now := time.Date(2026, 6, 11, 12, 0, 0, 0, time.UTC)
	srv := newUpsertTestServer(store, now)
	descriptor, err := validateRegister(register)
	if err != nil {
		t.Fatalf("validateRegister: %v", err)
	}
	row, err := srv.upsertRegistration(context.Background(), upsertTestIdentity(), register, descriptor, now, "10.0.0.1:1234")
	if err != nil {
		t.Fatalf("upsertRegistration: %v", err)
	}
	return row
}

func existingRow(descriptor *CapabilityDescriptor) *RegistrationRow {
	return &RegistrationRow{
		ID:                   "reg-1",
		IdentityId:           "ident-1",
		OwnerUserId:          "user-1",
		Name:                 "mbp",
		Capabilities:         []string{CapabilityHeadless},
		CapabilityDescriptor: descriptor,
		Version:              "0.8.0",
		RegisteredAt:         time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
}

// TestUpsertRegistration_NewWorkerCreates is the baseline: no
// existing row means a fresh CreateRegistration, no refresh.
func TestUpsertRegistration_NewWorkerCreates(t *testing.T) {
	store := &fakeRegistrationStore{}
	row := runUpsert(t, store, &memqlv1.Register{
		Name:                     "mbp",
		Capabilities:             []string{CapabilityHeadless, CapabilityComputerUse},
		CapabilityDescriptorJson: validDescriptorJSON,
	})
	if len(store.created) != 1 || len(store.refreshed) != 0 {
		t.Fatalf("expected 1 create / 0 refresh, got %d / %d", len(store.created), len(store.refreshed))
	}
	if row.ID == "" || row.CapabilityDescriptor == nil {
		t.Fatalf("created row incomplete: %+v", row)
	}
}

// TestUpsertRegistration_RefreshesChangedCapabilitiesAndDescriptor is
// the memql#1332 regression: a reconnect with a different
// capabilities list and a different descriptor must persist BOTH on
// the existing row, not just bump lastSeenAt.
func TestUpsertRegistration_RefreshesChangedCapabilitiesAndDescriptor(t *testing.T) {
	oldDesc := mustDescriptor(t, `{"platform":"darwin","displayServer":"quartz","computerUseAvailable":true,"actions":["screenshot"],"schemaVersion":1}`)
	store := &fakeRegistrationStore{existing: existingRow(oldDesc)}

	newDescJSON := `{"platform":"darwin","displayServer":"quartz","computerUseAvailable":true,"actions":["screenshot","mouse_move","key_type"],"schemaVersion":1}`
	row := runUpsert(t, store, &memqlv1.Register{
		Name:                     "mbp",
		Capabilities:             []string{CapabilityHeadless, CapabilityComputerUse},
		CapabilityDescriptorJson: newDescJSON,
		Version:                  "0.9.0",
	})

	if len(store.created) != 0 || len(store.refreshed) != 1 {
		t.Fatalf("expected 0 create / 1 refresh, got %d / %d", len(store.created), len(store.refreshed))
	}
	got := store.refreshed[0]
	if got.ID != "reg-1" {
		t.Fatalf("refresh must target the existing row, got id %q", got.ID)
	}
	if !got.RegisteredAt.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("registeredAt must be preserved, got %v", got.RegisteredAt)
	}
	if len(got.Capabilities) != 2 {
		t.Fatalf("capabilities not refreshed: %v", got.Capabilities)
	}
	if got.CapabilityDescriptor == nil || len(got.CapabilityDescriptor.Actions) != 3 {
		t.Fatalf("descriptor not refreshed: %+v", got.CapabilityDescriptor)
	}
	if got.Version != "0.9.0" {
		t.Fatalf("version not refreshed: %q", got.Version)
	}
	if row.ID != "reg-1" || row.CapabilityDescriptor == nil || len(row.CapabilityDescriptor.Actions) != 3 {
		t.Fatalf("returned row stale: %+v", row)
	}
	if len(store.lastSeen) != 0 {
		t.Fatalf("upsert must not also call UpdateLastSeen, got %v", store.lastSeen)
	}
}

// TestUpsertRegistration_DescriptorAddedWhereThereWasNone covers the
// cockpit-upgrade direction: an old row without a descriptor gains
// one when the upgraded worker reconnects.
func TestUpsertRegistration_DescriptorAddedWhereThereWasNone(t *testing.T) {
	store := &fakeRegistrationStore{existing: existingRow(nil)}
	runUpsert(t, store, &memqlv1.Register{
		Name:                     "mbp",
		Capabilities:             []string{CapabilityHeadless, CapabilityComputerUse},
		CapabilityDescriptorJson: validDescriptorJSON,
	})
	if len(store.refreshed) != 1 {
		t.Fatalf("expected 1 refresh, got %d", len(store.refreshed))
	}
	got := store.refreshed[0].CapabilityDescriptor
	if got == nil || got.DisplayServer != "quartz" || len(got.Actions) != 4 {
		t.Fatalf("descriptor not persisted on refresh: %+v", got)
	}
}

// TestUpsertRegistration_DescriptorOmittedClearsPersisted locks the
// omission semantics: when a re-registration no longer carries a
// descriptor, the refresh row carries nil so the store CLEARS the
// persisted one rather than keeping the stale copy.
func TestUpsertRegistration_DescriptorOmittedClearsPersisted(t *testing.T) {
	oldDesc := mustDescriptor(t, validDescriptorJSON)
	store := &fakeRegistrationStore{existing: existingRow(oldDesc)}
	row := runUpsert(t, store, &memqlv1.Register{
		Name:         "mbp",
		Capabilities: []string{CapabilityHeadless},
	})
	if len(store.refreshed) != 1 {
		t.Fatalf("expected 1 refresh, got %d", len(store.refreshed))
	}
	if store.refreshed[0].CapabilityDescriptor != nil {
		t.Fatalf("omitted descriptor must clear the persisted one, got %+v", store.refreshed[0].CapabilityDescriptor)
	}
	if row.CapabilityDescriptor != nil {
		t.Fatalf("returned row must drop the descriptor, got %+v", row.CapabilityDescriptor)
	}
}

// TestUpsertRegistration_LegacyWorkerUnchanged: a worker that never
// sent a descriptor keeps registering with none -- before and after.
func TestUpsertRegistration_LegacyWorkerUnchanged(t *testing.T) {
	store := &fakeRegistrationStore{existing: existingRow(nil)}
	row := runUpsert(t, store, &memqlv1.Register{
		Name:         "mbp",
		Capabilities: []string{CapabilityHeadless},
	})
	if len(store.refreshed) != 1 {
		t.Fatalf("expected 1 refresh, got %d", len(store.refreshed))
	}
	got := store.refreshed[0]
	if got.CapabilityDescriptor != nil || row.CapabilityDescriptor != nil {
		t.Fatalf("legacy worker must stay descriptor-less: %+v", got.CapabilityDescriptor)
	}
	if len(got.Capabilities) != 1 || got.Capabilities[0] != CapabilityHeadless {
		t.Fatalf("legacy capabilities changed: %v", got.Capabilities)
	}
	if got.ID != "reg-1" {
		t.Fatalf("refresh must keep the existing row id, got %q", got.ID)
	}
}

// TestUpsertRegistration_RevokedRowRejected: a revoked registration
// must not be refreshed back to life.
func TestUpsertRegistration_RevokedRowRejected(t *testing.T) {
	revoked := existingRow(nil)
	revoked.RevokedAt = time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	store := &fakeRegistrationStore{existing: revoked}

	now := time.Date(2026, 6, 11, 12, 0, 0, 0, time.UTC)
	srv := newUpsertTestServer(store, now)
	register := &memqlv1.Register{Name: "mbp", Capabilities: []string{CapabilityHeadless}}
	descriptor, err := validateRegister(register)
	if err != nil {
		t.Fatalf("validateRegister: %v", err)
	}
	if _, err := srv.upsertRegistration(context.Background(), upsertTestIdentity(), register, descriptor, now, ""); err == nil {
		t.Fatalf("expected revoked-worker error")
	}
	if len(store.refreshed) != 0 || len(store.created) != 0 {
		t.Fatalf("revoked row must not be written: %d created / %d refreshed", len(store.created), len(store.refreshed))
	}
}

// fakeEngineExecutor captures the raw queries EngineStore emits, and the
// CONTEXT each was executed on. The context matters as much as the query
// string here: v1:worker:registration is owner-tiered, so a call on an
// actor-less context is refused by the write guard (or silently reads nothing)
// no matter how correct its arguments are.
type fakeEngineExecutor struct {
	queries []string
	ctxs    []context.Context
}

func (f *fakeEngineExecutor) Execute(ctx context.Context, query string) (*memqlengine.ExecuteResult, error) {
	f.queries = append(f.queries, query)
	f.ctxs = append(f.ctxs, ctx)
	return nil, nil
}

// actorUserId reads back the actor the store stamped, or "" when it stamped
// none.
func actorUserId(ctx context.Context) string {
	ac, ok := auth.AccessFromContext(ctx)
	if !ok || ac == nil {
		return ""
	}
	return ac.UserId
}

// TestEngineStoreRefreshRegistration_WireShape asserts the engine
// mutation EngineStore.RefreshRegistration emits: the right mutation
// name, the refreshed fields, and `"capabilityDescriptor":null` when
// the row carries no descriptor (which the mutation coalesces to {}
// -- the clear path).
func TestEngineStoreRefreshRegistration_WireShape(t *testing.T) {
	eng := &fakeEngineExecutor{}
	store := &EngineStore{Engine: eng}

	desc := mustDescriptor(t, validDescriptorJSON)
	row := RegistrationRow{
		ID: "reg-1",
		// The owner is not decoration: ownerActor refuses a blank one, so a
		// row without it never reaches the engine at all.
		OwnerUserId:          "user-1",
		Name:                 "mbp",
		Capabilities:         []string{CapabilityHeadless, CapabilityComputerUse},
		CapabilityDescriptor: desc,
		Version:              "0.9.0",
		BuildTag:             "computeruse",
		LastSeenAt:           time.Date(2026, 6, 11, 12, 0, 0, 0, time.UTC),
		LastConnectedFromIP:  "10.0.0.1:1234",
	}
	if err := store.RefreshRegistration(context.Background(), row); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if len(eng.queries) != 1 {
		t.Fatalf("expected 1 engine call, got %d", len(eng.queries))
	}
	q := eng.queries[0]
	// Top-level arguments are spelled `k: v` since memql#5004; only values
	// nested inside an object argument (displayServer, below) stay JSON. The
	// prior spelling asserted the content of a statement the parser refused.
	for _, want := range []string{
		"refreshWorkerRegistration(",
		`registrationId: "reg-1"`,
		`"displayServer":"quartz"`,
		`version: "0.9.0"`,
		`buildTag: "computeruse"`,
	} {
		if !strings.Contains(q, want) {
			t.Fatalf("query missing %q:\n%s", want, q)
		}
	}

	// Nil descriptor serializes as null -> coalesced to {} by the
	// mutation, clearing the persisted descriptor.
	row.CapabilityDescriptor = nil
	if err := store.RefreshRegistration(context.Background(), row); err != nil {
		t.Fatalf("refresh without descriptor: %v", err)
	}
	if !strings.Contains(eng.queries[1], `capabilityDescriptor: null`) {
		t.Fatalf("nil descriptor must serialize as null:\n%s", eng.queries[1])
	}
}

func TestUpsertRegistration_ReclaimsSameMachineByMachineId(t *testing.T) {
	// Re-pair mints a new worker token (new identityId). Without reclaim that
	// inserts a second registration for the same Mac -- the prod duplicate
	// lineage. A stable machineId label must refresh the existing row and
	// rebind identityId instead.
	old := existingRow(nil)
	old.IdentityId = "ident-old"
	old.Labels = map[string]string{LabelMachineId: "install-uuid-1"}
	old.Platform = map[string]any{"hostname": "MacBook.local", "os": "darwin", "arch": "arm64"}
	store := &fakeRegistrationStore{byUser: []RegistrationRow{*old}}

	now := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	srv := newUpsertTestServer(store, now)
	register := &memqlv1.Register{
		Name:         "MacBook.local",
		Capabilities: []string{CapabilityHeadless},
		Labels:       map[string]string{LabelMachineId: "install-uuid-1"},
		Platform:     &memqlv1.PlatformInfo{Hostname: "MacBook.local", Os: "darwin", Arch: "arm64"},
		Concurrency:  map[string]uint32{CapabilityHeadless: 1},
	}
	identity := &WorkerIdentity{IdentityId: "ident-new", OwnerUserId: "user-1", Active: true}
	descriptor, err := validateRegister(register)
	if err != nil {
		t.Fatalf("validateRegister: %v", err)
	}
	row, err := srv.upsertRegistration(context.Background(), identity, register, descriptor, now, "10.0.0.1:9")
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if len(store.created) != 0 || len(store.refreshed) != 1 {
		t.Fatalf("want reclaim refresh, got create=%d refresh=%d", len(store.created), len(store.refreshed))
	}
	if row.ID != "reg-1" {
		t.Fatalf("row id = %q, want reg-1", row.ID)
	}
	if row.IdentityId != "ident-new" {
		t.Fatalf("identityId = %q, want rebound ident-new", row.IdentityId)
	}
	if store.refreshed[0].IdentityId != "ident-new" {
		t.Fatalf("refresh did not rebind identityId: %+v", store.refreshed[0])
	}
}

func TestUpsertRegistration_DoesNotReclaimRevokedMachine(t *testing.T) {
	old := existingRow(nil)
	old.IdentityId = "ident-old"
	old.RevokedAt = time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	old.Labels = map[string]string{LabelMachineId: "install-uuid-1"}
	store := &fakeRegistrationStore{byUser: []RegistrationRow{*old}}
	row := runUpsert(t, store, &memqlv1.Register{
		Name:         "mbp",
		Capabilities: []string{CapabilityHeadless},
		Labels:       map[string]string{LabelMachineId: "install-uuid-1"},
		Platform:     &memqlv1.PlatformInfo{Hostname: "MacBook.local", Os: "darwin", Arch: "arm64"},
		Concurrency:  map[string]uint32{CapabilityHeadless: 1},
	})
	if len(store.created) != 1 {
		t.Fatalf("revoked row must not be reclaimed; create=%d", len(store.created))
	}
	if row.ID == "reg-1" {
		t.Fatal("new registration must not reuse the revoked id")
	}
}

func (f *fakeRegistrationStore) UpdatePermissions(_ context.Context, _, _ string, p map[string]any) error {
	if f.permissionErr != nil {
		return f.permissionErr
	}
	f.permissionUpdates = append(f.permissionUpdates, p)
	return nil
}

func TestRegistrationPublishesTheReportedAppCapabilitiesToTheLiveWorker(t *testing.T) {
	store := &fakeRegistrationStore{}
	srv := newUpsertTestServer(store, time.Now())
	register := registerMsg([]string{CapabilityHeadless}, "")
	register.AppDescriptors = []*memqlv1.AppDescriptor{
		{Id: AppIdCodex, Harness: HarnessCodexAppServer, InferenceOnly: true, StructuredResult: true},
	}
	session, err := srv.admitRegistration(t.Context(), newFakeCockpitStream(), upsertTestIdentity(), register, "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	defer session.close(nil)
	descriptor, ok := session.worker.AppDescriptor(AppIdCodex)
	if !ok || !descriptor.InferenceOnly || !descriptor.StructuredResult || descriptor != store.created[0].AppDescriptors[0] {
		t.Fatalf("descriptor on live worker disagrees with registered capability: %+v", descriptor)
	}
}
