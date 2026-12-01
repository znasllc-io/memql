package accounts

// owner_change_preview_db_test.go -- the builtin behind the preview of an owner
// change (owner_change_preview.go), against a real Postgres. The rule and the
// notices are the engine's, tested in
// component/memql/account_owner_change_db_test.go; this holds what the builtin
// adds: the words of each notice, from the renderer app/ installs, or none.

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/component"
)

// seedOwnerChange writes one client account, acme, owned by Carla, with Mo as
// a Viewer in it, and the primary account naming Boss, the cluster owner.
func (d *noticeDesk) seedOwnerChange() {
	d.t.Helper()
	for _, p := range []struct{ id, name, role string }{{"boss", "Boss", "owner"}, {"carla", "Carla", "viewer"}, {"mo", "Mo", "viewer"}} {
		version(d.t, d.db, "v1:identity:user", "v1:identity:user:"+p.id, 0, map[string]any{
			"displayName": p.name, "primaryEmail": p.id + "@acme.test", "role": p.role, "active": true,
		})
	}
	version(d.t, d.db, accountConcept, canonicalPrefix+"self", 0, map[string]any{"name": "Primary", "ownerUserId": "v1:identity:user:boss", "status": "active"})
	version(d.t, d.db, accountConcept, acmeCanonical, 0, map[string]any{"name": "Acme", "ownerUserId": "v1:identity:user:carla", "status": "active"})
	version(d.t, d.db, "v1:identity:group", "v1:identity:group:acct-acme", 0, map[string]any{"name": "Acme", "kind": "account", "status": "active", "accountId": acmeCanonical})
	version(d.t, d.db, "v1:identity:groupMembership", "v1:identity:groupMembership:acct-acme-mo", 0, map[string]any{
		"groupId": "v1:identity:group:acct-acme", "userId": "v1:identity:user:mo", "accountId": acmeCanonical,
		"origin": "added", "status": "active", "organizationRole": "viewer",
	})
}

// preview is one call of the builtin as boss and its one answer row.
func (d *noticeDesk) preview(userID string) map[string]any {
	d.t.Helper()
	ctx := auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "boss", Role: auth.RoleOwner})
	nodes, err := d.pass.handleOwnerChangePreview(ctx, map[string]any{"accountId": "acme", "userId": userID}, 0)
	require.NoError(d.t, err)
	answers := payloads(d.t, nodes)
	require.Len(d.t, answers, 1, "the preview answers one row")
	return answers[0]
}

func TestThePreviewBuiltinAnswersTheWordsOfEachNotice(t *testing.T) {
	d := newNoticeDesk(t)
	d.seedOwnerChange()

	// A renderer is installed: each notice carries its words.
	d.pass.SetSender(nil, words)
	answer := d.preview("mo")
	require.Equal(t, true, answer["allowed"])
	require.Equal(t, "", answer["refusal"])
	require.Equal(t, true, answer["rendered"])
	notices, ok := answer["notices"].([]any)
	require.True(t, ok, "notices is not a list: %#v", answer["notices"])
	got := map[string]map[string]any{}
	for _, raw := range notices {
		n := raw.(map[string]any)
		got[n["kind"].(string)] = n
	}
	require.Len(t, got, 2)
	for kind, to := range map[string]map[string]any{
		"owner-replaced-previous": {"name": "Carla", "email": "carla@acme.test"},
		"owner-replaced-new":      {"name": "Mo", "email": "mo@acme.test"},
	} {
		n, ok := got[kind]
		require.True(t, ok, "no %s notice", kind)
		require.Equal(t, to, n["to"], kind)
		require.Equal(t, "subject of "+kind, n["subject"], kind)
		require.Equal(t, "words for "+to["email"].(string), n["text"], kind)
	}

	// No renderer: the notices are listed, with no words of the builtin's own.
	d.pass.SetSender(nil, nil)
	answer = d.preview("mo")
	require.Equal(t, true, answer["allowed"])
	require.Equal(t, false, answer["rendered"])
	notices = answer["notices"].([]any)
	require.Len(t, notices, 2)
	for _, raw := range notices {
		n := raw.(map[string]any)
		require.Equal(t, "", n["subject"])
		require.Equal(t, "", n["text"])
	}

	// A person the change would refuse: the change's sentence and no notice.
	// rendered still says whether this node words notices, with or without a
	// notice to word, so the screen reads one answer the same way every time.
	d.pass.SetSender(nil, words)
	answer = d.preview("stranger")
	require.Equal(t, false, answer["allowed"])
	require.Contains(t, answer["refusal"], "choose an active member of this account")
	require.Equal(t, []any{}, answer["notices"])
	require.Equal(t, true, answer["rendered"])
	d.pass.SetSender(nil, nil)
	answer = d.preview("stranger")
	require.Equal(t, false, answer["allowed"])
	require.Equal(t, false, answer["rendered"], "a node with no renderer said it words notices")
}

// The registered plug-in offers the handler the builtin's executor names
// (integration.accounts.ownerChangePreview, held to the tree by
// TestTheOwnerChangePreviewBuiltinLeavesWhoToTheRows in component/memql), over
// the engine it was handed.
func TestThePlugInOffersTheOwnerChangePreview(t *testing.T) {
	eng, err := memql.New(nil, (&component.Component{}).WithLoggerWriter(io.Discard))
	require.NoError(t, err)
	var factory memql.PluginFactory
	for _, registration := range memql.RegisteredPlugins() {
		if registration.Name == IntegrationName {
			factory = registration.Factory
		}
	}
	require.NotNil(t, factory, "the accounts plug-in is not registered")
	built, err := factory(memql.PluginContext{Engine: eng, BunDB: func() *bun.DB { return nil }, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	require.NoError(t, err)
	provider, ok := built.(*Provider)
	require.True(t, ok)
	require.Same(t, eng, provider.Notices.noticeEngine, "the preview reads through the engine the plug-in was handed")
	offered := false
	for _, capability := range provider.Capabilities() {
		if capability.Name == "ownerChangePreview" {
			offered = capability.Handler != nil
		}
	}
	require.True(t, offered, "the plug-in does not offer ownerChangePreview")
}

// Somebody who may not change the owner is not answered, whatever role their
// request says: the notices name the account's people.
func TestThePreviewBuiltinAnswersOnlyWhoMayChangeTheOwner(t *testing.T) {
	d := newNoticeDesk(t)
	d.seedOwnerChange()
	d.pass.SetSender(nil, words)
	ctx := auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "mo", Role: auth.RoleOwner})
	_, err := d.pass.handleOwnerChangePreview(ctx, map[string]any{"accountId": "acme", "userId": "mo"}, 0)
	require.ErrorContains(t, err, "account_transfer_refused")

	var none *Notices
	_, err = none.handleOwnerChangePreview(ctx, map[string]any{"accountId": "acme", "userId": "mo"}, 0)
	require.ErrorContains(t, err, "account_owner_change_unavailable")
}
