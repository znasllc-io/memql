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
)

var ErrMeliHistoryAccess = errors.New("history is unavailable to this actor")
var ErrMeliHistorySelection = errors.New("invalid history interval or continuation")

type MeliHistoryBucket struct {
	Key    string `json:"key"`
	Count  int    `json:"count"`
	Status int    `json:"status"`
}
type MeliHistoryRow struct {
	ID      string    `json:"id"`
	Kind    string    `json:"kind"`
	Name    string    `json:"name"`
	Date    time.Time `json:"date"`
	State   string    `json:"state"`
	Context string    `json:"context"`
	Run     string    `json:"run,omitempty"`
	Session string    `json:"session,omitempty"`
}
type MeliHistoryPage struct {
	Buckets []MeliHistoryBucket `json:"buckets"`
	Rows    []MeliHistoryRow    `json:"rows"`
	Cursor  string              `json:"cursor"`
}
type meliHistorySource struct{ kind, concept, app, name, stamp, state, caption string }

var meliHistorySources = []meliHistorySource{
	{"ask", "v1:os:askConversation", "ask", `COALESCE(NULLIF(mn.payload->>'title',''),'Ask session')`, "", "''", "Ask"},
	{"goal", "v1:work:goal", "work", `COALESCE(NULLIF(mn.payload->>'statement',''),'Goal')`, "", `mn.payload->>'status'`, "Goals"},
	{"run", "v1:work:run", "work", `COALESCE(NULLIF(mn.payload->>'title',''),NULLIF(mn.payload#>>'{classification,workTitle}',''),NULLIF(mn.payload->>'automationName',''),'Work run')`, "startedAt", `mn.payload->>'status'`, "Work"},
	{"pipeline", "v1:pipelines:run", "pipelines", `COALESCE(NULLIF(mn.payload->>'title',''),NULLIF(mn.payload->>'repository',''),'Pipeline run')`, "queuedAt", `COALESCE(NULLIF(mn.payload->>'conclusion',''),mn.payload->>'status')`, "Pipelines"},
	{"worker", "v1:worker:activity", "fleet", `COALESCE(NULLIF(mn.payload->>'label',''),'Worker activity')`, "startedAt", `mn.payload->>'status'`, "Fleet activity"},
	{"platform", "v1:work:run", "platform", `COALESCE(NULLIF(mn.payload->>'automationName',''),'Cluster automation')`, "startedAt", `mn.payload->>'status'`, "Cluster activity"},
}

// staged-data: GATE -- ReadMeliHistory adds this CTE only after the work-run
// staged check, and both run kinds apply their ordinary row predicate.
// Recovery's projected heads are authoritative when the capture triggers are
// active, the backfill is complete, and no invalidation is waiting. Check and
// consume them in the same statement. A freshly written, transferred or deleted
// run is read from canonical versions while the projector catches up.
const meliRunHeads = `
WITH ready AS MATERIALIZED (
    SELECT s.backfill_complete AND NOT EXISTS (SELECT 1 FROM work_run_head_events)
      AND (SELECT count(*) FROM pg_trigger WHERE tgrelid='"MemoryNodes"'::regclass
           AND NOT tgisinternal AND tgenabled IN ('O','A')
           AND ((tgname IN ('work_run_head_insert','work_run_head_update','work_run_head_delete')
                 AND tgfoid='enqueue_work_run_head()'::regprocedure)
                OR (tgname='work_run_head_reset' AND tgfoid='invalidate_work_run_heads()'::regprocedure)))=4 AS usable
    FROM work_run_head_state s WHERE singleton
)
SELECT id,"createdAt" FROM work_run_heads WHERE EXISTS (SELECT 1 FROM ready WHERE usable)
UNION ALL
SELECT n.id,max(n."createdAt") FROM "MemoryNodes" n
WHERE n.concept='v1:work:run' AND NOT EXISTS(SELECT 1 FROM ready WHERE usable)
GROUP BY n.id
`

