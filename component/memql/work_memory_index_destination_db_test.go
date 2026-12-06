package memql

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/core/id"
)

// work_memory_index_destination_db_test.go -- the engine's two memory triggers
// index a source where it is kept.
//
// Work is kept apart by destination: MemQL OS, and each installed deployable.
// A conversation, a run and the evidence indexed from them are all Work. The
// triggers start from an event, on a context with no destination, which is
// MemQL OS, and they borrowed the source's owner there: a conversation or a
// run kept in a deployable read as nothing, and the trigger failed on every
// update of one (review finding I6). What a deployable's session remembered
// came only from recall's own bounded backfill.
//
// The trigger now asks where the source is kept (WorkRowDestination) and
// indexes there: the evidence is stamped with that destination and filed in
// that destination's memory domain, so it is recalled from that destination
// and from no other.

type embeddingCall struct{ node, destination string }

// memoryTriggerWorld is one person with an embedder that records where each
// embedding was asked for.
type memoryTriggerWorld struct {
	t      *testing.T
	e      *MemQLEngine
	person context.Context
	owner  string

	mu       sync.Mutex
	embedded []embeddingCall
}

func newMemoryTriggerWorld(t *testing.T) *memoryTriggerWorld {
	t.Helper()
	e, _, _ := readMergeTestEngine(t)
	previous := auth.InstalledCapabilityCatalog()
	auth.SetCapabilityCatalog(nil)
	t.Cleanup(func() { auth.SetCapabilityCatalog(previous) })
	person := askTestActor()
	access, _ := auth.AccessFromContext(person)
	w := &memoryTriggerWorld{t: t, e: e, person: person, owner: access.UserId}

	binding, err := e.ReadEmbedderBinding(person)
	if err != nil {
		for _, write := range []struct {
			name string
			args map[string]any
		}{
			{"platform.recordEmbedderBindingPlan", map[string]any{"bindingId": "active", "providerRef": "memory-index-test", "dimensions": 1536}},
			{"platform.activateEmbedderBinding", map[string]any{"bindingId": "active", "activatedAt": time.Now().UTC().Format(time.RFC3339Nano)}},
		} {
			write.args["versionTime"] = time.Now().UTC().Format(time.RFC3339Nano)
			call, _ := parser.RenderCall(write.name, write.args)
			_, err := e.Execute(auth.ContextWithInternalOrigin(person), "mutation "+call)
			require.NoError(t, err)
		}
		binding, err = e.ReadEmbedderBinding(person)
	}
	require.NoError(t, err)
	table, err := EnsureEmbeddingVectorTable(person, e.database().DB, binding.ProviderRef, binding.Dimensions)
	require.NoError(t, err)
	require.NoError(t, e.integrations.Register(memoryIndexTestIntegration{handler: func(c context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
		w.mu.Lock()
		w.embedded = append(w.embedded, embeddingCall{node: args["nodeId"].(string), destination: currentWorkScope(c)})
		w.mu.Unlock()
		vector := "[1," + strings.Repeat("0,", binding.Dimensions-2) + "0]"
		_, err := e.database().DB.ExecContext(c, `INSERT INTO `+table+`(id,concept,vector_field,embedding) VALUES($1,$2,'content',$3::vector) ON CONFLICT(id,vector_field) DO NOTHING`, args["nodeId"], conversationEvidenceConcept, vector)
		return nil, err
	}}))
	return w
}

// in is the person's own session for a destination ("" is MemQL OS).
func (w *memoryTriggerWorld) in(destination string) context.Context {
	access, _ := auth.AccessFromContext(w.person)
	session := *access
	session.WorkScope = destination
	return auth.ContextWithAccessAsGiven(w.person, &session)
}

// conversation is a conversation of the person's kept in a destination, with
// one finished exchange in it.
func (w *memoryTriggerWorld) conversation(destination, prompt string) string {
	w.t.Helper()
	session := w.in(destination)
	conversation := askTestConversation(w.t, w.e, session)
	turn := AskTurn{ID: "t-" + id.NewShortId(), Prompt: prompt, Answer: "Understood.", State: "done", StartedAt: time.Now().UTC()}
	require.NoError(w.t, w.e.askSave(session, conversation, "Preference", askTranscript{Turns: []AskTurn{turn}}))
	return conversation
}

