package memql

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
)

// work_row_destination_db_test.go -- where a stored Work row is kept, asked by
// the cluster for its own work on that row.
//
// Work is kept apart by destination: MemQL OS, and each installed deployable.
// A person acts in the destination they signed in to. The cluster's own work
// on one stored row has no sign-in to go by: the answer check of a finished
// run, the indexing of a conversation, the kill switch. Each starts from an
// event with no destination, which is MemQL OS, and a row kept in a deployable
// is unreadable from there. So the check never ran for a deployable's run, its
// conversations were never indexed, and a run using a machine was not asked to
// stop (review finding I6). This lookup is how that work learns where to act.
//
// It grants no row access. It answers one string, for a row whose id and owner
// the caller already named, and the read that follows runs under the ordinary
// rules in that destination.

const (
	destinationCanvas = "site:canvas:production"
	destinationStudio = "site:studio:sandbox"
)

func TestAStoredWorkRowsDestinationIsResolvedForTheClustersOwnWork(t *testing.T) {
	w := newWorkWriteWorld(t)
	there, deployableRun := w.deployable(destinationCanvas)
	deployableGoal := w.goalOf(there, deployableRun)
	conversationThere := askTestConversation(t, w.e, there)
	conversationHere := askTestConversation(t, w.e, w.owner)

	validator := auth.ContextWithAccess(context.Background(), auth.AutomationActor(auth.AutomationOriginEngine, "validateGoalAnswer"))
	sweep := auth.ContextWithAccess(context.Background(), auth.MaintenanceActor(auth.AutomationOriginEngine, "sweepWaitingWorkRuns"))
	// The cluster's automation already acting in a destination, as it is while
	// it handles one stored row: the next row is still resolved from its own.
	standing := *auth.AutomationActor(auth.AutomationOriginEngine, "validateGoalAnswer")
	standing.WorkScope = destinationStudio
	elsewhere := auth.ContextWithAccessAsGiven(context.Background(), &standing)

	for _, caller := range []struct {
		name string
		ctx  context.Context
	}{
		{"the engine's own automation", validator},
		{"the engine's automation standing in another destination", elsewhere},
		{"the maintenance principal", sweep},
		{"a detached worker, which carries no actor", context.Background()},
	} {
		t.Run(caller.name, func(t *testing.T) {
			for _, row := range []struct {
				name, concept, id, want string
			}{
				{"a MemQL OS run", conceptWorkRun, w.run, ""},
				{"a deployable's run", conceptWorkRun, deployableRun, destinationCanvas},
				{"a MemQL OS conversation", conceptAskConversation, conversationHere, ""},
				{"a deployable's conversation", conceptAskConversation, conversationThere, destinationCanvas},
			} {
				got, err := w.e.WorkRowDestination(caller.ctx, row.concept, row.id, w.user)
				require.NoError(t, err, row.name)
				require.Equal(t, row.want, got, row.name)
				// Either spelling of the owner's id names the same person.
				got, err = w.e.WorkRowDestination(caller.ctx, row.concept, row.id, BareShortId(w.user))
				require.NoError(t, err, row.name)
				require.Equal(t, row.want, got, row.name)
			}
		})
	}

	t.Run("a row that is not the named owner's is not found, which is not MemQL OS", func(t *testing.T) {
		// "" is an answer here: it is MemQL OS. A row the caller did not
		// name correctly must be an error, or a wrong owner would be handed
		// the person's MemQL OS work to read next.
		for _, id := range []string{w.run, deployableRun} {
			got, err := w.e.WorkRowDestination(validator, conceptWorkRun, id, "v1:identity:user:somebody-else")
			require.Error(t, err)
			require.Empty(t, got)
		}
		_, err := w.e.WorkRowDestination(validator, conceptWorkRun, "no-such-run", w.user)
		require.ErrorIs(t, err, sql.ErrNoRows, "no such row is the one answer a caller may read as \"not this owner's\"")
		// The right id under the wrong kind is not that row either.
		_, err = w.e.WorkRowDestination(validator, conceptAskConversation, deployableRun, w.user)
		require.Error(t, err)
	})

	t.Run("an owner must be named", func(t *testing.T) {
		// A system run is stored with an empty owner. A caller that lost the
		// owner on the way here must not be answered about one of those, and
		// must not be told "no such row" either: that reads as "not this
		// owner's", and nobody was named.
		for _, nobody := range []string{"", "   "} {
			for _, id := range []string{w.run, deployableRun} {
				got, err := w.e.WorkRowDestination(validator, conceptWorkRun, id, nobody)
				require.ErrorContains(t, err, "resolved for a named owner", "owner %q", nobody)
				require.NotErrorIs(t, err, sql.ErrNoRows, "owner %q", nobody)
				require.Empty(t, got)
			}
		}
	})

	t.Run("a person is refused: they act where they signed in", func(t *testing.T) {
		borrowed := auth.ContextWithUserActor(context.Background(), w.user)
		for name, person := range map[string]context.Context{
			"the owner in MemQL OS":             w.owner,
			"the owner in the row's own place":  there,
			"the owner, borrowed by the server": borrowed,
		} {
			got, err := w.e.WorkRowDestination(person, conceptWorkRun, deployableRun, w.user)
			require.Error(t, err, name)
			require.Empty(t, got, name)
		}
	})

	t.Run("only a run or a conversation is resolved", func(t *testing.T) {
		const refusal = "only a run or a conversation is"
		for _, concept := range []string{"v1:work:goal", conceptLibraryArtifact, "v1:identity:user", ""} {
			_, err := w.e.WorkRowDestination(validator, concept, w.run, w.user)
			require.ErrorContains(t, err, refusal, concept)
		}
		// A real row of another kind, asked for by its own id and its own
		// owner: the goal is kept by destination and names its owner the same
		// way, so nothing but the rule keeps it from being answered.
		for name, goal := range map[string]string{"a MemQL OS goal": w.goal, "a deployable's goal": deployableGoal} {
			got, err := w.e.WorkRowDestination(validator, "v1:work:goal", goal, w.user)
			require.ErrorContains(t, err, refusal, name)
			require.Empty(t, got, name)
		}
	})
}

