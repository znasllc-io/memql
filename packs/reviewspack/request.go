package reviewspack

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
)

// request.go -- THE BUYER'S LINK.
//
// One v1:reviews:reviewRequest per product line of a paid order, at an id
// derived from (store, order, product) so a line is one link however often it
// is considered. A line bought on a subscription plan is keyed on the buyer's
// Shopify customer instead of the order (due.go's askOrder,
// subscriberRequestID), so a subscriber is asked once rather than after every
// delivery. The link is /reviews/write?product=<handle>&t=<token> on the
// store's own site. The token is 32 random bytes; only its SHA-256 is stored,
// so a database read never yields a working link.
//
// Through the link the buyer writes a review -- VERIFIED, because the link
// was minted from a paid order line -- reopens it to read what they wrote,
// and edits it while it waits: each edit is the next revision of the SAME
// review row, which returns it to the moderation queue. The link closes when
// its review is published, removed or erased (read off the review's state,
// so publishing writes nothing here) and when it expires.
//
// A refusal is NAMED (memql.ShopperRefusal), so the shopper's page can say
// what happened: link_invalid (no such link, another store, another
// product), link_expired, link_used (the review can no longer change).

// The link refusals, declared on the form and the draft read (shopper.go).
const (
	RefusalLinkInvalid = "link_invalid"
	RefusalLinkExpired = "link_expired"
	RefusalLinkUsed    = "link_used"
)

// NotThisSitesLink is the one answer the form's construct gives a caller who
// is not the owner of the site it names, or who names a site the pack does not
// admit for the store: link_invalid, before the token is judged.
const NotThisSitesLink = "the link cannot be used through this site"

// LinkRefusals is every code the link path may refuse with.
var LinkRefusals = []string{RefusalLinkExpired, RefusalLinkUsed, RefusalLinkInvalid}

const requestIDPrefix = "request-"

// mintToken makes one link token and the hash that is stored for it.
func mintToken() (token, hash string, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", fmt.Errorf("reviews: minting a link token: %w", err)
	}
	token = base64.RawURLEncoding.EncodeToString(b)
	return token, tokenHash(token), nil
}

// tokenHash is the stored form of a token.
func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// requestIDFor derives one order line's request id: stable, so a line is one
// link, and a bare slug, because the engine refuses a colon in a row id. key
// is the order's gid, or for a subscription line the buyer's
// (subscriberRequestID).
//
// THE KEY MUST NOT BE PUBLIC. The review a link writes takes its id from this
// one (reviewIDForRequest), and reviewPublic serves that id to anyone, while
// the store's id comes from its domain and the handle is the product's. So
// whoever can name the key can confirm which review it wrote.
func requestIDFor(storeID, key, handle string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(storeID) + "\n" + strings.TrimSpace(key) + "\n" + strings.TrimSpace(handle)))
	return requestIDPrefix + hex.EncodeToString(sum[:])[:24]
}

// subscriberRequestID is a subscription line's request id for one attempt,
// keyed on the buyer's Shopify customer (the order's customerGid) so every
// delivery of the subscription finds the same requests. Never on the buyer's
// email, which anyone may guess (requestIDFor); a customer's id is no more
// public than an order's. Its gid names its type, so it never equals an
// order's. Attempt 0 is the first; a later one exists only once the attempt
// before it lapsed (subscriberRequest).
func subscriberRequestID(storeID, customerGid, handle string, attempt int) string {
	if attempt > 0 {
		customerGid = fmt.Sprintf("%s#%d", customerGid, attempt)
	}
	return requestIDFor(storeID, customerGid, handle)
}

