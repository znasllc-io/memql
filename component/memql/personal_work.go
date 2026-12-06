package memql

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/auth"
)

// CanReadPersonalWork applies both the actor capability and stage gates for goals and runs.
func (e *MemQLEngine) CanReadPersonalWork(ctx context.Context) bool {
	ac, ok := auth.AccessFromContext(ctx)
	if !ok || ac == nil || ac.UserId == "" || ac.Synthetic || ac.Unranked || ac.IsConnector() || ac.IsAnonymousActor() || !e.GlobalDataCapable(ctx, auth.VerbRead) {
		return false
	}
	allowed := e.OrganizationCapable(ctx, "", auth.VerbRead, "app:ask") || e.OrganizationCapable(ctx, "", auth.VerbRead, "app:nexus")
	scope := e.stagedScopeFor(ctx)
	return allowed && !e.stagedConceptWithheld(scope, "v1:work:goal") && !e.stagedConceptWithheld(scope, "v1:work:run")
}

// PersonalWorkDateRange selects a half-open interval of local wall time. Only the
// civil components of From and Until are used, so both occurrences of a repeated
// hour match and a skipped hour has no rows.
type PersonalWorkDateRange struct {
	Zone        string
	From, Until time.Time
}

// Apply the ordinary concept predicate and owner check to
// the current row, including when a historical reference supplied its ID.
func (e *MemQLEngine) personalWorkCurrent(ctx context.Context, actor, concept string, q *bun.SelectQuery) (*bun.SelectQuery, error) {
	_, _, filter, err := e.directorySourceFilter(ctx, fmt.Sprintf("concept==%q", concept))
	if err != nil {
		return nil, err
	}
	owner := BareShortId(actor)
	return workScopeScan(ctx, q, concept).Where(filter.sql, filter.args...).
		Where(`mn.payload->>'ownerUserId' IN (?,?)`, owner, "v1:identity:user:"+owner), nil
}

// staged-data: GATE -- this probe only rejects candidates. personalWorkCurrent
// checks the row and stage permissions before returning a result.
// A candidate is admitted only when no later version exists, including a
// version that moved to a different goal or no longer passes the row gate.
const personalWorkIsCurrent = `(SELECT 1 FROM "MemoryNodes" later WHERE later.id=mn.id
	AND later."createdAt">mn."createdAt" LIMIT 1) IS NULL`

// staged-data: GATE -- this first retained timestamp is projected only for a
// current run admitted by personalWorkCurrent, even if ownership has changed.
const personalWorkOpened = `(SELECT first."createdAt" FROM "MemoryNodes" first
	WHERE first.concept=mn.concept AND first.id=mn.id ORDER BY first."createdAt" LIMIT 1)`

// PersonalWorkGoals builds the signed-in actor's authorized goal directory. Optional
// surface rows identify a carrier's own entrypoints (goal_id, surface, opened_at);
// both goals and attempts still pass the caller's native row permissions.
// Work records intent on the goal and execution on its attempts. Use the
// original admission to exclude internal goals even if one is later replayed.
// Pick a present, top-level attempt to open; a step or delegated run cannot
// override its parent. An accepted result identifies the exact run reviewed.
func (e *MemQLEngine) PersonalWorkGoals(ctx context.Context, selected string, surfaces *bun.SelectQuery, surfaceTrigger string) (*bun.SelectQuery, error) {
	var ids []string
	if selected != "" {
		ids = []string{selected}
	}
	return e.PersonalWorkGoalsFor(ctx, ids, nil, surfaces, surfaceTrigger)
}

