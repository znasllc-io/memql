package reviewspack

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/secret"
)

// due_test.go -- THE DAILY ASK (reviewsSendDueRequests).
//
// Once a day the store's own automation runs this. For every store whose
// requests are on, every paid order processed the store's delay ago earns one
// link per paid product (request.go's EligibleLines), written as the store's
// merchant, and each is mailed to the order's buyer through the order mail
// route. A line already asked is not asked again; a send that failed is.

var dueNow = time.Date(2026, 11, 20, 15, 0, 0, 0, time.UTC)

type dueReader struct {
	settings []map[string]any
	sites    []map[string]any
	orders   []map[string]any
	lines    map[string][]map[string]any
	products map[string]map[string]any
	requests map[string]map[string]any
	reviews  map[string]map[string]any // by canonical review id
	asked    map[string]map[string]string
}

func (d *dueReader) Rows(_ context.Context, query string, args map[string]string) ([]map[string]any, error) {
	if d.asked == nil {
		d.asked = map[string]map[string]string{}
	}
	d.asked[query] = args
	switch query {
	case "reviewSettingsAll":
		return d.settings, nil
	case "reviewDueOrders":
		return d.orders, nil
	case "reviewOrderLines":
		return d.lines[args["orderGid"]], nil
	case "shopifyProductByGid":
		if p, ok := d.products[args["gid"]]; ok {
			return []map[string]any{p}, nil
		}
	case "reviewRequestById":
		if r, ok := d.requests[args["requestId"]]; ok {
			return []map[string]any{r}, nil
		}
	case "reviewById":
		if r, ok := d.reviews[args["reviewId"]]; ok {
			return []map[string]any{r}, nil
		}
	case "siteById":
		for _, site := range d.sites {
			if site["id"] == args["siteId"] {
				return []map[string]any{site}, nil
			}
		}
	}
	return nil, nil
}

func (d *dueReader) RowsWithList(_ context.Context, query string, _ map[string]string, _ string, _ []string) ([]map[string]any, error) {
	if query == "sitesBoundToStore" {
		return d.sites, nil
	}
	return nil, nil
}

type fakeMailer struct {
	calls  []map[string]any
	answer string
	err    error
}

func (f *fakeMailer) SendOrderMessage(_ context.Context, args map[string]any) (string, string, error) {
	f.calls = append(f.calls, args)
	if f.err != nil {
		return "", "", f.err
	}
	if f.answer == "" {
		return "sent", "", nil
	}
	return f.answer, "", nil
}

func dueFixture(t *testing.T) (*dueReader, *fakeWriter, *fakeMailer, *Provider) {
	t.Helper()
	t.Setenv(secret.EnvMasterKey, strings.Repeat("17", 32))
	r := &dueReader{
		settings: []map[string]any{{"storeId": "store-live", "accountId": "acct-shop", "requestsEnabled": true,
			"requestTemplateId": "tmpl-ask", "requestSenderIdentityId": "si-house", "requestDelayDays": 14, "linkLifetimeDays": 14}},
		sites: []map[string]any{liveSite},
		orders: []map[string]any{{"gid": "gid://shopify/Order/9", "name": "#1009", "email": "buyer@example.com",
			"displayFinancialStatus": "PAID", "totalPriceSet": money("24.00"),
			"processedAt": dueNow.Add(-14*24*time.Hour - time.Hour).Format(time.RFC3339)}},
		lines:    map[string][]map[string]any{"gid://shopify/Order/9": {line("gid://shopify/Product/1", "12.00")}},
		products: map[string]map[string]any{"gid://shopify/Product/1": {"handle": "floss-picks", "title": "Floss Picks"}},
	}
	w, m := &fakeWriter{}, &fakeMailer{}
	w.onWrite = func(ctx context.Context, mutation string, row map[string]any) error {
		if mutation != "putReviewRequest" {
			return nil
		}
		if r.requests == nil {
			r.requests = map[string]map[string]any{}
		}
		stored := requestWrite(row, asString(row["requestId"]))
		stored["id"] = requestConcept + ":" + asString(row["requestId"])
		stored["createdAt"] = dueNow.Add(time.Duration(len(w.calls)) * time.Microsecond)
		if ac, ok := auth.AccessFromContext(ctx); ok {
			stored["ownerUserId"] = ac.UserId
		}
		r.requests[asString(row["requestId"])] = stored
		return nil
	}
	return r, w, m, &Provider{coordinateRequest: fakeRequestCoordinator, reader: r, writer: w, mailer: m, now: func() time.Time { return dueNow }}
}