// subscriberRequest is the request one delivery of a subscription uses for a
// product, and whether the daily ask may mail it: the subscriber's newest
// attempt.
//
// A SUBSCRIBER IS ASKED AGAIN ONLY WHEN THE ASK BEFORE NEVER REACHED THEM. A
// delivery's own attempt is asked as any line is. An earlier delivery's
// attempt stops the ask while it was sent or suppressed, while its link still
// runs (its own delivery's catch-up may still mail it), and once it holds a
// review or was erased. Otherwise it lapsed: it failed or stayed pending past
// its expiry, and nothing mails it again (RETRY.md). The next attempt is a new
// request, with a new link and id, because Campaigns replays a receipt by its
// request id. A pending send Campaigns did hand over may have reached the
// buyer, who is then asked twice; the alternative was never asking.
//
// The walk is bounded by the subscriber's deliveries: each attempt names the
// one delivery that made it, and a delivery finds its own.
func (p *Provider) subscriberRequest(sys context.Context, storeID, customerGid, handle, orderGid string) (string, bool, error) {
	for attempt := 0; ; attempt++ {
		id := subscriberRequestID(storeID, customerGid, handle, attempt)
		row, _, err := p.currentRequest(sys, id)
		if err != nil {
			return "", false, err
		}
		if row == nil || asString(row["orderGid"]) == orderGid {
			return id, true, nil
		}
		switch asString(row["sendState"]) {
		case "sent", "skipped":
			return id, false, nil
		}
		expires := asTime(row["expiresAt"])
		if asString(row["erasedAt"]) != "" || expires.IsZero() || p.clock().Before(expires) {
			return id, false, nil
		}
		reviews, err := p.rowsFor(memql.ContextWithFreshRead(sys), "reviewById",
			map[string]string{"reviewId": canonicalReviewID(reviewIDForRequest(bareID(id, requestConcept+":")))})
		if err != nil || len(reviews) > 0 {
			return id, false, err
		}
	}
}

// subscriberNewestRequest is the subscriber's newest attempt for a product, or
// the first when there is none: the one request whose link may still run. The
// daily ask makes an attempt only once the one before it lapsed (its link ran
// out with no review), so every older attempt's link is dead, and a link put
// on one would be a second live link beside the newest. A hand-made link for
// any of the subscriber's deliveries replaces this one's.
//
// KNOWN LIMIT: the walk and the write hold no lock shared with the daily ask, so
// an operator issuing a link in the moment the daily ask makes the next
// attempt for the same subscriber and product can still leave two live links.
// Closing that needs one gate per subscriber and product around both.
func (p *Provider) subscriberNewestRequest(sys context.Context, storeID, customerGid, handle string) (string, error) {
	newest := subscriberRequestID(storeID, customerGid, handle, 0)
	for attempt := 1; ; attempt++ {
		id := subscriberRequestID(storeID, customerGid, handle, attempt)
		row, _, err := p.currentRequest(sys, id)
		if err != nil {
			return "", err
		}
		if row == nil {
			return newest, nil
		}
		newest = id
	}
}

// reviewIDForRequest is the one review row a request's link writes, every
// revision of it.
func reviewIDForRequest(requestID string) string {
	return "review-" + strings.TrimPrefix(bareID(requestID, "v1:reviews:reviewRequest:"), requestIDPrefix)
}

// bareID strips a canonical concept prefix off a row id.
func bareID(id, prefix string) string {
	return strings.TrimPrefix(strings.TrimSpace(id), prefix)
}

// ---------------------------------------------------------------- eligibility

// EligibleLine is one product of an order that earns a review link.
type EligibleLine struct {
	ProductHandle string
	ProductTitle  string
	ProductGid    string
	// Subscription is a line bought on a selling plan (its sellingPlan): every
	// delivery of a subscription is a new order, so the daily ask keys it on
	// the buyer's customer. Any plan counts, pre-order and try-before-you-buy
	// included: the line holds only the plan's name and id, and the category
	// is on the plan's own row. Counting one of those asks a repeat buyer of
	// the product once rather than once per order, and never skips a first
	// ask. When an order carries the product on several lines, the first
	// eligible one decides.
	Subscription bool
}

// paidStatuses are the financial statuses of an order whose payment was
// captured. A refunded order is still a purchase: leaving unhappy buyers out
// of the ask is review gating.
var paidStatuses = map[string]bool{"PAID": true, "PARTIALLY_PAID": true, "PARTIALLY_REFUNDED": true, "REFUNDED": true}

