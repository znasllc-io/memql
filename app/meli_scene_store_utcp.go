//go:build utcp

package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

type contourPreference struct {
	Scene      contourScene `json:"scene"`
	Preference int          `json:"preference"`
	Starred    bool         `json:"starred"`
	Reasons    []string     `json:"reasons"`
}

// Prompt examples are limited independently per sentiment so a long history
// of rejected layouts cannot crowd out the user's starred or liked layout.
func readContourPreferences(ctx context.Context, db *sql.DB, owner, scope, shape string) ([]contourPreference, error) {
	rows, err := db.QueryContext(ctx, `SELECT descriptor,preference,starred,reasons FROM (
  SELECT descriptor,preference,starred,reasons,row_number() OVER (PARTITION BY preference ORDER BY starred DESC,updated_at DESC,scene_hash) AS rank
  FROM memql_contour_scenes WHERE `+contourKey+` AND (preference<>0 OR starred)) examples
  WHERE rank<=8 ORDER BY preference DESC,rank`, owner, scope, shape)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	prefs := []contourPreference{}
	for rows.Next() {
		var p contourPreference
		var scene, notes []byte
		if err := rows.Scan(&scene, &p.Preference, &p.Starred, &notes); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(scene, &p.Scene); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(notes, &p.Reasons); err != nil {
			return nil, err
		}
		prefs = append(prefs, p)
	}
	return prefs, rows.Err()
}

// This store contains the original scene as well as completed revisions, even
// after the short-lived inference receipts expire or the browser is reopened.
func readRecentContourScenes(ctx context.Context, db *sql.DB, owner, scope, shape string) ([]contourScene, error) {
	rows, err := db.QueryContext(ctx, `SELECT descriptor FROM memql_contour_scenes WHERE `+contourKey+`
  ORDER BY updated_at DESC,scene_hash LIMIT 16`, owner, scope, shape)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var recent []contourScene
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var scene contourScene
		if err := json.Unmarshal(raw, &scene); err != nil {
			return nil, err
		}
		if scene.valid() {
			recent = append(recent, scene)
		}
	}
	return recent, rows.Err()
}

const contourDailyLimit = 12

var (
	errContourDailyLimit         = errors.New("daily layout generation limit reached")
	errContourGenerationPending  = errors.New("layout request is in progress")
	errContourGenerationFailed   = errors.New("previous layout attempt failed")
	errContourGenerationConflict = errors.New("layout request ID already used for another request")
)

type contourQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// Replaying a browser retry is free, including while Fleet is unavailable.
// Bind the UUID to the account, data shape and exact request before replaying.
// Inactive claims eventually report failure, never automatic re-dispatch.
func lookupContourGeneration(ctx context.Context, db contourQuery, owner, scope, shape, requestID, inputHash string) (*meliGeneratedLayout, error) {
	var matches, expired bool
	var state, reply string
	var result []byte
	err := db.QueryRowContext(ctx, `SELECT account_scope=$3 AND schema_hash=$4 AND input_hash=$5,state,result,
  started_at<clock_timestamp()-interval '15 minutes',COALESCE(generated_reply,'')
  FROM memql_meli_scene_generations WHERE owner_id=$1 AND request_id=$2
  AND started_at>=((CURRENT_TIMESTAMP AT TIME ZONE 'UTC')::date-2)::timestamp AT TIME ZONE 'UTC'`, owner, requestID, scope, shape, inputHash).Scan(&matches, &state, &result, &expired, &reply)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !matches {
		return nil, errContourGenerationConflict
	}
	switch state {
	case "complete":
		var scene contourScene
		if err = json.Unmarshal(result, &scene); err != nil {
			return nil, err
		}
		return &meliGeneratedLayout{Scene: scene, Reply: reply}, nil
	case "pending":
		if !expired {
			return nil, errContourGenerationPending
		}
	}
	return nil, errContourGenerationFailed
}

func claimContourGeneration(ctx context.Context, db *sql.DB, owner, scope, shape, requestID, inputHash string) (*meliGeneratedLayout, time.Time, error) {
	return claimMeliLayout(ctx, db, owner, scope, shape, requestID, inputHash, false, nil)
}

