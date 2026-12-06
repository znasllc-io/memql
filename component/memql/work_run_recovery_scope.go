package memql

import (
	"context"
	"errors"

	"github.com/znasllc-io/memql/component/auth"
)

// WorkRunRecoveryScope resolves only a destination for the detached dispatcher.
// The event supplies hints. The latest durable version must name this exact
// run and owner before any worker can use its scope to reload the journal.
// staged-data: GATE -- this lookup grants no row access. The dispatcher's next
// read uses the ordinary owner and staged-data rules in the resolved scope.
func (e *MemQLEngine) WorkRunRecoveryScope(ctx context.Context, runID, owner string) (string, error) {
	if ac, ok := auth.AccessFromContext(ctx); ok && !auth.IsMaintenancePrincipal(ac) {
		return "", errors.New("work scope recovery requires a detached worker")
	}
	id, err := resolveFullId(runID, conceptWorkRun)
	if err != nil {
		return "", err
	}
	var scope string
	err = e.database().NewSelect().TableExpr("public.memql_latest_node(?::text, NULL::timestamptz) AS mn", id).
		ColumnExpr("COALESCE(mn.payload->>'workScope','')").
		Where("mn.concept=?", conceptWorkRun).
		Where("mn.payload->>'ownerUserId' IN (?,?)", BareShortId(owner), "v1:identity:user:"+BareShortId(owner)).
		Scan(ctx, &scope)
	return scope, err
}