// EligibleLines is the products of an order that earn a link: a paid order
// with a total above zero (an order at 100% off is not a purchase), not a
// test, not cancelled, with an address to write to; and, within it, each
// product whose own line is above zero after every discount (a free sample in
// a paid order earns none), once however many lines carry it.
func EligibleLines(order map[string]any, lines []map[string]any, handleOf func(productGid string) string) []EligibleLine {
	if order == nil || !paidStatuses[strings.ToUpper(asString(order["displayFinancialStatus"]))] {
		return nil
	}
	if b, _ := order["test"].(bool); b {
		return nil
	}
	if b, _ := order["deleted"].(bool); b {
		return nil
	}
	if strings.TrimSpace(asString(order["cancelledAt"])) != "" || strings.TrimSpace(asString(order["email"])) == "" {
		return nil
	}
	if amountOf(order["totalPriceSet"]) <= 0 {
		return nil
	}
	out := []EligibleLine{}
	seen := map[string]bool{}
	for _, l := range lines {
		if b, _ := l["deleted"].(bool); b {
			continue
		}
		if b, _ := l["isGiftCard"].(bool); b {
			continue
		}
		price := l["priceAfterAllDiscountsBeforeTaxesSet"]
		if price == nil {
			price = l["discountedTotalSet"]
		}
		if amountOf(price) <= 0 {
			continue
		}
		gid := strings.TrimSpace(asString(l["productGid"]))
		if gid == "" {
			continue
		}
		handle := strings.TrimSpace(handleOf(gid))
		if handle == "" || seen[handle] {
			continue
		}
		seen[handle] = true
		plan, _ := l["sellingPlan"].(map[string]any)
		out = append(out, EligibleLine{ProductHandle: handle, ProductTitle: asString(l["title"]), ProductGid: gid, Subscription: len(plan) > 0})
	}
	return out
}

// amountOf reads a Shopify MoneyBag's shop amount. Unreadable is zero, which
// earns nothing: fail toward not mailing.
func amountOf(v any) float64 {
	m, _ := v.(map[string]any)
	shop, _ := m["shopMoney"].(map[string]any)
	f, err := strconv.ParseFloat(strings.TrimSpace(asString(shop["amount"])), 64)
	if err != nil {
		return 0
	}
	return f
}

// ---------------------------------------------------------------- the link

type link struct {
	request   map[string]any
	requestID string
	reviewID  string
	review    map[string]any // nil before the first submission
	state     State
}

func refuse(code, why string) error {
	return memql.NewShopperRefusal(code, why)
}

func (p *Provider) clock() time.Time {
	if p.now != nil {
		return p.now().UTC()
	}
	return time.Now().UTC()
}

// openLink resolves a token to its request and the review written through it,
// or refuses by name. Reads run under the caller's actor, which on the shopper
// path is the site owner's borrowed authority -- the request's owner.
func (p *Provider) openLink(ctx context.Context, storeID, token, productHandle string) (*link, error) {
	ctx = memql.ContextWithFreshRead(ctx)
	token = strings.TrimSpace(token)
	if token == "" || strings.TrimSpace(storeID) == "" {
		return nil, refuse(RefusalLinkInvalid, "no link token")
	}
	rows, err := p.rowsFor(ctx, "reviewRequestByTokenHash", map[string]string{"storeId": storeID, "tokenHash": tokenHash(token)})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, refuse(RefusalLinkInvalid, "no request carries this token for this store")
	}
	req := rows[0]
	if asString(req["erasedAt"]) != "" {
		return nil, refuse(RefusalLinkUsed, "the reviewer data was erased")
	}
	if productHandle = strings.TrimSpace(productHandle); productHandle != "" && productHandle != strings.TrimSpace(asString(req["productHandle"])) {
		return nil, refuse(RefusalLinkInvalid, "the link is for another product")
	}
	lk := &link{request: req, requestID: bareID(asString(req["id"]), "v1:reviews:reviewRequest:")}
	lk.reviewID = reviewIDForRequest(lk.requestID)
	reviews, err := p.rowsFor(ctx, "reviewById", map[string]string{"reviewId": lk.reviewID})
	if err != nil {
		return nil, err
	}
	if len(reviews) > 0 {
		lk.review = reviews[0]
		decisions, err := p.decisionsForReview(ctx, canonicalReviewID(lk.reviewID))
		if err != nil {
			return nil, err
		}
		lk.state = StateOf(VersionOf(lk.review), decisions)
		switch lk.state {
		case StatePublished, StateRemoved, StateErased:
			return nil, refuse(RefusalLinkUsed, "the review is "+string(lk.state)+" and can no longer change")
		}
	}
	expires := asTime(req["expiresAt"])
	if expires.IsZero() || !p.clock().Before(expires) {
		return nil, refuse(RefusalLinkExpired, "the link expired at "+timeText(req["expiresAt"]))
	}
	return lk, nil
}

