package sitepreview

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

// A deployable's sandbox address opens calls only where MEMQL_CALLS_DESTINATIONS
// maps that website to a sandbox runtime; everywhere else the edge answers the
// calls routes 404 (component/edge/calls.go, Destinations.Runtime). Readiness
// gives the same answer, so the Visit page can say so beside the sandbox
// instead of a tester finding the 404.
//
// Postgres-gated; MEMQL_REQUIRE_DB=1 turns the skip into a failure.

// sandboxCallsMapping maps website to a sandbox runtime and a production
// runtime of its own, in the shape InstalledDestinations accepts.
func sandboxCallsMapping(website, suffix string) string {
	return fmt.Sprintf(`{"websiteSiteId":%q,"sandboxSiteId":"sbx-%s","productionSiteId":"prod-%s","sandboxHost":"sandbox.example.com","productionHost":"example.com"}`,
		website, suffix, suffix)
}

func TestReadinessSaysWhetherTheSandboxOpensCalls(t *testing.T) {
	t.Setenv("MEMQL_CALLS_DESTINATIONS", "")
	eng, db := parityBoot(t)
	suffix := fmt.Sprint(time.Now().UnixNano())
	siteID, host := "calls-"+suffix, "calls-"+suffix+".example.com"
	owner := parityOwner("calls-owner-" + suffix)
	if _, err := eng.Execute(owner, fmt.Sprintf(`mutation createSite(accountId: "self", siteId: %s, hostname: %s, kind: "spa", status: "draft", bundleRef: %s)`,
		langparser.QuoteString(siteID), langparser.QuoteString(host), langparser.QuoteString("blob://sites/"+siteID+"/v1/"))); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.NewDelete().TableExpr(`"MemoryNodes"`).Where("id = ? OR payload->>'siteId' = ? OR payload->>'siteId' = ?", "v1:platform:site:"+siteID, siteID, "v1:platform:site:"+siteID).Exec(context.Background())
	})
	integration := NewIntegration(parityEngine{eng}, Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	readiness := func() map[string]any {
		t.Helper()
		nodes, err := integration.handleReadiness(owner, map[string]any{"siteId": siteID}, 0)
		if err != nil {
			t.Fatal(err)
		}
		var reply map[string]any
		if err := json.Unmarshal(nodes[0].Payload, &reply); err != nil {
			t.Fatal(err)
		}
		return reply
	}

	// Calls off: there is nothing to say about calls on the sandbox.
	if got, present := readiness()["sandboxCalls"]; present {
		t.Fatalf("calls are off, yet readiness reports sandboxCalls=%v", got)
	}

	if _, err := eng.Execute(owner, fmt.Sprintf(`mutation updateSiteCalls(siteId: %s, calls: true)`, langparser.QuoteString(siteID))); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, mapping string
		want          bool
	}{
		{"no mapping installed", "", false},
		{"this website mapped to a sandbox runtime", sandboxCallsMapping(siteID, suffix), true},
		{"another website mapped", sandboxCallsMapping("other-"+suffix, suffix), false},
		{"a mapping the edge refuses", `{"websiteSiteId":`, false},
	} {
		t.Setenv("MEMQL_CALLS_DESTINATIONS", c.mapping)
		got, present := readiness()["sandboxCalls"]
		if !present || got != c.want {
			t.Fatalf("%s: sandboxCalls = %v (present %v), want %v", c.name, got, present, c.want)
		}
	}
}

// A member who may only visit the sandbox is told too: it is a fact about the
// address the reply already gives them, and visiting it shows the same answer.
func TestVisitOnlyReadinessSaysWhetherTheSandboxOpensCalls(t *testing.T) {
	t.Setenv("MEMQL_CALLS_DESTINATIONS", "")
	e, db := parityBoot(t)
	ctx := context.Background()
	suffix := fmt.Sprint(time.Now().UnixNano())
	account, site, host := "shop-"+suffix, "web-"+suffix, "web-"+suffix+".example.test"
	owner := "v1:identity:user:client-" + suffix
	dbtest.SeedClientAccount(t, db.DB, account, "Sandbox calls test", memql.BareShortId(owner))
	t.Cleanup(func() {
		_, err := db.DB.ExecContext(ctx, `DELETE FROM "MemoryNodes" WHERE id IN ($1,$2) OR payload->>'siteId' IN ($2,$3)`, owner, "v1:platform:site:"+site, site)
		require.NoError(t, err)
	})
	_, err := db.DB.ExecContext(ctx, `INSERT INTO "MemoryNodes" (id,"createdAt","createdBy",concept,type,schema,payload) VALUES ($1,NOW(),'sandbox-test','v1:identity:user','object','{}',jsonb_build_object('active',true,'role','viewer'))`, owner)
	require.NoError(t, err)
	claims := map[string]any{"sub": owner, "sid": "v1:identity:authSession:session-" + memql.BareShortId(owner), "revocation_epoch": 2}
	resolver := auth.NewIdentityResolver(auth.QueryRunnerFunc(func(ctx context.Context, q string) (any, error) {
		result, err := e.Execute(ctx, q)
		if err != nil {
			return nil, err
		}
		return result.OutputPayload(), nil
	}), nil)
	access, err := resolver.LoadFromClaims(ctx, claims)
	require.NoError(t, err)
	session := auth.ContextWithAccess(auth.ContextWithToken(auth.ContextWithClaims(ctx, claims), auth.BuildTokenInfo(claims)), access)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO "MemoryNodes" (id,"createdAt","createdBy",concept,type,schema,payload) VALUES ($1,NOW(),'sandbox-test','v1:platform:site','object','{}',jsonb_build_object('ownerUserId',$2::text,'accountId',$3::text,'hostname',$4::text,'kind','spa','status','live','bundleRef','blob://sites/test/v1/','calls',true))`, "v1:platform:site:"+site, owner, "v1:accounts:account:"+account, host)
	require.NoError(t, err)
	require.NoError(t, e.RegisterIntegration(NewIntegration(engineAdapter{e}, Config{}, e.Logger)))
	readiness := func() map[string]any {
		t.Helper()
		res, err := e.Execute(session, fmt.Sprintf("builtin sitePreviewReadiness(siteId:%s)", langparser.QuoteString(site)))
		require.NoError(t, err)
		rows := memql.MaterializeRows(res)
		require.Len(t, rows, 1)
		require.Equal(t, true, rows[0]["visitOnly"], "the member reads the visit-only reply")
		return rows[0]
	}

	require.Equal(t, false, readiness()["sandboxCalls"])
	t.Setenv("MEMQL_CALLS_DESTINATIONS", sandboxCallsMapping(site, suffix))
	require.Equal(t, true, readiness()["sandboxCalls"])
}
