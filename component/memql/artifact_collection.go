package memql

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/znasllc-io/memql/component/auth"
	langparser "github.com/znasllc-io/memql/component/language/parser"
)

var ErrArtifactCollectionAccess = errors.New("the Files collection is unavailable for this caller")

type artifactCollectionCursor struct {
	Scope    string    `json:"scope"`
	AsOf     time.Time `json:"asOf"`
	Position string    `json:"after"`
}

// ReadArtifactCollection pages the same current, owner-scoped inventory Files uses.
// A continuation is bound to its reader, ordering, filters and initial cutoff.
func (e *MemQLEngine) ReadArtifactCollection(ctx context.Context, args map[string]any) (map[string]any, error) {
	if !e.PersonalAppCapable(ctx, "files") {
		return nil, ErrArtifactCollectionAccess
	}
	ac, _ := auth.AccessFromContext(ctx)
	filters := make(map[string]any)
	order := "newest"
	var cursorText string
	for k, v := range args {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("invalid %s value", k)
		}
		switch k {
		case "sort":
			if s != "newest" && s != "oldest" {
				return nil, errors.New("sort must be newest or oldest")
			}
			order = s
		case "cursor":
			cursorText = s
		case "kind", "source", "label", "folderId", "accountId", "search", "pipelineId", "producedByRunId":
			if utf8.RuneCountInString(s) > 512 {
				return nil, fmt.Errorf("%s is too long", k)
			}
			filters[k] = s
		default:
			return nil, fmt.Errorf("unknown artifact filter %q", k)
		}
	}
	for _, key := range []string{"pipelineId", "producedByRunId"} {
		if value, provided := filters[key]; provided {
			if value == "" {
				return nil, fmt.Errorf("%s requires a nonempty ID", key)
			}
			if source, explicit := filters["source"]; explicit && source != "pipeline" {
				return nil, fmt.Errorf("%s requires pipeline source", key)
			}
			filters["source"] = "pipeline"
		}
	}
	scopeJSON, err := json.Marshal([]any{ac.UserId, order, filters})
	if err != nil {
		return nil, err
	}
	scope := fmt.Sprintf("%x", sha256.Sum256(scopeJSON))
	cursor := artifactCollectionCursor{Scope: scope, AsOf: time.Now().UTC()}
	if cursorText != "" {
		if len(cursorText) > 16384 {
			return nil, errors.New("invalid collection cursor")
		}
		raw, err := base64.RawURLEncoding.DecodeString(cursorText)
		if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.Scope != scope || cursor.Position == "" || cursor.AsOf.IsZero() || cursor.AsOf.After(time.Now().UTC().Add(time.Minute)) {
			return nil, errors.New("invalid collection cursor for this reader or selection")
		}
	}
	if account, _ := filters["accountId"].(string); account != "" && !e.OrganizationCapable(ctx, account, auth.VerbRead, "app:files") {
		return nil, ErrArtifactCollectionAccess
	}
	filters["asOf"] = cursor.AsOf.Format(time.RFC3339Nano)
	var page map[string]any
	if filters["source"] == "pipeline" {
		page, err = e.ReadPipelineArtifactCollection(ctx, filters, order, cursor.Position)
	} else {
		page, err = e.readLibraryArtifactCollection(ctx, filters, order, cursor.Position)
	}
	if err != nil {
		return nil, err
	}
	next, _ := page["cursor"].(string)
	if next != "" {
		cursor.Position = next
		raw, err := json.Marshal(cursor)
		if err != nil {
			return nil, err
		}
		page["cursor"] = base64.RawURLEncoding.EncodeToString(raw)
	}
	return page, nil
}

func (e *MemQLEngine) readLibraryArtifactCollection(ctx context.Context, filters map[string]any, order, after string) (map[string]any, error) {
	name := "libraryArtifactsBrowse"
	if order == "oldest" {
		name = "libraryArtifactsBrowseOldest"
	}
	call, err := langparser.RenderCall(name, filters)
	if err != nil {
		return nil, err
	}
	read := ContextWithFreshRead(ContextWithRootsOnlyRead(ContextWithCursor(ctx, after)))
	result, err := e.Execute(read, "query "+call)
	if err != nil {
		return nil, err
	}
	next, err := ResultPageCursor(result)
	if err != nil {
		return nil, err
	}
	rows := make([]map[string]any, 0, 10)
	for _, row := range MaterializeRows(result) {
		summary := make(map[string]any)
		for _, key := range []string{"id", "title", "kind", "source", "createdAt", "summary", "format", "mimeType", "labels", "folderId", "producedByRunId"} {
			if v, ok := row[key]; ok && v != nil {
				summary[key] = v
			}
		}
		if value, ok := summary["summary"].(string); ok && len(value) > 640 {
			summary["summary"] = boundedMemoryText(value, 640)
		}
		if value, ok := summary["title"].(string); ok && len(value) > 512 {
			summary["title"] = boundedMemoryText(value, 512)
		}
		if stamp, ok := summary["createdAt"].(time.Time); ok {
			summary["createdAt"] = stamp.UTC().Format(time.RFC3339Nano)
		}
		rows = append(rows, summary)
	}
	return map[string]any{"rows": rows, "cursor": next}, nil
}
