package work

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/core/airoute"
	"github.com/znasllc-io/memql/core/common"

	memqlengine "github.com/znasllc-io/memql/component/memql"
)

// work_destination_trigger_test.go -- the cluster's own work on one stored run
// happens where that run is kept.
//
// Work is kept apart by destination: MemQL OS, and each installed deployable.
// The answer check and the computer-use kill switch start from an event, on a
// context with no destination, which is MemQL OS. A run kept in a deployable is
// unreadable and unwritable from there, so the check failed on every such run
// ("not readable as its owner") and the kill switch neither found nor stopped
// one (review finding I6). Each now asks the engine where the run is kept and
// borrows its owner there.
//
// A fake engine has no row gate, so what is asserted is the DESTINATION ON
// EACH CALL, the standard recorder_test.go's header states. That a call made
// in the wrong destination reads nothing and writes nothing is the engine's
// rule, held by component/memql's own tests.

// destinationAsk is one question put to the engine's stored-destination lookup.
type destinationAsk struct {
	concept, id, owner string
	// asker is the actor the question was asked under ("" for none), and
	// person says that actor was not the cluster acting for itself.
	asker  string
	person bool
}

// destinationEngine is the validator's engine plus the engine's lookup of where
// a stored row is kept, answering per run id.
type destinationEngine struct {
	*judgeEngine
	stored map[string]string
	fail   error
	asked  []destinationAsk
	// callDestinations is the destination each model call was made in.
	callDestinations []string
}

func (e *destinationEngine) WorkRowDestination(ctx context.Context, concept, id, owner string) (string, error) {
	ask := destinationAsk{concept: concept, id: id, owner: owner}
	if ac, ok := auth.AccessFromContext(ctx); ok && ac != nil {
		ask.asker, ask.person = ac.UserId, !ac.Synthetic
	}
	e.asked = append(e.asked, ask)
	if e.fail != nil {
		return "", e.fail
	}
	return e.stored[id], nil
}

func (e *destinationEngine) CallAIStructured(ctx context.Context, req airoute.ResolveRequest, messages []common.ChatMessage, schema common.StructuredSchema) (memqlengine.StructuredAIResult, error) {
	destination := ""
	if ac, ok := auth.AccessFromContext(ctx); ok && ac != nil {
		destination = ac.WorkScope
	}
	e.callDestinations = append(e.callDestinations, destination)
	return e.judgeEngine.CallAIStructured(ctx, req, messages, schema)
}

const studio = "site:studio:production"

func TestTheAnswerCheckRunsWhereTheRunIsKept(t *testing.T) {
	for _, tc := range []struct{ name, stored, standing string }{
		{"a MemQL OS run", "", ""},
		{"a deployable's run", studio, ""},
		// The trigger's own actor already standing somewhere, as it would be
		// while it handles a row there: the next run is still checked where
		// THAT run is kept. Back to MemQL OS is the case that needs saying:
		// "" is an answer, and an install that reads it as "names none"
		// leaves the check in the place the trigger stood.
		{"a MemQL OS run, while the trigger stands in a deployable", "", "site:other:sandbox"},
		{"a deployable's run, while the trigger stands in another", studio, "site:other:sandbox"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i, judge := newValidatorIntegration(t)
			engine := &destinationEngine{judgeEngine: judge, stored: map[string]string{actRunId: tc.stored}}
			i.engine = engine

			caller := validatorCaller()
			if tc.standing != "" {
				trigger, _ := auth.AccessFromContext(caller)
				standing := *trigger
				standing.WorkScope = tc.standing
				caller = auth.ContextWithAccessAsGiven(caller, &standing)
			}
			if _, err := i.handleValidateAnswer(caller, validatorArgs(), 0); err != nil {
				t.Fatalf("validateAnswer: %v", err)
			}

			owner := "v1:identity:user:" + actOwner
			if len(engine.asked) != 1 {
				t.Fatalf("the run's destination was asked %d times, want once: %+v", len(engine.asked), engine.asked)
			}
			if ask := engine.asked[0]; ask.concept != runConcept || ask.id != actRunId || ask.owner != owner || ask.person {
				t.Errorf("asked %+v, want this run and the owner the event carried, asked as the automation and not as a person", ask)
			}

			calls := judge.recorded()
			if len(calls) == 0 || len(mutationsIn(judge.recordingEngine)) == 0 {
				t.Fatalf("the check read or wrote nothing, so where it acted was not asked: %s", judge.summary())
			}
			for _, c := range calls {
				if c.Actor != owner {
					t.Errorf("%s ran as %q, want the run's owner", c.Name(), c.Actor)
				}
				if c.Destination != tc.stored {
					t.Errorf("%s ran in %q, want %q, where the run is kept", c.Name(), c.Destination, tc.stored)
				}
			}
			if len(engine.callDestinations) != 1 || engine.callDestinations[0] != tc.stored {
				t.Errorf("the model was called in %q, want once in %q: its journal is the run's", engine.callDestinations, tc.stored)
			}
		})
	}
}

