package campaigns

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/auth"
)

// server_only_origin_test.go -- the gate this package cannot fail quietly
// (memql#4820).
//
// Many of the domain's mutations carry @serverOnly. The executor refuses one
// unless auth.OriginFromContext(ctx).IsInternal(), and the refusal is not a
// degradation: the call fails EVERY TIME, on EVERY cluster, and the only trace
// on the way past is a WARN. A drain worker whose recordCampaignDelivery is
// refused writes no ledger row, which means the resume diff finds nobody dealt
// with, which means it mails the same audience again on the next tick. The
// worst outcome in the domain, reached by an omitted context argument.
//
// So this test drives every @serverOnly store method against an engine that
// records the ORIGIN of the context it was called with, and asserts internal.
// The converse half matters just as much and is asserted too: an ordinary
// write must NOT be stamped, or `execServerOnly` would be a blanket rather
// than a split, and the file would stop telling a reader which writes this
// package claims are engine-initiated.
//
// # Why this exists alongside the repo-root gate
//
// TestEveryGoCallerOfAServerOnlyConstructStampsInternalOrigin matches
// `mutation <name>(` inside STRING LITERALS, at FILE granularity. Both limits
// bite here:
//
//   - SetCampaignStatus builds its call from a mutationName VARIABLE, so
//     startCampaign / pauseCampaign / resumeCampaign appear in no literal and
//     are invisible to it;
//   - store.go stamps SOMEWHERE, so the file-level check is satisfied by any
//     one of the calls even if another were routed through plain `exec`.
//
// This is the per-operation pin the root gate names as its own limitation.

// originEngine records, per call, whether the context carried internal origin.
// Deliberately its own fixture rather than the package's fakeEngine: a
// package-level fake shared across files is how one test's fixture rows leak
// into another's assertions.
type originEngine struct {
	mu    sync.Mutex
	calls []originCall
}

type originCall struct {
	query    string
	internal bool
}

func (e *originEngine) Execute(ctx context.Context, q string) (any, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, originCall{query: q, internal: auth.OriginFromContext(ctx).IsInternal()})
	return map[string]any{"nodes": []any{}}, nil
}

func (e *originEngine) last() originCall {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.calls) == 0 {
		return originCall{}
	}
	return e.calls[len(e.calls)-1]
}

// serverOnlyWrites is every @serverOnly mutation this package issues, paired
// with the store method that issues it. Keeping the CONSTRUCT NAME next to the
// call is what makes a drift visible: rename a mutation in the DSL and this
// list stops matching the rendered call, which fails loudly rather than
// silently checking a call nobody makes.
func serverOnlyWrites() []struct {
	construct string
	issue     func(*Store, context.Context) error
} {
	return []struct {
		construct string
		issue     func(*Store, context.Context) error
	}{
		{"restartRecipientMembership", func(s *Store, ctx context.Context) error { return s.RejoinRecipient(ctx, "r1", "pending", time.Now()) }},
		{"confirmRecipientSubscription", func(s *Store, ctx context.Context) error { return s.ConfirmRecipient(ctx, "r1", time.Now()) }},
		{"recordOrganizationSuppression", func(s *Store, ctx context.Context) error {
			return s.RecordOrganizationSuppression(ctx, "org", strings.Repeat("a", 64), "unsubscribed", "example.test", "", "")
		}},
		{"recordCampaignDelivery", func(s *Store, ctx context.Context) error {
			return s.RecordDelivery(ctx, Delivery{
				CampaignID: "c1", RecipientID: "r1", Email: "a@example.test",
				Status: "sent", SentAt: time.Now().UTC(), Attempts: 1,
			})
		}},
		{"updateCampaignProgress", func(s *Store, ctx context.Context) error {
			sent := 3
			return s.UpdateCampaignProgress(ctx, "c1", CampaignProgress{SentCount: &sent})
		}},
		{"scheduleCampaign", func(s *Store, ctx context.Context) error {
			return s.ScheduleCampaign(ctx, "c1", time.Now().UTC())
		}},
		{"startCampaign", func(s *Store, ctx context.Context) error {
			return s.SetCampaignStatus(ctx, "startCampaign", "c1")
		}},
		{"pauseCampaign", func(s *Store, ctx context.Context) error {
			return s.SetCampaignStatus(ctx, "pauseCampaign", "c1")
		}},
		{"resumeCampaign", func(s *Store, ctx context.Context) error {
			return s.SetCampaignStatus(ctx, "resumeCampaign", "c1")
		}},
		{"recordEngagementEvent", func(s *Store, ctx context.Context) error {
			return s.RecordEngagementEvent(ctx, EngagementEvent{
				CampaignID: "c1", DeliveryID: "d1", Kind: "open", OccurredAt: time.Now().UTC(),
			})
		}},
		{"setRecipientSubscription", func(s *Store, ctx context.Context) error {
			return s.SetRecipientSubscription(ctx, "r1", "unsubscribed", time.Now().UTC())
		}},
		{"addRecipient", func(s *Store, ctx context.Context) error {
			return s.AddRecipient(ctx, "r1", "a1", "a@b.test", "", "manual", "", "subscribed", nil)
		}},
		// The send queue (Review R3, finding F2): the drain carries a job out
		// under the owner and account it names, so no caller may write one,
		// and the clusterOwner tier alone admits the cluster owner's session.
		{"enqueueCampaignSend", func(s *Store, ctx context.Context) error {
			return s.EnqueueSend(ctx, SendJob{
				CampaignID: "c1", CampaignOwnerUserID: "u1", AudienceID: "a1", TemplateID: "t1",
			})
		}},
		{"updateSendJob", func(s *Store, ctx context.Context) error {
			status := "queued"
			return s.UpdateJob(ctx, "job-1", SendJobPatch{Status: &status})
		}},
		// Not this domain's mutation -- platform's -- but this store issues it,
		// and it is @serverOnly (memql#5707 follow-up). The ingester is a
		// builtin a client may call directly (it is gated by configuration, not
		// origin), so it cannot rely on the automation's step context to carry
		// the stamp: without it a client-called ingest would do the work and
		// then fail to record that it had.
		{"updateInboundRequestStatus", func(s *Store, ctx context.Context) error {
			return s.SetInboundStatus(ctx, "inb-1", "processed", "")
		}},
	}
}

