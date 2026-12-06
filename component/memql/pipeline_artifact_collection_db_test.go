package memql

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

func TestPipelineArtifactCollectionUsesCurrentDeclaredOutput(t *testing.T) {
	e := boundaryCast(t)
	db := e.database()
	ctx := context.Background()
	// This fixture's isolated schema shadows the real journal to isolate its receipts.
	_, err := db.ExecContext(ctx, `CREATE TABLE pipeline_artifact_uploads (LIKE public.pipeline_artifact_uploads INCLUDING ALL)`)
	require.NoError(t, err)
	base := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
	owner := userRef("primary-owner")
	stored := func(kind, id string, p map[string]any, at time.Time) {
		raw, err := json.Marshal(p)
		require.NoError(t, err)
		row := memorynodes.MemoryNode{ID: kind + ":" + id, Concept: kind, Type: memorynodes.NodeTypeObject, CreatedAt: at, CreatedBy: "pipeline-collection-test", Schema: json.RawMessage("{}"), Payload: raw}
		_, err = db.NewInsert().Model(&row).Exec(ctx)
		require.NoError(t, err)
	}
	file := func(k string) string { return "v1:library:file:" + k }
	var ids []string
	for i := 0; i < 19; i++ {
		id := fmt.Sprintf("f%02d", i)
		artifact := map[string]any{"ownerUserId": owner, "lens": "artifact", "source": "uploaded", "kind": "file", "title": "build " + id, "archived": false, "sourceConceptRef": file(id), "labels": []string{"release"}}
		stored("v1:library:artifact", id, artifact, base)
		stored("v1:library:file", id, map[string]any{"ownerUserId": owner, "status": "ready", "name": id, "producedByRunId": "r", "producedByStepKey": "build"}, base)
		state := "ready"
		if i == 15 {
			state = "retired"
		}
		_, err = db.ExecContext(ctx, `INSERT INTO pipeline_artifact_uploads(intent_id,owner_user_id,identity,file_id,object_key,size_bytes,generation,state) VALUES(?,?,?::jsonb,?,?,1,1,?)`, id, "primary-owner", `{"WorkRunID":"r","StepKey":"build","Attempt":1}`, id, id, state)
		require.NoError(t, err)
		if i != 18 {
			ids = append(ids, id)
		} // f18 is a log, never a declared output.
		if i == 16 {
			artifact["archived"] = true
			stored("v1:library:artifact", id, artifact, base.Add(time.Second))
		}
		if i == 17 {
			stored("v1:library:file", id, map[string]any{"ownerUserId": userRef("dev"), "status": "ready", "producedByRunId": "r", "producedByStepKey": "build"}, base.Add(time.Second))
		}
	}
	step := map[string]any{"runId": "r", "key": "build", "attempt": 1, "ownerUserId": owner, "logFileId": "f18", "artifactFileIds": ids}
	stored("v1:work:step", "s", step, base)
	reader := func() context.Context { return ownSession(t, e, "primary-owner", auth.RoleOwner) }
	args := map[string]any{"asOf": time.Now().UTC().Format(time.RFC3339Nano), "source": "pipeline", "label": "release", "search": "build"}
	for _, order := range []string{"newest", "oldest"} {
		got := []string{}
		cursor := ""
		for expected := 0; expected < 2; expected++ {
			page, err := e.ReadPipelineArtifactCollection(reader(), args, order, cursor)
			require.NoError(t, err)
			rows := page["rows"].([]map[string]any)
			for _, row := range rows {
				got = append(got, BareShortId(row["id"].(string)))
				require.Equal(t, "pipeline", row["source"])
			}
			if expected == 0 {
				require.Len(t, rows, 10)
			} else {
				require.Len(t, rows, 5)
			}
			cursor = page["cursor"].(string)
		}
		require.Empty(t, cursor)
		expected := []string{}
		for i := 0; i < 15; i++ {
			n := i
			if order == "newest" {
				n = 14 - i
			}
			expected = append(expected, fmt.Sprintf("f%02d", n))
		}
		require.Equal(t, expected, got)
	}
	stored("v1:pipelines:run", "pipeline-run", map[string]any{"pipelineId": "definition", "workRunId": "v1:work:run:r", "ownerUserId": owner}, base)
	for _, tc := range []struct {
		key, value string
		count      int
	}{
		{"pipelineId", "v1:pipelines:pipeline:definition", 10}, {"pipelineId", "unknown", 0}, {"producedByRunId", "v1:work:run:r", 10}, {"producedByRunId", "missing", 0},
	} {
		args[tc.key] = tc.value
		page, err := e.ReadPipelineArtifactCollection(reader(), args, "newest", "")
		require.NoError(t, err)
		require.Len(t, page["rows"], tc.count)
		delete(args, tc.key)
	}
	args["pipelineId"] = "definition"
	stored("v1:pipelines:run", "pipeline-run", map[string]any{"pipelineId": "other", "workRunId": "r", "ownerUserId": owner}, base.Add(time.Second))
	page, err := e.ReadPipelineArtifactCollection(reader(), args, "newest", "")
	require.NoError(t, err)
	require.Empty(t, page["rows"])
	delete(args, "pipelineId")
	for _, kind := range []string{"v1:library:artifact", "v1:library:file", "v1:work:step"} {
		e.markConceptDataStaged(kind)
		hidden, err := e.ReadPipelineArtifactCollection(reader(), args, "newest", "")
		require.NoError(t, err)
		require.Empty(t, hidden["rows"])
		e.clearConceptDataStaging(kind)
	}
	step["accountId"] = "v1:accounts:account:third"
	stored("v1:work:step", "s", step, base.Add(2*time.Second))
	hidden, err := e.ReadPipelineArtifactCollection(reader(), args, "newest", "")
	require.NoError(t, err)
	require.Empty(t, hidden["rows"], "a newly client-scoped declaration must not disclose provenance")
	delete(step, "accountId")
	step["artifactFileIds"] = []string{}
	stored("v1:work:step", "s", step, base.Add(3*time.Second))
	page, err = e.ReadPipelineArtifactCollection(reader(), args, "newest", "")
	require.NoError(t, err)
	require.Empty(t, page["rows"])
	_, err = e.ReadPipelineArtifactCollection(context.Background(), args, "newest", "")
	require.Error(t, err)
}