// A run the engine cannot find for the owner the event named is refused before
// anything is read as that owner. "" would be an answer (MemQL OS), so a
// lookup that failed must not become one.
func TestTheAnswerCheckRefusesARunItCannotPlace(t *testing.T) {
	for name, fail := range map[string]error{
		"no such run of that owner": sql.ErrNoRows,
		"the lookup failed":         context.DeadlineExceeded,
	} {
		t.Run(name, func(t *testing.T) {
			i, judge := newValidatorIntegration(t)
			i.engine = &destinationEngine{judgeEngine: judge, fail: fail}
			_, err := i.handleValidateAnswer(validatorCaller(), validatorArgs(), 0)
			if err == nil {
				t.Fatal("a run the engine could not place was checked")
			}
			if fail == sql.ErrNoRows && !strings.Contains(err.Error(), "not readable as") {
				t.Errorf("the refusal reads %q, want the one a run its owner cannot read gets", err)
			}
			if len(judge.recorded()) != 0 || judge.calls() != 0 {
				t.Errorf("read or called a model after the refusal: %s", judge.summary())
			}
		})
	}
}

// A person the check runs for keeps the destination they are acting in: where
// a person acts was decided at sign-in, and the lookup is the cluster's.
func TestTheAnswerCheckLeavesAPersonWhereTheyAre(t *testing.T) {
	owner := "v1:identity:user:" + actOwner
	for _, standing := range []string{"", studio} {
		i, judge := newValidatorIntegration(t)
		engine := &destinationEngine{judgeEngine: judge, stored: map[string]string{actRunId: "site:other:sandbox"}}
		i.engine = engine
		person := auth.ContextWithInternalOrigin(auth.ContextWithAccessAsGiven(context.Background(),
			&auth.AccessContext{UserId: owner, Role: auth.RoleWriter, WorkScope: standing}))
		if _, err := i.handleValidateAnswer(person, validatorArgs(), 0); err != nil {
			t.Fatalf("validateAnswer for the owner standing in %q: %v", standing, err)
		}
		if len(engine.asked) != 0 {
			t.Errorf("the lookup was asked for a person standing in %q: %+v", standing, engine.asked)
		}
		for _, c := range judge.recorded() {
			if c.Destination != standing {
				t.Errorf("%s ran in %q, want %q, where the person is acting", c.Name(), c.Destination, standing)
			}
		}
	}
}

// inWorkDestination puts an actor in the destination a stored row names, MemQL
// OS included, and changes nothing else about them.
func TestInWorkDestinationPutsTheActorWhereTheRowIs(t *testing.T) {
	for _, tc := range []struct{ name, standing, row string }{
		{"from MemQL OS to a deployable", "", studio},
		// "" is where the row is, not "no answer": the ordinary install
		// (auth.ContextWithAccess) would keep the standing destination here.
		{"from a deployable back to MemQL OS", studio, ""},
		{"from one deployable to another", studio, "site:other:sandbox"},
		{"already where the row is", studio, studio},
		{"already in MemQL OS", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := auth.ContextWithAccessAsGiven(context.Background(),
				&auth.AccessContext{UserId: "u-alice", Role: auth.RoleWriter, WorkScope: tc.standing})
			got, ok := auth.AccessFromContext(inWorkDestination(start, tc.row))
			if !ok || got == nil {
				t.Fatal("the actor was lost")
			}
			if got.WorkScope != tc.row {
				t.Errorf("the actor stands in %q, want %q, where the row is kept", got.WorkScope, tc.row)
			}
			if got.UserId != "u-alice" || got.Role != auth.RoleWriter {
				t.Errorf("the actor became %q with role %q; only the destination may change", got.UserId, got.Role)
			}
			// The actor it started from is somebody else's to keep using.
			if before, _ := auth.AccessFromContext(start); before.WorkScope != tc.standing {
				t.Errorf("the standing actor was moved to %q in place", before.WorkScope)
			}
		})
	}
	// With nobody acting there is nobody to place.
	if _, ok := auth.AccessFromContext(inWorkDestination(context.Background(), studio)); ok {
		t.Error("a context with no actor gained one")
	}
}