func TestServerOnlyWritesStampInternalOrigin(t *testing.T) {
	for _, w := range serverOnlyWrites() {
		engine := &originEngine{}
		store := NewStore(engine)
		if err := w.issue(store, context.Background()); err != nil {
			t.Fatalf("%s: %v", w.construct, err)
		}
		call := engine.last()
		if !strings.Contains(call.query, "mutation "+w.construct+"(") {
			t.Fatalf("%s: the rendered call is %q, which does not name the construct this case claims to cover",
				w.construct, call.query)
		}
		if !call.internal {
			t.Errorf("%s ran WITHOUT internal origin.\n"+
				"  rendered: %s\n"+
				"The mutation is @serverOnly, so the executor refuses it outright -- this call cannot "+
				"succeed on any cluster. Route it through Store.execServerOnly, which stamps inline at "+
				"the one Execute that needs it.", w.construct, call.query)
		}
	}
}

// TestOrdinaryWritesAreNotStamped is the converse, and it is the half that
// keeps execServerOnly a SPLIT rather than a blanket.
//
// recordSuppression is clusterOwner-tier and NOT @serverOnly: reaching it
// already requires the cluster owner's identity, which is an authorization
// fact rather than a channel one. Stamping it would mark a context that has no
// business being marked, and -- worse -- would remove the one signal in
// store.go that says which writes this package claims are engine-initiated.
// The send queue's two writes were in this list until Review R3 (finding F2)
// showed the tier admits the cluster owner's own session: they are
// @serverOnly now and pinned above.
func TestOrdinaryWritesAreNotStamped(t *testing.T) {
	cases := []struct {
		name  string
		issue func(*Store, context.Context) error
	}{
		{"recordSuppression", func(s *Store, ctx context.Context) error {
			return s.RecordSuppression(ctx, strings.Repeat("a", 64), "manual", "example.test", "", "")
		}},
	}
	for _, c := range cases {
		engine := &originEngine{}
		store := NewStore(engine)
		if err := c.issue(store, context.Background()); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if engine.last().internal {
			t.Errorf("%s was stamped with internal origin. It is not @serverOnly, so the stamp buys "+
				"nothing and costs the signal: store.go's two exec paths are how a reader tells which "+
				"writes are engine-initiated.", c.name)
		}
	}
}

// This store/query fixture never authorizes sending.
func (e *originEngine) OrganizationCapable(context.Context, string, string, string) bool {
	return false
}

// TestSeedPackageEmailRefusesAClientBeforeAnythingElse: the seed builtin has no
// @serverOnly (a builtin cannot carry it), so the handler is the gate. A call
// with ordinary origin is refused for its origin before anything is read, even
// one that names everything a seed needs, and one with internal origin passes
// the gate (and is refused for what it leaves out, still before any read).
func TestSeedPackageEmailRefusesAClientBeforeAnythingElse(t *testing.T) {
	engine := &originEngine{}
	w := newTestWorker(t, engine, &recordingSender{})
	w.templateGate, w.brandGate = (&layoutGateLog{}).acquire, (&layoutGateLog{}).acquire
	client := auth.ContextWithUserActor(context.Background(), testOwner)
	everything := map[string]any{"accountId": "acme", "package": "acme-site", "templates": []any{
		map[string]any{"path": "templates/welcome.email.json", "name": "Welcome", "document": map[string]any{}, "contentHash": strings.Repeat("a", 64)},
	}}
	if _, err := w.handleSeedPackageEmail(client, everything, 0); err == nil || !strings.Contains(err.Error(), "refuses a call from a client") {
		t.Fatalf("client call: %v", err)
	}
	if n := len(engine.calls); n != 0 {
		t.Fatalf("a client's call read or wrote %d times before it was refused", n)
	}
	ctx := auth.ContextWithInternalOrigin(context.Background())
	if _, err := w.handleSeedPackageEmail(ctx, map[string]any{}, 0); err == nil || strings.Contains(err.Error(), "refuses a call from a client") || strings.Contains(err.Error(), "not available yet") {
		t.Fatalf("internal call: %v", err)
	}
	if n := len(engine.calls); n != 0 {
		t.Fatalf("an internal call with nothing in it read %d times", n)
	}
}