// A row stored before owner ids were written in their canonical spelling names
// its owner by the bare id. It is the same person's row, and the cluster's
// work on it must still find where it is kept, whichever spelling the event
// carried.
func TestAStoredWorkRowsDestinationIsResolvedForAnOwnerStoredByBareId(t *testing.T) {
	w := newWorkWriteWorld(t)
	_, deployableRun := w.deployable(destinationCanvas)
	validator := auth.ContextWithAccess(context.Background(), auth.AutomationActor(auth.AutomationOriginEngine, "validateGoalAnswer"))
	for _, run := range []string{w.run, deployableRun} {
		changed, err := w.db.ExecContext(context.Background(),
			`UPDATE "MemoryNodes" SET payload = jsonb_set(payload, '{ownerUserId}', to_jsonb(?::text)) WHERE concept = ? AND id = ?`,
			BareShortId(w.user), conceptWorkRun, conceptWorkRun+":"+run)
		require.NoError(t, err)
		n, err := changed.RowsAffected()
		require.NoError(t, err)
		require.NotZero(t, n, "the stored run was not rewritten, so nothing below is about a bare owner id")
	}
	for _, row := range []struct{ name, id, want string }{
		{"a MemQL OS run", w.run, ""},
		{"a deployable's run", deployableRun, destinationCanvas},
	} {
		for _, owner := range []string{w.user, BareShortId(w.user)} {
			got, err := w.e.WorkRowDestination(validator, conceptWorkRun, row.id, owner)
			require.NoError(t, err, "%s, asked for %q", row.name, owner)
			require.Equal(t, row.want, got, "%s, asked for %q", row.name, owner)
		}
		// Somebody else is still not found.
		_, err := w.e.WorkRowDestination(validator, conceptWorkRun, row.id, "v1:identity:user:somebody-else")
		require.ErrorIs(t, err, sql.ErrNoRows, row.name)
	}
}

// goalOf is the goal a stored run belongs to, read as its owner in the
// destination the run is kept in.
func (w *workWriteWorld) goalOf(ctx context.Context, run string) string {
	w.t.Helper()
	meta, err := w.e.concepts.Get(conceptWorkRun)
	require.NoError(w.t, err)
	row, exists, err := w.e.loadPriorPayload(ctx, meta, conceptWorkRun+":"+run)
	require.NoError(w.t, err)
	require.True(w.t, exists)
	goal, _ := row["goalId"].(string)
	require.NotEmpty(w.t, goal)
	return goal
}