func TestADueOrderEarnsOneMailedLinkPerPaidProduct(t *testing.T) {
	r, w, m, p := dueFixture(t)
	nodes, err := p.sendDueRequests(fromAutomation(), map[string]any{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	// The window ends the store's delay ago.
	if to := r.asked["reviewDueOrders"]["to"]; !strings.HasPrefix(to, dueNow.Add(-14*24*time.Hour).Format("2006-01-02T15")) {
		t.Fatalf("orders were asked up to %q, want 14 days ago", to)
	}
	var writes []writeCall
	for _, c := range w.calls {
		if c.mutation == "putReviewRequest" {
			writes = append(writes, c)
		}
	}
	if len(writes) != 2 {
		t.Fatalf("request writes = %+v, want the request written pending, then marked sent", writes)
	}
	for _, c := range writes {
		if c.actor != "merchant-1" {
			t.Fatalf("a request was written as %q, want the store's merchant", c.actor)
		}
	}
	if writes[0].args["sendState"] != "pending" || writes[1].args["sendState"] != "sent" || writes[1].args["sentAt"] == nil {
		t.Fatalf("writes = %+v, want pending then sent with its time", writes)
	}
	if len(m.calls) != 1 {
		t.Fatalf("mails = %d, want one", len(m.calls))
	}
	mail := m.calls[0]
	for k, want := range map[string]any{"storeId": "store-live", "orderGid": "gid://shopify/Order/9", "accountId": "acct-shop",
		"templateId": "tmpl-ask", "requestId": requestIDFor("store-live", "gid://shopify/Order/9", "floss-picks")} {
		if mail[k] != want {
			t.Fatalf("mail %s = %v, want %v", k, mail[k], want)
		}
	}
	fields, _ := mail["fields"].(map[string]any)
	url, _ := fields["reviewUrl"].(string)
	if !strings.HasPrefix(url, "https://shop.example.com/reviews/write?product=floss-picks&t=") || fields["productTitle"] != "Floss Picks" {
		t.Fatalf("fields = %v, want the link on the store's site and the product", fields)
	}
	if token := strings.TrimPrefix(url, "https://shop.example.com/reviews/write?product=floss-picks&t="); tokenHash(token) != writes[0].args["tokenHash"] {
		t.Fatal("the mailed link's token does not hash to the stored hash")
	}
	var summary map[string]any
	_ = json.Unmarshal(nodes[0].Payload, &summary)
	if summary["sent"] != float64(1) {
		t.Fatalf("summary = %v", summary)
	}
}

// A SUBSCRIBER IS ASKED ONCE. Every delivery of a subscription is a new order,
// so a link per order line mailed the same buyer a new ask for the same
// product after every delivery, and each link could post another verified
// review. A line bought on a subscription plan is asked once per buyer and
// product: after the first delivery. A one-time purchase is asked as before.
// subscribed is a line bought on a subscription plan.
func subscribed() map[string]any {
	l := line("gid://shopify/Product/1", "10.80")
	l["sellingPlan"] = map[string]any{"name": "Delivered every month", "sellingPlanId": "gid://shopify/SellingPlan/1"}
	return l
}

// delivery is a copy of the fixture's order with its own gid and name.
func delivery(r *dueReader, gid, name string) map[string]any {
	out := map[string]any{}
	for k, v := range r.orders[0] {
		out[k] = v
	}
	out["gid"], out["name"] = gid, name
	return out
}

// mailedOrders is the order of each mail sent, in order.
func mailedOrders(m *fakeMailer) string {
	var mailed []string
	for _, c := range m.calls {
		mailed = append(mailed, asString(c["orderGid"]))
	}
	return strings.Join(mailed, " ")
}

const subscriberGid = "gid://shopify/Customer/77"

func TestASubscriberIsAskedOnceNotAfterEveryDelivery(t *testing.T) {
	r, _, m, p := dueFixture(t)
	r.orders[0]["customerGid"] = subscriberGid
	renewal := delivery(r, "gid://shopify/Order/10", "#1010")
	oneTime := delivery(r, "gid://shopify/Order/11", "#1011")
	r.orders = append(r.orders, renewal, oneTime)
	r.lines = map[string][]map[string]any{
		"gid://shopify/Order/9":  {subscribed()},
		"gid://shopify/Order/10": {subscribed()},
		"gid://shopify/Order/11": {line("gid://shopify/Product/1", "12.00")},
	}
	if _, err := p.sendDueRequests(fromAutomation(), map[string]any{}, 0); err != nil {
		t.Fatal(err)
	}
	if got := mailedOrders(m); got != "gid://shopify/Order/9 gid://shopify/Order/11" {
		t.Fatalf("mailed for %v, want the first delivery and the one-time purchase only", got)
	}
}

// A SUBSCRIBER'S REQUEST IS KEYED ON THEIR SHOPIFY CUSTOMER, NOT THEIR EMAIL.
// The review a link writes takes its id from the request's, and reviewPublic
// serves that id to anyone. The store's id comes from its domain and the
// handle is the product's, so an id derived from the buyer's email would let
// anyone holding a guess at an address confirm who wrote a review. A
// customer's Shopify id is no more public than an order's, which is what the
// id held before. And it stays the same when the buyer edits their email
// between deliveries. A subscription line whose order names no customer is
// asked per order, as any other line.
func TestASubscribersRequestIsKeyedOnTheirCustomerNotTheirEmail(t *testing.T) {
	r, _, m, p := dueFixture(t)
	r.orders[0]["customerGid"] = subscriberGid
	renewal := delivery(r, "gid://shopify/Order/10", "#1010")
	renewal["email"] = "new-address@example.com"
	r.orders = append(r.orders, renewal)
	r.lines = map[string][]map[string]any{
		"gid://shopify/Order/9":  {subscribed()},
		"gid://shopify/Order/10": {subscribed()},
	}
	if _, err := p.sendDueRequests(fromAutomation(), map[string]any{}, 0); err != nil {
		t.Fatal(err)
	}
	if got := mailedOrders(m); got != "gid://shopify/Order/9" {
		t.Errorf("mailed for %v, want the first delivery only: a new address is the same subscriber", got)
	}
	if len(m.calls) == 0 {
		t.Fatal("nothing was mailed")
	}
	id := asString(m.calls[0]["requestId"])
	for _, email := range []string{"buyer@example.com", "new-address@example.com"} {
		if guessed := requestIDFor("store-live", "subscriber\n"+email, "floss-picks"); id == guessed {
			t.Errorf("the request id %s is derived from the buyer's email; its review id is public", id)
		}
	}
	if id == requestIDFor("store-live", "gid://shopify/Order/9", "floss-picks") {
		t.Errorf("the request id %s is the first delivery's own: every renewal would be asked", id)
	}

	// No customer on the orders: each delivery is asked on its own.
	r, _, m, p = dueFixture(t)
	r.orders = append(r.orders, delivery(r, "gid://shopify/Order/10", "#1010"))
	r.lines = map[string][]map[string]any{
		"gid://shopify/Order/9":  {subscribed()},
		"gid://shopify/Order/10": {subscribed()},
	}
	if _, err := p.sendDueRequests(fromAutomation(), map[string]any{}, 0); err != nil {
		t.Fatal(err)
	}
	if got := mailedOrders(m); got != "gid://shopify/Order/9 gid://shopify/Order/10" {
		t.Fatalf("with no customer, mailed for %v, want each delivery on its own", got)
	}
}

// A SUBSCRIBER WHOSE FIRST ASK NEVER REACHED THEM IS ASKED AT A LATER
// DELIVERY. The first delivery's request is the subscriber's, and the daily ask
// retries it only while that order is in its catch-up window. A send that failed
// or stayed pending past it is mailed by nothing again (RETRY.md), so keyed on
// the buyer alone, every later delivery found it and asked nobody. Once its link
// has run out with no review, the next delivery asks with a new request: a new
// link and id, because Campaigns replays a receipt by its request id. A request
// whose link still runs, or that holds a review, still stops the ask.
func TestASubscriberWhoseFirstAskNeverReachedThemIsAskedAtALaterDelivery(t *testing.T) {
	run := func(t *testing.T, p *Provider, r *dueReader, m *fakeMailer, at time.Time, answer string, order map[string]any) {
		t.Helper()
		p.now = func() time.Time { return at }
		m.answer = answer
		r.orders = []map[string]any{order}
		if _, err := p.sendDueRequests(fromAutomation(), map[string]any{}, 0); err != nil {
			t.Fatal(err)
		}
	}
	setup := func(t *testing.T) (*dueReader, *fakeMailer, *Provider, map[string]any, map[string]any) {
		r, _, m, p := dueFixture(t)
		r.orders[0]["customerGid"] = subscriberGid
		first := r.orders[0]
		renewal := delivery(r, "gid://shopify/Order/10", "#1010")
		r.lines = map[string][]map[string]any{
			"gid://shopify/Order/9":  {subscribed()},
			"gid://shopify/Order/10": {subscribed()},
			"gid://shopify/Order/11": {subscribed()},
		}
		// The first delivery's send fails, and its catch-up window ends.
		run(t, p, r, m, dueNow, "failed", first)
		if got := mailedOrders(m); got != "gid://shopify/Order/9" {
			t.Fatalf("the first delivery tried %q, want order 9", got)
		}
		m.calls = nil
		return r, m, p, first, renewal
	}
	expired := dueNow.Add(30 * 24 * time.Hour)

	t.Run("its link ran out with no review: the renewal asks", func(t *testing.T) {
		r, m, p, first, renewal := setup(t)
		run(t, p, r, m, expired, "sent", renewal)
		if got := mailedOrders(m); got != "gid://shopify/Order/10" {
			t.Fatalf("after a failed first ask, the renewal mailed %q, want order 10", got)
		}
		firstID := requestIDFor("store-live", subscriberGid, "floss-picks")
		if id := asString(m.calls[0]["requestId"]); id == firstID || id == "" {
			t.Errorf("the renewal reused the first request's id %q: Campaigns would replay its receipt", id)
		}
		if got := asString(r.requests[firstID]["orderGid"]); got != asString(first["gid"]) {
			t.Errorf("the first request now names %q, want it left as the first delivery's", got)
		}
		// Asked once that reached them, a third delivery is not asked.
		m.calls = nil
		third := delivery(r, "gid://shopify/Order/11", "#1011")
		run(t, p, r, m, expired.Add(30*24*time.Hour), "sent", third)
		if got := mailedOrders(m); got != "" {
			t.Errorf("the third delivery mailed %q, want nothing: the second ask reached them", got)
		}
	})
	t.Run("its link still runs: the renewal does not ask", func(t *testing.T) {
		r, m, p, _, renewal := setup(t)
		run(t, p, r, m, dueNow.Add(10*24*time.Hour), "sent", renewal)
		if got := mailedOrders(m); got != "" {
			t.Errorf("the renewal mailed %q while the first link still runs", got)
		}
	})
	t.Run("it holds a review: the renewal does not ask", func(t *testing.T) {
		r, m, p, _, renewal := setup(t)
		reviewID := canonicalReviewID(reviewIDForRequest(requestIDFor("store-live", subscriberGid, "floss-picks")))
		r.reviews = map[string]map[string]any{reviewID: {"id": reviewID, "rating": 5}}
		run(t, p, r, m, expired, "sent", renewal)
		if got := mailedOrders(m); got != "" {
			t.Errorf("the renewal mailed %q though the first link wrote a review", got)
		}
	})
}

// AN OPERATOR'S LINK FOR A SUBSCRIBER IS THEIR ONE REQUEST. The daily ask
// keys a subscription line on the buyer; a link an operator issues by hand for
// a renewal, keyed on that delivery's order, was a second request beside it,
// and the buyer could post a second verified review. The operator's link takes
// the subscriber's request instead, replacing its link.
func TestAnOperatorsLinkForASubscriberIsTheirOneRequest(t *testing.T) {
	r, w, m, p := dueFixture(t)
	r.orders[0]["customerGid"] = subscriberGid
	renewal := delivery(r, "gid://shopify/Order/10", "#1010")
	r.lines = map[string][]map[string]any{"gid://shopify/Order/9": {subscribed()}}
	if _, err := p.sendDueRequests(fromAutomation(), map[string]any{}, 0); err != nil {
		t.Fatal(err)
	}
	if len(m.calls) != 1 {
		t.Fatalf("the first delivery mailed %d asks, want 1", len(m.calls))
	}
	asked := asString(m.calls[0]["requestId"])
	p.orders = func(context.Context, string, string) (map[string]any, []map[string]any, func(string) string, error) {
		return renewal, []map[string]any{subscribed()}, handles, nil
	}
	w.calls = nil
	args := map[string]any{"storeId": "store-live", "orderGid": "gid://shopify/Order/10", "productHandle": "floss-picks", "siteId": "site-1"}
	if _, err := p.issueRequest(operatorCtxFor("staff-1"), args, 0); err != nil {
		t.Fatal(err)
	}
	row := w.only(t, "putReviewRequest")
	if got := asString(row["requestId"]); got != asked {
		t.Errorf("the operator's link is request %q, want the subscriber's %q: a second request is a second review", got, asked)
	}
}

// AN OPERATOR'S LINK FOR AN OLDER DELIVERY TAKES THE SUBSCRIBER'S NEWEST
// REQUEST. The first delivery's ask failed and lapsed, so the renewal was asked
// with a second request, and that mail reached the buyer. A link issued by hand
// for the first delivery used to land on the first request, its own, and give
// it a fresh link beside the renewal's: two live links, two verified reviews.
func TestAnOperatorsLinkForAnOlderDeliveryTakesTheSubscribersNewestRequest(t *testing.T) {
	r, w, m, p := dueFixture(t)
	r.orders[0]["customerGid"] = subscriberGid
	first := r.orders[0]
	renewal := delivery(r, "gid://shopify/Order/10", "#1010")
	r.lines = map[string][]map[string]any{
		"gid://shopify/Order/9":  {subscribed()},
		"gid://shopify/Order/10": {subscribed()},
	}
	ask := func(at time.Time, answer string, order map[string]any) {
		t.Helper()
		p.now = func() time.Time { return at }
		m.answer = answer
		r.orders = []map[string]any{order}
		if _, err := p.sendDueRequests(fromAutomation(), map[string]any{}, 0); err != nil {
			t.Fatal(err)
		}
	}
	ask(dueNow, "failed", first)
	ask(dueNow.Add(30*24*time.Hour), "sent", renewal)
	if got := mailedOrders(m); got != "gid://shopify/Order/9 gid://shopify/Order/10" {
		t.Fatalf("the asks went to %q, want the first delivery (failed) and the renewal", got)
	}
	renewalRequest := asString(m.calls[1]["requestId"])
	firstRequest := requestIDFor("store-live", subscriberGid, "floss-picks")

	p.now = func() time.Time { return dueNow.Add(31 * 24 * time.Hour) }
	p.orders = func(context.Context, string, string) (map[string]any, []map[string]any, func(string) string, error) {
		return first, []map[string]any{subscribed()}, handles, nil
	}
	w.calls = nil
	args := map[string]any{"storeId": "store-live", "orderGid": "gid://shopify/Order/9", "productHandle": "floss-picks", "siteId": "site-1"}
	if _, err := p.issueRequest(operatorCtxFor("staff-1"), args, 0); err != nil {
		t.Fatal(err)
	}
	row := w.only(t, "putReviewRequest")
	if got := asString(row["requestId"]); got != renewalRequest {
		t.Errorf("the operator's link for the first delivery is request %q, want the subscriber's newest %q", got, renewalRequest)
	}
	if got := asString(r.requests[firstRequest]["sendState"]); got != "failed" {
		t.Errorf("the lapsed first request now reads %q, want it left failed: a fresh link there is a second live link", got)
	}
}

func TestSettledAndLegacyUnrecoverableRequestsAreNotMailed(t *testing.T) {
	id := requestIDFor("store-live", "gid://shopify/Order/9", "floss-picks")
	for state, wantMail := range map[string]bool{"sent": false, "skipped": false, "failed": false, "pending": false} {
		r, _, m, p := dueFixture(t)
		r.requests = map[string]map[string]any{id: {"id": "v1:reviews:reviewRequest:" + id, "sendState": state, "createdAt": dueNow}}
		if _, err := p.sendDueRequests(fromAutomation(), map[string]any{}, 0); err != nil {
			t.Fatal(err)
		}
		if got := len(m.calls) == 1; got != wantMail {
			t.Errorf("a line whose request is %s was mailed: %v, want %v", state, got, wantMail)
		}
	}
}

func TestStoresThatAskNothing(t *testing.T) {
	cases := map[string]func(map[string]any){
		"requests off":    func(s map[string]any) { s["requestsEnabled"] = false },
		"no template":     func(s map[string]any) { delete(s, "requestTemplateId") },
		"no sender":       func(s map[string]any) { delete(s, "requestSenderIdentityId") },
		"no organization": func(s map[string]any) { delete(s, "accountId") },
	}
	for name, change := range cases {
		r, w, m, p := dueFixture(t)
		change(r.settings[0])
		if _, err := p.sendDueRequests(fromAutomation(), map[string]any{}, 0); err != nil {
			t.Fatal(err)
		}
		if len(m.calls) != 0 || len(w.calls) != 0 {
			t.Errorf("%s: the store was asked (%d mails, %d writes)", name, len(m.calls), len(w.calls))
		}
	}
}

func TestAFailedSendIsRecordedAndTheRunGoesOn(t *testing.T) {
	_, w, m, p := dueFixture(t)
	m.err = context.DeadlineExceeded
	if _, err := p.sendDueRequests(fromAutomation(), map[string]any{}, 0); err != nil {
		t.Fatalf("one failed send stopped the run: %v", err)
	}
	last := w.calls[len(w.calls)-1]
	if last.args["sendState"] != "failed" || last.args["sendNote"] == "" {
		t.Fatalf("last write = %v, want the request marked failed with why", last.args)
	}
}

func TestTheDailyAskRefusesAClient(t *testing.T) {
	_, w, m, p := dueFixture(t)
	if _, err := p.sendDueRequests(moderatorCtx("mod-1"), map[string]any{}, 0); err == nil {
		t.Fatal("a client started the daily ask")
	}
	if len(m.calls) != 0 || len(w.calls) != 0 {
		t.Fatal("a refused call did something")
	}
}

// THE LINK GOES TO THE ONE LIVE SITE THAT SERVES THE STORE. The site is the
// link's address and the authority each request is written under, so it is
// chosen strictly: a serving binding (a preview binding never makes a store a
// site's), the store's organization, a site that is live, and ids of the
// right concept in either spelling -- a slug that only LOOKS like the store's
// or the organization's is not theirs. Two live sites serving one store is
// not a choice the job can make: the store is skipped and the receipt counts
// it, so a person decides.
func TestTheLinkGoesToTheOneLiveSiteThatServesTheStore(t *testing.T) {
	site := func(id string, change func(map[string]any)) map[string]any {
		s := map[string]any{}
		for k, v := range liveSite {
			s[k] = v
		}
		s["id"], s["hostname"] = id, id+".example.com"
		if change != nil {
			change(s)
		}
		return s
	}
	status := func(v string) func(map[string]any) { return func(s map[string]any) { s["status"] = v } }
	cases := []struct {
		name      string
		sites     []map[string]any
		host      string // the link's host; empty means nothing is asked
		ambiguous int
	}{
		{"the store's live site", []map[string]any{site("live", nil)}, "live.example.com", 0},
		{"a preview binding does not serve the store", []map[string]any{site("preview", func(s map[string]any) {
			s["binding"] = map[string]any{"storeId": "store-other"}
			s["previewBinding"] = map[string]any{"storeId": "store-live"}
		})}, "", 0},
		{"a draft site", []map[string]any{site("draft", status("draft"))}, "", 0},
		{"a disabled site", []map[string]any{site("paused", status("disabled"))}, "", 0},
		{"an archived site", []map[string]any{site("gone", status("archived"))}, "", 0},
		{"a site with no status", []map[string]any{site("unset", func(s map[string]any) { delete(s, "status") })}, "", 0},
		{"another organization's site", []map[string]any{site("theirs", func(s map[string]any) { s["accountId"] = "acct-other" })}, "", 0},
		{"another concept's id carrying the store's slug", []map[string]any{site("lookalike", func(s map[string]any) {
			s["binding"] = map[string]any{"storeId": "v1:shopify:product:store-live"}
		})}, "", 0},
		{"another concept's id carrying the organization's slug", []map[string]any{site("lookalike", func(s map[string]any) {
			s["accountId"] = "v1:identity:user:acct-shop"
		})}, "", 0},
		{"the canonical spellings", []map[string]any{site("canonical", func(s map[string]any) {
			s["binding"] = map[string]any{"storeId": "v1:shopify:store:store-live"}
			s["accountId"] = "v1:accounts:account:acct-shop"
		})}, "canonical.example.com", 0},
		{"one live site among others that are not", []map[string]any{
			site("draft", status("draft")), site("live", nil), site("gone", status("archived")),
		}, "live.example.com", 0},
		{"two live sites", []map[string]any{site("one", nil), site("two", nil)}, "", 1},
	}
	for _, c := range cases {
		r, w, m, p := dueFixture(t)
		r.sites = c.sites
		nodes, err := p.sendDueRequests(fromAutomation(), map[string]any{}, 0)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var summary map[string]any
		_ = json.Unmarshal(nodes[0].Payload, &summary)
		if got := summary["ambiguous"]; got != float64(c.ambiguous) {
			t.Errorf("%s: receipt ambiguous = %v, want %d", c.name, got, c.ambiguous)
		}
		if c.host == "" {
			if len(m.calls) != 0 || len(w.calls) != 0 {
				t.Errorf("%s: the store was asked (%d mails, %d writes)", c.name, len(m.calls), len(w.calls))
			}
			continue
		}
		if len(m.calls) != 1 {
			t.Errorf("%s: mails = %d, want one", c.name, len(m.calls))
			continue
		}
		fields, _ := m.calls[0]["fields"].(map[string]any)
		if url, _ := fields["reviewUrl"].(string); !strings.HasPrefix(url, "https://"+c.host+"/reviews/write?") {
			t.Errorf("%s: link = %q, want it on %s", c.name, url, c.host)
		}
	}
}

// THE LINK'S PARTS AND THE CHOSEN SENDER TRAVEL WITH EVERY REQUEST. A template
// may not let a value choose where its link goes, so it writes the store's own
// address and takes the product and the token as fields; and a send under a
// store's organization goes out only as the sender its operator named.
func TestARequestCarriesItsLinksPartsAndTheChosenSender(t *testing.T) {
	_, w, m, p := dueFixture(t)
	if _, err := p.sendDueRequests(fromAutomation(), map[string]any{}, 0); err != nil {
		t.Fatal(err)
	}
	if len(m.calls) != 1 {
		t.Fatalf("mails = %d, want one", len(m.calls))
	}
	mail := m.calls[0]
	if mail["senderIdentityId"] != "si-house" || mail["installationSender"] != true {
		t.Fatalf("mail = %v, want the operator's sender, which may be the installation's", mail)
	}
	fields, _ := mail["fields"].(map[string]any)
	if fields["productHandle"] != "floss-picks" {
		t.Fatalf("fields = %v, want the product's handle", fields)
	}
	token, _ := fields["reviewToken"].(string)
	var pending map[string]any
	for _, c := range w.calls {
		if c.mutation == "putReviewRequest" {
			pending = c.args
			break
		}
	}
	if token == "" || tokenHash(token) != pending["tokenHash"] {
		t.Fatal("the mailed token does not hash to the stored hash")
	}
	if url, _ := fields["reviewUrl"].(string); !strings.HasSuffix(url, "&t="+token) {
		t.Fatalf("reviewUrl = %q, want the same token", url)
	}
}

// A DELAY CAN BE MINUTES (Jesús, 2026-11-12), the way an email automation's
// wait can be: a tester asks a buyer minutes after the order and turns it back
// to days with the same switch. The delay is the days and the minutes added.
func TestTheDelayCanBeMinutes(t *testing.T) {
	cases := []struct {
		days, minutes any
		want          time.Duration
	}{
		{0, 5, 5 * time.Minute},
		{1, 30, 24*time.Hour + 30*time.Minute},
		{14, nil, 14 * 24 * time.Hour},
	}
	for _, c := range cases {
		r, _, _, p := dueFixture(t)
		r.settings[0]["requestDelayDays"] = c.days
		if c.minutes != nil {
			r.settings[0]["requestDelayMinutes"] = c.minutes
		}
		if _, err := p.sendDueRequests(fromAutomation(), map[string]any{}, 0); err != nil {
			t.Fatal(err)
		}
		if got, want := r.asked["reviewDueOrders"]["to"], dueNow.Add(-c.want).Format(time.RFC3339); got != want {
			t.Errorf("%v days and %v minutes: orders asked up to %s, want %s", c.days, c.minutes, got, want)
		}
	}
}
