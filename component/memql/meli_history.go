package memql

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/work"
)

var ErrMeliHistoryAccess = errors.New("history is unavailable to this actor")
var ErrMeliHistorySelection = errors.New("invalid history interval or continuation")

type MeliHistoryBucket struct {
	Key    string `json:"key"`
	Count  int    `json:"count"`
	Status int    `json:"status"`
}
type MeliHistoryRow struct {
	ID          string    `json:"id"`
	Kind        string    `json:"kind"`
	Surface     string    `json:"surface,omitempty"`
	Name        string    `json:"name"`
	Date        time.Time `json:"date"`
	State       string    `json:"state"`
	Status      int       `json:"status"`
	Context     string    `json:"context"`
	Run         string    `json:"run,omitempty"`
	Statement   string    `json:"-"`
	IntakeTitle string    `json:"-"`
}
type MeliHiveCell struct {
	Surface string    `json:"surface,omitempty"`
	Group   string    `json:"group,omitempty"`
	ID      string    `json:"id"`
	Status  int       `json:"status"`
	Date    time.Time `json:"-"` // stable page boundary, omitted from the spatial index
}
type MeliHistoryPage struct {
	Cells   []MeliHiveCell      `json:"cells"`
	Unit    string              `json:"unit"`
	Buckets []MeliHistoryBucket `json:"buckets"`
	Rows    []MeliHistoryRow    `json:"rows"`
	Cursor  string              `json:"cursor"`
}

var meliPathPattern = regexp.MustCompile(`^([0-9]{4})(/[0-9]{2}){0,3}$`)
var meliDateLayouts = []string{"", "2006", "2006/01", "2006/01/02", "2006/01/02/15"}
var meliDateFormats = []string{"", "YYYY", "YYYY/MM", "YYYY/MM/DD", "YYYY/MM/DD/HH24"}
var meliBucketKeys = []string{"YYYY", "MM", "DD", "HH24"}

type meliHistoryCursor struct {
	Actor, Zone, Path, ID, Unit, View, Scope string
	Date                                     time.Time
}

// ReadMeliHistory counts the signed-in caller's harness goals, once per goal.
// Calendar totals cover the full retained history. Day and hour leaves fetch only
// the next page of summaries. No transcript, input, output or trigger payload is projected.
func (e *MemQLEngine) ReadMeliHistory(ctx context.Context, zone, path string, byHour bool, cursor string) (MeliHistoryPage, error) {
	return e.QueryMeliHistory(ctx, MeliHistoryQuery{Zone: zone, Path: path, ByHour: byHour, Cursor: cursor})
}

// MeliHistoryQuery selects the calendar, a bounded spatial index, or a goal
// summary. Every representation uses the same authorization and admission.
type MeliHistoryQuery struct {
	Zone, Path, Cursor, View, Goal, AccountScope string
	ByHour                                       bool
}

