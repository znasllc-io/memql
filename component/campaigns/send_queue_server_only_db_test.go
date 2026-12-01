package campaigns

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

// TestNoCallerWritesTheSendQueue: the send queue is written by the engine's own
// Go alone.
//
// A send job says "send campaign X as user Y, for account Z", and the drain
// carries it out under Y's borrowed authority, marked for Z (worker.go,
// ownerActorContext). So a job somebody can write is an instruction the engine
// obeys on their word (v1:campaigns:sendJob's own note in concepts.memql). The
// concept's tier is clusterOwner, and the cluster owner's own session passes
// it: until both writes were @serverOnly he could queue a send of a client's
// campaign naming any owner and account, or re-queue a client's stalled send,
// from outside the client's account while account recording was off, when the
// row records no account for the boundary to judge (Review R3, finding F2). Now
// every caller is refused both writes, the cluster owner's session and the
// operator credential among them, before anything is written; and the two
// store methods the engine's own Go uses (campaignStartSend's and the series'
// EnqueueSend, the drain's UpdateJob) still write on the context they are
// handed, because they stamp internal origin at the one call that needs it.
func TestNoCallerWritesTheSendQueue(t *testing.T) {
	ctx := context.Background()
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN()))), pgdialect.New())
	t.Cleanup(func() { _ = db.Close() })
	ping, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := db.PingContext(ping); err != nil {
		dbtest.Unreachable(t, "the send queue's writers", dbtest.DSN(), err)
		return
	}
	if _, err := memql.LoadUnifiedConcepts(nil); err != nil {
		t.Fatal(err)
	}
	eng, err := memql.New(db)
	if err != nil {
		t.Fatal(err)
	}
	eng.Logger = quietLogger()
	if err := eng.Init(memorynodes.DefaultRegistry()); err != nil {
		t.Fatal(err)
	}
	worker := newTestWorker(t, deliveryDBEngine{eng}, &recordingSender{})
	store := NewStore(deliveryDBEngine{eng})

	suffix := fmt.Sprintf("send-queue-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		like := "%" + suffix + "%"
		if _, err := db.NewDelete().
			Model((*memorynodes.MemoryNode)(nil)).
			Where(`"id" LIKE ? OR "createdBy" LIKE ? OR "payload"::text LIKE ?`, like, like, like).
			Exec(context.Background()); err != nil {
			t.Errorf("removing the test's rows: %v", err)
		}
	})
	owner, client, queued, forged := suffix+"-owner", suffix+"-client", suffix+"-campaign", suffix+"-forged"
	cleanupCampaignUser(t, owner)
	system := auth.ContextWithInternalOrigin(worker.systemActorContext(ctx))
	if _, err := eng.Execute(system, fmt.Sprintf(`insert("v1:identity:user", id=%s, payload={"primaryEmail":%s,"displayName":"Cluster owner","role":"owner","active":true})`,
		langparser.QuoteString(owner), langparser.QuoteString(owner+"@example.test"))); err != nil {
		t.Fatal(err)
	}

	// The engine's own path: the context campaignStartSend hands the store,
	// which carries no internal origin of its own.
	job := SendJob{CampaignID: queued, CampaignOwnerUserID: owner, CampaignAccountID: client, AudienceID: suffix + "-aud", TemplateID: suffix + "-tpl"}
	if err := store.EnqueueSend(worker.systemActorContext(ctx), job); err != nil {
		t.Fatalf("the engine's own enqueue: %v", err)
	}
	paused := "paused"
	if err := store.UpdateJob(worker.systemActorContext(ctx), queued, SendJobPatch{Status: &paused}); err != nil {
		t.Fatalf("the engine's own update: %v", err)
	}

	operatorClaims := map[string]any{"sub": auth.OperatorSubject, "role": string(auth.RoleOwner), auth.OperatorClaimKey: map[string]any{"source": "operator_key"}}
	for _, caller := range []struct {
		who string
		ctx context.Context
	}{
		{"the cluster owner in his own session", auth.ContextWithToken(auth.ContextWithAccess(ctx, &auth.AccessContext{UserId: owner, Role: auth.RoleOwner}), &auth.TokenInfo{Subject: owner})},
		{"the operator credential", auth.ContextWithAccess(auth.ContextWithClaims(ctx, operatorClaims), auth.FallbackFromClaims(operatorClaims))},
	} {
		for _, write := range []struct{ name, call string }{
			{"enqueueCampaignSend", call("mutation", "enqueueCampaignSend", arg{"campaignId", forged}, arg{"campaignOwnerUserId", owner},
				arg{"campaignAccountId", client}, arg{"audienceId", suffix + "-aud"}, arg{"templateId", suffix + "-tpl"})},
			{"updateSendJob", call("mutation", "updateSendJob", arg{"sendJobId", queued}, arg{"status", "queued"}, arg{"lastError", "re-queued by a caller"})},
		} {
			_, err := eng.Execute(caller.ctx, write.call)
			if err == nil || !strings.Contains(err.Error(), "is server-only and cannot be called by a client") {
				t.Errorf("%s wrote the send queue through %s: %v; want it refused as server-only", caller.who, write.name, err)
			}
		}
	}

	read := memql.ContextWithFreshRead(worker.systemActorContext(ctx))
	if _, found, err := store.JobByID(read, forged); err != nil || found {
		t.Fatalf("a caller's enqueue left a job behind: found=%v err=%v", found, err)
	}
	got, found, err := store.JobByID(read, queued)
	if err != nil || !found {
		t.Fatalf("the engine's job is gone: found=%v err=%v", found, err)
	}
	if got.Status != "paused" {
		t.Fatalf("the engine's job reads status %q; want the engine's own paused, untouched by any caller", got.Status)
	}
	if memql.BareShortId(got.CampaignOwnerUserID) != owner || memql.BareShortId(got.CampaignAccountID) != client {
		t.Fatalf("the engine's job names %q for %q; want the owner and account the engine wrote", got.CampaignOwnerUserID, got.CampaignAccountID)
	}
}
