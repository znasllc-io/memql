package accounts

// notices_db_test.go -- the pass that sends the account notices
// (notices.go), against a real Postgres.
//
// The claim takes every owed notice in the table, whoever wrote it, and the
// counts these tests read are the whole pass's. So each test works on TEMP
// copies of the two notice tables and of the row table, on one connection
// (openTempDB's harness): the pass sees exactly the rows the test wrote.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/component"
)

// noticeDesk is one test's notice tables, an engine over them and the pass.
type noticeDesk struct {
	t     *testing.T
	db    *bun.DB
	pass  *Notices
	clock time.Time
}

func newNoticeDesk(t *testing.T) *noticeDesk {
	t.Helper()
	db := openTempDB(t)
	for _, table := range []string{"account_notice", "client_boundary_notice"} {
		_, err := db.ExecContext(context.Background(), `CREATE TEMP TABLE `+table+` (LIKE public.`+table+` INCLUDING ALL)`)
		require.NoError(t, err, table)
	}
	eng, err := memql.New(db, (&component.Component{}).WithLoggerWriter(io.Discard))
	require.NoError(t, err)
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	return &noticeDesk{t: t, db: db, pass: NewNotices(eng, quiet), clock: time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)}
}

// person stores a user row.
func (d *noticeDesk) person(id, name, address string, active bool) {
	d.t.Helper()
	payload := map[string]any{"displayName": name, "role": "viewer", "active": active}
	if address != "" {
		payload["primaryEmail"] = address
	}
	version(d.t, d.db, "v1:identity:user", "v1:identity:user:"+id, 0, payload)
}

// owe stores one owed notice, a second after the previous one.
func (d *noticeDesk) owe(id, kind, recipient string) {
	d.t.Helper()
	d.clock = d.clock.Add(time.Second)
	facts, err := json.Marshal(memql.AccountNoticeFacts{AccountName: "Acme", At: d.clock})
	require.NoError(d.t, err)
	_, err = d.db.ExecContext(context.Background(),
		`INSERT INTO account_notice (id, account_id, kind, recipient_user_id, facts, created_at) VALUES (?, 'acme', ?, ?, ?::jsonb, ?)`,
		id, kind, recipient, string(facts), d.clock)
	require.NoError(d.t, err)
}

// oweBoundary stores the client boundary pass's notice for an account, as
// the pass writes it, and the account row naming its owner now.
func (d *noticeDesk) oweBoundary(account, owner string) {
	d.t.Helper()
	version(d.t, d.db, accountConcept, canonicalPrefix+account, 0, map[string]any{"name": "Globex", "ownerUserId": owner, "status": "active"})
	_, err := d.db.ExecContext(context.Background(),
		`INSERT INTO client_boundary_notice (account_id, owner_user_id, people) VALUES (?, ?, '[{"id":"dev","name":"Dev","email":"dev@example.test"}]'::jsonb)`,
		account, owner)
	require.NoError(d.t, err)
}

type noticeState struct {
	ID      string     `bun:"id"`
	TriedAt *time.Time `bun:"tried_at"`
	SentAt  *time.Time `bun:"sent_at"`
	Settled *string    `bun:"settled"`
}

// states reads every notice of both tables, keyed by id (an account's id for
// the pass's notices).
func (d *noticeDesk) states() map[string]noticeState {
	d.t.Helper()
	var rows []noticeState
	require.NoError(d.t, d.db.NewRaw(`SELECT id, tried_at, sent_at, settled FROM account_notice
		UNION ALL SELECT account_id, tried_at, sent_at, settled FROM client_boundary_notice`).Scan(context.Background(), &rows))
	out := map[string]noticeState{}
	for _, row := range rows {
		out[row.ID] = row
	}
	return out
}

// asTheNoticePass is the context the engine's own scheduled automation runs
// the pass under: the actor the executor mints for an automation of the
// engine's tree (component/automations/executor.go, contextWithSystemActor).
func asTheNoticePass() context.Context {
	return auth.ContextWithAccess(context.Background(), auth.AutomationActor(auth.AutomationOriginEngine, accountNoticesAutomation))
}

// run is one pass as the automation makes it, and its counts.
func (d *noticeDesk) run() map[string]float64 {
	d.t.Helper()
	nodes, err := d.pass.handleSendNotices(asTheNoticePass(), map[string]any{}, 0)
	require.NoError(d.t, err)
	answers := payloads(d.t, nodes)
	require.Len(d.t, answers, 1, "the pass answers one row")
	out := map[string]float64{}
	for _, key := range []string{"owed", "sent", "failed", "nobody"} {
		value, ok := answers[0][key].(float64)
		require.True(d.t, ok, "the pass's answer has no %s: %v", key, answers[0])
		out[key] = value
	}
	return out
}

