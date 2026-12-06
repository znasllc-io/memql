package memql

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
)

func TestWorkJournalOriginRequiresNativeAdmission(t *testing.T) {
	eng, db, _ := sharedReadMergeEngine(t)
	f := shareDirFixture{t: t, eng: eng, db: db, prefix: uniqueSuffix("goal-plan-provenance")}
	owner := f.person("owner", true)
	client := shareDirActor(context.Background(), owner, auth.RoleOwner)
	internal := auth.ContextWithInternalOrigin(client)
	id := uniqueSuffix("goal-origin")
	payload := map[string]any{"origin": "user", "status": "open", "statement": "My goal"}
	require.NoError(t, writeOn(eng, client, rawInsertOf(t, workGoalConcept, id, payload)))
	require.NoError(t, writeOn(eng, client, rawInsertOf(t, workGoalConcept, id, map[string]any{"statement": "An edited goal"})))
	require.ErrorContains(t, writeOn(eng, client, rawInsertOf(t, workGoalConcept, id, map[string]any{"origin": "system"})), "execution origin")
	require.ErrorContains(t, writeOn(eng, client, rawInsertOf(t, workGoalConcept, id, map[string]any{"acceptance": map[string]any{"approved": true}})), "acceptance")
	require.ErrorContains(t, writeOn(eng, client, rawInsertOf(t, workGoalConcept, id+"-system", map[string]any{"origin": "system", "status": "open", "statement": "Background job"})), "open user goal")
	require.NoError(t, writeOn(eng, internal, rawInsertOf(t, workGoalConcept, id+"-system", map[string]any{"origin": "system", "status": "open", "statement": "Background job"})))
	// Even cluster owners enter through the server's validated run writers.
	run := rawInsertOf(t, conceptWorkRun, id+"-run", map[string]any{"triggeredBy": "user", "automationName": "sample", "templateFingerprint": "example", "mode": "live", "startedAt": time.Now().UTC().Format(time.RFC3339Nano), "status": "running"})
	require.ErrorContains(t, writeOn(eng, client, run), "@serverWritten")
	require.NoError(t, writeOn(eng, internal, run))
	require.ErrorContains(t, writeOn(eng, client, rawInsertOf(t, conceptWorkRun, id+"-run", map[string]any{"triggeredBy": "system"})), "@serverWritten")
}