func (e *MemQLEngine) QueryMeliHistory(ctx context.Context, query MeliHistoryQuery) (MeliHistoryPage, error) {
	zone, path, cursor := query.Zone, query.Path, query.Cursor
	page := MeliHistoryPage{Unit: "goal", Cells: []MeliHiveCell{}, Buckets: []MeliHistoryBucket{}, Rows: []MeliHistoryRow{}}
	ac, ok := auth.AccessFromContext(ctx)
	if !ok || ac == nil || ac.UserId == "" || ac.Synthetic || ac.Unranked || ac.IsConnector() || ac.IsAnonymousActor() || !e.GlobalDataCapable(ctx, auth.VerbRead) {
		return page, ErrMeliHistoryAccess
	}
	if zone == "" {
		zone = "UTC"
	}
	if len(zone) > 128 || zone == "Local" {
		return page, ErrMeliHistorySelection
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return page, ErrMeliHistorySelection
	}
	depth := 0
	if path != "" {
		if !meliPathPattern.MatchString(path) {
			return page, ErrMeliHistorySelection
		}
		depth = len(strings.Split(path, "/"))
		if _, err = time.ParseInLocation(meliDateLayouts[depth], path, loc); err != nil {
			return page, ErrMeliHistorySelection
		}
	}
	if query.View != "" && query.View != "goals" && query.View != "cells" {
		return page, ErrMeliHistorySelection
	}
	if query.Goal != "" && (len(query.Goal) > 512 || !strings.HasPrefix(query.Goal, "v1:work:goal:") || BareShortId(query.Goal) == query.Goal || query.View != "" || cursor != "") {
		return page, ErrMeliHistorySelection
	}
	leaves := query.Goal != "" || query.View != "" || depth >= 3 && (!query.ByHour || depth == 4)
	after := meliHistoryCursor{}
	if cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		if !leaves || len(cursor) > 4096 || err != nil || json.Unmarshal(raw, &after) != nil || after.View != query.View || after.Unit != page.Unit || after.Actor != ac.UserId || after.Scope != query.AccountScope || after.Zone != zone || after.Path != path || after.ID == "" || after.Date.IsZero() {
			return page, ErrMeliHistorySelection
		}
	}
	ctx = contextWithAccountScopeMemo(ctx, e)
	if !e.meliWorkReadable(ctx) {
		return page, nil
	}
	history, err := e.meliGoalHistory(ctx, ac.UserId, query.Goal, query.AccountScope)
	if err != nil {
		return page, err
	}
	q := e.database().NewSelect().TableExpr("(?) AS h", history)
	if query.Goal != "" {
		q = q.Where("h.id=?", query.Goal)
	}
	if depth > 0 {
		q = q.Where("to_char(h.date AT TIME ZONE ?,?)=?", zone, meliDateFormats[depth], path)
	}
	if !leaves {
		err = q.ColumnExpr("to_char(h.date AT TIME ZONE ?,?) AS key, count(*) AS count, max(h.status) AS status", zone, meliBucketKeys[depth]).
			GroupExpr("1").OrderExpr("1 DESC").Scan(ctx, &page.Buckets)
		return page, err
	}
	if after.ID != "" {
		q = q.Where("(h.date,h.id)<(?,?)", after.Date, after.ID)
	}
	q = q.OrderExpr("h.date DESC,h.id DESC")
	var nextID string
	var nextDate time.Time
	if query.View == "cells" {
		const size = 512
		q = q.ColumnExpr("h.id,h.status,h.date,h.surface")
		if depth+1 < len(meliDateFormats) {
			q = q.ColumnExpr(`to_char(h.date AT TIME ZONE ?,?) AS "group"`, zone, meliDateFormats[depth+1])
		}
		err = q.Limit(size+1).Scan(ctx, &page.Cells)
		if len(page.Cells) > size {
			page.Cells = page.Cells[:size]
			nextID, nextDate = page.Cells[size-1].ID, page.Cells[size-1].Date
		}
	} else {
		const size = 25
		err = q.ColumnExpr("h.*").Limit(size+1).Scan(ctx, &page.Rows)
		if len(page.Rows) > size {
			page.Rows = page.Rows[:size]
			nextID, nextDate = page.Rows[size-1].ID, page.Rows[size-1].Date
		}
	}
	if err != nil {
		return page, err
	}
	for i := range page.Rows {
		row := &page.Rows[i]
		row.Name = work.DisplayTitle(row.Statement, row.Name, row.IntakeTitle)
		row.Statement, row.IntakeTitle = "", ""
	}
	if nextID != "" {
		data, err := json.Marshal(meliHistoryCursor{Actor: ac.UserId, Scope: query.AccountScope, Zone: zone, Path: path, ID: nextID, Date: nextDate, Unit: page.Unit, View: query.View})
		if err != nil {
			return page, err
		}
		page.Cursor = base64.RawURLEncoding.EncodeToString(data)
	}
	return page, nil
}

func (e *MemQLEngine) meliWorkReadable(ctx context.Context) bool {
	allowed := e.OrganizationCapable(ctx, "", auth.VerbRead, "app:ask") || e.OrganizationCapable(ctx, "", auth.VerbRead, "app:nexus")
	scope := e.stagedScopeFor(ctx)
	return allowed && !e.stagedConceptWithheld(scope, "v1:work:goal") && !e.stagedConceptWithheld(scope, "v1:work:run")
}

// staged-data: GATE -- ReadMeliHistory gates both concepts. Their current
// versions also pass the ordinary concept predicate and explicit owner check.
func (e *MemQLEngine) meliOwnedHistoryRows(ctx context.Context, actor, concept, selected string) (*bun.SelectQuery, error) {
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

// Work records intent on the goal and execution on its attempts. Use the
// original admission to exclude internal goals even if one is later replayed.
// Pick a present, top-level attempt to open; a step or delegated run cannot
// override its parent. An accepted result identifies the exact run reviewed.
func (e *MemQLEngine) meliGoalHistory(ctx context.Context, actor, selected, scope string) (*bun.SelectQuery, error) {
	goals, err := e.meliOwnedHistoryRows(ctx, actor, "v1:work:goal", selected)
	if err != nil {
		return nil, err
	}
	runs, err := e.meliOwnedHistoryRows(ctx, actor, "v1:work:run", selected)
	if err != nil {
		return nil, err
	}
	if selected != "" {
		runs = runs.Where("mn.payload->>'goalId' IN (?,?)", selected, BareShortId(selected))
	}
	if scope == "" {
		goals = goals.ColumnExpr(`mn.id AS goal_id,true AS is_goal,mn.id,mn.opened,mn.payload,NULL::text AS surface`).
			Where(`coalesce(mn.payload->>'origin','') IN ('','user','responsibility')`)
	} else {
		goals = goals.Join("LEFT JOIN memql_meli_surface_work sw ON sw.goal_id=mn.id AND sw.owner_id=? AND sw.account_scope=?", BareShortId(actor), scope).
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
			AND (split_part(coalesce(payload->>'triggeredBy',''),':',1) NOT IN ('event','schedule','journal','procedure','sub') OR (directory_surface IS NOT NULL AND payload->>'triggeredBy'='journal:meliDirectory'))
			AND coalesce(payload->>'triggeredBy','') NOT IN ('approval-discussion','catalog.weekly','refresh.cadence','pipeline-maintenance','pipeline-security','agent.dsl')
			AND (coalesce(via,'')<>'pipeline' OR (coalesce(payload->>'triggeredBy','')='repository-change' AND coalesce(payload#>>'{input,parentRequestId}','')=''))
			AND (coalesce(via,'')<>'agent' OR coalesce(payload->>'triggeredBy','')='user.implicit') AS primary_attempt`)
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