func counts(owed, sent, failed, nobody float64) map[string]float64 {
	return map[string]float64{"owed": owed, "sent": sent, "failed": failed, "nobody": nobody}
}

// outbox records what the sender was handed, and answers as scripted.
type outbox struct {
	mu   sync.Mutex
	got  []memql.AccountNotice
	fail error
}

func (o *outbox) send(_ context.Context, n memql.AccountNotice) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.got = append(o.got, n)
	return o.fail
}

func (o *outbox) sent() []memql.AccountNotice {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]memql.AccountNotice(nil), o.got...)
}

func (o *outbox) failing(err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.fail = err
}

func words(_ context.Context, n memql.AccountNotice) (string, string) {
	return "subject of " + n.Kind, "words for " + n.Recipient.Email
}

func TestOnlyTheEnginesAccountNoticesAutomationSendsNotices(t *testing.T) {
	d := newNoticeDesk(t)
	d.person("dana", "Dana", "dana@acme.test", true)
	d.owe("n1", memql.AccountNoticeOwnerReplacedNew, "dana")
	out := &outbox{}
	d.pass.SetSender(out.send, words)

	ownSession := auth.ContextWithAccess(
		auth.ContextWithClaims(context.Background(), map[string]any{"sub": "owner-1", "role": "owner"}),
		&auth.AccessContext{UserId: "owner-1", Role: auth.RoleOwner})
	maintenance := auth.MaintenanceActor(auth.AutomationOriginEngine, auth.MaintenanceAutomationNames()[0])
	require.NotNil(t, maintenance)
	// The operator credential's stream, as its interceptor stamps it.
	operator := auth.ContextWithAccess(
		auth.ContextWithClaims(context.Background(), map[string]any{"sub": auth.OperatorSubject, "role": "owner", auth.OperatorClaimKey: map[string]any{"source": "operator_key"}}),
		&auth.AccessContext{UserId: auth.OperatorSubject, Role: auth.RoleOwner})
	refused := map[string]context.Context{
		"the owner's own session": ownSession,
		"the operator credential": operator,
		"another engine automation": auth.ContextWithAccess(context.Background(),
			auth.AutomationActor(auth.AutomationOriginEngine, "vendorKeysOwnerNotices")),
		"an automation of the same name from a mounted bundle": auth.ContextWithAccess(context.Background(),
			auth.AutomationActor(auth.AutomationOriginOther, accountNoticesAutomation)),
		"the maintenance principal": auth.ContextWithAccess(context.Background(), maintenance),
		"a synthetic owner": auth.ContextWithAccess(context.Background(),
			&auth.AccessContext{UserId: "system:sweep", Role: auth.RoleOwner, Synthetic: true}),
		"nobody": context.Background(),
	}
	for name, ctx := range refused {
		_, err := d.pass.handleSendNotices(ctx, map[string]any{}, 0)
		require.Error(t, err, name)
		require.Contains(t, err.Error(), "account_notices_refused: only the engine's own accountNotices automation sends account notices", name)
	}
	require.Nil(t, d.states()["n1"].TriedAt, "a refused caller claimed a notice")
	require.Empty(t, out.sent(), "a refused caller sent a notice")

	require.Equal(t, counts(1, 1, 0, 0), d.run())
	require.Len(t, out.sent(), 1)
}

func TestThePassSendsEachOwedNoticeAndCounts(t *testing.T) {
	d := newNoticeDesk(t)
	d.person("dana", "Dana", "dana@acme.test", true)
	d.person("gone", "Gone", "gone@acme.test", false)
	d.person("gina", "Gina", "gina@globex.test", true)
	d.owe("n1", memql.AccountNoticeOwnerReplacedNew, "dana")
	d.owe("n2", memql.AccountNoticeOwnerReplacedPrevious, "gone")
	// The client boundary pass's notice for globex, whose owner is gina.
	d.oweBoundary("globex", "gina")
	out := &outbox{}
	d.pass.SetSender(out.send, words)

	require.Equal(t, counts(3, 2, 0, 1), d.run())
	sent := out.sent()
	require.Len(t, sent, 2)
	require.Equal(t, "n1", sent[0].ID)
	require.Equal(t, memql.NoticePerson{ID: "dana", Name: "Dana", Email: "dana@acme.test"}, sent[0].Recipient)
	require.Equal(t, memql.AccountNoticeBoundary, sent[1].Kind)
	require.Equal(t, "globex", sent[1].AccountID)
	require.Equal(t, "gina@globex.test", sent[1].Recipient.Email)
	require.Equal(t, "Globex", sent[1].Facts.AccountName)

	states := d.states()
	for id, want := range map[string]string{"n1": "sent", "n2": "nobody", "globex": "sent"} {
		require.NotNil(t, states[id].SentAt, id)
		require.NotNil(t, states[id].Settled, id)
		require.Equal(t, want, *states[id].Settled, id)
	}

	// Everything owed was settled: a second pass has nothing to do.
	require.Equal(t, counts(0, 0, 0, 0), d.run())
	require.Len(t, out.sent(), 2)
}

