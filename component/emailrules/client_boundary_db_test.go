package emailrules

// client_boundary_db_test.go -- an email rule's own work in its owner's name,
// under the client boundary (client approval design, step 1; Task B9, part
// B9b: the mark is ruleContext, fire.go), against a REAL engine and a REAL
// Postgres.
//
// THE CAST, built here because this package has none of component/memql's
// fixtures. dev is a user row with the developer role, primary staff, in no
// account. clientOwner is a viewer row, a client's own person, who owns acme,
// a client account made with dbtest.SeedClientAccount. dev builds acme's rule,
// its template, audience and sender, and turns the rule on, while acme counts
// dev (a planted active membership of acme's own group, approved by
// clientOwner); acme then removes dev (a planted removed version). Only a
// rule's owner may turn it on, and nothing changes a row's owner, so acme's
// rule keeps naming somebody acme no longer counts. That is a state that
// lasts, and the rule must keep sending.
//
// The marketing lane is the campaigns worker, registered on the same engine
// with a sender that records what it is handed; the fire builtin is this
// package's integration, materialized as a node materializes it, so the
// firing reads the rule's account through the engine exactly as production
// does.
//
// Postgres-gated like its neighbours: MEMQL_REQUIRE_DB=1 turns the skip into a
// failure.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/automations"
	"github.com/znasllc-io/memql/component/campaigns"
	"github.com/znasllc-io/memql/component/database"
	"github.com/znasllc-io/memql/component/database/dbtest"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/integrations/email"
)

// ruleCast is the cast and the node it runs on.
type ruleCast struct {
	eng      *memql.MemQLEngine
	db       *bun.DB
	sender   *ruleSender
	registry *memql.AuthoredRuntimeRegistry
	deps     func() memql.AuthoredRuntimeDeps
	suffix   string
	// dev, clientOwner and acme are bare ids; devCtx is dev's envelope, role
	// developer, the one an activation is made under.
	dev, clientOwner, acme string
	devCtx                 context.Context
	// audience, template, identity and rule are acme's, built by dev.
	audience, template, identity, rule string
	// bundle is the bundle the rule was armed from.
	bundle string
}

// ruleSender records every message the campaigns lane hands it.
type ruleSender struct {
	mu   sync.Mutex
	sent []email.Message
}

func (s *ruleSender) Send(_ context.Context, msg email.Message, _ email.SendAs) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, msg)
	return nil
}

func (s *ruleSender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sent)
}

// campaignEngine fits the live engine to the campaigns worker's seam.
type campaignEngine struct{ *memql.MemQLEngine }

func (e campaignEngine) Execute(ctx context.Context, q string) (any, error) {
	return e.MemQLEngine.Execute(ctx, q)
}