// killSwitchCaller is the engine's kill-switch automation as the executor
// presents it to the handler: its own synthetic actor, under internal origin.
func killSwitchCaller() context.Context {
	ctx := auth.ContextWithAccess(context.Background(), auth.AutomationActor(auth.AutomationOriginEngine, "killSwitchCancelsComputerUseRuns"))
	return auth.ContextWithInternalOrigin(ctx)
}

// keptIn is a running run's row as the running-runs read answers it for a run
// kept in a deployable: the stored stamp rides with the row.
func keptIn(row map[string]any, destination string) map[string]any {
	row["workScope"] = destination
	return row
}

// Turning computer use off is the person's decision about all their work, not
// about the place they happened to make it in. The cluster's kill switch lists
// their running runs in every destination, and asks each one to stop from the
// destination it is kept in -- the only place a run is written from.
func TestTheKillSwitchStopsEachRunWhereItIsKept(t *testing.T) {
	for name, caller := range map[string]context.Context{
		"the engine's kill-switch automation": killSwitchCaller(),
		"a trigger that carries no actor":     automationContext(),
	} {
		t.Run(name, func(t *testing.T) {
			i, eng := newTestIntegration(t)
			var listed []bool
			var listedIn []string
			i.runningRuns = func(ctx context.Context, _ string) ([]map[string]any, error) {
				listed = append(listed, readsEveryDestination(ctx))
				ac, _ := auth.AccessFromContext(ctx)
				listedIn = append(listedIn, ac.WorkScope)
				return []map[string]any{
					runningRun("v1:work:run:r-os"),
					keptIn(runningRun("v1:work:run:r-studio"), studio),
					keptIn(runningRun("v1:work:run:r-canvas"), "site:canvas:sandbox"),
				}, nil
			}
			for _, run := range []string{"r-os", "r-studio", "r-canvas"} {
				eng.replyWhen("invocationsForRun", run, invocationRow("v1:work:run:"+run))
			}

			if _, err := i.handleCancelComputerUseRuns(caller, map[string]any{"ownerUserId": "u-alice"}, 0); err != nil {
				t.Fatalf("cancelComputerUseRuns: %v", err)
			}

			if len(listed) != 1 || !listed[0] {
				t.Fatalf("the running runs were listed %d time(s), in every destination = %v; want one list of the person's runs wherever they are kept", len(listed), listed)
			}
			want := map[string]string{
				"v1:work:run:r-os":     "",
				"v1:work:run:r-studio": studio,
				"v1:work:run:r-canvas": "site:canvas:sandbox",
			}
			updates := eng.callsTo("updateWorkRun")
			if len(updates) != len(want) {
				t.Fatalf("asked %d runs to stop, want all %d: %s", len(updates), len(want), eng.summary())
			}
			for _, c := range eng.recorded() {
				run, _ := c.Args(t)["runId"].(string)
				destination, known := want[run]
				if !known {
					t.Fatalf("%s named run %q, which was not listed", c.Name(), run)
				}
				if c.Actor != "u-alice" {
					t.Errorf("%s for %s ran as %q, want the owner's borrowed authority", c.Name(), run, c.Actor)
				}
				if c.Destination != destination {
					t.Errorf("%s for %s ran in %q, want %q, where that run is kept", c.Name(), run, c.Destination, destination)
				}
			}
		})
	}
}

