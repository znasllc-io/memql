package memql

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
)

func TestArtifactCollectionPagesRealScopedLibraryRows(t *testing.T) {
	e, db, _ := sharedReadMergeEngine(t)
	owner, other := uniqueSuffix("artifact-page"), uniqueSuffix("other-artifact-page")
	ctx := clusterOwnerCtx(owner)
	for _, u := range []string{owner, other} {
		_, err := db.ExecContext(ctx, `INSERT INTO "MemoryNodes" (id,concept,"createdAt","createdBy",payload,schema)
SELECT 'v1:library:artifact:'||?||'-'||n,'v1:library:artifact',TIMESTAMPTZ '2026-01-10' + (n/2)*interval '1 second', ?,
jsonb_build_object('ownerUserId','v1:identity:user:'||?, 'lens','artifact','kind','file','source','uploaded','title','File '||n,'labels',jsonb_build_array('samples')), '{}' FROM generate_series(0,22) n`, u, u, u)
		require.NoError(t, err)
	}
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE "createdBy" IN (?,?)`, owner, other)
	})
	window := map[string]any{"sort": "newest", "label": "samples", "source": "uploaded", "kind": "file", "search": "File"}
	page, err := e.ReadArtifactCollection(ctx, window)
	require.NoError(t, err)
	first := page["rows"].([]map[string]any)
	require.Len(t, first, 10)
	require.Contains(t, first[0]["id"], owner)
	require.Contains(t, first[0], "createdAt")
	require.NotContains(t, first[0], "ownerUserId")
	token := page["cursor"].(string)
	require.NotEmpty(t, token)
	window["cursor"] = token
	_, err = e.ReadArtifactCollection(clusterOwnerCtx(other), window)
	require.ErrorContains(t, err, "cursor")
	for _, key := range []string{"pipelineId", "producedByRunId"} {
		_, err = e.ReadArtifactCollection(ctx, map[string]any{key: "sample", "source": "uploaded"})
		require.ErrorContains(t, err, "requires pipeline source")
		_, err = e.ReadArtifactCollection(ctx, map[string]any{key: ""})
		require.ErrorContains(t, err, "nonempty")
		_, err = e.ReadArtifactCollection(ctx, map[string]any{key: "sample", "cursor": token})
		require.ErrorContains(t, err, "cursor")
		scoped, err := e.ReadArtifactCollection(ctx, map[string]any{key: "sample"})
		require.NoError(t, err)
		require.Empty(t, scoped["rows"])
	}
	window["accountId"] = "other-account"
	_, err = e.ReadArtifactCollection(ctx, window)
	require.ErrorContains(t, err, "cursor")
	delete(window, "accountId")
	window["sort"] = "oldest"
	_, err = e.ReadArtifactCollection(ctx, window)
	require.ErrorContains(t, err, "cursor")
	window["sort"] = "newest"
	window["label"] = "other-label"
	_, err = e.ReadArtifactCollection(ctx, window)
	require.ErrorContains(t, err, "cursor")
	window["label"] = "samples"
	_, err = e.ReadArtifactCollection(context.Background(), window)
	require.ErrorIs(t, err, ErrArtifactCollectionAccess)
	revoked := auth.ContextWithAccess(ctx, &auth.AccessContext{UserId: owner, Role: auth.RoleReader, Unranked: true})
	_, err = e.ReadArtifactCollection(revoked, window)
	require.ErrorIs(t, err, ErrArtifactCollectionAccess)
	_, err = db.ExecContext(ctx, `INSERT INTO "MemoryNodes" (id,concept,"createdAt","createdBy",payload,schema)
VALUES ('v1:library:artifact:'||?||'-late','v1:library:artifact',clock_timestamp(), ?,jsonb_build_object('ownerUserId','v1:identity:user:'||?, 'lens','artifact','kind','file','source','uploaded','title','File late','labels',jsonb_build_array('samples')), '{}')`, owner, owner, owner)
	require.NoError(t, err)
	seen := map[string]bool{}
	for _, row := range first {
		seen[row["id"].(string)] = true
	}
	for _, size := range []int{10, 3} {
		page, err = e.ReadArtifactCollection(ctx, window)
		require.NoError(t, err)
		rows := page["rows"].([]map[string]any)
		require.Len(t, rows, size)
		for _, row := range rows {
			id := row["id"].(string)
			require.False(t, seen[id])
			require.Contains(t, id, owner)
			seen[id] = true
		}
		window["cursor"] = page["cursor"]
	}
	require.Empty(t, window["cursor"])
	page, err = e.ReadArtifactCollection(ctx, map[string]any{"sort": "oldest", "label": "samples"})
	require.NoError(t, err)
	created := page["rows"].([]map[string]any)[0]["createdAt"]
	require.Contains(t, created, time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC).Format("2006-01-02"))
}
