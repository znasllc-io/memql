package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/events"
	"github.com/znasllc-io/memql/component/server/fileversion"
	"github.com/znasllc-io/memql/core/id"
	"github.com/znasllc-io/memql/integrations/pipelinesteps"
)

type pipelineLibraryTestSQL interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// appendPipelineLibraryTestVersion writes one more version of a Library row,
// as a person's edit does, in db's transaction when db is one, and makes it
// the newest version.
//
// Its createdAt comes after the version it supersedes, the rule
// memql.VersionTimeAfter applies to a fenced write, and not from the
// database's clock alone. The engine stamped the superseded version with this
// process's clock, and the database's clock can lag it: a local Docker
// database ran 0.6 to 1.1 ms behind the host under load on 2026-12-06. An
// edit stamped behind the newest version is not the newest version, so the
// retirement and the adoption rightly ignored it. edit_wins and "user edit
// during verification" failed that way that day.
func appendPipelineLibraryTestVersion(ctx context.Context, db pipelineLibraryTestSQL, rowID string, changes map[string]any) error {
	data, err := json.Marshal(changes)
	if err != nil {
		return err
	}
	result, err := db.ExecContext(ctx, `INSERT INTO "MemoryNodes"
(id,"createdAt","createdBy",schema,payload,metadata,type,concept)
SELECT id,GREATEST(clock_timestamp(),"createdAt"+interval '1 microsecond'),"createdBy",schema,payload||$2::jsonb,metadata,type,concept
FROM "MemoryNodes" WHERE id=$1 ORDER BY "createdAt" DESC LIMIT 1`, rowID, string(data))
	if err != nil {
		return err
	}
	if appended, err := result.RowsAffected(); err != nil || appended != 1 {
		return fmt.Errorf("appended %d versions of %s: %v", appended, rowID, err)
	}
	return nil
}

