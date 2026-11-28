package memql

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

type clientDirectoryCursor struct {
	SortName string
	ID       string
	Search   string
	Archived bool
}

// The cluster's service desk needs to find an account to administer it.
// Restrict both projection AND search to service metadata: finding a client
// by its private notes or contact email would itself disclose customer data.
func (e *MemQLEngine) clientAccountDirectoryPage(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	ac, _ := auth.AccessFromContext(ctx)
	if !actorIsAPerson(ac) || ac.Unranked || ac.RoleStandIn || !auth.IsClusterOperator(ac.Role) || auth.RoleRank(ac.Role) < auth.RoleRank(auth.RoleDeveloper) {
		return nil, ErrOrganizationRowForbidden
	}
	actual, ok := e.organizationUserRole(ctx, ac.UserId)
	if !ok || !auth.IsClusterOperator(actual) || auth.RoleRank(actual) < auth.RoleRank(auth.RoleDeveloper) {
		return nil, ErrOrganizationRowForbidden
	}
	search := strings.TrimSpace(stringArg(args, "search"))
	archived, _ := args["includeArchived"].(bool)
	cursor := stringArg(args, "cursor")
	if len(search) > 256 || len(cursor) > 8192 {
		return nil, errors.New("invalid client directory request")
	}
	// staged-data: MUST-NOT-GATE -- existence, service name and status are
	// service administration metadata, equivalent to accountAccess's registry.
	latest := e.database().NewSelect().Model((*memorynodes.MemoryNode)(nil)).DistinctOn("id").
		Column("id").ColumnExpr("payload->>'name' AS name").ColumnExpr("payload->>'status' AS status").
		Where("concept = ?", conceptAccountsAccount).OrderExpr(`id ASC, "createdAt" DESC`)
	q := e.database().NewSelect().TableExpr("(?) AS directory", latest).Column("id", "name", "status").ColumnExpr("lower(name) AS sort_name").
		Where("status IN ('active','archived')").OrderExpr("lower(name) ASC, id ASC").Limit(11)
	if !archived {
		q = q.Where("status = 'active'")
	}
	if search != "" {
		q = q.Where("(strpos(lower(name), lower(?)) > 0 OR strpos(lower(id), lower(?)) > 0)", search, search)
	}
	if cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		var last clientDirectoryCursor
		if err != nil || json.Unmarshal(raw, &last) != nil || last.ID == "" || last.Search != search || last.Archived != archived {
			return nil, errors.New("invalid client directory cursor")
		}
		q = q.Where("(lower(name), id) > (?, ?)", last.SortName, last.ID)
	}
	var rows []struct {
		ID       string
		Name     string
		Status   string
		SortName string
	}
	if err := q.Scan(ctx, &rows); err != nil {
		return nil, err
	}
	next := ""
	if len(rows) > 10 {
		rows = rows[:10]
		last := rows[9]
		encoded, err := json.Marshal(clientDirectoryCursor{last.SortName, last.ID, search, archived})
		if err != nil {
			return nil, err
		}
		next = base64.RawURLEncoding.EncodeToString(encoded)
	}
	accounts := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		accounts = append(accounts, map[string]any{"id": BareShortId(r.ID), "name": r.Name, "status": r.Status})
	}
	return singleVirtualRow("memql:clientAccountDirectoryPage", "page", map[string]any{"accounts": accounts, "nextCursor": next})
}