func TestAFailedNoticeIsTriedAgainHalfAnHourLater(t *testing.T) {
	d := newNoticeDesk(t)
	d.person("dana", "Dana", "dana@acme.test", true)
	d.owe("n1", memql.AccountNoticePersonPlaced, "dana")
	out := &outbox{}
	out.failing(errors.New("the mail server refused the connection"))
	d.pass.SetSender(out.send, words)

	require.Equal(t, counts(1, 0, 1, 0), d.run())
	state := d.states()["n1"]
	require.Nil(t, state.SentAt, "a notice whose send failed was settled")
	require.NotNil(t, state.TriedAt)

	// The mail server is back. The notice waits out the half hour from its
	// last try, then goes.
	out.failing(nil)
	require.Equal(t, counts(0, 0, 0, 0), d.run())
	_, err := d.db.ExecContext(context.Background(), `UPDATE account_notice SET tried_at = clock_timestamp() - interval '31 minutes' WHERE id = 'n1'`)
	require.NoError(t, err)
	require.Equal(t, counts(1, 1, 0, 0), d.run())
	require.Len(t, out.sent(), 2, "the failed try and the one that went")
	require.Equal(t, "sent", *d.states()["n1"].Settled)
}

func TestWithNoSenderInstalledThePassClaimsNoNotice(t *testing.T) {
	d := newNoticeDesk(t)
	d.person("dana", "Dana", "dana@acme.test", true)
	d.person("gina", "Gina", "gina@globex.test", true)
	d.owe("n1", memql.AccountNoticeOwnerReplacedNew, "dana")
	d.oweBoundary("globex", "gina")

	// Nothing installed, then a renderer alone: neither can send, so neither
	// takes a notice another node could send now.
	require.Equal(t, counts(0, 0, 0, 0), d.run())
	d.pass.SetSender(nil, words)
	require.Equal(t, counts(0, 0, 0, 0), d.run())
	for id, state := range d.states() {
		require.Nil(t, state.TriedAt, "%s was claimed by a node that cannot send it", id)
		require.Nil(t, state.SentAt, id)
	}

	// Installed: the same pass sends both.
	out := &outbox{}
	d.pass.SetSender(out.send, words)
	require.Equal(t, counts(2, 2, 0, 0), d.run())
}

// The preview of an owner change (Task C2) shows the words a notice would be
// sent with, by the renderer app/ installs beside the sender.
func TestRenderAnswersTheInstalledNoticeWords(t *testing.T) {
	var n *Notices
	_, _, ok := n.Render(context.Background(), memql.AccountNotice{})
	require.False(t, ok, "a pass that was never built has no words")

	n = NewNotices(nil, nil)
	notice := memql.AccountNotice{Kind: memql.AccountNoticeOwnerReplacedNew, Recipient: memql.NoticePerson{Email: "dana@acme.test"}}
	_, _, ok = n.Render(context.Background(), notice)
	require.False(t, ok, "no renderer installed")

	n.SetSender(nil, words)
	subject, text, ok := n.Render(context.Background(), notice)
	require.True(t, ok)
	require.Equal(t, "subject of owner-replaced-new", subject)
	require.Equal(t, "words for dana@acme.test", text)

	n.SetSender(nil, nil)
	_, _, ok = n.Render(context.Background(), notice)
	require.False(t, ok, "the renderer was taken away")
}

// The plug-in the registry materializes carries the pass, over the engine it
// was handed, and offers it as integration.accounts.sendNotices: the executor
// the builtin accountNoticesSend names.
func TestThePlugInOffersTheNoticePass(t *testing.T) {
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
	require.NotNil(t, provider.Notices)
	require.Same(t, eng, provider.Notices.noticeEngine, "the pass claims through the engine the plug-in was handed")

	offered := false
	for _, capability := range provider.Capabilities() {
		if capability.Name == "sendNotices" {
			offered = capability.Handler != nil
		}
	}
	require.True(t, offered, "the plug-in does not offer sendNotices")
}