// submitFromLink is the shopper form's construct: a review written, or
// edited, through the buyer's link.
func (p *Provider) submitFromLink(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	storeID := strings.TrimSpace(asString(args["storeId"]))
	siteID := strings.TrimSpace(asString(args["siteId"]))
	// THE SITE FIRST, and before the token: the construct writes as the owner
	// of the site the post arrived through, so it is for that site's owner and
	// for a site the pack admits for the store. The shopper handler runs it so,
	// as the site's owner; a caller naming it directly gets the same one answer
	// for every other site and every other caller, which says nothing about the
	// token.
	site, err := p.sitePostedThrough(ctx, siteID, storeID)
	if err != nil {
		return nil, err
	}
	lk, err := p.openLink(ctx, storeID, asString(args["requestToken"]), asString(args["productHandle"]))
	if err != nil {
		return nil, err
	}
	revision := 1
	if lk.review != nil {
		revision = revisionOf(asInt(lk.review["revision"])) + 1
	}
	write := map[string]any{
		"reviewId":      lk.reviewID,
		"storeId":       storeID,
		"productHandle": strings.TrimSpace(asString(lk.request["productHandle"])),
		"body":          asString(args["body"]),
		"requestId":     lk.requestID,
		"verifiedBuyer": true,
		"revision":      revision,
	}
	setIfPresent(write, "siteId", siteID)
	setIfPresent(write, "title", strings.TrimSpace(asString(args["title"])))
	setIfPresent(write, "authorName", strings.TrimSpace(asString(args["authorName"])))
	setIfPresent(write, "authorEmail", strings.TrimSpace(asString(args["authorEmail"])))
	if rating := asInt(args["rating"]); rating >= 1 && rating <= 5 {
		write["rating"] = rating
	}
	// THE ORGANIZATION IS THE SITE'S, copied onto the row so the store's
	// people read and moderate it (the account grant). A site of no
	// organization leaves the row untied: its owner's and the operators'.
	setIfPresent(write, "accountId", strings.TrimSpace(asString(site["accountId"])))
	if err := p.writer.Write(ctx, "putReview", write); err != nil {
		return nil, err
	}
	return receipt("v1:reviews:submitted", lk.reviewID, map[string]any{"reviewId": lk.reviewID, "revision": revision})
}

// sitePostedThrough is the site a form post names, once the caller is its
// owner and the pack admits it for the store (siteForStore): a site that serves
// the store and belongs to the store's organization. Every other case -- no
// site, no such site, a site of another store or organization, a caller who is
// not its owner, no session -- is one refusal, NotThisSitesLink. A read that
// fails is returned as the fault it is.
func (p *Provider) sitePostedThrough(ctx context.Context, siteID, storeID string) (map[string]any, error) {
	notThis := refuse(RefusalLinkInvalid, NotThisSitesLink)
	access, ok := auth.AccessFromContext(ctx)
	if !ok || access == nil || access.IsAnonymousActor() || strings.TrimSpace(access.UserId) == "" {
		return nil, notThis
	}
	site, err := p.siteForStore(ctx, siteID, storeID)
	if errors.Is(err, errSiteNotAdmitted) {
		return nil, notThis
	}
	// A FAULT IS NOT A REFUSAL: it goes back as it is, and the shopper handler
	// tells the shopper its general failure. It depends on nothing about which
	// site was named or whose it is, so it reveals neither.
	if err != nil {
		return nil, err
	}
	if !sameUser(asString(site["ownerUserId"]), access.UserId) {
		return nil, notThis
	}
	return site, nil
}

