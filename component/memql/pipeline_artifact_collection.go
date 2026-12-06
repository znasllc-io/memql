package memql

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
)

// staged-data: GATE -- withhold all results when any source concept is staged;
// compile each participating source under the caller’s staged scope.
//
// ReadPipelineArtifactCollection pages current Library entries backed by a
// runner's ready upload and its current work-step declaration. Logs also have
// upload receipts, but occupy logFileId rather than artifactFileIds.
func (e *MemQLEngine) ReadPipelineArtifactCollection(ctx context.Context, filters map[string]any, order, cursor string) (map[string]any, error) {
	if !e.PersonalAppCapable(ctx, "files") {
		return nil, ErrArtifactCollectionAccess
	}
	if order != "newest" && order != "oldest" {
		return nil, fmt.Errorf("unsupported artifact order")
	}
	args := map[string]any{}
	var pipelineID, workID string
	for key, val := range filters {
		switch key {
		case "source":
			if val != "pipeline" {
				return nil, fmt.Errorf("unsupported artifact source")
			}
		case "pipelineId", "producedByRunId":
			ref, ok := val.(string)
			if !ok || ref == "" {
				return nil, fmt.Errorf("invalid %s", key)
			}
			prefix := "v1:pipelines:pipeline:"
			if key == "producedByRunId" {
				prefix = "v1:work:run:"
			}
			bare := strings.TrimPrefix(ref, prefix)
			if bare == "" || strings.Contains(bare, ":") {
				return nil, fmt.Errorf("invalid %s", key)
			}
			if key == "pipelineId" {
				pipelineID = bare
			} else {
				workID = bare
			}
		case "asOf", "kind", "accountId", "folderId", "label", "search":
			if _, ok := val.(string); !ok {
				return nil, fmt.Errorf("invalid artifact filter %q", key)
			}
			args[key] = val
		default:
			return nil, fmt.Errorf("unsupported artifact filter %q", key)
		}
	}
	// The file, declaration and directory entry are independent source rows.
	// A staged concept withholds the association as well as its contents.
	concepts := []string{"v1:library:artifact", "v1:library:file", "v1:work:step"}
	if pipelineID != "" {
		concepts = append(concepts, "v1:pipelines:run")
	}
	scope := e.stagedScopeFor(ctx)
	for _, kind := range concepts {
		if e.stagedConceptWithheld(scope, kind) {
			return map[string]any{"rows": []map[string]any{}, "cursor": ""}, nil
		}
	}
	if account, _ := args["accountId"].(string); account != "" && !e.OrganizationCapable(ctx, account, auth.VerbRead, "app:pipelines") {
		return nil, ErrArtifactCollectionAccess
	}
	stamp, _ := args["asOf"].(string)
	asOf, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return nil, fmt.Errorf("invalid artifact page timestamp")
	}
	call, err := langparser.RenderCall("libraryArtifactsBrowse", args)
	if err != nil {
		return nil, err
	}
	ctx, _, entry, err := e.directorySourceFilter(ctx, "query "+call)
	if err != nil {
		return nil, err
	}
	_, _, file, err := e.directorySourceFilter(ctx, "query libraryFileSizeRows()")
	if err != nil {
		return nil, err
	}
	_, _, step, err := e.directorySourceFilter(ctx, `concept=="v1:work:step"`)
	if err != nil {
		return nil, err
	}
	bareOwner := BareShortId(actingUserFromContext(ctx))
	owner := "v1:identity:user:" + bareOwner
	// A person can own rows in an account that subsequently withdrew its
	// approval. Match current grants on each actual source's account, before
	// the page window. The empty spelling covers personal, unplaced records.
	allowed := func(app string) []string {
		accounts := []string{}
		if e.OrganizationCapable(ctx, "", auth.VerbRead, "app:"+app) {
			accounts = append(accounts, "")
		}
		scope := e.accountScopeFor(ctx)
		if scope == nil {
			return accounts
		}
		for ref := range scope.accounts {
			bare := BareShortId(ref)
			if ref != bare {
				continue
			}
			if e.OrganizationCapable(ctx, bare, auth.VerbRead, "app:"+app) {
				accounts = append(accounts, bare, "v1:accounts:account:"+bare)
			}
		}
		return accounts
	}
	libraryAccounts := allowed("files")
	pipelineAccounts := allowed("pipelines")
	if len(pipelineAccounts) == 0 {
		return nil, ErrArtifactCollectionAccess
	}
	// Each subquery uses the same "mn" alias as its compiled visibility predicate.
	// Check later versions independently of every filter, so a revoked, retired
	// or reassigned row cannot fall back to its previous admissible version.
	const latest = `NOT EXISTS (SELECT 1 FROM ` + memorynodes.ObservedRowsSQL + ` newer WHERE newer.id=mn.id AND newer."createdAt">mn."createdAt" LIMIT 1 OFFSET 0)`
	steps := e.database().NewSelect().TableExpr(`"MemoryNodes" AS mn`).ColumnExpr("1").
		Where("mn.concept = 'v1:work:step'").Where(step.sql, step.args...).Where("coalesce(mn.payload->>'accountId','') IN (?)", bun.In(pipelineAccounts)).
		Where("mn.payload->>'ownerUserId' IN (?,?)", owner, bareOwner).
		Where(`mn.payload->>'runId' IN (r.identity->>'WorkRunID','v1:work:run:'||(r.identity->>'WorkRunID'))`).
		Where(`mn.payload->>'key'=r.identity->>'StepKey' AND mn.payload->>'attempt'=r.identity->>'Attempt'`).
		Where(`(jsonb_exists(mn.payload->'artifactFileIds',r.file_id) OR jsonb_exists(mn.payload->'artifactFileIds',f.id))`).
		Where(latest).Limit(1)
	files := e.database().NewSelect().TableExpr(`"MemoryNodes" AS mn`).ColumnExpr("1").
		Where("mn.concept='v1:library:file' AND mn.id=f.id").Where(file.sql, file.args...).Where("coalesce(mn.payload->>'accountId','') IN (?)", bun.In(libraryAccounts)).
		Where(`mn.payload->>'status'='ready' AND COALESCE(mn.payload->>'archived','false') <> 'true'`).
		Where(`mn.payload->>'producedByStepKey'=r.identity->>'StepKey' AND mn.payload->>'producedByRunId' IN (r.identity->>'WorkRunID','v1:work:run:'||(r.identity->>'WorkRunID'))`).
		Where(latest).Limit(1)
	receipts := e.database().NewSelect().TableExpr("pipeline_artifact_uploads AS r").
		TableExpr(`LATERAL (SELECT mn.payload->>'sourceConceptRef' AS id) AS f`).ColumnExpr(`r.identity->>'WorkRunID' AS work_id`).
		Where(`r.file_id IN (f.id,substr(f.id,length('v1:library:file:')+1)) AND f.id LIKE 'v1:library:file:%'`).
		Where("r.state='ready' AND r.owner_user_id IN (?,?)", owner, bareOwner).
		Where("EXISTS (?)", files).Where("EXISTS (?)", steps)
	if workID != "" {
		receipts = receipts.Where("r.identity->>'WorkRunID' = ?", workID)
	}
	if pipelineID != "" {
		_, _, run, err := e.directorySourceFilter(ctx, "query pipelineRunsBrowse()")
		if err != nil {
			return nil, err
		}
		runs := e.database().NewSelect().TableExpr(`"MemoryNodes" AS mn`).ColumnExpr("1").
			Where("mn.concept='v1:pipelines:run'").Where(run.sql, run.args...).Where("coalesce(mn.payload->>'accountId','') IN (?)", bun.In(pipelineAccounts)).
			Where("mn.payload->>'pipelineId' IN (?,?)", pipelineID, "v1:pipelines:pipeline:"+pipelineID).
			Where(`mn.payload->>'workRunId' IN (r.identity->>'WorkRunID','v1:work:run:'||(r.identity->>'WorkRunID'))`).
			Where(latest).Limit(1)
		receipts = receipts.Where("EXISTS (?)", runs)
	}
	q := e.database().NewSelect().Model((*memorynodes.MemoryNode)(nil)).
		ColumnExpr(`mn.id, mn."createdAt", jsonb_strip_nulls(jsonb_build_object(
  'title',left(mn.payload->>'title',512),'kind',mn.payload->>'kind','format',mn.payload->>'format','mimeType',mn.payload->>'mimeType',
  'summary',left(mn.payload->>'summary',640),'folderId',mn.payload->>'folderId','producedByRunId',proof.work_id)) AS payload`).
		Join("JOIN LATERAL (?) AS proof ON true", receipts.Limit(1)).
		Where("mn.concept='v1:library:artifact'").Where(`mn."createdAt" <= ?`, asOf).Where("EXISTS (SELECT 1 WHERE ("+entry.sql+") OFFSET 0)", entry.args...).Where("coalesce(mn.payload->>'accountId','') IN (?)", bun.In(libraryAccounts)).Where(latest)
	sig := "pipelineArtifactCollection/" + order
	if cursor != "" {
		next, err := decodeCursor(cursor, sig)
		if err != nil {
			return nil, err
		}
		if order == "newest" {
			q = q.Where(`(mn."createdAt",mn.id COLLATE "C") < (?,?)`, next.createdAt, next.id)
		} else {
			q = q.Where(`(mn."createdAt",mn.id COLLATE "C") > (?,?)`, next.createdAt, next.id)
		}
	}
	// Walk the same per-owner, byte-collated chronology index that Files uses.
	// Independent keyset walks preserve legacy bare IDs without sorting an
	// entire inventory across both spellings. At most 22 rows reach the merge.
	ordering := `"createdAt" DESC,id COLLATE "C" DESC`
	if order == "oldest" {
		ordering = `"createdAt" ASC,id COLLATE "C" ASC`
	}
	q = q.OrderExpr(ordering).Limit(11)
	legacy := q.Clone().Where("mn.payload->>'ownerUserId' = ?", bareOwner)
	canonical := q.Where("mn.payload->>'ownerUserId' = ?", owner)
	merged := e.database().NewSelect().TableExpr("(?) AS page", canonical.UnionAll(legacy)).ColumnExpr("page.*").OrderExpr(ordering).Limit(11)
	var found []memorynodes.MemoryNode
	if err := merged.Scan(ctx, &found); err != nil {
		return nil, err
	}
	next := ""
	if len(found) > 10 {
		found = found[:10]
		next, err = encodeCursor(found[9], sig)
		if err != nil {
			return nil, err
		}
	}
	rows := make([]map[string]any, 0, len(found))
	for _, node := range found {
		var row map[string]any
		if err := json.Unmarshal(node.Payload, &row); err != nil {
			return nil, err
		}
		row["id"] = node.ID
		row["createdAt"] = node.CreatedAt.UTC().Format(time.RFC3339Nano)
		row["source"] = "pipeline"
		if title, _ := row["title"].(string); strings.TrimSpace(title) == "" {
			row["title"] = node.ID
		}
		rows = append(rows, row)
	}
	return map[string]any{"rows": rows, "cursor": next}, nil
}