// newRuleCast stands the node up and builds acme's rule, armed by dev while
// acme counted dev, and dev then removed. The rule is an "updated" rule on
// to-dos that mails acme's audience, which holds one subscribed person.
func newRuleCast(t *testing.T) *ruleCast {
	t.Helper()
	r := openReplica(t)
	if r.eng == nil {
		t.Skip("no database")
	}
	ctx := context.Background()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	c := &ruleCast{eng: r.eng, db: r.db, sender: &ruleSender{}, suffix: suffix,
		dev: "b9b-rule-dev-" + suffix, clientOwner: "b9b-rule-client-owner-" + suffix, acme: "b9b-rule-acme-" + suffix,
		audience: "b9b-rule-aud-" + suffix, template: "b9b-rule-tpl-" + suffix, identity: "b9b-rule-sender-" + suffix, rule: "b9b-rule-" + suffix}
	t.Cleanup(func() {
		_, _ = c.db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE id LIKE ? OR payload::text LIKE ?`, "%"+suffix+"%", "%"+suffix+"%")
	})

	// The node: this package's integration as a node materializes it, the
	// campaigns lane beside it, and the App's handoff (Bind).
	materializeRules(t, c.eng, c.db)
	t.Setenv("MEMQL_CAMPAIGNS_UNSUBSCRIBE_SECRET", "b9b-signing-secret-not-a-credential")
	t.Setenv("MEMQL_CAMPAIGNS_UNSUBSCRIBE_BASE_URL", "https://example.test")
	gates, err := database.NewGatePool(dbtest.DSN(), 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gates.Close() })
	if err := c.eng.RegisterIntegration(campaigns.NewWorker(campaignEngine{c.eng}, nil, func() email.Sender { return c.sender }, quietLogger(), func() *sql.DB { return gates })); err != nil {
		t.Fatal(err)
	}
	c.registry, c.deps = registryDeps()
	Bind(EngineAdapter{Engine: c.eng}, c.deps)

	// The cast.
	system := auth.ContextWithInternalOrigin(auth.ContextWithAccess(ctx, auth.SystemActor("b9b-rule-test")))
	system = auth.ContextWithToken(system, &auth.TokenInfo{Subject: "b9b-rule-test"})
	q := langparser.QuoteString
	c.exec(t, system, fmt.Sprintf(`insert("v1:identity:user", id=%s, payload={"displayName":"Primary developer","primaryEmail":"%s@example.test","role":"developer","active":true})`, q(c.dev), c.dev))
	c.exec(t, system, fmt.Sprintf(`insert("v1:identity:user", id=%s, payload={"displayName":"Acme's owner","primaryEmail":"%s@example.test","role":"viewer","active":true})`, q(c.clientOwner), c.clientOwner))
	dbtest.SeedClientAccount(t, c.db.DB, c.acme, "Acme", c.clientOwner, "app:email", "app:pipelines", "app:deployables")
	c.place(t, c.acme, c.dev, auth.AccountDeveloper)

	// What dev builds for acme, in dev's own name, while acme counts them.
	c.devCtx = auth.ContextWithToken(auth.ContextWithAccess(ctx, &auth.AccessContext{UserId: c.dev, Role: auth.RoleDeveloper}), &auth.TokenInfo{Subject: c.dev})
	c.exec(t, c.devCtx, fmt.Sprintf(`mutation createAudience(audienceId: %s, name: "Acme newsletter", accountId: %s)`, q(c.audience), q(c.acme)))
	c.exec(t, c.devCtx, fmt.Sprintf(`mutation createSenderIdentity(senderIdentityId: %s, accountId: %s, address: "hello@acme.test", fromName: "Acme")`, q(c.identity), q(c.acme)))
	internal := auth.ContextWithInternalOrigin(c.devCtx)
	c.exec(t, internal, fmt.Sprintf(`mutation createTemplate(versionTime: "2026-10-01T00:00:00Z", templateId: %s, name: "Acme update", subject: "Your to-do changed", textBody: "A to-do changed.", htmlBody: "<p>A to-do changed.</p>", accountId: %s)`,
		q(c.template), q(c.acme)))
	c.exec(t, internal, fmt.Sprintf(`mutation updateTemplate(templateId: %s, name: "Acme update", subject: "Your to-do changed", textBody: "A to-do changed.", htmlBody: "<p>A to-do changed.</p>", status: "ready", versionTime: "2026-10-01T00:00:01Z")`,
		q(c.template)))
	c.exec(t, internal, fmt.Sprintf(`mutation addRecipient(recipientId: %s, audienceId: %s, email: %s, accountId: %s)`,
		q("b9b-rule-rec-"+suffix), q(c.audience), q("reader@"+suffix+".example.test"), q(c.acme)))
	c.exec(t, c.devCtx, fmt.Sprintf(`mutation createEmailRule(emailRuleId: %s, name: "Tell acme's readers", triggerConcept: "v1:todos:todo", eventKind: "updated", templateId: %s, recipientMode: "audience", audienceId: %s, senderIdentityId: %s, accountId: %s)`,
		q(c.rule), q(c.template), q(c.audience), q(c.identity), q(c.acme)))
	res, err := NewActivator(EngineAdapter{Engine: c.eng}, c.deps).Activate(c.devCtx, c.dev, c.rule)
	if err != nil || res.Status != "active" {
		t.Fatalf("dev turns the rule on while acme counts them: %+v %v", res, err)
	}
	c.bundle = res.BundleID

	// acme removes dev. The rule still names dev, as its owner.
	c.place(t, c.acme, c.dev, "")
	return c
}

// materializeRules registers this package's integration on eng over the
// node's own pool, as app/plugins.go materializes it on a node: the plug-in
// context's engine is the live engine, so the firing reads a rule's account
// through it.
func materializeRules(t *testing.T, eng *memql.MemQLEngine, db *bun.DB) {
	t.Helper()
	for _, p := range memql.RegisteredPlugins() {
		if p.Name != IntegrationName {
			continue
		}
		prov, err := p.Factory(memql.PluginContext{Logger: quietLogger(), Engine: eng, BunDB: func() *bun.DB { return db }})
		if err != nil || prov == nil {
			t.Fatalf("materialize the emailrules integration: %v (provider %v)", err, prov)
		}
		if err := eng.RegisterIntegration(prov); err != nil {
			t.Fatalf("register the emailrules integration: %v", err)
		}
		return
	}
	t.Fatal("the emailrules integration is not registered as a plug-in")
}

func (c *ruleCast) exec(t *testing.T, ctx context.Context, q string) {
	t.Helper()
	if _, err := c.eng.Execute(ctx, q); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// place writes a version of user's membership of account's own group, approved
// by clientOwner (the account's owner) at role, or removed when role is "".
// Inserted directly, as dbtest.SeedClientAccount writes its rows: the rules
// that decide who is in an account read exactly these rows, fresh, on every
// request.
func (c *ruleCast) place(t *testing.T, account, user string, role auth.AccountRole) {
	t.Helper()
	payload := map[string]any{
		"groupId": "v1:identity:group:acct-" + account, "userId": "v1:identity:user:" + user,
		"accountId": "v1:accounts:account:" + account, "ownerUserId": "", "origin": "added", "status": "active",
		"organizationRole": string(role), "addedBy": c.clientOwner, "clientApprovedBy": c.clientOwner,
	}
	if role == "" {
		payload["status"], payload["organizationRole"] = "removed", string(auth.AccountDeveloper)
		delete(payload, "clientApprovedBy")
	}
	c.plant(t, "v1:identity:groupMembership", "acct-"+account+"-"+user, payload)
}

// plant inserts one version of a row directly. A second version of one row
// sorts after the first.
func (c *ruleCast) plant(t *testing.T, concept, bare string, payload map[string]any) {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(context.Background(),
		`INSERT INTO "MemoryNodes" (id,"createdAt","createdBy",concept,type,schema,payload,provenance) VALUES (?,?,'test-fixture',?,'object','{}',?,'{"kind":"system","name":"test-fixture"}')`,
		concept+":"+bare, time.Now().UTC().Truncate(time.Microsecond), concept, string(body)); err != nil {
		t.Fatalf("plant %s:%s: %v", concept, bare, err)
	}
	time.Sleep(2 * time.Millisecond)
}

// fireCall is the call the generated automation makes for one updated to-do.
func (c *ruleCast) fireCall(t *testing.T, todo string) string {
	t.Helper()
	call, err := langparser.RenderCall("emailRuleFire", map[string]any{
		"emailRuleId": c.rule, "nodeId": todo,
		"event": map[string]any{"timestamp": time.Now().UTC().Format(time.RFC3339Nano), "payload": map[string]any{"id": todo, "title": "A to-do"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return "builtin " + call
}

// ruleDeliveries is the newest version of every delivery the rule mailed,
// straight from the table.
func (c *ruleCast) ruleDeliveries(t *testing.T) []map[string]any {
	t.Helper()
	rows, err := c.db.QueryContext(context.Background(),
		`SELECT payload FROM (SELECT DISTINCT ON (id) id, payload FROM "MemoryNodes" WHERE concept = 'v1:campaigns:delivery' ORDER BY id, "createdAt" DESC) newest WHERE payload->>'emailRuleId' IN (?, ?)`,
		c.rule, "v1:campaigns:emailRule:"+c.rule)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var p map[string]any
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

// ownSession is user's own signed-in session: sign-in claims on the context
// and the actor auth.IdentityResolver.LoadFromClaims resolves for them, the one
// context the client boundary takes for the person's own (Task B1b).
func ownSession(t *testing.T, user string, role auth.Role) context.Context {
	t.Helper()
	claims := map[string]any{"sub": "v1:identity:user:" + memql.BareShortId(user)}
	resolver := auth.NewIdentityResolver(auth.QueryRunnerFunc(func(context.Context, string) (any, error) {
		return map[string]any{"role": string(role)}, nil
	}), nil)
	ac, err := resolver.LoadFromClaims(context.Background(), claims)
	if err != nil {
		t.Fatal(err)
	}
	ctx := auth.ContextWithClaims(context.Background(), claims)
	ctx = auth.ContextWithToken(ctx, auth.BuildTokenInfo(claims))
	return auth.ContextWithAccess(ctx, ac)
}

// TestARuleKeepsFiringWhenItsAuthorIsNotInTheAccount: row 21. acme's rule,
// turned on by dev while acme counted dev, still names dev after acme removed
// them. The fire builtin, executed by the engine under the author's envelope
// (the call the generated automation makes), fires and sends: one delivery
// under acme naming dev, and the rule's fired count rises. It fires through
// the builtin, a call the engine executes, so the mark is set inside the
// request the engine runs the firing in, as in production. The same firing
// through a Firer with no reader of the rule's account -- the mark removed by
// hand -- answers that the rule is gone and sends nothing.
func TestARuleKeepsFiringWhenItsAuthorIsNotInTheAccount(t *testing.T) {
	c := newRuleCast(t)
	ctx := context.Background()

	result, err := c.eng.Execute(automations.AuthorContext(ctx, c.dev), c.fireCall(t, "b9b-todo-1-"+c.suffix))
	if err != nil {
		t.Fatalf("the rule's firing as its author: %v", err)
	}
	rows := memql.MaterializeRows(result)
	if len(rows) != 1 || fmt.Sprint(rows[0]["sent"]) != "1" {
		t.Fatalf("the firing answered %v, want one message sent", rows)
	}
	if got := c.sender.count(); got != 1 {
		t.Fatalf("the firing handed %d messages to the sender, want 1", got)
	}
	deliveries := c.ruleDeliveries(t)
	if len(deliveries) != 1 || str(deliveries[0], "status") != "sent" {
		t.Fatalf("the rule's deliveries: %v, want one sent", deliveries)
	}
	if memql.BareShortId(str(deliveries[0], "ownerUserId")) != c.dev || memql.BareShortId(str(deliveries[0], "accountId")) != c.acme {
		t.Fatalf("the delivery names %q under %q, want dev under acme", str(deliveries[0], "ownerUserId"), str(deliveries[0], "accountId"))
	}
	if got := readStoredFiring(t, c.db, c.rule); got.count != 1 || got.lastError != "" {
		t.Fatalf("the rule's record after its firing: count %d, error %q; want 1 and none", got.count, got.lastError)
	}

	// The mark removed by hand: a Firer that cannot read the rule's account.
	_, err = NewFirer(dbEngine{c.eng}).Fire(automations.AuthorContext(ctx, c.dev), c.rule, "b9b-todo-2-"+c.suffix,
		map[string]any{"timestamp": time.Now().UTC().Format(time.RFC3339Nano), "payload": map[string]any{"id": "b9b-todo-2-" + c.suffix}})
	if err == nil || !strings.Contains(err.Error(), "is gone; retire its construct") {
		t.Fatalf("an unmarked firing answered %v, want the rule read as gone", err)
	}
	if got := c.sender.count(); got != 1 {
		t.Fatalf("an unmarked firing sent mail: %d messages", got)
	}
}

// TestOnlyTheRulesOwnFiringIsMarked: the fire builtin is not gated on its
// caller, so the mark must not follow it to whoever calls it. Somebody who is
// not the rule's owner, and the rule's owner in their own signed-in session,
// fire exactly as before the mark: judged as themselves, outside acme, they
// read the rule as gone and send nothing. The somebody is an owner-role person:
// a developer would not read dev's rule even marked, because a developer's
// rows are private from another developer through an account they share, and
// so would not show the owner check doing it.
func TestOnlyTheRulesOwnFiringIsMarked(t *testing.T) {
	c := newRuleCast(t)
	ctx := context.Background()
	other := "b9b-rule-other-owner-" + c.suffix
	system := auth.ContextWithInternalOrigin(auth.ContextWithAccess(ctx, auth.SystemActor("b9b-rule-test")))
	system = auth.ContextWithToken(system, &auth.TokenInfo{Subject: "b9b-rule-test"})
	c.exec(t, system, fmt.Sprintf(`insert("v1:identity:user", id=%s, payload={"displayName":"Another owner","primaryEmail":"%s@example.test","role":"owner","active":true})`,
		langparser.QuoteString(other), other))

	for _, caller := range []struct {
		who string
		ctx context.Context
	}{
		{"an owner-role person in no account, in the author's envelope", automations.AuthorContext(ctx, other)},
		{"the rule's owner, in their own session", ownSession(t, c.dev, auth.RoleDeveloper)},
	} {
		_, err := c.eng.Execute(caller.ctx, c.fireCall(t, "b9b-todo-direct-"+c.suffix))
		if err == nil || !strings.Contains(err.Error(), "is gone; retire its construct") {
			t.Errorf("%s fired acme's rule: %v; want it read as gone, as before the mark", caller.who, err)
		}
	}
	if got := c.sender.count(); got != 0 {
		t.Fatalf("a direct call sent %d messages", got)
	}
	if got := readStoredFiring(t, c.db, c.rule); got.count != 0 {
		t.Fatalf("a direct call recorded a firing: count %d", got.count)
	}
}

// TestARulesAutomationStillReceivesItsAccountsRows: the engine's trigger gate
// (Task B7) hands a judged author's automation a client's row only when the
// author may read it or it is the automation's own account's. A rule's bundle
// records its author's account, so after Bind the gate asks this package which
// account the rule's automation acts for: acme's recipient is handed to it,
// another client's is not, and a bundle that is not a rule's has no answer
// here. Without the answer, acme's row is not handed over either.
func TestARulesAutomationStillReceivesItsAccountsRows(t *testing.T) {
	c := newRuleCast(t)
	ctx := context.Background()
	other := "b9b-rule-other-" + c.suffix
	dbtest.SeedClientAccount(t, c.db.DB, other, "Other", c.clientOwner, "app:email")
	recipient := func(account string) map[string]any {
		return map[string]any{"accountId": "v1:accounts:account:" + account, "audienceId": c.audience, "email": "row@" + c.suffix + ".example.test", "ownerUserId": c.clientOwner}
	}

	if !c.eng.AuthoredTriggerAllowed(ctx, c.dev, c.bundle, "v1:campaigns:recipient", "b9b-rule-row-a-"+c.suffix, recipient(c.acme)) {
		t.Fatal("acme's recipient is not handed to acme's rule: the rule would never fire for its own account's rows")
	}
	if c.eng.AuthoredTriggerAllowed(ctx, c.dev, c.bundle, "v1:campaigns:recipient", "b9b-rule-row-b-"+c.suffix, recipient(other)) {
		t.Fatal("another client's recipient is handed to acme's rule, whose author is in neither account")
	}
	if account, ok := ruleBundleAccount(ctx, EngineAdapter{Engine: c.eng}, EngineAdapter{Engine: c.eng}, c.dev, c.bundle); !ok || memql.BareShortId(account) != c.acme {
		t.Fatalf("the rule's bundle answers %q (%v), want acme", account, ok)
	}
	// A bundle that is not a rule's has no answer here, and costs no read: the
	// gate asks about every judged author's automation, most of them no rule's.
	watch := &markWatch{inner: dbEngine{c.eng}}
	if account, ok := ruleBundleAccount(ctx, watch, EngineAdapter{Engine: c.eng}, c.dev, "not-a-rule-bundle-"+c.suffix); ok || watch.calls != 0 {
		t.Fatalf("a bundle that is not a rule's answers %q (%v) after %d reads, want no answer and no read", account, ok, watch.calls)
	}

	// Without this package's answer the gate reads the bundle's own account,
	// which is its author's, and acme's row is not handed over.
	c.eng.SetAuthoredAccountResolver(IntegrationName, nil)
	if c.eng.AuthoredTriggerAllowed(ctx, c.dev, c.bundle, "v1:campaigns:recipient", "b9b-rule-row-c-"+c.suffix, recipient(c.acme)) {
		t.Fatal("acme's recipient is handed over with no resolver registered: the test would not show the resolver doing it")
	}
	Bind(EngineAdapter{Engine: c.eng}, c.deps)
}

// TestARuleOfNoAccountMarksNothing: a rule whose row records no account gives
// the firing no account to mark it for, and the firing runs as its author
// alone, exactly as before the client boundary. So does a firing whose reader
// failed. Asserted on every engine call the firing makes.
func TestARuleOfNoAccountMarksNothing(t *testing.T) {
	c := newRuleCast(t)
	ctx := context.Background()
	noAccount := "b9b-rule-noacct-" + c.suffix
	c.plant(t, RuleConcept, noAccount, map[string]any{"ownerUserId": "v1:identity:user:" + c.dev, "name": "No account", "triggerConcept": "v1:todos:todo",
		"eventKind": "updated", "templateId": c.template, "recipientMode": "audience", "audienceId": c.audience, "status": "draft", "firedCount": 0})
	account, found, err := c.eng.RecordedAccountOfRow(ctx, RuleConcept, noAccount)
	if err != nil || !found || account != "" {
		t.Fatalf("the engine reads the rule's account as %q (found %v, %v), want none", account, found, err)
	}

	for _, reader := range []struct {
		why  string
		read RuleAccount
	}{
		{"a rule of no account", func(context.Context, string) (string, error) { return "", nil }},
		{"a read that failed", func(context.Context, string) (string, error) { return c.acme, fmt.Errorf("the database went away") }},
	} {
		watch := &markWatch{inner: dbEngine{c.eng}}
		_, _ = NewFirer(watch).WithRuleAccount(reader.read).Fire(automations.AuthorContext(ctx, c.dev), noAccount, "b9b-todo-"+c.suffix,
			map[string]any{"timestamp": time.Now().UTC().Format(time.RFC3339Nano), "payload": map[string]any{"id": "b9b-todo-" + c.suffix}})
		if watch.calls == 0 || watch.marked != 0 {
			t.Errorf("%s: %d of %d engine calls were marked, want none", reader.why, watch.marked, watch.calls)
		}
	}

	// The control: the same Firer with acme's account marks the calls it makes
	// as the rule's author.
	watch := &markWatch{inner: dbEngine{c.eng}}
	_, _ = NewFirer(watch).WithRuleAccount(func(context.Context, string) (string, error) { return c.acme, nil }).Fire(automations.AuthorContext(ctx, c.dev), c.rule, "b9b-todo-control-"+c.suffix,
		map[string]any{"timestamp": time.Now().UTC().Format(time.RFC3339Nano), "payload": map[string]any{"id": "b9b-todo-control-" + c.suffix}})
	if watch.marked == 0 {
		t.Fatal("a firing of acme's rule with acme's account marked nothing: the watch would not see a mark")
	}
}

// markWatch counts the engine calls a firing makes and how many of them carry
// an unattended mark.
type markWatch struct {
	inner         Engine
	mu            sync.Mutex
	calls, marked int
}

func (w *markWatch) Execute(ctx context.Context, q string) (any, error) {
	w.mu.Lock()
	w.calls++
	if _, ok := auth.UnattendedAccountFromContext(ctx); ok {
		w.marked++
	}
	w.mu.Unlock()
	return w.inner.Execute(ctx, q)
}

// readerless is an engine that cannot read a row's account: an Execute and
// nothing else.
type readerless struct{ inner Engine }

func (e readerless) Execute(ctx context.Context, q string) (any, error) {
	return e.inner.Execute(ctx, q)
}

// TestABreakerPauseIsRecordedWhenTheAuthorIsNotInTheAccount: the breaker of
// acme's rule tripped and the engine recorded the pause on the bundle. The
// record on the rule's own row is the rule's own work: recordBreakerPause marks
// the rule paused with the breaker's sentence, although the rule's owner is
// outside acme. Bound to an engine that cannot read a row's account, it records
// nothing, as before the mark.
func TestABreakerPauseIsRecordedWhenTheAuthorIsNotInTheAccount(t *testing.T) {
	c := newRuleCast(t)
	ctx := context.Background()
	var held *memql.AuthoredConstruct
	for _, armed := range c.registry.ListAll() {
		if armed.Kind == "automation" && armed.Name == ConstructNameFor(c.rule) {
			held = armed
		}
	}
	if held == nil {
		t.Fatal("the rule's automation is not armed")
	}
	// The trip itself, with this package's listener taken off so the two
	// records below are what is measured.
	c.eng.SetAuthoredPauseListener(IntegrationName, nil)
	outcome, err := c.eng.PauseTrippedAutomation(ctx, c.deps(), memql.AuthoredTrip{Owner: held.OwnerUserId, Automation: held.Name, BundleId: held.BundleId, Version: held.Version, Reason: "Paused after repeated failures."})
	if err != nil || outcome != memql.TripPaused {
		t.Fatalf("the trip: %v %v", outcome, err)
	}
	state := func() RuleState {
		t.Helper()
		var raw []byte
		if err := c.db.QueryRowContext(ctx, `SELECT payload FROM "MemoryNodes" WHERE concept = ? AND id = ? ORDER BY "createdAt" DESC LIMIT 1`,
			RuleConcept, RuleConcept+":"+c.rule).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var p map[string]any
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatal(err)
		}
		return ruleStateFromRow(p)
	}

	if err := recordBreakerPause(ctx, readerless{inner: EngineAdapter{Engine: c.eng}}, c.dev, c.bundle); err != nil {
		t.Fatalf("an engine that cannot read the account: %v", err)
	}
	if got := state(); got.Status != "active" {
		t.Fatalf("with no reader the rule reads %q (%q), want it left as it was", got.Status, got.LastError)
	}

	if err := recordBreakerPause(ctx, EngineAdapter{Engine: c.eng}, c.dev, c.bundle); err != nil {
		t.Fatalf("the breaker's record: %v", err)
	}
	if got := state(); got.Status != "paused" || got.LastError != BreakerStoppedSentence || !sameBundle(got.BundleID, c.bundle) {
		t.Fatalf("the rule reads %+v, want it paused with the breaker's sentence, naming its bundle", got)
	}
}

// TestSomebodyElseInTheAccountCannotArmARuleWhoseOwnerIsOutside states a limit:
// only a rule's owner may turn it on, and the owner may be outside the
// account. Nobody acme placed can arm dev's rule: an owner-role person acme
// placed reads it and is told whose it is; a developer acme placed does not
// read it at all, because a developer's rows are private from another
// developer through an account they share (developer peers); and acme's own
// owner, whose cluster role does not author, cannot arm any rule. Each is what
// main answers; nothing here widens it.
func TestSomebodyElseInTheAccountCannotArmARuleWhoseOwnerIsOutside(t *testing.T) {
	c := newRuleCast(t)
	ctx := context.Background()
	system := auth.ContextWithInternalOrigin(auth.ContextWithAccess(ctx, auth.SystemActor("b9b-rule-test")))
	system = auth.ContextWithToken(system, &auth.TokenInfo{Subject: "b9b-rule-test"})
	activator := NewActivator(EngineAdapter{Engine: c.eng}, c.deps)
	for _, placed := range []struct {
		who, role, refusal string
	}{
		{"an owner-role person acme placed", string(auth.RoleOwner), "cannot arm a rule owned by"},
		{"a developer acme placed", string(auth.RoleDeveloper), "not found"},
	} {
		person := "b9b-rule-placed-" + placed.role + "-" + c.suffix
		c.exec(t, system, fmt.Sprintf(`insert("v1:identity:user", id=%s, payload={"displayName":"A placed person","primaryEmail":"%s@example.test","role":%s,"active":true})`,
			langparser.QuoteString(person), person, langparser.QuoteString(placed.role)))
		c.place(t, c.acme, person, auth.AccountDeveloper)
		personCtx := auth.ContextWithToken(auth.ContextWithAccess(ctx, &auth.AccessContext{UserId: person, Role: auth.Role(placed.role)}), &auth.TokenInfo{Subject: person})
		if _, err := activator.Activate(personCtx, person, c.rule); err == nil || !strings.Contains(err.Error(), placed.refusal) {
			t.Errorf("%s arming dev's rule answered %v, want it refused (%q)", placed.who, err, placed.refusal)
		}
	}
	clientCtx := auth.ContextWithToken(auth.ContextWithAccess(ctx, &auth.AccessContext{UserId: c.clientOwner, Role: auth.Role("viewer")}), &auth.TokenInfo{Subject: c.clientOwner})
	if _, err := activator.Activate(clientCtx, c.clientOwner, c.rule); err == nil || !strings.Contains(err.Error(), "owner or developer only") {
		t.Fatalf("acme's owner arming dev's rule answered %v, want it refused (owner or developer only)", err)
	}
}

// TestAnybodyWhoReadsARuleFiresItAsThemselvesByACallOfTheBuiltin pins a LIMIT
// the texts used to deny (Review R3, finding F6): the fire builtin is not
// gated on its caller, so anybody who can read a rule can call it directly,
// with an event of their own, and fire the rule as themselves, unmarked:
// acme's owner, who reads acme's rules through the account, does so in their
// own session, and the message goes out in their name, not the rule owner's.
// This is what such a call did before client approval; only the owner's own
// firing outside their session is lent the rule's account
// (TestOnlyTheRulesOwnFiringIsMarked). Gating the builtin to the authored
// runtime is not done here.
func TestAnybodyWhoReadsARuleFiresItAsThemselvesByACallOfTheBuiltin(t *testing.T) {
	c := newRuleCast(t)
	if _, err := c.eng.Execute(ownSession(t, c.clientOwner, auth.Role("viewer")), c.fireCall(t, "b9b-todo-by-hand-"+c.suffix)); err != nil {
		t.Fatalf("acme's owner calling the fire builtin in their own session: %v; want the rule fired as them", err)
	}
	if got := c.sender.count(); got != 1 {
		t.Fatalf("a direct call by somebody who reads the rule sent %d messages, want 1", got)
	}
	deliveries := c.ruleDeliveries(t)
	if len(deliveries) != 1 || memql.BareShortId(str(deliveries[0], "ownerUserId")) != c.clientOwner {
		t.Fatalf("the rule's deliveries: %v; want one in the caller's own name, %s", deliveries, c.clientOwner)
	}
}