// draftForLink answers what the buyer wrote through their link, so reopening
// it pre-fills the form, and refuses a closed link before anyone types.
func (p *Provider) draftForLink(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	storeID := strings.TrimSpace(asString(args["storeId"]))
	lk, err := p.openLink(ctx, storeID, asString(args["requestToken"]), asString(args["productHandle"]))
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"state":         "new",
		"productHandle": strings.TrimSpace(asString(lk.request["productHandle"])),
		"expiresAt":     timeText(lk.request["expiresAt"]),
	}
	if lk.review != nil {
		body["state"] = string(lk.state)
		body["revision"] = revisionOf(asInt(lk.review["revision"]))
		for _, k := range []string{"title", "body", "authorName"} {
			if v := strings.TrimSpace(asString(lk.review[k])); v != "" {
				body[k] = v
			}
		}
		if r := asRating(lk.review["rating"]); r >= 1 && r <= 5 {
			body["rating"] = r
		}
	}
	return receipt("v1:reviews:draft", lk.reviewID, body)
}

// siteRow reads one site under the caller's actor; nil when it cannot, a
// failed read included. For a caller that refuses on nil (reviewsIssueRequest).
func (p *Provider) siteRow(ctx context.Context, siteID string) map[string]any {
	site, err := p.siteRowErr(ctx, siteID)
	if err != nil {
		return nil
	}
	return site
}