var meliPathPattern = regexp.MustCompile(`^([0-9]{4})(/[0-9]{2}){0,3}$`)
var meliDateLayouts = []string{"", "2006", "2006/01", "2006/01/02", "2006/01/02/15"}
var meliDateFormats = []string{"", "YYYY", "YYYY/MM", "YYYY/MM/DD", "YYYY/MM/DD/HH24"}
var meliBucketKeys = []string{"YYYY", "MM", "DD", "HH24"}

type meliHistoryCursor struct {
	Actor, Zone, Path, ID string
	Date                  time.Time
}

// ReadMeliHistory aggregates the signed-in caller's visible activity in PostgreSQL.
// Calendar totals cover the full retained history. Day and hour leaves fetch only
// the next page of summaries. No transcript, input, output or trigger payload is projected.
func (e *MemQLEngine) ReadMeliHistory(ctx context.Context, zone, path string, byHour bool, cursor string) (MeliHistoryPage, error) {
	page := MeliHistoryPage{Buckets: []MeliHistoryBucket{}, Rows: []MeliHistoryRow{}}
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
	leaves := depth >= 3 && (!byHour || depth == 4)
	after := meliHistoryCursor{}
	if cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		if !leaves || len(cursor) > 4096 || err != nil || json.Unmarshal(raw, &after) != nil || after.Actor != ac.UserId || after.Zone != zone || after.Path != path || after.ID == "" || after.Date.IsZero() {
			return page, ErrMeliHistorySelection
		}
	}
	ctx = contextWithAccountScopeMemo(ctx, e)
	grants := map[string]bool{}
	for _, app := range []string{"ask", "nexus", "fleet", "pipelines"} {
		grants[app] = e.OrganizationCapable(ctx, "", auth.VerbRead, "app:"+app)
	}
	grants["work"] = grants["ask"] || grants["nexus"]
	grants["platform"] = grants["nexus"] && rowAuthzIsClusterOwner(ctx) && e.primaryOwnerActs(ctx)
	var history *bun.SelectQuery
	for _, src := range meliHistorySources {
		if !grants[src.app] || e.stagedConceptWithheld(e.stagedScopeFor(ctx), src.concept) {
			continue
		}
		q, err := e.meliHistorySource(ctx, ac.UserId, src)
		if err != nil {
			return page, err
		}
		if history == nil {
			history = q
		} else {
			history = history.UnionAll(q)
		}
	}
	if history == nil {
		return page, nil
	}
	db := e.database()
	// Pipeline records and their underlying work-spine entries describe the
	// same execution. Deduplicate only against pipeline rows this actor can read.
	source := db.NewSelect().TableExpr("visible h").ColumnExpr("h.*").
		Where(`h.kind<>'run' OR NOT EXISTS (SELECT 1 FROM visible p WHERE p.kind='pipeline' AND p.work_id<>'' AND p.work_id=regexp_replace(h.id,'^v1:work:run:',''))`)
	if depth > 0 {
		source = source.Where("to_char(h.date AT TIME ZONE ?,?)=?", zone, meliDateFormats[depth], path)
	}
	q := db.NewSelect()
	if grants["work"] && !e.stagedConceptWithheld(e.stagedScopeFor(ctx), "v1:work:run") {
		q = q.With("run_heads", db.NewRaw(meliRunHeads))
	}
	q = q.With("visible", history).TableExpr("(?) AS hits", source)
	if !leaves {
		status := `CASE WHEN bool_or(state IN ('failed','error','waiting','blocked','abandoned','awaiting_feedback','interrupted')) THEN 2
             WHEN bool_or(state IN ('running','pending','queued','active','in_progress','streaming')) THEN 1
             WHEN bool_and(state IN ('succeeded','success','completed','complete','closed','passed','done')) THEN 0 ELSE -1 END`
		err = q.ColumnExpr("to_char(date AT TIME ZONE ?,?) AS key, count(*) AS count, "+status+" AS status", zone, meliBucketKeys[depth]).GroupExpr("1").OrderExpr("1 DESC").Scan(ctx, &page.Buckets)
		return page, err
	}
	q = q.ColumnExpr(`id,kind,name,date,state,context,CASE WHEN kind='run' THEN id WHEN kind='pipeline' AND work_id<>'' THEN 'v1:work:run:'||work_id ELSE '' END AS run, CASE WHEN kind='ask' THEN id ELSE '' END AS session`)
	if after.ID != "" {
		q = q.Where("(date,id)<(?,?)", after.Date, after.ID)
	}
	if err = q.OrderExpr("date DESC,id DESC").Limit(26).Scan(ctx, &page.Rows); err != nil {
		return page, err
	}
	if len(page.Rows) > 25 {
		page.Rows = page.Rows[:25]
		last := page.Rows[24]
		data, err := json.Marshal(meliHistoryCursor{ac.UserId, zone, path, last.ID, last.Date})
		if err != nil {
			return page, err
		}
		page.Cursor = base64.RawURLEncoding.EncodeToString(data)
	}
	return page, nil
}