// waitForPipelineLibraryLockWaiter returns once another session is queued on
// fileID's Library lock (pipelineLibraryLockKey), which the caller holds
// through an uncommitted Library edit or a decision in progress. The race cases
// wait for this condition instead of sleeping. If the caller let go before the
// other side queued, the case would test only an edit already committed, or a
// decision already made. finished, when not nil, carries the other side's
// result: a result before it queued means it never waited for the lock.
func waitForPipelineLibraryLockWaiter(ctx context.Context, db *sql.DB, fileID string, finished <-chan error) error {
	key := uint64(pipelineLibraryLockKey(fileID))
	for {
		var queued bool
		// pg_locks shows a bigint advisory key as its high and low 32 bits.
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND NOT granted
AND database=(SELECT oid FROM pg_database WHERE datname=current_database())
AND classid::bigint=$1 AND objid::bigint=$2 AND objsubid=1)`, int64(key>>32), int64(key&0xffffffff)).Scan(&queued); err != nil {
			return err
		}
		if queued {
			return nil
		}
		select {
		case err := <-finished:
			return fmt.Errorf("finished without waiting for the Library lock: %v", err)
		case <-ctx.Done():
			return fmt.Errorf("nothing queued on the Library lock: %w", ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func testPipelineRetentionLibraryDB(t *testing.T, replicas pipelineDBReplicas) {
	for _, mode := range []string{"purge", "edit_wins", "edit_waits_for_retirement", "retirement_wins", "interrupted_version"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			u := &pipelineRetirementFake{}
			factory := replicas.caseFactory()
			writer, engine, db := factory(t, u)
			cleaner, _, cleanerDB := factory(t, u)
			bus := events.NewBus()
			previousBus := engine.EventBus()
			engine.SetEventBus(bus)
			t.Cleanup(func() { engine.SetEventBus(previousBus); bus.Close() })
			deleted := make(chan events.Event, 4)
			unsubscribe := bus.Subscribe("graph.node.deleted.v1:library:artifact", func(event events.Event) { deleted <- event })
			t.Cleanup(unsubscribe)
			app := &App{engine: engine}
			writer.notifyRetired = app.notifyRetiredPipelineFile
			file := pipelineStreamFile(id.NewShortId(), "retention evidence")
			stored, err := writer.StoreRunFileStream(ctx, file)
			if err != nil {
				t.Fatal("stream finalization must not deadlock against the Library fence", err)
			}
			owner := auth.ContextWithUserActor(ctx, file.OwnerUserID)
			templateMutation(t, engine, owner, "createArtifact", map[string]any{
				"sourceConceptRef": "v1:library:file:" + stored.FileID,
				"ownerUserId":      file.OwnerUserID, "lens": "artifact", "kind": "file",
				"source": "pipeline", "title": file.Name,
			})
			scoped := auth.ContextWithInternalOrigin(owner)
			_, scope := pipelineLifecycleScope(file)
			artifactID := pipelineLibraryArtifactID(stored.FileID)
			if mode == "interrupted_version" {
				templateMutation(t, engine, scoped, "createLibraryFileVersion", map[string]any{
					"versionId": fileversion.DerivedVersionId(stored.FileID, 1), "fileId": stored.FileID, "versionNumber": 1,
					"name": file.Name, "mimeType": file.MimeType, "size": file.Size, "sha256": file.SHA256, "blobUrl": stored.Receipt.URL, "uploadedAt": time.Now().UTC().Format(time.RFC3339Nano),
				})
				if _, err := cleaner.RetireRunFile(scoped, scope, stored.Receipt.IntentID); !errors.Is(err, pipelinesteps.ErrArtifactRetained) {
					t.Fatal("interrupted supersession lost its bytes", err)
				}
				return
			}
			if err := cleaner.PurgeRetiredRunFile(scoped, scope, stored.Receipt.IntentID); err == nil {
				t.Fatal("presentation disappeared before confirmed byte retirement")
			}
			if mode == "edit_wins" {
				// The person's edit holds the file's Library lock before the
				// retirement looks: its insert fired the Library fence trigger,
				// which took the lock in this transaction. The retirement on the
				// other replica must queue behind it, not read past it, and then
				// see the edit. The commit waits until the retirement is queued,
				// so the case does not depend on timing. A writer that took no
				// lock, or a different key, fails the wait.
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				if err := appendPipelineLibraryTestVersion(ctx, tx, artifactID, map[string]any{"labels": []string{"keep"}}); err != nil {
					t.Fatal(err)
				}
				result := make(chan error, 1)
				go func() { _, err := cleaner.RetireRunFile(scoped, scope, stored.Receipt.IntentID); result <- err }()
				if err := waitForPipelineLibraryLockWaiter(ctx, db, stored.FileID, result); err != nil {
					t.Fatal("retirement did not wait for the uncommitted Library edit", err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				if err := <-result; !errors.Is(err, pipelinesteps.ErrArtifactRetained) {
					t.Fatal("other replica ignored the committed Library edit", err)
				}
				if len(u.tokens) != 0 {
					t.Fatal("retained file reached storage retirement")
				}
				return
			}
			if mode == "edit_waits_for_retirement" {
				// The other order: the edit arrives while the retirement holds
				// the lock and is deciding. The trigger must wait for the lock and
				// read the journal after it. It then finds the decision and
				// refuses the edit. This transaction does what
				// beginPipelineRetirement's does (the lock, then the journal's
				// 'retiring'), because the real one has nowhere to pause between
				// its lock and its commit. retirement_wins covers an edit that
				// arrives after the commit.
				decide, err := db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer decide.Rollback()
				if _, err := decide.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1)", pipelineLibraryLockKey(stored.FileID)); err != nil {
					t.Fatal(err)
				}
				if _, err := decide.ExecContext(ctx, `UPDATE pipeline_artifact_uploads SET state='retiring',generation=generation+1,
retirement_lease_id=$2,updated_at=clock_timestamp() WHERE intent_id=$1`, stored.Receipt.IntentID, id.NewShortId()); err != nil {
					t.Fatal(err)
				}
				edit := make(chan error, 1)
				go func() {
					edit <- appendPipelineLibraryTestVersion(ctx, cleanerDB, artifactID, map[string]any{"labels": []string{"too late"}})
				}()
				if err := waitForPipelineLibraryLockWaiter(ctx, db, stored.FileID, edit); err != nil {
					t.Fatal("the Library edit did not wait for the retirement's lock", err)
				}
				if err := decide.Commit(); err != nil {
					t.Fatal(err)
				}
				if err := <-edit; err == nil || !strings.Contains(err.Error(), "permanently retired") {
					t.Fatal("an edit that waited for the retirement's decision was saved", err)
				}
				return
			}
			if mode == "retirement_wins" {
				entered, proceed := make(chan struct{}), make(chan struct{})
				u.entered, u.proceed = entered, proceed
				result := make(chan error, 1)
				go func() { _, err := cleaner.RetireRunFile(scoped, scope, stored.Receipt.IntentID); result <- err }()
				select {
				case <-entered:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				err := appendPipelineLibraryTestVersion(ctx, db, artifactID, map[string]any{"labels": []string{"too late"}})
				close(proceed)
				if err == nil || !strings.Contains(err.Error(), "permanently retired") {
					t.Fatal("late Library write crossed the durable retirement fence", err)
				}
				if err := <-result; err != nil {
					t.Fatal(err)
				}
			} else if _, err := cleaner.RetireRunFile(scoped, scope, stored.Receipt.IntentID); err != nil {
				t.Fatal(err)
			}
			foreign := scope
			foreign.OwnerUserID = id.NewShortId()
			if err := writer.PurgeRetiredRunFile(scoped, foreign, stored.Receipt.IntentID); err == nil {
				t.Fatal("cleanup accepted another owner")
			}
			for n := 0; n < 2; n++ {
				if err := writer.PurgeRetiredRunFile(scoped, scope, stored.Receipt.IntentID); err != nil {
					t.Fatal("replacement/repeated presentation cleanup", err)
				}
				select {
				case event := <-deleted:
					if event.Payload["id"] != artifactID || event.Payload["ownerUserId"] != file.OwnerUserID || event.Payload["sourceConceptRef"] != "v1:library:file:"+stored.FileID {
						t.Fatal("Library deletion escaped its owning file", event.Payload)
					}
				case <-ctx.Done():
					t.Fatal("committed cleanup did not notify the live Library", ctx.Err())
				}
			}
			var remaining int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM "MemoryNodes" WHERE id=$1 OR id=$2`,
				"v1:library:file:"+stored.FileID, artifactID).Scan(&remaining); err != nil || remaining != 0 {
				t.Fatal("old Library versions remain visible", remaining, err)
			}
			var state, tombstone string
			if err := db.QueryRowContext(ctx, `SELECT state,retired_etag FROM pipeline_artifact_uploads WHERE intent_id=$1`, stored.Receipt.IntentID).Scan(&state, &tombstone); err != nil || state != "retired" || tombstone == "" {
				t.Fatal("cleanup lost the permanent native receipt", state, err)
			}
			// The ordinary promotion path cannot resurrect the deleted index.
			_, err = engine.Execute(owner, `mutation createArtifact(sourceConceptRef:"v1:library:file:`+stored.FileID+`",ownerUserId:"`+file.OwnerUserID+`",lens:"artifact",kind:"file",source:"pipeline",title:"late")`)
			if err == nil {
				t.Fatal("delayed promotion resurrected a retired artifact")
			}
		})
	}
}
