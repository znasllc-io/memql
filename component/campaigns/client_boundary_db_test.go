package campaigns

// client_boundary_db_test.go -- the email domain's own work in its owner's
// name, under the client boundary (client approval design, step 1; Task B9,
// part B9b: the borrow is ownerActorContext, worker.go).
//
// THE CAST, built on this package's digest harness. dev is a user row with the
// developer role: primary staff. clientOwner is a viewer row, a client's own
// person, who owns acme, a client account made with dbtest.SeedClientAccount.
// dev builds acme's rows while acme counts them (a planted active membership
// of acme's own group, approved by clientOwner) through the package's own
// handlers and mutations, as a primary person working for a client does, and
// acme then removes dev (a planted removed version of that membership).
// Nothing changes a row's owner, so every row still names dev: a campaign, a
// journey, a series, a welcome and a sent email of acme's whose owner acme no
// longer counts. That state lasts, and the server's work for those rows must
// go on.
//
// Each test of a marked path has its two halves: the work is done, and the
// same call with the account passed as "" -- the mark removed by hand -- is
// refused. The person's wish and the limit are stated with their own tests.
//
// Postgres-gated like its neighbours: MEMQL_REQUIRE_DB=1 turns the skip into a
// failure.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

// outsideOwner is the cast: a storefront newsletter of acme's (a published
// template, a sender identity, a site and its newsletter, an audience), built
// by dev, whose user, owner context and organization are the harness's
// user, owner and org.
type outsideOwner struct {
	*digestNewsletter
	// clientOwner is acme's owner, a viewer row; client is their context.
	clientOwner string
	client      context.Context
}

// newOutsideOwner builds the cast with dev placed in acme. The test builds
// what it needs as dev, then calls leave.
func newOutsideOwner(t *testing.T, f *digestFixture, name string) *outsideOwner {
	t.Helper()
	started := time.Now()
	suffix := fmt.Sprintf("%s-%d", name, started.UnixNano())
	forgetWhenDone(t, f.db, started, suffix)
	d := &digestTenant{
		engine: f.engine, db: f.db, store: NewStore(deliveryDBEngine{f.engine}), suffix: suffix,
		user: suffix + "-dev", org: suffix + "-acme", audience: suffix + "-aud",
		system: auth.ContextWithInternalOrigin(auth.ContextWithToken(auth.ContextWithAccess(context.Background(), auth.SystemActor("b9b-test")), &auth.TokenInfo{Subject: "b9b-test"})),
	}
	d.owner = digestOwner(d.user)
	o := &outsideOwner{clientOwner: suffix + "-client-owner"}
	o.client = layoutActor(o.clientOwner, auth.Role("viewer"))
	cleanupCampaignUser(t, d.user)
	cleanupCampaignUser(t, o.clientOwner)
	d.execute(t, d.system, fmt.Sprintf(`insert("v1:identity:user", id=%s, payload={"primaryEmail":%s,"displayName":"Primary developer","role":"developer","active":true})`,
		langparser.QuoteString(d.user), langparser.QuoteString(d.user+"@example.test")))
	d.execute(t, d.system, fmt.Sprintf(`insert("v1:identity:user", id=%s, payload={"primaryEmail":%s,"displayName":"Acme's owner","role":"viewer","active":true})`,
		langparser.QuoteString(o.clientOwner), langparser.QuoteString(o.clientOwner+"@example.test")))
	dbtest.SeedClientAccount(t, f.db.DB, d.org, "Acme", o.clientOwner, "app:email", "app:pipelines", "app:deployables")
	placeIn(t, f.db, d.org, d.user, o.clientOwner, auth.AccountDeveloper)
	d.execute(t, d.owner, call("mutation", "createAudience", arg{"audienceId", d.audience}, arg{"accountId", d.org}, arg{"name", "Newsletter"}))
	sender := &recordingSender{}
	o.digestNewsletter = setUpStorefront(t, d, newGatedWorker(t, d.engine, d.db, sender), sender)
	return o
}

// leave stores dev's membership of acme removed: acme no longer counts dev.
func (o *outsideOwner) leave(t *testing.T) {
	t.Helper()
	placeIn(t, o.db, o.org, o.user, o.clientOwner, "")
}

// placeIn writes a version of user's membership of account's own group,
// approved by approver (the account's owner) at role, or removed when role is
// "". Inserted directly, as dbtest.SeedClientAccount writes its rows: no
// engine rule runs, and the rules that decide who is in an account read
// exactly these rows, fresh, on every request.
func placeIn(t *testing.T, db *bun.DB, account, user, approver string, role auth.AccountRole) {
	t.Helper()
	payload := map[string]any{
		"groupId": "v1:identity:group:acct-" + account, "userId": "v1:identity:user:" + user,
		"accountId": "v1:accounts:account:" + account, "ownerUserId": "", "origin": "added", "status": "active",
		"organizationRole": string(role), "addedBy": approver, "clientApprovedBy": approver,
	}
	if role == "" {
		payload["status"], payload["organizationRole"] = "removed", string(auth.AccountDeveloper)
		delete(payload, "clientApprovedBy")
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(),
		`INSERT INTO "MemoryNodes" (id,"createdAt","createdBy",concept,type,schema,payload,provenance) VALUES (?,?,'test-fixture',?,'object','{}',?,'{"kind":"system","name":"test-fixture"}')`,
		"v1:identity:groupMembership:acct-"+account+"-"+user, time.Now().UTC().Truncate(time.Microsecond), "v1:identity:groupMembership", string(body)); err != nil {
		t.Fatalf("plant the membership of %s in %s: %v", user, account, err)
	}
	// A later version of the same membership must sort after this one.
	time.Sleep(2 * time.Millisecond)
}