// staged-data: GATE -- ReadMeliHistory checks each source's staged tier;
// the compiled per-row predicate also enforces the actor and client boundary.
func (e *MemQLEngine) meliHistorySource(ctx context.Context, actor string, src meliHistorySource) (*bun.SelectQuery, error) {
	_, _, filter, err := e.directorySourceFilter(ctx, fmt.Sprintf("concept==%q", src.concept))
	if err != nil {
		return nil, err
	}
	// The intrinsic createdAt belongs to a version. For records without a
	// valid event stamp, the first retained version records their origin.
	stamp := `(SELECT old."createdAt" FROM "MemoryNodes" old WHERE old.id=mn.id ORDER BY old."createdAt" LIMIT 1)`
	if src.stamp != "" {
		// Older records may omit the event timestamp. Row observation time is
		// the persisted fallback. Invalid legacy strings cannot break other dates.
		val := "mn.payload->>'" + src.stamp + "'"
		stamp = "CASE WHEN " + val + " ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T' AND pg_input_is_valid(" + val + ",'timestamptz') THEN (" + val + ")::timestamptz ELSE " + stamp + " END"
	}
	workID := "''"
	if src.kind == "pipeline" {
		workID = `regexp_replace(coalesce(mn.payload->>'workRunId',''),'^v1:work:run:','')`
	}
	q := e.database().NewSelect().TableExpr(`"MemoryNodes" AS mn`).
		ColumnExpr("mn.id,?::text AS kind,left("+src.name+",300) AS name,"+stamp+" AS date,coalesce("+src.state+",'') AS state,?::text AS context,"+workID+" AS work_id", src.kind, src.caption).
		Where("mn.concept=?", src.concept).Where(filter.sql, filter.args...)
	if src.kind == "platform" {
		q = q.Where(`coalesce(mn.payload->>'ownerUserId','')='' AND coalesce(mn.payload->>'callerSuppliedPayload','false')='false' AND split_part(mn.payload->>'triggeredBy',':',1) IN ('schedule','event')`)
	} else {
		q = q.Where(`mn.payload->>'ownerUserId' IN (?,?)`, BareShortId(actor), "v1:identity:user:"+BareShortId(actor))
	}
	// Match the latest version before eligibility. Changes of owner, status,
	// and account cannot revive an older version the caller could once read.
	if src.concept == "v1:work:run" {
		return q.Join(`JOIN run_heads rh ON (rh.id,rh."createdAt")=(mn.id,mn."createdAt")`), nil
	}
	return q.Where(`NOT EXISTS (SELECT 1 FROM "MemoryNodes" later WHERE later.id=mn.id AND later."createdAt">mn."createdAt")`), nil
}
