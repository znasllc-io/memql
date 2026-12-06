package identity

// ownership_transfer_destination_db_test.go -- a leaver's Work kept in an
// installed deployable, against a real engine over the test database
// (ownership_transfer.go, "WHAT A TRANSFER LEAVES WHERE IT WAS"; the cast is
// ownership_transfer_boundary_db_test.go's).
//
// Work is kept apart by destination: MemQL OS, and each installed deployable.
// A stored Work row is changed only from its own destination, internal origin
// included, and the transfer lists a person's rows from the table, in every
// destination. Before it asked, a cluster owner's transfer of a leaver who had
// one row in a deployable stopped at that row: the concepts sorted before it
// had moved, the rest had not, and no audit entry was written.

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	componentAuth "github.com/znasllc-io/memql/component/auth"
)

const (
	eventConcept      = "v1:calendar:calendarEvent"
	canvasDestination = "site:canvas:production"
)

// event is a calendar event of the leaver's, kept in the destination named
// ("" is MemQL OS, whose rows carry no stamp).
func (c transferCast) event(t *testing.T, name, destination string) string {
	payload := map[string]any{
		"ownerUserId": "v1:identity:user:" + c.leaver, "title": name,
		"startsAt": "2027-01-10T15:00:00Z", "source": "native",
	}
	if destination != "" {
		payload["workScope"] = destination
	}
	return c.row(t, eventConcept, name+"-"+c.s, payload)
}

// inDeployable is the same caller in a session for an installed deployable.
func inDeployable(caller context.Context, destination string) context.Context {
	access, _ := componentAuth.AccessFromContext(caller)
	session := *access
	session.WorkScope = destination
	return componentAuth.ContextWithAccessAsGiven(caller, &session)
}

func TestATransferLeavesWorkKeptInAnotherDestinationAndFinishes(t *testing.T) {
	c := newTransferCast(t)
	ours, theirs := c.event(t, "os-event", ""), c.event(t, "canvas-event", canvasDestination)
	// A concept sorted after the calendar's: before the transfer asked, it was
	// never reached.
	note := c.note(t, "self-note", "self")

	answer, err := c.transfer(t, c.eng, personCall(c.owner, componentAuth.RoleOwner))
	require.NoError(t, err, "the transfer stopped at a row kept in another destination")

	require.Equal(t, c.heir, c.storedOwner(t, ours))
	require.Equal(t, c.heir, c.storedOwner(t, note), "the rows after the one left were not reached")
	require.Equal(t, c.leaver, c.storedOwner(t, theirs), "a deployable's Work was changed from MemQL OS")

	require.Equal(t, 2, answer.Moved)
	require.ElementsMatch(t, []transferRow{moved(eventConcept, ours), moved(noteConcept, note)}, answer.Rows)
	require.Equal(t, []transferRow{left(eventConcept, theirs, "work_destination")}, answer.Skipped)

	entries := c.auditEntries(t)
	require.Len(t, entries, 1, "one audit entry for the whole transfer")
	detail, _ := entries[0]["detail"].(map[string]any)
	require.NotNil(t, detail)
	require.EqualValues(t, 2, detail["rowCount"])
	require.EqualValues(t, 1, detail["skippedCount"])
	require.EqualValues(t, 1, detail["destinationCount"])
	require.Equal(t, "Work kept in an installed deployable, which is changed only from a session for that deployable", detail["skippedReason"])
	encoded, err := json.Marshal(detail["skipped"])
	require.NoError(t, err)
	var skipped []transferRow
	require.NoError(t, json.Unmarshal(encoded, &skipped))
	require.Equal(t, answer.Skipped, skipped, "the audit entry's list is not the answer's")
}

// A TRANSFER IS RUN FROM MEMQL OS. It is about everything a person owns, and a
// session for a deployable changes Work in that deployable alone: run there it
// would move the leaver's rows of one deployable and of every kind that is not
// Work, leave the rest, and say it had handed the person over.
func TestATransferIsNotRunFromADeployablesSession(t *testing.T) {
	c := newTransferCast(t)
	ours, theirs := c.event(t, "os-event", ""), c.event(t, "canvas-event", canvasDestination)
	note := c.note(t, "self-note", "self")

	_, err := c.transfer(t, c.eng, inDeployable(personCall(c.owner, componentAuth.RoleOwner), canvasDestination))
	require.ErrorContains(t, err, "is run from MemQL OS")

	for _, id := range []string{ours, theirs, note} {
		require.Equal(t, c.leaver, c.storedOwner(t, id), "a refused transfer moved %s", id)
	}
	require.Empty(t, c.auditEntries(t), "a refused transfer wrote an audit entry")
}