// storedRows is the newest version of every row of concept whose payload
// field names one of values, straight from the table: no engine, no actor, no
// cache.
func storedRows(t *testing.T, db *bun.DB, concept, field string, values ...string) []map[string]any {
	t.Helper()
	rows, err := db.QueryContext(context.Background(),
		`SELECT payload FROM (SELECT DISTINCT ON (id) id, payload FROM "MemoryNodes" WHERE concept = ? ORDER BY id, "createdAt" DESC) newest WHERE payload->>? IN (?)`,
		concept, field, bun.In(values))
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
		var payload map[string]any
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatal(err)
		}
		out = append(out, payload)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// spellings is a bare id in both spellings a stored reference may carry.
func spellings(concept, id string) []string {
	return []string{bare(id), concept + ":" + bare(id)}
}

// namesDevUnderAcme fails unless row names dev as its owner and acme as its
// account, in either spelling.
func (o *outsideOwner) namesDevUnderAcme(t *testing.T, what string, row map[string]any) {
	t.Helper()
	if bare(str(row, "ownerUserId")) != o.user || !sameOrganization(str(row, "accountId"), o.org) {
		t.Fatalf("%s names owner %q under account %q, want dev (%s) under acme (%s): nothing changes owner, and the work is the account's",
			what, str(row, "ownerUserId"), str(row, "accountId"), o.user, o.org)
	}
}

