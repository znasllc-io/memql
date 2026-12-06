package memql

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// The reader owns the fixture's thousands of pipeline run versions. Only one
// visible goal points into them. A historical owner or goal reference must
// never authorize a current row, and the first version supplies its date.
func TestPersonalWorkGoalsReadOnlyVisibleFamilies(t *testing.T) {
	db, eng, _ := runHistoryFixture(t)
	ctx := clusterOwnerCtx(runHistoryOwner)
	first := time.Date(2026, 1, 11, 12, 0, 0, 0, time.UTC)
	_, err := db.ExecContext(ctx, `INSERT INTO "MemoryNodes" (id,concept,"createdAt","createdBy",schema,payload)
		SELECT 'v1:work:goal:'||slug,'v1:work:goal',?::timestamptz+age,'fixture','{}',
		       jsonb_build_object('ownerUserId',owner,'origin','user','status','open','statement',slug)
		FROM (VALUES ('target',interval '0 days','stranger'),('target',interval '1 day',?::text),
		             ('hidden',interval '0 days',?::text),('hidden',interval '1 day','stranger')) g(slug,age,owner)`,
		first, runHistoryOwner, runHistoryOwner)
	require.NoError(t, err)

	key, ok := memorynodes.LookupKeyFor("v1:work:run", "goalId", nil)
	require.True(t, ok)
	_, err = db.ExecContext(ctx, `CREATE TABLE memory_lookup (LIKE public.memory_lookup INCLUDING ALL)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO memory_lookup (key,value,id,created_at)
		SELECT ?,payload->>'goalId',id,"createdAt" FROM "MemoryNodes"
		WHERE concept='v1:work:run' AND payload->>'goalId' <> ''`, key)
	require.NoError(t, err)
	for _, tc := range []struct {
		name  string
		state *memorynodes.LookupTableState
		table bool
	}{
		{"before migration", nil, false},
		{"lookup ready", &memorynodes.LookupTableState{Reads: true, Ready: map[int16]bool{key: true}}, true},
		{"lookup refilling", &memorynodes.LookupTableState{Reads: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng.SetLookupTableState(tc.state)
			q, err := eng.PersonalWorkGoalsFor(ctx, nil, nil, nil, "")
			require.NoError(t, err)
			var rows []struct {
				ID   string
				Run  string
				Date time.Time
			}
			view := db.NewSelect().TableExpr("(?) h", q).ColumnExpr("h.id,h.run,h.date")
			if tc.table {
				require.Contains(t, view.String(), "memory_lookup v")
			} else {
				require.NotContains(t, view.String(), "memory_lookup v")
			}
			require.NoError(t, view.Scan(ctx, &rows))
			require.Len(t, rows, 1)
			require.Equal(t, "v1:work:goal:target", rows[0].ID)
			require.Equal(t, "v1:work:run:target-new", rows[0].Run)
			require.True(t, first.Equal(rows[0].Date), "%v", rows[0].Date)
			requireBuffersBelow(t, db, view.String(), 3000, "the goal directory must not read unrelated pipeline history")
		})
	}

	empty, err := eng.PersonalWorkGoalsFor(ctx, []string{}, nil, nil, "")
	require.NoError(t, err)
	count, err := db.NewSelect().TableExpr("(?) h", empty).Count(ctx)
	require.NoError(t, err)
	require.Zero(t, count)
}