// A person who calls the same handler keeps the destination they are acting
// in, for the list and for every write. A row cannot move them: where a person
// acts was decided at sign-in.
func TestTheKillSwitchLeavesAPersonWhereTheyAre(t *testing.T) {
	for _, standing := range []string{"", studio} {
		i, eng := newTestIntegration(t)
		var listed []bool
		i.runningRuns = func(ctx context.Context, _ string) ([]map[string]any, error) {
			listed = append(listed, readsEveryDestination(ctx))
			return []map[string]any{keptIn(runningRun("v1:work:run:r-elsewhere"), "site:other:sandbox")}, nil
		}
		eng.replyWhen("invocationsForRun", "r-elsewhere", invocationRow("v1:work:run:r-elsewhere"))
		person := auth.ContextWithInternalOrigin(auth.ContextWithAccessAsGiven(context.Background(),
			&auth.AccessContext{UserId: "u-alice", Role: auth.RoleWriter, WorkScope: standing}))
		if _, err := i.handleCancelComputerUseRuns(person, map[string]any{"ownerUserId": "u-alice"}, 0); err != nil {
			t.Fatalf("cancelComputerUseRuns for a person standing in %q: %v", standing, err)
		}
		if len(listed) != 1 || listed[0] {
			t.Errorf("a person standing in %q listed runs in every destination: %v", standing, listed)
		}
		calls := eng.recorded()
		if len(calls) == 0 {
			t.Fatal("nothing was asked of the engine, so where it was asked is not shown")
		}
		for _, c := range calls {
			if c.Destination != standing {
				t.Errorf("%s ran in %q, want %q, where the person is acting", c.Name(), c.Destination, standing)
			}
		}
	}
}

// inEveryDestination is the kill switch's list mark, built as
// CancelComputerUseRuns builds it inline for its one read. That the kill
// switch sets it is asserted on the context its list was read with
// (TestTheKillSwitchStopsEachRunWhereItIsKept); the tests below ask what the
// mark admits.
func inEveryDestination(ctx context.Context) context.Context {
	return context.WithValue(ctx, everyDestinationKey{}, true)
}

// The list itself: under the kill switch's mark each run is put to the row gate
// in the destination it is stored in, as the sweeps' are. Without the mark a
// borrowed owner is asked where they stand, so a person's own call still sees
// one destination.
func TestTheKillSwitchsListAdmitsEachRunWhereItIsKept(t *testing.T) {
	owner := func(standing string) context.Context {
		return inWorkDestination(ownerActor(context.Background(), "u-alice"), standing)
	}
	for _, tc := range []struct {
		name    string
		ctx     context.Context
		payload string
		want    string
	}{
		{"marked: a MemQL OS run, while standing in a deployable", inEveryDestination(owner(studio)), `{}`, ""},
		{"marked: a deployable's run, from MemQL OS", inEveryDestination(owner("")), `{"workScope":"site:studio:production"}`, studio},
		{"marked: another deployable's run", inEveryDestination(owner(studio)), `{"workScope":"site:other:sandbox"}`, "site:other:sandbox"},
		{"unmarked: a deployable's run, from MemQL OS", owner(""), `{"workScope":"site:studio:production"}`, ""},
		{"unmarked: a MemQL OS run, from a deployable", owner(studio), `{}`, studio},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seen, who, asked := "", "", false
			i := &Integration{admitRow: func(ctx context.Context, _ memorynodes.MemoryNode) bool {
				ac, _ := auth.AccessFromContext(ctx)
				seen, who, asked = ac.WorkScope, ac.UserId, true
				return true
			}}
			if !i.admitSweepRow(tc.ctx, memorynodes.MemoryNode{Payload: []byte(tc.payload)}) || !asked {
				t.Fatal("the row gate was not asked, or refused")
			}
			if seen != tc.want || who != "u-alice" {
				t.Fatalf("the row gate was asked as %q in %q, want the owner in %q", who, seen, tc.want)
			}
		})
	}

	// A stamp that cannot be read admits nothing, as for the sweeps.
	i := &Integration{admitRow: func(context.Context, memorynodes.MemoryNode) bool { return true }}
	if i.admitSweepRow(inEveryDestination(owner("")), memorynodes.MemoryNode{Payload: []byte(`{"workScope":7}`)}) {
		t.Fatal("a run whose stored destination cannot be read was admitted")
	}
}
