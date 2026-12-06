package memql

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/provenance"
)

// work_scope_write_refusal_db_test.go -- the question a caller asks before it
// writes a row it found by itself: would the Work destination rules refuse this
// caller a write onto this stored row?
//
// The transfer of a leaver's rows asks it (integrations/identity
// ownership_transfer.go). It lists a person's rows from the table, in every
// destination, and writes each through the engine; the write of a row kept in
// another destination is refused, internal origin included, and before the
// question existed the transfer stopped there with the rows before it moved,
// the rest not, and no audit entry.
//
// The answer is held here to the write's own: for every stored row and every
// caller, the question refuses exactly when the write is refused.

func TestWorkDestinationWriteRefusalIsWhatTheWriteReturns(t *testing.T) {
	e, _, _ := sharedReadMergeEngine(t)
	w := newLibraryRecordWorld(t, e)
	elsewhere := *w.scoped
	elsewhere.WorkScope = "site:canvas:sandbox"

	osEvent := w.event(w.os, "Dentist at three")
	theirEvent := w.event(w.deployable, "Poster review")
	note := w.note()
	require.NoError(t, w.record(w.os, osEvent, "record", "calendar_event", "Dentist at three"))
	require.NoError(t, w.record(w.os, note, "record", "note", "Shopping list"))
	recordOf := func(source string) string {
		rows := w.rows(w.os, fmt.Sprintf(`query libraryArtifactBySourceConceptRef(sourceConceptRef:%s)`, parser.QuoteString(source)))
		require.Len(t, rows, 1)
		return fmt.Sprint(rows[0]["id"])
	}

	rows := []struct{ name, concept, id string }{
		{"a calendar event made in MemQL OS", "v1:calendar:calendarEvent", osEvent},
		{"a calendar event made in the deployable", "v1:calendar:calendarEvent", theirEvent},
		{"the Library's record of the MemQL OS event", conceptLibraryArtifact, recordOf(osEvent)},
		{"a Library record of something that is not Work", conceptLibraryArtifact, recordOf(note)},
	}
	callers := []struct {
		name string
		ctx  context.Context
	}{
		{"MemQL OS", w.os},
		{"the deployable", w.deployable},
		{"another destination", auth.ContextWithAccessAsGiven(w.os, &elsewhere)},
	}
	// What each pair must answer, so the parity below cannot pass by both
	// halves refusing everything or nothing.
	refused := map[string]bool{
		"a calendar event made in MemQL OS/the deployable":               true,
		"a calendar event made in MemQL OS/another destination":          true,
		"a calendar event made in the deployable/MemQL OS":               true,
		"a calendar event made in the deployable/another destination":    true,
		"the Library's record of the MemQL OS event/the deployable":      true,
		"the Library's record of the MemQL OS event/another destination": true,
	}

	for _, row := range rows {
		for _, caller := range callers {
			t.Run(row.name+"/"+caller.name, func(t *testing.T) {
				stored := storedVersionOf(t, e, row.concept, row.id)
				require.NotNil(t, stored)
				refusal := e.WorkDestinationWriteRefusal(caller.ctx, row.concept, stored)

				// The write the transfer makes: the owner field alone, as the
				// engine's own write on the caller's behalf.
				ctx := provenance.ContextWithProvenance(auth.ContextWithInternalOrigin(caller.ctx), provenance.Direct("rawUpdate:"+row.concept))
				_, _, written := e.executeWrite(ctx, MutationNode{Concept: row.concept, ID: row.id, PayloadRaw: fmt.Sprintf(`{"ownerUserId":%q}`, w.owner)}, true)

				if refused[row.name+"/"+caller.name] {
					require.ErrorIs(t, refusal, errWorkScope, "the question")
					require.Error(t, written, "the write the question said would be refused went through")
					require.NotContains(t, written.Error(), "has no row", "the refusal is the row's, not a write that found nothing")
					return
				}
				require.NoError(t, refusal, "the question refused a write the destination rules allow")
				require.NoError(t, written)
			})
		}
	}
}
