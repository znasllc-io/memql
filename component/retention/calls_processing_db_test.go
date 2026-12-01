package retention

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
)

func TestProcessingMetadataExpiresOnlyAfterTheMaximumCallLifetime(t *testing.T) {
	// processingRate keeps two days, not one: it also holds a transcribed call's receive
	// sequence, which the transcript's close reads up to ten minutes after a call of up to 24
	// hours ends (dsl/calls/concepts.memql).
	for concept, ttl := range map[string]time.Duration{"v1:calls:processingState": 24 * time.Hour, "v1:calls:processingReceipt": 24 * time.Hour, "v1:calls:processingRate": 48 * time.Hour} {
		t.Run(concept, func(t *testing.T) {
			f, integration := statusRowSweep(t, concept)
			require.Equal(t, ttl, f.concept.Retention.TTL)
			require.False(t, f.concept.Retention.KeepLatest, "finished rooms must not retain processing metadata forever")
			require.Equal(t, "none", f.concept.Retention.Archive)
			active, expired := concept+":active", concept+":expired"
			payload := `{"ownerUserId":"v1:identity:user:the-owner","siteId":"v1:platform:site:s","roomId":"v1:calls:room:r"}`
			// An early receipt in a maximum-length call still protects replay just
			// before the call's hard deadline; it expires only after the room does.
			f.insert(t, "MemoryNodes", active, ttl-time.Minute, payload)
			f.insert(t, "MemoryNodes", expired, ttl+time.Hour, payload)
			scheduled := auth.ContextWithAccess(context.Background(), auth.MaintenanceActor(auth.AutomationOriginEngine, "retireDeclaredConceptVersions"))
			nodes, e := integration.sweep(scheduled, map[string]any{}, 0)
			require.NoError(t, e)
			require.Equal(t, 1, sweepReport(t, nodes).Deleted)
			require.Len(t, f.versionsOf(t, active), 1, "an active maximum-length call lost its replay guard")
			require.Empty(t, f.versionsOf(t, expired))
		})
	}
}