// succeededRun is a finished run of the person's, kept in a destination, that
// answered in the conversation.
func (w *memoryTriggerWorld) succeededRun(destination, conversation string) string {
	w.t.Helper()
	session := auth.ContextWithInternalOrigin(w.in(destination))
	goal, run := "memory-goal-"+id.NewShortId(), "memory-run-"+id.NewShortId()
	for _, write := range []struct {
		name string
		args map[string]any
	}{
		{"createWorkGoal", map[string]any{"goalId": goal, "statement": "Answer in the conversation", "origin": "user"}},
		{"createWorkRun", map[string]any{
			"runId": run, "goalId": goal, "automationName": "memory", "templateFingerprint": "test",
			"triggeredBy": "manual", "status": "running", "startedAt": time.Now().UTC().Format(time.RFC3339Nano),
			"input": map[string]any{"conversation": map[string]any{"id": conversation}},
		}},
		{"updateWorkRun", map[string]any{"runId": run, "status": "succeeded", "endedAt": time.Now().UTC().Format(time.RFC3339Nano)}},
	} {
		call, err := parser.RenderCall(write.name, write.args)
		require.NoError(w.t, err)
		_, err = w.e.Execute(session, "mutation "+call)
		require.NoError(w.t, err, write.name)
	}
	return run
}

// trigger is one of the engine's memory triggers as the executor presents it:
// its own synthetic actor under internal origin, with no destination.
func memoryTrigger(name string) context.Context {
	return auth.ContextWithInternalOrigin(auth.ContextWithAccess(context.Background(), auth.AutomationActor(auth.AutomationOriginEngine, name)))
}

// evidence is the stored evidence rows indexed from one conversation.
func (w *memoryTriggerWorld) evidence(conversation string) []map[string]any {
	w.t.Helper()
	rows, err := w.e.database().DB.QueryContext(context.Background(),
		`SELECT DISTINCT ON (id) payload FROM "MemoryNodes" WHERE concept=$1 AND payload->>'ownerUserId'=$2 AND payload->>'conversationId'=$3 ORDER BY id, "createdAt" DESC`,
		conversationEvidenceConcept, w.owner, BareShortId(conversation))
	require.NoError(w.t, err)
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw []byte
		require.NoError(w.t, rows.Scan(&raw))
		var row map[string]any
		require.NoError(w.t, json.Unmarshal(raw, &row))
		out = append(out, row)
	}
	require.NoError(w.t, rows.Err())
	return out
}

func (w *memoryTriggerWorld) embeddedIn() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, call := range w.embedded {
		out = append(out, call.destination)
	}
	w.embedded = nil
	return out
}

func TestTheMemoryTriggersIndexASourceWhereItIsKept(t *testing.T) {
	w := newMemoryTriggerWorld(t)
	for _, tc := range []struct{ name, destination string }{
		{"MemQL OS", ""},
		{"a deployable", destinationCanvas},
	} {
		t.Run("a conversation updated in "+tc.name, func(t *testing.T) {
			conversation := w.conversation(tc.destination, "For reports in "+tc.name+", I prefer concise bullet points.")
			_, err := w.e.indexConversationMemoryBuiltin(memoryTrigger("indexConversationMemoryOnUpdate"),
				map[string]any{"conversationId": conversation, "ownerUserId": w.owner}, 0)
			require.NoError(t, err)
			w.requireIndexedIn(t, conversation, tc.destination)
		})
		t.Run("a run that succeeded in "+tc.name, func(t *testing.T) {
			conversation := w.conversation(tc.destination, "After the run in "+tc.name+", remember the ledger is closed on Fridays.")
			run := w.succeededRun(tc.destination, conversation)
			_, err := w.e.indexConversationMemoryBuiltin(memoryTrigger("indexCompletedWorkMemory"),
				map[string]any{"runId": run, "ownerUserId": w.owner}, 0)
			require.NoError(t, err)
			w.requireIndexedIn(t, conversation, tc.destination)
		})
	}
}