// jobRow is the newest version of a campaign's send job, whose id is the
// campaign's, straight from the table.
func (o *outsideOwner) jobRow(t *testing.T, campaign string) map[string]any {
	t.Helper()
	var raw []byte
	if err := o.db.QueryRowContext(context.Background(), `SELECT payload FROM "MemoryNodes" WHERE concept = 'v1:campaigns:sendJob' AND id IN (?) ORDER BY "createdAt" DESC LIMIT 1`,
		bun.In(spellings("v1:campaigns:sendJob", campaign))).Scan(&raw); err != nil {
		t.Fatalf("read the send job of %s: %v", campaign, err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

// devCampaign creates a campaign of acme's as dev, on the cast's audience,
// template and sender. dev must still be placed.
func (o *outsideOwner) devCampaign(t *testing.T, name string) string {
	t.Helper()
	id := o.suffix + "-" + name
	o.execute(t, o.owner, call("mutation", "createCampaign", arg{"campaignId", id}, arg{"accountId", o.org}, arg{"name", "Acme " + name},
		arg{"audienceId", o.audience}, arg{"templateId", o.suffix + "-tpl"}, arg{"senderIdentityId", o.suffix + "-sender"}))
	return id
}

// devRecipient adds a recipient to the cast's audience as dev, at status, with
// an address of the test's own: a cluster-wide suppression an unmarked opt-out
// records names only this address, and forgetWhenDone finds it by its domain.
func (o *outsideOwner) devRecipient(t *testing.T, name, status string) (string, string) {
	t.Helper()
	id, address := o.suffix+"-"+name, name+"@"+o.suffix+".example.test"
	if err := o.store.AddRecipient(o.owner, id, o.audience, address, "Reader", "manual", o.org, status, nil); err != nil {
		t.Fatal(err)
	}
	return id, address
}

// recipientStatus is the stored subscription status of one recipient: its
// newest version, read straight from the table.
func (o *outsideOwner) recipientStatus(t *testing.T, id string) string {
	t.Helper()
	var raw []byte
	if err := o.db.QueryRowContext(context.Background(), `SELECT payload FROM "MemoryNodes" WHERE concept = ? AND id IN (?) ORDER BY "createdAt" DESC LIMIT 1`,
		recipientConcept, bun.In(spellings(recipientConcept, id))).Scan(&raw); err != nil {
		t.Fatalf("read recipient %s: %v", id, err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	return str(payload, "subscriptionStatus")
}

// TestTheCampaignsBorrowMarksOnlyItsOwner pins ownerActorContext's own rules,
// with no database: the owner is borrowed and then the borrow is marked, so the
// mark holds for the owner and for nobody borrowed after them; a blank account
// marks nothing; and a blank owner borrows nothing and marks nothing, so the
// caller's own actor is never marked for an account.
func TestTheCampaignsBorrowMarksOnlyItsOwner(t *testing.T) {
	caller := auth.ContextWithUserActor(context.Background(), "the-caller")
	w := &Worker{}

	marked := w.ownerActorContext(caller, "dev", "acme")
	if account, ok := auth.UnattendedAccountFromContext(marked); !ok || account != "acme" || callerUserID(marked) != "dev" {
		t.Fatalf("a marked borrow reads %q (%v) as %q, want acme's mark on dev", account, ok, callerUserID(marked))
	}
	if _, ok := auth.UnattendedAccountFromContext(auth.ContextWithUserActor(marked, "somebody-else")); ok {
		t.Fatal("the mark followed a later borrow of somebody else: it must belong to the owner borrowed")
	}
	if _, ok := auth.UnattendedAccountFromContext(w.ownerActorContext(caller, "dev", "")); ok {
		t.Fatal("a borrow with no account is marked: a blank account is how a caller says a person's wish")
	}
	blank := w.ownerActorContext(caller, " ", "acme")
	if _, ok := auth.UnattendedAccountFromContext(blank); ok || callerUserID(blank) != "the-caller" {
		t.Fatalf("a borrow of nobody marked the caller (%q) for acme", callerUserID(blank))
	}
	if _, ok := auth.UnattendedAccountFromContext(ownerActorContext(caller, "dev", "acme")); !ok {
		t.Fatal("the package-level twin does not mark: it must delegate to the one borrow")
	}
}

// TestAClientSendsACampaignWhoseOwnerIsNotInTheAccount: row 12. dev built two
// campaigns of acme's and acme removed dev. acme's own owner presses Send on
// one: the job names the campaign's owner (capabilities.go startSend), and one
// drain pass sends it, each delivery under acme naming dev. A terminal failure
// of the job is written onto its campaign, and a scheduled campaign coming due
// is promoted, both in dev's name. With the account passed as "" -- a job that
// records none -- the drain refuses, as it did for every such campaign before
// the mark.
func TestAClientSendsACampaignWhoseOwnerIsNotInTheAccount(t *testing.T) {
	f := newDigestFixture(t)
	ctx := context.Background()

	t.Run("a send acme's own owner starts", func(t *testing.T) {
		o := newOutsideOwner(t, f, "b9b-send")
		o.devRecipient(t, "reader", "subscribed")
		campaign := o.devCampaign(t, "news")
		unmarked := o.devCampaign(t, "unmarked")
		o.leave(t)

		if _, err := o.worker.handleStartSend(o.client, map[string]any{"campaignId": campaign}, 0); err != nil {
			t.Fatalf("acme's owner starts the send of a campaign dev built: %v", err)
		}
		sys := o.worker.systemActorContext(ctx)
		job, found, err := o.worker.store.JobByID(sys, campaign)
		if err != nil || !found {
			t.Fatalf("the send job: %v %v", found, err)
		}
		if bare(job.CampaignOwnerUserID) != o.user || !sameOrganization(job.CampaignAccountID, o.org) {
			t.Fatalf("the job names %q under %q, want the campaign's owner dev under acme, whoever pressed Send", job.CampaignOwnerUserID, job.CampaignAccountID)
		}
		for pass := 0; pass < 2; pass++ {
			current, _, err := o.worker.store.JobByID(sys, campaign)
			if err != nil {
				t.Fatal(err)
			}
			o.worker.processJob(ctx, sys, current)
		}
		if got := o.sender.count(); got != 1 {
			t.Fatalf("the drain sent %d messages, want 1", got)
		}
		deliveries := storedRows(t, o.db, "v1:campaigns:delivery", "campaignId", spellings("v1:campaigns:campaign", campaign)...)
		if len(deliveries) != 1 || str(deliveries[0], "status") != "sent" {
			t.Fatalf("the campaign's deliveries: %v, want one sent", deliveries)
		}
		o.namesDevUnderAcme(t, "the delivery", deliveries[0])

		// The mark removed by hand: a job of dev's other campaign that records no
		// account. Judged as dev alone, the campaign reads as gone.
		if err := o.worker.store.EnqueueSend(sys, SendJob{CampaignID: unmarked, CampaignOwnerUserID: o.user, AudienceID: o.audience, TemplateID: o.suffix + "-tpl"}); err != nil {
			t.Fatal(err)
		}
		job, _, err = o.worker.store.JobByID(sys, unmarked)
		if err != nil {
			t.Fatal(err)
		}
		o.worker.processJob(ctx, sys, job)
		if stored := o.jobRow(t, unmarked); str(stored, "status") != "failed" || !strings.Contains(str(stored, "lastError"), "campaign is not readable as its recorded owner; refusing to send") {
			t.Fatalf("a job with no account is %q (%q), want it failed as unreadable: the mark is what reaches acme", str(stored, "status"), str(stored, "lastError"))
		}
		if got := o.sender.count(); got != 1 {
			t.Fatalf("an unmarked job sent mail: %d messages", got)
		}
	})

	t.Run("a terminal failure reaches its campaign", func(t *testing.T) {
		o := newOutsideOwner(t, f, "b9b-fail")
		o.devRecipient(t, "reader", "subscribed")
		broken := o.devCampaign(t, "broken")
		if err := o.worker.store.SetCampaignStatus(o.owner, "startCampaign", broken); err != nil {
			t.Fatal(err)
		}
		o.leave(t)
		sys := o.worker.systemActorContext(ctx)
		// A queued snapshot that is not the campaign's template: the drain fails
		// the job and must write the failure onto the campaign, in dev's name.
		if err := o.worker.store.EnqueueSend(sys, SendJob{CampaignID: broken, CampaignOwnerUserID: o.user, CampaignAccountID: o.org, AudienceID: o.audience, TemplateID: o.suffix + "-tpl",
			TemplateSnapshot: &Template{ID: "not-this-template", Status: "ready", Subject: "s", TextBody: "b"}}); err != nil {
			t.Fatal(err)
		}
		job, _, err := o.worker.store.JobByID(sys, broken)
		if err != nil {
			t.Fatal(err)
		}
		o.worker.processJob(ctx, sys, job)
		campaigns := storedRows(t, o.db, "v1:campaigns:campaign", "name", "Acme broken")
		if len(campaigns) != 1 || str(campaigns[0], "status") != "failed" || !strings.Contains(str(campaigns[0], "lastError"), "snapshot is invalid") {
			t.Fatalf("the campaign of a failed job reads %v, want failed with the job's reason: otherwise it reads sending behind a job nothing drains", campaigns)
		}
	})

	t.Run("a scheduled send comes due", func(t *testing.T) {
		o := newOutsideOwner(t, f, "b9b-schedule")
		o.devRecipient(t, "reader", "subscribed")
		later := o.devCampaign(t, "later")
		due := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
		if _, err := o.worker.handleScheduleSend(o.owner, map[string]any{"campaignId": later, "scheduledAt": due.Format(time.RFC3339)}, 0); err != nil {
			t.Fatalf("dev schedules the send while acme counts them: %v", err)
		}
		o.leave(t)
		sys := o.worker.systemActorContext(ctx)
		job, found, err := o.worker.store.JobByID(sys, later)
		if err != nil || !found || job.Status != "scheduled" {
			t.Fatalf("the scheduled job: %+v %v %v", job, found, err)
		}
		o.worker.now = func() time.Time { return due.Add(time.Minute) }
		o.worker.promoteSchedule(ctx, sys, job)
		if stored := o.jobRow(t, later); str(stored, "status") != "queued" {
			t.Fatalf("the due job is %q (%q), want queued: the campaign is read as its owner, marked for acme", str(stored, "status"), str(stored, "lastError"))
		}
		campaigns := storedRows(t, o.db, "v1:campaigns:campaign", "name", "Acme later")
		if len(campaigns) != 1 || str(campaigns[0], "status") != "sending" {
			t.Fatalf("the due campaign reads %v, want sending", campaigns)
		}
	})
}

// TestAJourneyASeriesAndAWelcomeKeepRunningWhenTheirOwnerIsNotInTheAccount:
// row 13 and row 14, with the confirmation link of row 16. Each built row
// names dev under acme, and acme removed dev.
func TestAJourneyASeriesAndAWelcomeKeepRunningWhenTheirOwnerIsNotInTheAccount(t *testing.T) {
	f := newDigestFixture(t)
	ctx := context.Background()

	t.Run("a journey enrols, waits for a confirmation and advances", func(t *testing.T) {
		o := newOutsideOwner(t, f, "b9b-journey")
		o.worker.journeyGate = NewWorker(o.worker.store.engine, nil, nil, quietLogger(), gatePoolFor(t)).journeyGate
		o.execute(t, o.owner, call("mutation", "setAudienceConfirmation", arg{"audienceId", o.audience}, arg{"confirmation", "required"}))
		template := o.suffix + "-tpl"
		rows, err := o.store.rows(o.owner, call("query", "templateById", arg{"templateId", template}))
		if err != nil || len(rows) != 1 {
			t.Fatalf("template: %v %v", rows, err)
		}
		if err = o.worker.newsletterWrite(o.owner, "updateTemplate", map[string]any{"templateId": template, "name": "Confirm", "subject": "Confirm your subscription",
			"textBody": "Confirm: {{confirmUrl}}", "htmlBody": "<p><a href=\"{{confirmUrl}}\">Confirm</a></p>", "status": "ready",
			"versionTime": memql.VersionTimeAfter(templateTime(rows[0]["createdAt"]), time.Now()).Format(time.RFC3339Nano)}); err != nil {
			t.Fatal(err)
		}
		journeyID := o.suffix + "-journey"
		nodes, err := o.worker.handleSaveJourney(o.owner, map[string]any{"journeyId": journeyID, "accountId": o.org, "name": "Welcome sequence",
			"trigger": map[string]any{"kind": "joined", "audienceId": o.audience}, "steps": []map[string]any{
				{"id": "confirm", "kind": "confirm", "templateId": template, "senderIdentityId": o.suffix + "-sender", "timeoutDays": 7},
				{"id": "welcome", "kind": "send", "templateId": template, "senderIdentityId": o.suffix + "-sender"},
			}}, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = o.worker.handleSetJourneyState(o.owner, map[string]any{"journeyId": journeyID, "action": "activate", "expectedRevision": decodeResult(t, nodes)["revision"]}, 0); err != nil {
			t.Fatal(err)
		}
		recipient, _ := o.devRecipient(t, "joiner", "pending")
		member, found, err := o.store.RecipientByID(o.owner, recipient)
		if err != nil || !found {
			t.Fatalf("recipient: %v %v", found, err)
		}
		o.leave(t)

		sys := auth.ContextWithInternalOrigin(o.worker.systemActorContext(ctx))
		if err := o.worker.runJourney(ctx, sys, map[string]any{"id": journeyID}); err != nil {
			t.Fatalf("the journey's drain: %v", err)
		}
		enrollmentID := journeyEnrollmentID(journeyID, recipient, member.JoinedAt)
		enrollment := func() map[string]any {
			t.Helper()
			row, err := o.worker.newsletterRow(o.system, "journeyEnrollmentById", "enrollmentId", enrollmentID)
			if err != nil || row == nil {
				t.Fatalf("enrollment: %v %v", row, err)
			}
			return row
		}
		if got := enrollment(); str(got, "status") != "waiting" || o.sender.count() != 1 {
			t.Fatalf("the first step is %v with %d messages sent, want the confirmation sent and the run waiting", got, o.sender.count())
		}
		o.namesDevUnderAcme(t, "the enrollment", enrollment())

		// The recipient follows the link the confirmation carries. The page borrows
		// the owner signed into it, marked for the account signed into it, and the
		// confirmation nudges the waiting run, read as the journey's owner.
		o.sender.mu.Lock()
		message := o.sender.sent[0].TextBody
		o.sender.mu.Unlock()
		var token string
		for _, word := range strings.Fields(message) {
			if strings.Contains(word, ConfirmPath+"?token=") {
				address, err := url.Parse(word)
				if err != nil {
					t.Fatal(err)
				}
				token = address.Query().Get("token")
			}
		}
		if token == "" {
			t.Fatal("the confirmation carries no confirm link")
		}
		page := NewEmailLinkHandler(deliveryDBEngine{o.engine}, o.worker.cfg, quietLogger(), gatePoolFor(t))
		if response := pageRequest(page, "POST", ConfirmPath, token, ""); response.Code != 200 {
			t.Fatalf("the confirmation page: %d %s", response.Code, response.Body.String())
		}
		if got := o.recipientStatus(t, recipient); got != "subscribed" {
			t.Fatalf("the recipient is %q after confirming, want subscribed", got)
		}
		// The nudge makes the waiting run due now, rather than when its wait for
		// the confirmation times out a week from now.
		if got := enrollment(); templateTime(got["nextAt"]).After(time.Now()) {
			t.Fatalf("the confirmation left the run waiting until %v, want it nudged to due now", got["nextAt"])
		}
		// A tick takes one durable step per run: the confirmation, then the welcome.
		for tick := 0; tick < 3 && str(enrollment(), "status") != "completed"; tick++ {
			if err := o.worker.runJourney(ctx, sys, map[string]any{"id": journeyID}); err != nil {
				t.Fatalf("the journey's drain after the confirmation: %v", err)
			}
		}
		if got := enrollment(); str(got, "status") != "completed" || o.sender.count() != 2 {
			t.Fatalf("the run is %v with %d messages sent, want the welcome sent and the run completed", got, o.sender.count())
		}

		// The mark removed by hand: the drain's first question, asked of dev alone.
		if err := o.worker.requireJourneyOrganization(o.worker.ownerActorContext(ctx, o.user, ""), o.org); err == nil {
			t.Fatal("dev alone may send for acme: the journey would not need its mark")
		}
	})

	t.Run("a series opens its next occurrence", func(t *testing.T) {
		o := newOutsideOwner(t, f, "b9b-series")
		o.worker.seriesGate = NewWorker(o.worker.store.engine, nil, nil, quietLogger(), gatePoolFor(t)).seriesGate
		o.devRecipient(t, "reader", "subscribed")
		blueprint := o.devCampaign(t, "blueprint")
		now := time.Date(2028, 1, 1, 12, 0, 0, 0, time.UTC)
		o.worker.now = func() time.Time { return now }
		first := now.AddDate(0, 0, 1)
		if _, err := o.worker.handleConfigureSeries(o.owner, map[string]any{"campaignId": blueprint, "action": "save", "intervalWeeks": 1,
			"firstSendAt": first.Format(time.RFC3339Nano), "timeZone": "UTC"}, 0); err != nil {
			t.Fatalf("dev saves the series while acme counts them: %v", err)
		}
		o.leave(t)

		sys := o.worker.systemActorContext(ctx)
		row, err := o.worker.seriesForCampaign(memql.ContextWithFreshRead(auth.ContextWithInternalOrigin(sys)), blueprint)
		if err != nil || row == nil {
			t.Fatalf("the series: %v %v", row, err)
		}
		if bare(str(row, "authorizedByUserId")) != o.user {
			t.Fatalf("the series is authorized by %q, want dev", str(row, "authorizedByUserId"))
		}
		now = first.Add(time.Minute)
		if err := o.worker.promoteSeries(ctx, sys, row); err != nil {
			t.Fatalf("the series' next occurrence: %v", err)
		}
		occurrence := occurrenceID(seriesID(blueprint), first)
		advanced, err := o.worker.seriesForCampaign(memql.ContextWithFreshRead(auth.ContextWithInternalOrigin(sys)), blueprint)
		if err != nil || bare(str(advanced, "lastCampaignId")) != occurrence || str(advanced, "status") != "active" {
			t.Fatalf("the series after its occurrence: %v %v, want it active and naming %s", advanced, err, occurrence)
		}
		campaigns := storedRows(t, o.db, "v1:campaigns:campaign", "name", "Acme blueprint · "+first.UTC().Format("2006-01-02 15:04 UTC"))
		if len(campaigns) != 1 || str(campaigns[0], "status") != "scheduled" {
			t.Fatalf("the occurrence: %v, want one scheduled campaign", campaigns)
		}
		o.namesDevUnderAcme(t, "the occurrence", campaigns[0])

		// The mark removed by hand: the occurrence's first read, made as dev alone.
		if _, found, err := o.worker.store.CampaignByID(o.worker.ownerActorContext(ctx, o.user, ""), blueprint); err != nil || found {
			t.Fatalf("dev alone reads acme's campaign (found %v, %v): the series would not need its mark", found, err)
		}
	})

	t.Run("a welcome is sent", func(t *testing.T) {
		o := newOutsideOwner(t, f, "b9b-welcome")
		signup := pendingWelcome(t, o.digestNewsletter)
		o.namesDevUnderAcme(t, "the signup", signup)
		o.leave(t)

		if err := o.worker.sendNewsletterWelcome(ctx, o.worker.systemActorContext(ctx), signup); err != nil {
			t.Fatalf("the welcome: %v", err)
		}
		row, err := o.worker.newsletterRow(o.system, "newsletterSignupById", "signupId", bare(str(signup, "id")))
		if err != nil || row == nil {
			t.Fatalf("the signup: %v %v", row, err)
		}
		if got := str(row, "status"); got != "sent" {
			t.Fatalf("the welcome is %q (%q), want sent: blocked is what an owner outside the account reads unmarked", got, str(row, "lastError"))
		}
		if o.sender.count() != 1 {
			t.Fatalf("the welcome sent %d messages, want 1", o.sender.count())
		}

		// The mark removed by hand: the welcome's first read, made as dev alone.
		site, err := o.worker.newsletterRow(o.worker.ownerActorContext(ctx, o.user, ""), "siteById", "siteId", bare(str(signup, "siteId")))
		if err != nil || site != nil {
			t.Fatalf("dev alone reads acme's site (%v, %v): the welcome would not need its mark", site, err)
		}
	})
}

// TestAnOpenIsCountedWhenItsSenderIsNotInTheAccount: row 15. A send job under
// acme recording dev, and a tracking token for one of its messages: the pixel
// fetch stores one engagement event under acme naming dev.
func TestAnOpenIsCountedWhenItsSenderIsNotInTheAccount(t *testing.T) {
	o := newOutsideOwner(t, newDigestFixture(t), "b9b-open")
	ctx := context.Background()
	campaign := o.devCampaign(t, "tracked")
	o.leave(t)
	sys := o.worker.systemActorContext(ctx)
	if err := o.worker.store.EnqueueSend(sys, SendJob{CampaignID: campaign, CampaignOwnerUserID: o.user, CampaignAccountID: o.org, AudienceID: o.audience, TemplateID: o.suffix + "-tpl"}); err != nil {
		t.Fatal(err)
	}
	delivery := deliveryRowID(campaign, o.suffix+"-reader")
	token, err := MintTrackingToken(o.worker.cfg.UnsubscribeSecret, TrackingPayload{DeliveryID: delivery, CampaignID: campaign, Kind: EngagementOpen})
	if err != nil {
		t.Fatal(err)
	}
	h := NewTrackingHandler(deliveryDBEngine{o.engine}, o.worker.cfg, quietLogger())
	response := httptest.NewRecorder()
	h.ServeHTTP(response, httptest.NewRequest(http.MethodGet, TrackingOpenPath+token, nil))
	if response.Code != http.StatusOK {
		t.Fatalf("the pixel answered %d", response.Code)
	}
	events := storedRows(t, o.db, "v1:campaigns:engagementEvent", "campaignId", spellings("v1:campaigns:campaign", campaign)...)
	if len(events) != 1 || str(events[0], "kind") != EngagementOpen {
		t.Fatalf("the open's engagement events: %v, want one open", events)
	}
	o.namesDevUnderAcme(t, "the engagement event", events[0])

	// The mark removed by hand: the same write, dev alone.
	if err := o.store.RecordEngagementEvent(ownerActorContext(ctx, o.user, ""), EngagementEvent{CampaignID: campaign, DeliveryID: delivery, Kind: EngagementClick,
		URL: "https://example.test/", OccurredAt: time.Now().UTC(), AccountID: o.org}); err == nil {
		t.Fatal("dev alone recorded an engagement event of acme's: the tracking path would not need its mark")
	}
}

// TestAnUnsubscribeUpdatesTheRecipientWhenItsSenderIsNotInTheAccount: row 16.
// A recipient of acme's and a bound token (its account and its mailbox's
// digest) signed with dev as owner: the POST records acme's suppression,
// unsubscribes the recipient and stores one consent event.
func TestAnUnsubscribeUpdatesTheRecipientWhenItsSenderIsNotInTheAccount(t *testing.T) {
	o := newOutsideOwner(t, newDigestFixture(t), "b9b-optout")
	recipient, address := o.devRecipient(t, "reader", "subscribed")
	other, otherAddress := o.devRecipient(t, "other", "subscribed")
	o.leave(t)

	h := NewUnsubscribeHandler(deliveryDBEngine{o.engine}, o.worker.cfg, quietLogger(), gatePoolFor(t))
	post := func(payload UnsubscribePayload) *httptest.ResponseRecorder {
		t.Helper()
		token, err := MintUnsubscribeToken(o.worker.cfg.UnsubscribeSecret, payload)
		if err != nil {
			t.Fatal(err)
		}
		response := httptest.NewRecorder()
		h.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/unsubscribe?token="+url.QueryEscape(token), nil))
		return response
	}
	if response := post(UnsubscribePayload{OwnerUserID: o.user, RecipientID: recipient, AccountID: o.org, EmailDigest: EmailDigest(address)}); response.Code != http.StatusOK {
		t.Fatalf("the opt-out answered %d: %s", response.Code, response.Body.String())
	}
	if row, err := o.store.organizationSuppression(o.system, o.org, EmailDigest(address)); err != nil || row == nil {
		t.Fatalf("acme's suppression of the mailbox: %v %v", row, err)
	}
	if got := o.recipientStatus(t, recipient); got != "unsubscribed" {
		t.Fatalf("the recipient is %q after opting out, want unsubscribed", got)
	}
	consents := storedRows(t, o.db, "v1:campaigns:consentEvent", "recipientId", spellings(recipientConcept, recipient)...)
	if len(consents) != 1 || str(consents[0], "kind") != ConsentWithdraw {
		t.Fatalf("the opt-out's consent events: %v, want one withdrawal", consents)
	}
	o.namesDevUnderAcme(t, "the consent event", consents[0])

	// The mark removed by hand: a token that names no account. The suppression is
	// still recorded (for the mailbox, cluster-wide), and the recipient, which dev
	// alone cannot read, is left as it was.
	if response := post(UnsubscribePayload{OwnerUserID: o.user, RecipientID: other, EmailDigest: EmailDigest(otherAddress)}); response.Code != http.StatusOK {
		t.Fatalf("the unmarked opt-out answered %d: %s", response.Code, response.Body.String())
	}
	if got := o.recipientStatus(t, other); got != "subscribed" {
		t.Fatalf("an opt-out with no account changed acme's recipient to %q: the opt-out would not need its mark", got)
	}
	if got := storedRows(t, o.db, "v1:campaigns:consentEvent", "recipientId", spellings(recipientConcept, other)...); len(got) != 0 {
		t.Fatalf("an opt-out with no account stored consent events %v", got)
	}
}

// TestARecipientsPageOpensWhenItsSenderIsNotInTheAccount: row 16, the pages. A
// pending recipient's preferences page, from a link signed with dev as owner,
// answers 200 naming the account, and the choice it offers is stored.
func TestARecipientsPageOpensWhenItsSenderIsNotInTheAccount(t *testing.T) {
	o := newOutsideOwner(t, newDigestFixture(t), "b9b-page")
	recipient, address := o.devRecipient(t, "reader", "pending")
	o.leave(t)

	h := NewEmailLinkHandler(deliveryDBEngine{o.engine}, o.worker.cfg, quietLogger(), gatePoolFor(t))
	token := func(account string) string {
		t.Helper()
		minted, err := MintLinkToken(o.worker.cfg.UnsubscribeSecret, LinkPreferences, LinkPayload{OwnerUserID: o.user, RecipientID: recipient, AccountID: account, EmailDigest: EmailDigest(address)})
		if err != nil {
			t.Fatal(err)
		}
		return minted
	}
	response := pageRequest(h, "GET", PreferencesPath, token(o.org), "")
	if response.Code != 200 || !strings.Contains(response.Body.String(), "Acme") {
		t.Fatalf("the preferences page answered %d: %s", response.Code, response.Body.String())
	}
	if response := pageRequest(h, "POST", PreferencesPath, token(o.org), "confirm"); response.Code != 200 {
		t.Fatalf("the confirmation choice answered %d: %s", response.Code, response.Body.String())
	}
	if got := o.recipientStatus(t, recipient); got != "subscribed" {
		t.Fatalf("the recipient is %q after confirming on the page, want subscribed", got)
	}

	// The mark removed by hand: the same page from a link that names no account.
	if response := pageRequest(h, "GET", PreferencesPath, token(""), ""); response.Code == 200 || strings.Contains(response.Body.String(), "Acme") {
		t.Fatalf("a page with no account answered %d naming acme: the page would not need its mark", response.Code)
	}
}

// legacyUnsubscribeToken mints an already-mailed u2 link: an owner, a
// recipient and a campaign, and neither the account nor the mailbox's digest.
func legacyUnsubscribeToken(secret, owner, recipient, campaign string) string {
	values := []string{"u2", UnsubscribeKeyID(secret)}
	for _, v := range []string{owner, recipient, campaign} {
		values = append(values, base64.RawURLEncoding.EncodeToString([]byte(v)))
	}
	body := strings.Join(values, ".")
	return body + "." + base64.RawURLEncoding.EncodeToString(unsubscribeTag(secret, body))
}

// TestALegacyLinkOfASenderOutsideIsNotMarked states a limit (row 16): a u2 link
// carries neither its account nor the mailbox's digest and resolves both from
// the recipient, read as its signer. Signed by dev, who acme removed, it marks
// nothing: the recipient stays subscribed, and the page answers that the
// opt-out could not be recorded and to try again (503).
func TestALegacyLinkOfASenderOutsideIsNotMarked(t *testing.T) {
	o := newOutsideOwner(t, newDigestFixture(t), "b9b-legacy")
	recipient, _ := o.devRecipient(t, "reader", "subscribed")
	o.leave(t)

	h := NewUnsubscribeHandler(deliveryDBEngine{o.engine}, o.worker.cfg, quietLogger(), gatePoolFor(t))
	response := httptest.NewRecorder()
	h.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/unsubscribe?token="+url.QueryEscape(legacyUnsubscribeToken(o.worker.cfg.UnsubscribeSecret, o.user, recipient, "")), nil))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("the legacy opt-out answered %d: %s", response.Code, response.Body.String())
	}
	if got := o.recipientStatus(t, recipient); got != "subscribed" {
		t.Fatalf("the recipient is %q: a legacy link of a signer outside the account marks nothing, so nothing of acme's changes", got)
	}
}

// TestASingleSendMadeByHandIsNotRetriedOnceItsSenderIsOutside states a person's
// wish (row 19): a send dev made by hand met the rate limit and was deferred.
// Its delivery names dev under acme and no rule, so its retry is dev's own and
// is judged as dev: once acme no longer counts dev it is not sent.
func TestASingleSendMadeByHandIsNotRetriedOnceItsSenderIsOutside(t *testing.T) {
	o := newOutsideOwner(t, newDigestFixture(t), "b9b-byhand")
	recipient, _ := o.devRecipient(t, "reader", "subscribed")
	request := o.suffix + "-request"
	o.deferSend(t, map[string]any{"requestId": request, "templateId": o.suffix + "-tpl", "recipientId": recipient, "senderIdentityId": o.suffix + "-sender"})
	o.leave(t)

	o.retryLater(t)
	if got := o.sender.count(); got != 0 {
		t.Fatalf("a send made by hand by somebody acme removed was retried: %d messages", got)
	}
	row, err := o.worker.newsletterRow(o.system, "deferredSingleSendById", "deliveryId", singleDeliveryRowID(request, recipient))
	if err != nil || row == nil {
		t.Fatalf("the delivery: %v %v", row, err)
	}
	if str(row, "status") == "sent" {
		t.Fatalf("the delivery reads %v", row)
	}
	o.namesDevUnderAcme(t, "the delivery", row)
}

// TestARulesDeferredMailIsStillSentWhenItsOwnerIsNotInTheAccount: row 19. The
// same deferred send, naming a rule of acme's: it is the rule's own mail, so
// one pass sends it, and the delivery reads sent, still naming dev.
func TestARulesDeferredMailIsStillSentWhenItsOwnerIsNotInTheAccount(t *testing.T) {
	o := newOutsideOwner(t, newDigestFixture(t), "b9b-ruledeferred")
	recipient, _ := o.devRecipient(t, "reader", "subscribed")
	rule := o.suffix + "-rule"
	o.execute(t, o.owner, call("mutation", "createEmailRule", arg{"emailRuleId", rule}, arg{"name", "Acme welcome"}, arg{"triggerConcept", "v1:campaigns:recipient"},
		arg{"eventKind", "created"}, arg{"templateId", o.suffix + "-tpl"}, arg{"recipientMode", "audience"}, arg{"audienceId", o.audience}, arg{"accountId", o.org}))
	request := o.suffix + "-request"
	o.deferSend(t, map[string]any{"requestId": request, "templateId": o.suffix + "-tpl", "recipientId": recipient, "senderIdentityId": o.suffix + "-sender", "emailRuleId": rule})
	o.leave(t)

	o.retryLater(t)
	if got := o.sender.count(); got != 1 {
		t.Fatalf("the rule's deferred mail sent %d messages, want 1", got)
	}
	row, err := o.worker.newsletterRow(o.system, "deferredSingleSendById", "deliveryId", singleDeliveryRowID(request, recipient))
	if err != nil || row == nil || str(row, "status") != "sent" {
		t.Fatalf("the delivery: %v %v, want sent", row, err)
	}
	o.namesDevUnderAcme(t, "the delivery", row)
}

// TestAPacksDeferredRowMessageIsStillSentWhenItsOwnerIsNotInTheAccount: row 19,
// the row lane. A pack's message about one person's own request is sent only
// by a trusted job, and a deferred one names the pack's row it is about: its
// replay is that row's own work, marked like a rule's, and goes out whoever the
// row names.
func TestAPacksDeferredRowMessageIsStillSentWhenItsOwnerIsNotInTheAccount(t *testing.T) {
	o := newOutsideOwner(t, newDigestFixture(t), "b9b-rowlane")
	concept, template := "v1:test:"+strings.ReplaceAll(o.suffix, "-", ""), o.suffix+"-lane-tpl"
	args := map[string]any{"templateId": template, "accountId": o.org, "name": "Application approved", "purpose": "transactional",
		"content": map[string]any{"subject": "Welcome, {{fields.companyName}}", "textBody": "Sign in: {{fields.signInUrl}}", "htmlBody": "<p>Sign in: {{fields.signInUrl}}</p>"}}
	nodes, err := o.worker.handleSaveTemplate(o.owner, args, 0)
	if err != nil {
		t.Fatal(err)
	}
	args["expectedRevision"], args["action"] = decodeResult(t, nodes)["revision"], "publish"
	if _, err := o.worker.handleSaveTemplate(o.owner, args, 0); err != nil {
		t.Fatal(err)
	}
	resolver := &countingResolver{answer: func(int) (RowMessage, error) {
		return RowMessage{Email: "applicant@" + o.suffix + ".example.test", AccountID: o.org, Fields: map[string]string{"companyName": "Acme Widgets", "signInUrl": "https://example.test/sign-in"}}, nil
	}}
	registerTestRowAddress(t, concept, resolver.resolve)
	o.worker.limiter = newRateLimiter(1, o.worker.now)
	if !o.worker.allowSend() {
		t.Fatal("new limiter empty")
	}
	request := o.suffix + "-approved"
	sent, err := o.worker.handleSendRowMessage(auth.ContextWithInternalOrigin(o.owner), map[string]any{"rowConcept": concept, "rowId": o.suffix + "-application",
		"accountId": o.org, "kind": "approved", "templateId": template, "requestId": request, "senderIdentityId": o.suffix + "-sender"}, 0)
	if err != nil || decodeResult(t, sent)["deferred"] != true {
		t.Fatalf("the first call did not defer: %v %v", sent, err)
	}
	o.leave(t)

	o.retryLater(t)
	if got := o.sender.count(); got != 1 {
		t.Fatalf("the pack's deferred message sent %d messages, want 1", got)
	}
	row, err := o.worker.newsletterRow(o.system, "providerDeliveryById", "deliveryId", singleDeliveryRowID(request, rowRecipientID(concept, o.suffix+"-application")))
	if err != nil || row == nil || str(row, "status") != "sent" {
		t.Fatalf("the row message's delivery: %v %v, want sent", row, err)
	}
	o.namesDevUnderAcme(t, "the row message's delivery", row)
}

// deferSend makes one single send as dev with the rate limit spent, so it is
// deferred: a pending delivery naming dev under acme.
func (o *outsideOwner) deferSend(t *testing.T, args map[string]any) {
	t.Helper()
	o.worker.limiter = newRateLimiter(1, o.worker.now)
	if !o.worker.allowSend() {
		t.Fatal("new limiter empty")
	}
	nodes, err := o.worker.handleSendToRecipient(o.owner, args, 0)
	if err != nil || decodeResult(t, nodes)["deferred"] != true {
		t.Fatalf("the send was not deferred: %v %v", nodes, err)
	}
}

// retryLater runs the deferred sends' pass once their retry is due, with the
// rate limit no longer spent.
func (o *outsideOwner) retryLater(t *testing.T) {
	t.Helper()
	later := time.Now().Add(2 * time.Minute)
	o.worker.now = func() time.Time { return later }
	o.worker.limiter = newRateLimiter(1000, o.worker.now)
	o.worker.retryDeferredSends(context.Background(), o.system)
}