// PersonalWorkGoalsFor restricts the authorized goals before finding their
// attempts. A nil ID list selects all goals. An empty list selects none.
// A receipt's opening time takes precedence over the goal's first version.
// staged-data: GATE -- CanReadPersonalWork checks both concepts before lookup.
// personalWorkCurrent applies row and stage predicates to each current version.
func (e *MemQLEngine) PersonalWorkGoalsFor(ctx context.Context, ids []string, window *PersonalWorkDateRange, surfaces *bun.SelectQuery, surfaceTrigger string) (*bun.SelectQuery, error) {
	if !e.CanReadPersonalWork(ctx) {
		return nil, errors.New("personal work is unavailable to this actor")
	}
	ac, _ := auth.AccessFromContext(ctx)
	db := e.database()
	// The covering index holds both timestamps. Read the goal payload only
	// at its exact version, so the hypertable can exclude older chunks.
	keys := db.NewSelect().TableExpr(`"MemoryNodes"`).Column("id").
		ColumnExpr(`min("createdAt") AS opened,max("createdAt") AS head`).
		Where("concept='v1:work:goal'").Group("id")
	if ids != nil {
		keys.Where("id IN (?)", bun.In(ids))
	}
	goals, err := e.personalWorkCurrent(ctx, ac.UserId, "v1:work:goal", db.NewSelect().TableExpr("(?) k", keys).
		Join(`CROSS JOIN LATERAL (SELECT v.* FROM "MemoryNodes" v WHERE v.id=k.id
			AND v."createdAt"=k.head LIMIT 1) mn`).Where(personalWorkIsCurrent))
	if err != nil {
		return nil, err
	}
	opened := "k.opened"
	surface := "NULL::text"
	origin := `coalesce(mn.payload->>'origin','') IN ('','user','responsibility')`
	if surfaces != nil {
		goals.Join("LEFT JOIN (?) sw ON sw.goal_id=mn.id", surfaces)
		opened = "coalesce(sw.opened_at," + opened + ")"
		surface = "sw.surface"
		origin += " OR sw.goal_id IS NOT NULL"
	}
	goals.ColumnExpr("mn.id AS goal_id,true AS is_goal,mn.id," + opened + " AS opened,mn.payload," + surface + " AS surface").
		Where(origin).Where(`coalesce(mn.payload->>'parentRunId','')=''
			AND coalesce(mn.payload#>>'{routing,forVisitor}','false')<>'true'`)
	if window != nil {
		goals = db.NewSelect().TableExpr("(?) g", goals).ColumnExpr("g.*").
			Where("(g.opened AT TIME ZONE ?) >= ?::timestamp", window.Zone, window.From.Format("2006-01-02 15:04:05.999999999")).
			Where("(g.opened AT TIME ZONE ?) < ?::timestamp", window.Zone, window.Until.Format("2006-01-02 15:04:05.999999999"))
	}
	// When the lookup table is complete its covering index supplies each
	// candidate's ID and latest matching timestamp without fetching any
	// historical payload. While filling or disabled, the permanent normalized
	// retention index covers both spellings of the goal reference.
	runKeys := db.NewSelect().TableExpr(`"MemoryNodes" v`).Column("v.id").
		ColumnExpr(`max(v."createdAt") AS head`).Group("v.id").
		Where("v.concept='v1:work:run'").
		Where(`regexp_replace(v.payload->>'goalId','^v1:work:goal:','')=regexp_replace(g.goal_id,'^v1:work:goal:','')`)
	drivers := []lookupDriver{{lookup: payloadLookup{field: "goalId"}}}
	if place, keys := e.lookupPlace("v1:work:run", drivers); place == lookupInTable {
		runKeys = db.NewSelect().TableExpr("memory_lookup v").Column("v.id").
			ColumnExpr("max(v.created_at) AS head").Group("v.id").Where("v.key=?", keys[0]).
			Where(`v.value IN (g.goal_id,regexp_replace(g.goal_id,'^v1:work:goal:',''))`)
	}
	runs, err := e.personalWorkCurrent(ctx, ac.UserId, "v1:work:run", db.NewSelect().TableExpr("goals g").
		Join("CROSS JOIN LATERAL (?) candidates", runKeys).
		Join(`CROSS JOIN LATERAL (SELECT v.* FROM "MemoryNodes" v WHERE v.id=candidates.id
			AND v."createdAt"=candidates.head LIMIT 1) mn`).Where(personalWorkIsCurrent))
	if err != nil {
		return nil, err
	}
	runs.ColumnExpr("g.goal_id,false AS is_goal,mn.id," + personalWorkOpened + " AS opened,mn.payload,NULL::text AS surface").
		Where(`mn.payload->>'goalId' <> '' AND CASE WHEN mn.payload->>'goalId' LIKE 'v1:work:goal:%'
			THEN mn.payload->>'goalId' ELSE 'v1:work:goal:'||(mn.payload->>'goalId') END = g.goal_id`)
	goalRows := db.NewSelect().TableExpr("goals").ColumnExpr("goals.*")
	families := db.NewSelect().With("goals", goals).TableExpr("(?) u", goalRows.UnionAll(runs)).
		ColumnExpr(`u.*,max(opened) FILTER (WHERE is_goal) OVER (PARTITION BY goal_id) AS date,
            max(surface) FILTER (WHERE is_goal) OVER (PARTITION BY goal_id) AS directory_surface,
			max(payload->>'statement') FILTER (WHERE is_goal) OVER (PARTITION BY goal_id) AS statement,
			max(payload->>'status') FILTER (WHERE is_goal) OVER (PARTITION BY goal_id) AS lifecycle,
			max(payload#>>'{acceptance,runId}') FILTER (WHERE is_goal) OVER (PARTITION BY goal_id) AS accepted,
			max(payload->>'requestedVia') FILTER (WHERE is_goal) OVER (PARTITION BY goal_id) AS via`)
	candidates := db.NewSelect().TableExpr("(?) f", families).
		ColumnExpr(`f.goal_id,f.is_goal,f.id,f.opened,f.date,f.statement,f.lifecycle,f.accepted,f.via,f.directory_surface,
			CASE WHEN NOT is_goal THEN payload->>'status' END AS state,
			payload#>>'{waitingOn,kind}' AS waiting,
			payload->>'title' AS title,payload#>>'{classification,workTitle}' AS intake_title,
			coalesce(payload->>'mode','live') AS mode,
			NOT is_goal
			AND coalesce(nullif(payload->>'parentRunId',''),nullif(payload#>>'{input,parentRunId}',''),'')=''
			AND (coalesce(payload->>'mode','live')<>'replay' OR
				(coalesce(payload->>'triggeredBy','') LIKE 'replay:%' AND nullif(payload->>'forkedFromRunId','') IS NOT NULL))
			AND (split_part(coalesce(payload->>'triggeredBy',''),':',1) NOT IN ('event','schedule','journal','procedure','sub') OR (directory_surface IS NOT NULL AND payload->>'triggeredBy'=?))
			AND coalesce(payload->>'triggeredBy','') NOT IN ('approval-discussion','catalog.weekly','refresh.cadence','pipeline-maintenance','pipeline-security','agent.dsl')
			AND (coalesce(via,'')<>'pipeline' OR (coalesce(payload->>'triggeredBy','')='repository-change' AND coalesce(payload#>>'{input,parentRequestId}','')=''))
			AND (coalesce(via,'')<>'agent' OR coalesce(payload->>'triggeredBy','')='user.implicit') AS primary_attempt`, surfaceTrigger)
	chosen := db.NewSelect().TableExpr("(?) c", candidates).DistinctOn("c.goal_id").
		ColumnExpr(`c.*,first_value(c.primary_attempt OR (c.is_goal AND coalesce(c.via,'') NOT IN ('agent','pipeline')))
			OVER (PARTITION BY c.goal_id ORDER BY c.is_goal,CASE WHEN c.mode='live' THEN 0 ELSE 1 END,c.opened,c.id) AS admitted`).
		OrderExpr(`c.goal_id,c.is_goal,c.primary_attempt DESC,
			(c.id IN (c.accepted,'v1:work:run:'||c.accepted)) DESC NULLS LAST,
			CASE WHEN c.state='waiting' AND c.waiting IN ('feedback','approval') THEN 0
			     WHEN c.state IN ('running','compiling','waiting','active','pending','queued') THEN 1 ELSE 2 END,
			c.opened DESC,c.id DESC`)
	facts := db.NewSelect().TableExpr("(?) c", chosen).Where("c.admitted").
		ColumnExpr(`c.goal_id AS id,'goal' AS kind,coalesce(c.directory_surface,'') AS surface,coalesce(c.title,'') AS name,
			coalesce(c.intake_title,'') AS intake_title,left(coalesce(c.statement,''),1024) AS statement,
			c.date,'Work' AS context,CASE WHEN c.is_goal THEN '' ELSE c.id END AS run,
			CASE WHEN c.lifecycle='closed' THEN CASE WHEN nullif(c.accepted,'') IS NOT NULL THEN 'accepted' ELSE 'closed' END
			     WHEN c.directory_surface IS NOT NULL AND c.state='succeeded' THEN 'succeeded'
             WHEN c.state='succeeded' THEN 'ready_for_review'
			     WHEN c.state='waiting' AND c.waiting='approval' THEN 'awaiting_approval'
			     WHEN c.state='waiting' AND c.waiting='feedback' THEN 'awaiting_feedback'
			     ELSE coalesce(nullif(c.state,''),nullif(c.lifecycle,''),'unknown') END AS state`)
	return db.NewSelect().TableExpr("(?) f", facts).ColumnExpr(`f.*,
		CASE WHEN state IN ('awaiting_approval','awaiting_feedback','ready_for_review','failed','abandoned','blocked') THEN 2
		     WHEN state IN ('open','active','running','compiling','waiting','pending','queued') THEN 1
		     WHEN state IN ('closed','accepted','cancelled','succeeded') THEN 0 ELSE -1 END AS status`), nil
}