func availableMeliDefault(ctx context.Context, db contourQuery, owner, scope, shape string) (*contourScene, error) {
	var raw []byte
	err := db.QueryRowContext(ctx, `SELECT descriptor FROM memql_contour_scenes WHERE `+contourKey+` AND starred`, owner, scope, shape).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var scene contourScene
	err = json.Unmarshal(raw, &scene)
	return &scene, err
}

func claimMeliLayout(ctx context.Context, db *sql.DB, owner, scope, shape, requestID, inputHash string, initial bool, stop *meliLayoutStop) (*meliGeneratedLayout, time.Time, error) {
	var reset time.Time
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, reset, err
	}
	defer tx.Rollback()
	// All scopes and shapes of the same signed-in user share one UTC budget.
	// The reservation commits before the network call; concurrent requests on
	// separate replicas cannot spend the final slot twice.
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "meli/scene-budget/"+owner); err != nil {
		return nil, reset, err
	}
	if err = tx.QueryRowContext(ctx, `SELECT ((clock_timestamp() AT TIME ZONE 'UTC')::date+1)::timestamp AT TIME ZONE 'UTC'`).Scan(&reset); err != nil {
		return nil, reset, err
	}
	// Keep today and two prior UTC days for retry replay. Pruning on reservation
	// bounds retained entries per user without a periodic cluster-wide scan.
	if _, err = tx.ExecContext(ctx, `DELETE FROM memql_meli_scene_generations WHERE owner_id=$1 AND started_at<$2`, owner, reset.Add(-72*time.Hour)); err != nil {
		return nil, reset, err
	}
	if replay, foundErr := lookupContourGeneration(ctx, tx, owner, scope, shape, requestID, inputHash); replay != nil || foundErr != nil {
		return replay, reset, foundErr
	}
	// Tabs can explicitly confirm the same daily proposal concurrently.
	// Serialize its reservation with the owner's budget, even if the tabs use
	// different attempt UUIDs. A failed attempt can be retried explicitly.
	if stop != nil {
		var busy, completed, canceled bool
		err := tx.QueryRowContext(ctx, `SELECT s.canceled,s.result_hash IS NOT NULL,`+meliPendingLayoutAttempt+`
			FROM memql_meli_session_layouts s WHERE s.owner_id=$1 AND s.account_scope=$2 AND s.schema_hash=$3
			AND s.goal_id=$4 AND s.stop_id=$5 AND s.group_key=$6 AND s.eligible AND s.next_stop_id IS NULL FOR UPDATE`, owner, scope, shape, stop.Goal, stop.ID, stop.Group).Scan(&canceled, &completed, &busy)
		if errors.Is(err, sql.ErrNoRows) || completed {
			return nil, reset, errMeliStopConflict
		}
		if err != nil {
			return nil, reset, err
		}
		if canceled {
			return nil, reset, errMeliStopCanceled
		}
		if busy {
			return nil, reset, errContourGenerationPending
		}
		if _, err = tx.ExecContext(ctx, `UPDATE memql_meli_session_layouts SET attempt_id=$1 WHERE goal_id=$2 AND stop_id=$3`, requestID, stop.Goal, stop.ID); err != nil {
			return nil, reset, err
		}
	}
	if initial {
		scene, err := availableMeliDefault(ctx, tx, owner, scope, shape)
		if err != nil {
			return nil, reset, err
		}
		if scene != nil {
			return &meliGeneratedLayout{Scene: *scene}, reset, nil
		}
		// Concurrent tabs can send different request IDs. Reserve at most one
		// first design for a shape, even across different UTCP replicas.
		var pending bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM memql_meli_scene_generations
			WHERE `+contourKey+` AND initial_layout AND state='pending' AND started_at>clock_timestamp()-interval '3 minutes')`, owner, scope, shape).Scan(&pending); err != nil {
			return nil, reset, err
		}
		if pending {
			return nil, reset, errContourGenerationPending
		}
	}
	var count int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM memql_meli_scene_generations WHERE owner_id=$1 AND started_at >= $2 AND started_at < $3`, owner, reset.Add(-24*time.Hour), reset).Scan(&count); err != nil {
		return nil, reset, err
	}
	if count >= contourDailyLimit {
		return nil, reset, errContourDailyLimit
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO memql_meli_scene_generations(owner_id,request_id,account_scope,schema_hash,input_hash,initial_layout) VALUES ($1,$2,$3,$4,$5,$6)`, owner, requestID, scope, shape, inputHash, initial)
	if err != nil {
		return nil, reset, err
	}
	return nil, reset, tx.Commit()
}

const contourClaimKey = `owner_id=$1 AND account_scope=$2 AND schema_hash=$3 AND request_id=$4 AND input_hash=$5`

func failContourGeneration(ctx context.Context, db *sql.DB, owner, scope, shape, requestID, inputHash string) error {
	_, err := db.ExecContext(ctx, `UPDATE memql_meli_scene_generations SET state='failed' WHERE `+contourClaimKey+` AND state='pending'`, owner, scope, shape, requestID, inputHash)
	return err
}
func finishContourGeneration(ctx context.Context, db *sql.DB, owner, scope, shape, requestID, inputHash string, current, output contourScene) error {
	return finishMeliLayout(ctx, db, owner, scope, shape, requestID, inputHash, current, meliGeneratedLayout{Scene: output}, "", nil)
}

func finishMeliLayout(ctx context.Context, db *sql.DB, owner, scope, shape, requestID, inputHash string, current contourScene, layout meliGeneratedLayout, initialWorkGoal string, stop *meliLayoutStop) error {
	output := layout.Scene
	if !current.valid() || !output.valid() || (layout.Reply != "" && !validMeliLayoutReply(layout.Reply)) {
		return errors.New("invalid layout for generation")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	raw, err := json.Marshal(output)
	if err != nil {
		return err
	}
	// The receipt and selected fallback are committed together. A retry can
	// replay the exact result, and a failed write cannot displace a good scene.
	result, err := tx.ExecContext(ctx, `UPDATE memql_meli_scene_generations SET state='complete',result=$6::jsonb,generated_reply=NULLIF($7,'') WHERE `+contourClaimKey+` AND state='pending'`, owner, scope, shape, requestID, inputHash, string(raw), layout.Reply)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errContourGenerationConflict
	}
	if err = lockContourScene(ctx, tx, owner, scope, shape); err != nil {
		return err
	}
	if initialWorkGoal != "" {
		// A vote/registration from an older client can win while Fleet is
		// running. Preserve that default and its vote if it already exists.
		existing, err := availableMeliDefault(ctx, tx, owner, scope, shape)
		if err != nil {
			return err
		}
		if existing == nil {
			_, err = tx.ExecContext(ctx, `INSERT INTO memql_contour_scenes(owner_id,account_scope,schema_hash,scene_hash,descriptor,starred,initial_work_goal)
				VALUES ($1,$2,$3,$4,$5::jsonb,true,$6)
				ON CONFLICT (owner_id,account_scope,schema_hash,scene_hash) DO UPDATE SET starred=true,initial_work_goal=excluded.initial_work_goal`, owner, scope, shape, contourDigest(raw), string(raw), initialWorkGoal)
			if err != nil {
				return err
			}
		}
		return tx.Commit()
	}
	original, err := json.Marshal(current)
	if err != nil {
		return err
	}
	if err := (contourFeedback{Scene: current}).register(ctx, tx, owner, scope, shape, contourDigest(original), original); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, insertContourScene, owner, scope, shape, contourDigest(raw), string(raw)); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE memql_contour_scenes SET selected=false WHERE `+contourKey+` AND selected`, owner, scope, shape); err != nil {
		return err
	}
	result, err = tx.ExecContext(ctx, `UPDATE memql_contour_scenes SET selected=true,updated_at=clock_timestamp() WHERE `+contourRow+` AND preference>=0`, owner, scope, shape, contourDigest(raw))
	if err != nil {
		return err
	}
	n, err = result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errContourRejected
	}
	// Keep the stop and paid result atomic. Replaying the inference receipt
	// then reopens the same stop even if the client lost the first response.
	if stop != nil {
		result, err = tx.ExecContext(ctx, `UPDATE memql_meli_session_layouts SET result_hash=$1,request_hash=$2,generated_reply=NULLIF($11,'')
			WHERE owner_id=$3 AND account_scope=$4 AND schema_hash=$5 AND goal_id=$6 AND stop_id=$7 AND attempt_id=$8
			AND group_key=$9 AND previous_hash=$10 AND result_hash IS NULL AND eligible AND NOT canceled`,
			contourDigest(raw), inputHash, owner, scope, shape, stop.Goal, stop.ID, requestID, stop.Group, contourDigest(original), layout.Reply)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return errMeliStopConflict
		}
	}
	return tx.Commit()
}
