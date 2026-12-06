package utcp

import "context"

const artifactPageTool = "libraryArtifactPage"

type artifactCollectionEngine interface {
	PersonalAppCapable(context.Context, string) bool
	OrganizationCapable(context.Context, string, string, string) bool
	ReadArtifactCollection(context.Context, map[string]any) (map[string]any, error)
}

func artifactPageDefinition(pipelines bool) map[string]any {
	inputs := map[string]any{}
	filters := map[string]string{
		"kind":            "Library artifact kind, such as file or document.",
		"pipelineId":      "Exact pipeline definition ID. Selects pipeline-produced files.",
		"producedByRunId": "Exact work run ID. Selects files declared by that run.",
		"source":          "Stored provenance. Use pipeline for files declared as outputs by a pipeline step.",
		"label":           "One exact Library label.",
		"folderId":        "Folder identifier, or the empty string for the root folder.",
		"accountId":       "Account label, or the empty string for unassigned entries.",
		"search":          "Text to match in the Library title or summary.",
	}
	if !pipelines {
		delete(filters, "pipelineId")
		delete(filters, "producedByRunId")
		filters["source"] = "Stored Library source."
	}
	for key, description := range filters {
		inputs[key] = map[string]any{"type": "string", "maxLength": 512, "description": description}
	}
	inputs["sort"] = map[string]any{"type": "string", "enum": []string{"newest", "oldest"}, "default": "newest"}
	inputs["cursor"] = map[string]any{"type": "string", "maxLength": 16384, "description": "Opaque continuation from the previous page with the same filters and ordering."}
	fields := map[string]any{}
	for _, key := range []string{"id", "title", "kind", "source", "createdAt", "format", "mimeType", "summary", "folderId", "producedByRunId"} {
		fields[key] = map[string]any{"type": "string"}
	}
	fields["createdAt"] = map[string]any{"type": "string", "format": "date-time"}
	fields["labels"] = map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
	item := map[string]any{"type": "object", "properties": fields, "required": []string{"id", "createdAt"}, "additionalProperties": false}
	return map[string]any{
		"name": artifactPageTool, "app": "files", "kind": "query", "collection": "artifacts",
		"description": "Browse your Library artifacts, ten at a time. Filters and chronological order apply before paging.",
		"inputSchema": map[string]any{"type": "object", "properties": inputs, "additionalProperties": false},
		"outputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"rows":   map[string]any{"type": "array", "items": item, "maxItems": 10},
			"cursor": map[string]any{"type": "string", "description": "Empty when all matching entries have been returned."},
		}, "required": []string{"rows", "cursor"}, "additionalProperties": false},
	}
}