// siteRowErr reads one site under the caller's actor: nil and no error when no
// such site is readable, and the read's own error when the read failed.
func (p *Provider) siteRowErr(ctx context.Context, siteID string) (map[string]any, error) {
	if siteID == "" {
		return nil, nil
	}
	rows, err := p.rowsFor(ctx, "siteById", map[string]string{"siteId": siteID})
	if err != nil {
		return nil, fmt.Errorf("reviews: reading site %q: %w", siteID, err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return rows[0], nil
}

// ---------------------------------------------------------------- issuing

// orderReader reads one order, its lines and its products' handles.
type orderReader func(ctx context.Context, storeID, orderGid string) (order map[string]any, lines []map[string]any, handleOf func(string) string, err error)

// engineOrders is the production orderReader: the mirrored order, its lines
// and its products, read under ctx.
func (p *Provider) engineOrders(ctx context.Context, storeID, orderGid string) (map[string]any, []map[string]any, func(string) string, error) {
	orders, err := p.rowsFor(ctx, "shopifyOrderByGid", map[string]string{"storeId": storeID, "gid": orderGid})
	if err != nil {
		return nil, nil, nil, err
	}
	if len(orders) == 0 {
		return nil, nil, nil, fmt.Errorf("reviews: order %q is not readable on store %q", orderGid, storeID)
	}
	lines, err := p.rowsFor(ctx, "reviewOrderLines", map[string]string{"storeId": storeID, "orderGid": orderGid})
	if err != nil {
		return nil, nil, nil, err
	}
	handles := map[string]string{}
	handleOf := func(productGid string) string {
		if h, ok := handles[productGid]; ok {
			return h
		}
		rows, err := p.rowsFor(ctx, "shopifyProductByGid", map[string]string{"storeId": storeID, "gid": productGid})
		h := ""
		if err == nil && len(rows) > 0 {
			h = strings.TrimSpace(asString(rows[0]["handle"]))
		}
		handles[productGid] = h
		return h
	}
	return orders[0], lines, handleOf, nil
}

// issueRequest mints one link by hand, for the cluster's operators: testing a
// store before it goes live, and re-sending a buyer's link on the store's
// request. The request row is written as the SITE OWNER, whose borrowed
// authority the shopper path reads it under, marked for the site's account
// (merchantContext).
func (p *Provider) issueRequest(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	ac, ok := auth.AccessFromContext(ctx)
	if !ok || !auth.IsClusterOperator(ac.Role) {
		return nil, fmt.Errorf("reviews: only the cluster's operators issue a review link by hand")
	}
	storeID := strings.TrimSpace(asString(args["storeId"]))
	orderGid := strings.TrimSpace(asString(args["orderGid"]))
	handle := strings.TrimSpace(asString(args["productHandle"]))
	siteID := strings.TrimSpace(asString(args["siteId"]))
	if storeID == "" || orderGid == "" || handle == "" || siteID == "" {
		return nil, fmt.Errorf("reviews: storeId, orderGid, productHandle and siteId are required")
	}
	site := p.siteRow(ctx, siteID)
	if site == nil {
		return nil, fmt.Errorf("reviews: site %q is not readable", siteID)
	}
	if !siteServesStore(site, storeID) {
		return nil, fmt.Errorf("reviews: site %q is not bound to store %q", siteID, storeID)
	}
	owner := strings.TrimSpace(asString(site["ownerUserId"]))
	host := strings.TrimSpace(asString(site["hostname"]))
	if owner == "" || host == "" {
		return nil, fmt.Errorf("reviews: site %q has no owner or no address", siteID)
	}
	read := p.orders
	if read == nil {
		read = p.engineOrders
	}
	// THE CLUSTER'S OPERATORS ONLY (the builtin's description). Mirrored orders are cluster-owner tier, so an operator
	// below owner could not read the order its link is for; an operator reads it as the daily ask does. Anyone else who
	// holds the reviews part (a client's moderator) still reads it as themselves, and is refused.
	readCtx := ctx
	if ac, ok := auth.AccessFromContext(ctx); ok && auth.IsClusterOperator(ac.Role) {
		readCtx = auth.ContextWithSystemActor(ctx, dueActor)
	}
	order, lines, handleOf, err := read(readCtx, storeID, orderGid)
	if err != nil {
		return nil, err
	}
	var chosen *EligibleLine
	for _, l := range EligibleLines(order, lines, handleOf) {
		if l.ProductHandle == handle {
			l := l
			chosen = &l
		}
	}
	if chosen == nil {
		return nil, fmt.Errorf("reviews: %s on order %s does not earn a review link (a paid line above $0 of a paid, uncancelled order is needed)", handle, orderGid)
	}
	settings, err := p.settingsFor(ctx, storeID)
	if err != nil {
		return nil, err
	}
	requestID := requestIDFor(storeID, orderGid, handle)
	if customer := strings.TrimSpace(asString(order["customerGid"])); chosen.Subscription && customer != "" {
		// A SUBSCRIBER'S LINK IS THEIR ONE REQUEST: the daily ask keys a
		// subscription line on the buyer, so a link keyed on this delivery's
		// order would be a second request, and a second verified review. It
		// replaces the link of the subscriber's newest attempt, whichever
		// delivery it is issued for: an older delivery's own attempt has lapsed.
		if requestID, err = p.subscriberNewestRequest(auth.ContextWithSystemActor(ctx, dueActor), storeID, customer, handle); err != nil {
			return nil, err
		}
	}
	held, hold, release, err := p.lockRequest(ctx, requestID)
	if err != nil {
		return nil, err
	}
	defer release()
	existing, at, err := p.currentRequest(auth.ContextWithSystemActor(held, dueActor), requestID)
	if err != nil {
		return nil, err
	}
	if erased, err := p.requestWasErased(auth.ContextWithSystemActor(held, dueActor), requestID); err != nil {
		return nil, err
	} else if erased {
		return nil, fmt.Errorf("reviews: an erased request cannot be reissued")
	}
	if existing != nil && asString(existing["erasedAt"]) != "" {
		return nil, fmt.Errorf("reviews: an erased request cannot be reissued")
	}
	token, hash, err := mintToken()
	if err != nil {
		return nil, err
	}
	now := p.clock()
	expires := now.Add(time.Duration(EffectiveSettings(settings).LinkLifetimeDays) * 24 * time.Hour)
	write := map[string]any{
		"requestId":       requestID,
		"storeId":         storeID,
		"siteId":          siteID,
		"orderGid":        orderGid,
		"productHandle":   handle,
		"email":           strings.TrimSpace(asString(order["email"])),
		"tokenHash":       hash,
		"issuedAt":        now.Format(time.RFC3339Nano),
		"expiresAt":       expires.Format(time.RFC3339Nano),
		"sendState":       "skipped",
		"sendNote":        "issued by hand",
		"tokenCiphertext": "",
	}
	setIfPresent(write, "accountId", strings.TrimSpace(asString(site["accountId"])))
	setIfPresent(write, "orderName", strings.TrimSpace(asString(order["name"])))
	setIfPresent(write, "productTitle", strings.TrimSpace(chosen.ProductTitle))
	if err := p.writeRequest(merchantContext(held, owner, strings.TrimSpace(asString(site["accountId"]))), hold, requestID, at, write); err != nil {
		return nil, err
	}
	return receipt("v1:reviews:issued", requestID, map[string]any{
		"requestId": requestID,
		"url":       linkURL(host, handle, token),
		"expiresAt": expires.Format(time.RFC3339Nano),
	})
}

// merchantContext is THE PACK'S ONE BORROW: ctx acting as owner, the merchant a
// buyer's link names, marked as the server's own work for account, the account
// of the row the pack acts for (auth.ContextWithUnattendedAccount). It is the
// only place this package marks, and every place the pack acts as a merchant
// goes through it.
//
// WHY A MARK (client approval design, step 1; Task B9, row 28). A link is
// written as the owner of the store's site, and nothing changes a row's owner,
// so the person a site and its links name can be a primary developer the
// client account never admitted, or one it removed. The client boundary judges
// such a person by their stored role, and under the bare borrow it refuses the
// account's own link. Then no buyer is asked for a review, and an erasure
// returns before either redaction and leaves the reviewer's words in the
// database, although the store's named owner asked for it on the reviewer's
// request. A buyer or the store's own people are on the other end of every
// caller below, so the work is the row's own and not that person's wish. The
// mark adds the row's account to what the borrowed person reaches, and only
// while that person is the actor. It makes nobody a reader and changes no
// owner.
//
// THE CALLERS, the row each acts for, and where its account comes from. The
// account is always read off a row the caller holds, never from the request:
//   - askLine (due.go): the store's automation writes each due line's link as
//     the serving site's owner. The account is the site's accountId, and
//     servingSite chose that site only when its account is the store's.
//   - issueRequest (this file): a cluster operator mints one link by hand,
//     judged first by their own read of the site. The account is the site's
//     accountId.
//   - eraseReviewer (erase.go): the store's named owner erases a reviewer, and
//     the link is rewritten as the person it names. The account is the link's
//     accountId, read two lines before the write.
//
// A row that records no account passes "", which marks nothing: the boundary
// decides nothing about such a row.
//
// A BLANK OWNER BORROWS NOBODY AND MARKS NOTHING, as before the mark: the
// context comes back unchanged. Marking it would put the mark on whoever the
// context carried, the person erasing among them, and widen that person to the
// account. Every caller refuses a blank owner first; this is the backstop.
// Regression: client_boundary_db_test.go.
func merchantContext(ctx context.Context, owner, account string) context.Context {
	if strings.TrimSpace(owner) == "" {
		return ctx
	}
	return auth.ContextWithUnattendedAccount(auth.ContextWithUserActor(ctx, owner), account)
}

// linkURL is a buyer's link on the store's own site.
func linkURL(host, handle, token string) string {
	return "https://" + host + "/reviews/write?product=" + url.QueryEscape(handle) + "&t=" + url.QueryEscape(token)
}

// siteServesStore reports whether a site is bound to a store, as its serving
// or its preview binding.
func siteServesStore(site map[string]any, storeID string) bool {
	for _, k := range []string{"binding", "previewBinding"} {
		b, _ := site[k].(map[string]any)
		if strings.TrimSpace(asString(b["storeId"])) == storeID {
			return true
		}
	}
	return false
}