// Where the trigger's own actor stands decides nothing: a source is indexed
// where IT is kept. Back to MemQL OS is the case that needs saying, because ""
// is where the source is and not "names no destination", which is how the
// ordinary install of an actor reads it.
func TestTheMemoryTriggersIndexASourceWhereItIsKeptWhereverTheTriggerStands(t *testing.T) {
	w := newMemoryTriggerWorld(t)
	standing := func(name string) context.Context {
		ctx := memoryTrigger(name)
		trigger, _ := auth.AccessFromContext(ctx)
		there := *trigger
		there.WorkScope = destinationStudio
		return auth.ContextWithAccessAsGiven(ctx, &there)
	}
	for _, tc := range []struct{ name, destination string }{
		{"MemQL OS", ""},
		{"another deployable", destinationCanvas},
	} {
		t.Run("a conversation kept in "+tc.name, func(t *testing.T) {
			conversation := w.conversation(tc.destination, "From a trigger standing elsewhere, for "+tc.name+": I prefer short summaries.")
			_, err := w.e.indexConversationMemoryBuiltin(standing("indexConversationMemoryOnUpdate"),
				map[string]any{"conversationId": conversation, "ownerUserId": w.owner}, 0)
			require.NoError(t, err)
			w.requireIndexedIn(t, conversation, tc.destination)
		})
		t.Run("a run that succeeded in "+tc.name, func(t *testing.T) {
			conversation := w.conversation(tc.destination, "From a trigger standing elsewhere, after the run in "+tc.name+": the ledger closes on Fridays.")
			run := w.succeededRun(tc.destination, conversation)
			_, err := w.e.indexConversationMemoryBuiltin(standing("indexCompletedWorkMemory"),
				map[string]any{"runId": run, "ownerUserId": w.owner}, 0)
			require.NoError(t, err)
			w.requireIndexedIn(t, conversation, tc.destination)
		})
	}
}

// requireIndexedIn holds that the conversation's one exchange was embedded in
// the destination, stamped with it, and filed in that destination's domain.
func (w *memoryTriggerWorld) requireIndexedIn(t *testing.T, conversation, destination string) {
	t.Helper()
	require.Equal(t, []string{destination}, w.embeddedIn(), "the exchange is embedded once, where its conversation is kept")
	rows := w.evidence(conversation)
	require.Len(t, rows, 1)
	stamp, _ := rows[0]["workScope"].(string)
	require.Equal(t, destination, stamp, "the evidence is kept where its conversation is")
	require.Equal(t, conversationMemoryDomain(w.in(destination), w.owner), rows[0]["domainId"],
		"and filed in that destination's memory domain, which is the one its recall searches")
}

// A source the trigger cannot place is refused: "" would be an answer (MemQL
// OS), and the owner the event named must own the source.
func TestTheMemoryTriggersRefuseASourceTheyCannotPlace(t *testing.T) {
	w := newMemoryTriggerWorld(t)
	conversation := w.conversation(destinationCanvas, "Keep this where it was said.")
	run := w.succeededRun(destinationCanvas, conversation)
	const stranger = "v1:identity:user:somebody-else"
	// The refusal names the placement, so a person reading the automation's
	// failure can tell a source nobody could place from a conversation that
	// is gone.
	const refusal = "could not tell where its source is kept"
	_, err := w.e.indexConversationMemoryBuiltin(memoryTrigger("indexConversationMemoryOnUpdate"),
		map[string]any{"conversationId": conversation, "ownerUserId": stranger}, 0)
	require.ErrorContains(t, err, refusal)
	_, err = w.e.indexConversationMemoryBuiltin(memoryTrigger("indexCompletedWorkMemory"),
		map[string]any{"runId": run, "ownerUserId": stranger}, 0)
	require.ErrorContains(t, err, refusal)
	require.Empty(t, w.embeddedIn())
	require.Empty(t, w.evidence(conversation))
}

// A person indexing their own conversation stays where they are acting: the
// lookup is the cluster's, and a conversation kept elsewhere is not theirs to
// index from here.
func TestAPersonIndexesOnlyWhereTheyAreActing(t *testing.T) {
	w := newMemoryTriggerWorld(t)
	conversation := w.conversation(destinationCanvas, "Said in the deployable.")
	_, err := w.e.indexConversationMemoryBuiltin(w.in(""), map[string]any{"conversationId": conversation}, 0)
	require.Error(t, err, "MemQL OS does not read a deployable's conversation")
	require.Empty(t, w.embeddedIn())
	_, err = w.e.indexConversationMemoryBuiltin(w.in(destinationCanvas), map[string]any{"conversationId": conversation}, 0)
	require.NoError(t, err)
	w.requireIndexedIn(t, conversation, destinationCanvas)
}
