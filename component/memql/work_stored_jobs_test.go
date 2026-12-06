package memql_test

// A STORED JOB IS SET UP FROM MEMQL OS.
//
// Work is kept apart by destination: MemQL OS, and each installed deployable.
// A person acts in the one they signed in to. A stored job has no sign-in to
// go by: an authored automation fires from an event or a schedule as its
// author, on a context that names no destination, which is MemQL OS. Armed
// from a deployable's page, it would run later in the person's MemQL OS work,
// which is not where they set it up and not what they could see from there
// (review finding I5).
//
// So a call acting in a deployable arms nothing, and is told where to go. This
// file holds the automation half; a responsibility is refused at the write
// (work_stored_jobs_db_test.go).

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
)

// countingActivationStore counts the reads, so a test can say a refusal came
// before any of them.
type countingActivationStore struct {
	*fakeActivationStore
	reads int
}

func (s *countingActivationStore) LoadBundle(ctx context.Context, id string) (memql.AuthoringBundleRow, error) {
	s.reads++
	return s.fakeActivationStore.LoadBundle(ctx, id)
}

func (s *countingActivationStore) LoadConstructs(ctx context.Context, id string) ([]memql.AuthoringConstructRow, error) {
	s.reads++
	return s.fakeActivationStore.LoadConstructs(ctx, id)
}

// authorStandingIn is a person's own actor acting in a Work destination ("" is
// MemQL OS).
func authorStandingIn(person, destination string) context.Context {
	ctx := auth.ContextWithUserActor(context.Background(), person)
	standing, _ := auth.AccessFromContext(ctx)
	there := *standing
	there.WorkScope = destination
	return auth.ContextWithAccessAsGiven(ctx, &there)
}

// armingFixture is one author with one approved bundle, and everything an
// activation would touch.
type armingFixture struct {
	owner     string
	bundle    memql.AuthoringBundleRow
	store     *countingActivationStore
	registry  *memql.AuthoredRuntimeRegistry
	scheduled []string
	audit     *recordingAuditSink
}

func newArmingFixture() *armingFixture {
	f := &armingFixture{owner: "user-a", store: &countingActivationStore{fakeActivationStore: newFakeStore()},
		registry: memql.NewAuthoredRuntimeRegistry(), audit: &recordingAuditSink{}}
	f.bundle = dryRunPassedBundle(f.owner)
	f.store.bundles[f.bundle.Id] = f.bundle
	f.store.constructs[f.bundle.Id] = bundleConstructs(f.owner, f.bundle.Id)
	return f
}

func (f *armingFixture) activate(ctx context.Context) error {
	_, err := memql.ActivateApprovedBundleWithStore(ctx, f.store, f.owner, f.bundle.Id, memql.AuthoredRuntimeDeps{
		Registry: f.registry,
		RegisterHook: func(c *memql.AuthoredConstruct) error {
			f.scheduled = append(f.scheduled, c.Name)
			return nil
		},
		Audit: f.audit,
	})
	return err
}

func TestArmingAnAutomationForACallActingInADeployableIsRefusedBeforeAnythingIsRead(t *testing.T) {
	for _, destination := range []string{"site:canvas:production", "site:canvas:sandbox"} {
		t.Run(destination, func(t *testing.T) {
			f := newArmingFixture()
			err := f.activate(authorStandingIn(f.owner, destination))
			if !errors.Is(err, memql.ErrStoredJobInMemQLOS) {
				t.Fatalf("err = %v, want the refusal that says where a stored job is set up", err)
			}
			if !strings.Contains(err.Error(), "MemQL OS") {
				t.Fatalf("refusal = %v, want it to say where to go", err)
			}
			if f.store.reads != 0 {
				t.Errorf("the store was read %d time(s) for a call that arms nothing", f.store.reads)
			}
			if len(f.store.bundleActive) != 0 || len(f.store.constructSet) != 0 {
				t.Errorf("a refused activation wrote: bundle %v, constructs %v", f.store.bundleActive, f.store.constructSet)
			}
			if _, armed := f.registry.Resolve(f.owner, "automation", "draftRefundReply"); armed {
				t.Error("the automation is resolvable after a refused activation")
			}
			if len(f.scheduled) != 0 || len(f.audit.events) != 0 {
				t.Errorf("a refused activation reached the scheduler (%v) or the audit (%d event(s))", f.scheduled, len(f.audit.events))
			}
		})
	}
}

// THE SAME PERSON IN MEMQL OS ARMS IT, and so does a caller with no actor on
// the context, which is how the engine's own callers and the existing tests
// reach this function.
func TestTheSameAuthorInMemQLOSStillArmsTheirAutomation(t *testing.T) {
	for name, ctx := range map[string]func(owner string) context.Context{
		"a person in MemQL OS":    func(owner string) context.Context { return authorStandingIn(owner, "") },
		"a context with no actor": func(string) context.Context { return context.Background() },
	} {
		t.Run(name, func(t *testing.T) {
			f := newArmingFixture()
			if err := f.activate(ctx(f.owner)); err != nil {
				t.Fatalf("activate: %v", err)
			}
			if len(f.store.bundleActive) != 1 || len(f.scheduled) != 1 || f.scheduled[0] != "draftRefundReply" {
				t.Fatalf("the bundle was not armed: active %v, scheduled %v", f.store.bundleActive, f.scheduled)
			}
		})
	}
}

// WHO MAY ARM IT IS STILL ASKED IN MEMQL OS: the destination rule is one more
// refusal, and takes the place of none.
func TestSomebodyElseInMemQLOSStillCannotArmTheBundle(t *testing.T) {
	f := newArmingFixture()
	_, err := memql.ActivateApprovedBundleWithStore(authorStandingIn("user-b", ""), f.store, "user-b", f.bundle.Id,
		memql.AuthoredRuntimeDeps{Registry: f.registry})
	if err == nil || errors.Is(err, memql.ErrStoredJobInMemQLOS) {
		t.Fatalf("err = %v, want the owner refusal", err)
	}
	if len(f.store.bundleActive) != 0 {
		t.Fatalf("somebody else's activation wrote: %v", f.store.bundleActive)
	}
}
