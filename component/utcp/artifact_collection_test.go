package utcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

type artifactPageFixture struct {
	allowed   bool
	pipelines bool
	args      map[string]any
}

func (f *artifactPageFixture) PersonalAppCapable(context.Context, string) bool { return f.allowed }
func (f *artifactPageFixture) OrganizationCapable(context.Context, string, string, string) bool {
	return f.pipelines
}
func (f *artifactPageFixture) ReadArtifactCollection(_ context.Context, args map[string]any) (map[string]any, error) {
	f.args = args
	return map[string]any{"rows": []map[string]any{{"id": "file-1", "title": "Archive"}}, "cursor": "next"}, nil
}

func TestArtifactCollectionUsesNativeDiscoveryAndRechecksAccess(t *testing.T) {
	f := &artifactPageFixture{allowed: true, pipelines: true}
	s := NewServer(nil, "memql", "test", f, Config{})
	ctx := context.Background()
	manual, err := s.Manual(ctx, "https://utcp.example")
	require.NoError(t, err)
	var page map[string]any
	for _, item := range manual["tools"].([]map[string]any) {
		if item["name"] == artifactPageTool {
			page = item
			break
		}
	}
	require.NotNil(t, page)
	require.Contains(t, page["tags"], "collection:artifacts")
	require.Equal(t, "https://utcp.example/utcp/tools/libraryArtifactPage", page["tool_call_template"].(map[string]any)["url"])
	require.Contains(t, page["outputs"].(map[string]any)["properties"], "cursor")
	input := map[string]any{"source": "pipeline", "pipelineId": "p-1", "producedByRunId": "r-1", "sort": "oldest", "cursor": "previous"}
	out, err := s.Call(ctx, artifactPageTool, input)
	require.NoError(t, err)
	require.Equal(t, input, f.args)
	require.Equal(t, "next", out.(map[string]any)["cursor"])
	_, err = s.Call(ctx, artifactPageTool, map[string]any{"limit": 999})
	require.Error(t, err)
	f.pipelines = false
	manual, err = s.Manual(ctx, "https://utcp.example")
	require.NoError(t, err)
	for _, item := range manual["tools"].([]map[string]any) {
		if item["name"] == artifactPageTool {
			request := item["inputs"].(map[string]any)["properties"].(map[string]any)["request"].(map[string]any)
			require.NotContains(t, request["properties"], "pipelineId")
			require.NotContains(t, request["properties"], "producedByRunId")
		}
	}
	_, err = s.Call(ctx, artifactPageTool, input)
	require.Error(t, err)
	f.allowed = false
	_, err = s.Call(ctx, artifactPageTool, input)
	require.Error(t, err)
	manual, err = s.Manual(ctx, "https://utcp.example")
	require.NoError(t, err)
	for _, item := range manual["tools"].([]map[string]any) {
		require.NotEqual(t, artifactPageTool, item["name"])
	}
}
