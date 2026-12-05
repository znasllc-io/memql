package memql

import (
	"context"
	"errors"
	"fmt"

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

// staged-data: GATE -- PersonalWorkGoals gates both concepts. Their current
// versions also pass the ordinary concept predicate and explicit owner check.
func (e *MemQLEngine) personalWorkVersions(ctx context.Context, actor, concept, selected string) (*bun.SelectQuery, error) {
	_, _, filter, err := e.directorySourceFilter(ctx, fmt.Sprintf("concept==%q", concept))
	if err != nil {
		return nil, err
	}
	owner := BareShortId(actor)
	versions := e.database().NewSelect().TableExpr(`(SELECT * FROM "MemoryNodes" WHERE concept=?) v`, concept).
		ColumnExpr(`v.*,min(v."createdAt") OVER (PARTITION BY v.id) AS opened,
			row_number() OVER (PARTITION BY v.id ORDER BY v."createdAt" DESC) AS version_num`)
	if selected != "" && concept == "v1:work:goal" {
		versions = versions.Where("v.id=?", selected)
	}
	return e.database().NewSelect().TableExpr("(?) mn", versions).
		Where("mn.version_num=1").Where(filter.sql, filter.args...).
		Where(`mn.payload->>'ownerUserId' IN (?,?)`, owner, "v1:identity:user:"+owner), nil
}

// PersonalWorkGoals builds the signed-in actor's authorized goal directory. Optional
// surface rows identify a carrier's own entrypoints (goal_id, surface, opened_at);
// both goals and attempts still pass the caller's native row permissions.
// Work records intent on the goal and execution on its attempts. Use the
// original admission to exclude internal goals even if one is later replayed.
// Pick a present, top-level attempt to open; a step or delegated run cannot
// override its parent. An accepted result identifies the exact run reviewed.
func (e *MemQLEngine) PersonalWorkGoals(ctx context.Context, selected string, surfaces *bun.SelectQuery, surfaceTrigger string) (*bun.SelectQuery, error) {
	if !e.CanReadPersonalWork(ctx) {
		return nil, errors.New("personal work is unavailable to this actor")
	}
	ac, _ := auth.AccessFromContext(ctx)
	actor := ac.UserId
	goals, err := e.personalWorkVersions(ctx, actor, "v1:work:goal", selected)
	if err != nil {
		return nil, err
	}
	runs, err := e.personalWorkVersions(ctx, actor, "v1:work:run", selected)
	if err != nil {
		return nil, err
	}
	if selected != "" {
		runs = runs.Where("mn.payload->>'goalId' IN (?,?)", selected, BareShortId(selected))
	}
	if surfaces == nil {
		goals = goals.ColumnExpr(`mn.id AS goal_id,true AS is_goal,mn.id,mn.opened,mn.payload,NULL::text AS surface`).
			Where(`coalesce(mn.payload->>'origin','') IN ('','user','responsibility')`)
	} else {
		goals = goals.Join("LEFT JOIN (?) sw ON sw.goal_id=mn.id", surfaces).
			ColumnExpr(`mn.id AS goal_id,true AS is_goal,mn.id,coalesce(sw.opened_at,mn.opened) AS opened,mn.payload,sw.surface`).
			Where(`(coalesce(mn.payload->>'origin','') IN ('','user','responsibility') OR sw.goal_id IS NOT NULL)`)
	}
	goals.Where(`coalesce(mn.payload->>'parentRunId','')=''
      AND coalesce(mn.payload#>>'{routing,forVisitor}','false')<>'true'`)
	runs = runs.ColumnExpr(`CASE WHEN mn.payload->>'goalId' LIKE 'v1:work:goal:%' THEN mn.payload->>'goalId' ELSE 'v1:work:goal:'||(mn.payload->>'goalId') END AS goal_id,false AS is_goal,mn.id,mn.opened,mn.payload,NULL::text AS surface`).
		Where(`mn.payload->>'goalId' <> ''`)
	// Process each work family in one ordered stream. Predicates on the latest
	// versions are evaluated before the union so a transferred goal or run
	// cannot contribute data. There is no per-goal database lookup.
	db := e.database()
	families := db.NewSelect().TableExpr("(?) u", goals.UnionAll(runs)).
		ColumnExpr(`u.*,bool_or(is_goal) OVER (PARTITION BY goal_id) AS has_goal,
			max(opened) FILTER (WHERE is_goal) OVER (PARTITION BY goal_id) AS date,
            max(surface) FILTER (WHERE is_goal) OVER (PARTITION BY goal_id) AS directory_surface,
			max(payload->>'statement') FILTER (WHERE is_goal) OVER (PARTITION BY goal_id) AS statement,
			max(payload->>'status') FILTER (WHERE is_goal) OVER (PARTITION BY goal_id) AS lifecycle,
			max(payload#>>'{acceptance,runId}') FILTER (WHERE is_goal) OVER (PARTITION BY goal_id) AS accepted,
			max(payload->>'requestedVia') FILTER (WHERE is_goal) OVER (PARTITION BY goal_id) AS via`)
	candidates := db.NewSelect().TableExpr("(?) f", families).Where("f.has_goal").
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
