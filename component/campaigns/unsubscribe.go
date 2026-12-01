package campaigns

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"html"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
	"github.com/znasllc-io/memql/integrations/email"
)

// unsubscribe.go -- the RFC 8058 one-click endpoint.
//
// # Why this is HTTP, when the house rule is gRPC-first
//
// It is the same exception `/inbound/{source}` is: THE THIRD PARTY DIALS
// US. RFC 8058 one-click is a contract with the recipient's MAIL CLIENT
// -- Gmail, Outlook, Yahoo -- which reads the `List-Unsubscribe` header
// and POSTs `List-Unsubscribe=One-Click` to the URI it finds there. There
// is no version of that conversation in which the mail provider speaks
// gRPC, and there is no way to offer one-click unsubscribe without it.
// The alternative is a `mailto:`-only List-Unsubscribe, which the same
// providers treat as not having one.
//
// It is declared in server.UnsubscribePaths() and reaches this handler
// through HandlerAuthorizedPaths + SelfAuthenticatedPaths, exactly as the
// inbound webhook does -- not through PublicPaths, because it is not
// public: it authorizes itself, on the signed token.
//
// # GET renders, POST acts, and the split is load-bearing
//
// A GET must never unsubscribe anyone. Mail clients, link scanners and
// corporate security appliances prefetch URLs found in messages, and a
// GET with a side effect means a scanner silently opts people out of mail
// they wanted. That is exactly why RFC 8058 specifies a POST. So:
//
//	GET   renders a one-button confirmation page (what a person clicking
//	      the link in the body reaches)
//	POST  performs the suppression (what the mail client's one-click
//	      button and that page's button both do)
//
// # What the endpoint trusts
//
// The token, and nothing else. It carries the owner, recipient and
// campaign ids, organization and mailbox digest; the handler verifies the
// MAC before writing the signed scope. It reads the recipient under the
// owner in the token only to converge that membership and append consent. No query parameter
// influences whose row is read, because the impersonated identity comes
// out of the signed payload.
//
// Valid tokens return the same success page for existing and deleted recipients.
// A failed authoritative write returns 503 so neither people nor mail clients
// are told an opt-out succeeded when it did not.

// UnsubscribeHandler serves GET + POST on UnsubscribePath.
type UnsubscribeHandler struct {
	store  *Store
	cfg    Config
	logger *slog.Logger
	system func(ctx context.Context) context.Context
	now    func() time.Time
	gate   emailChoiceGate
	// contact is where the pages' brand finds whom to name (WithSender), as the
	// pages behind email links do; nil names nobody.
	contact contactLookup
}

// NewUnsubscribeHandler builds the endpoint over the same store and
// system identity the worker uses.
func NewUnsubscribeHandler(engine Engine, cfg Config, logger *slog.Logger, database func() *sql.DB) *UnsubscribeHandler {
	if logger == nil {
		logger = slog.Default()
	}
	w := &Worker{}
	return &UnsubscribeHandler{
		store:  NewStore(engine),
		cfg:    cfg,
		logger: logger.With("component", "campaigns.unsubscribe"),
		system: w.systemActorContext,
		now:    time.Now,
		gate:   newEmailChoiceGate(database),
	}
}

// WithSender gives the pages the email transport, resolved when a page asks, that
// their brand names a contact from (email.Contact), as the pages behind email
// links do.
func (h *UnsubscribeHandler) WithSender(resolve func() email.Sender) *UnsubscribeHandler {
	h.contact = transportContact(resolve)
	return h
}

func (h *UnsubscribeHandler) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		h.serveGet(rw, r)
	case http.MethodPost:
		h.servePost(rw, r)
	default:
		rw.Header().Set("Allow", "GET, POST")
		http.Error(rw, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (h *UnsubscribeHandler) serveGet(rw http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	payload, err := h.parseToken(token)
	if err != nil {
		h.render(rw, http.StatusBadRequest, pageInvalid, "")
		return
	}
	brand, _ := h.pageFor(r.Context(), payload)
	h.renderFor(rw, http.StatusOK, pageConfirm, token, brand, "")
}

// parseToken verifies the token against the configured key ring and
// reports the one failure an operator can act on.
//
// A refused token is always the same page to the recipient. The split
// here is for the LOG: "the MAC did not match" is a prober, while "this
// node holds no key with that id" is a rotation that dropped a secret
// which had already signed live links -- the memql#3458 failure, which is
// otherwise invisible from our side and maximally visible from theirs.
// Neither branch logs the token or any secret.
func (h *UnsubscribeHandler) parseToken(token string) (UnsubscribePayload, error) {
	payload, err := ParseUnsubscribeToken(h.cfg.UnsubscribeKeys(), token)
	if errors.Is(err, errUnknownUnsubscribeKey) {
		h.logger.Warn("campaigns: refused an unsubscribe link signed by a key this node no longer holds; "+
			"the signing secret was rotated without keeping the old value in MEMQL_CAMPAIGNS_UNSUBSCRIBE_SECRET_PREVIOUS, "+
			"so a recipient could not opt out",
			"keyId", unsubscribeKeyIDOf(token))
	}
	return payload, err
}

// unsubscribeKeyIDOf pulls the (public, non-secret) key id out of a token
// for the log line above, so an operator can tell one dropped key from
// another. It returns "" for anything that is not shaped like a token --
// the log must never echo attacker-chosen bytes.
func unsubscribeKeyIDOf(token string) string {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if !((len(parts) == 6 && parts[0] == "u2") || (len(parts) == 8 && parts[0] == unsubscribeTokenVersion)) {
		return ""
	}
	if _, err := hex.DecodeString(parts[1]); err != nil || len(parts[1]) != unsubscribeKeyIDBytes*2 {
		return ""
	}
	return parts[1]
}

func (handler *UnsubscribeHandler) servePost(rw http.ResponseWriter, r *http.Request) {
	h := *handler
	// The token may arrive in the query (what the header URI carries) or
	// in the form body (what the confirmation page's button posts). Both
	// are read; the query wins, because that is the one the mail client
	// used and the one the MAC was minted for.
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	if token == "" {
		_ = r.ParseForm()
		token = strings.TrimSpace(r.PostFormValue("token"))
	}
	payload, err := h.parseToken(token)
	if err != nil {
		h.render(rw, http.StatusBadRequest, pageInvalid, "")
		return
	}

	// The same recipient/mailbox locks as preferences prevent a concurrent
	// resubscribe from lifting an opt-out that arrived after its consent read.
	account, digest := payload.AccountID, payload.EmailDigest
	if !payload.organizationBound || digest == "" {
		// This branch runs only for a link that signs no account (one that signs
		// an account signs its mailbox's digest too), so this borrow is never
		// marked: the limit of a legacy u2 link (ownerActorContext). The account
		// is passed all the same, so the borrow says where its mark comes from.
		recipient, _, err := h.store.RecipientByID(memql.ContextWithFreshRead(ownerActorContext(r.Context(), payload.OwnerUserID, payload.AccountID)), payload.RecipientID)
		if err == nil {
			if !payload.organizationBound {
				account = recipient.AccountID
			}
			if digest == "" {
				digest = EmailDigest(recipient.Email)
			}
		}
	}
	phase, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	r = r.WithContext(phase)
	hold, err := h.gate(context.WithoutCancel(phase), payload.RecipientID, account, digest)
	if err != nil {
		h.logger.Error("campaigns: unsubscribe coordination unavailable", "error", err)
		rw.Header().Set("Retry-After", "30")
		h.render(rw, 503, pageRetry, "") // the database just failed: no more reads for decoration
		return
	}
	defer hold.Release()
	h.store = NewStore(emailPageGateEngine{Engine: h.store.engine, hold: hold})

	if err := h.suppress(r.Context(), payload); err != nil {
		h.logger.Error("campaigns: unsubscribe failed after a valid token", "campaign", payload.CampaignID, "error", err)
		rw.Header().Set("Retry-After", "30")
		h.render(rw, http.StatusServiceUnavailable, pageRetry, "")
		return
	}
	brand, back := h.pageFor(r.Context(), payload)
	h.renderFor(rw, http.StatusOK, pageDone, "", brand, back)
}

// suppress first persists the authoritative suppression. Recipient convergence
// and the consent audit follow; neither may redirect a signed organization scope.
func (h *UnsubscribeHandler) suppress(ctx context.Context, payload UnsubscribePayload) error {
	return unsubscribeMailbox(ctx, h.store, h.system, h.now().UTC(), payload, "one_click")
}

// unsubscribeMailbox persists the signed mailbox suppression before converging
// the membership. Preferences and RFC 8058 share the same authoritative path.
//
// The signer is borrowed marked for the account signed into the link, never
// for the one a recipient read answers: a legacy u2 link names no account, so
// its borrow is not marked, and a signer outside the recipient's account
// cannot read the recipient to find one (TestALegacyLinkOfASenderOutsideIsNotMarked).
func unsubscribeMailbox(ctx context.Context, store *Store, system func(context.Context) context.Context, now time.Time, payload UnsubscribePayload, source string) error {
	ownerCtx := memql.ContextWithFreshRead(ownerActorContext(ctx, payload.OwnerUserID, payload.AccountID))
	recipient, found, readErr := store.RecipientByID(ownerCtx, payload.RecipientID)
	account, digest := payload.AccountID, payload.EmailDigest
	if !payload.organizationBound {
		account = recipient.AccountID
	}
	if digest == "" {
		if readErr != nil {
			return readErr
		}
		digest = EmailDigest(recipient.Email)
	}
	if digest == "" {
		return store.SetRecipientSubscription(ownerCtx, payload.RecipientID, "unsubscribed", now.UTC())
	}
	matchesRecipient := found && readErr == nil && sameOrganization(account, recipient.AccountID) && digest == EmailDigest(recipient.Email)
	domain := ""
	if matchesRecipient {
		domain = EmailDomain(recipient.Email)
	}
	var err error
	if account == "" {
		err = store.RecordSuppression(system(ctx), digest, "unsubscribed", domain, payload.CampaignID, "")
	} else {
		err = store.RecordOrganizationSuppression(system(ctx), account, digest, "unsubscribed", domain, payload.CampaignID, "")
	}
	if err != nil {
		return err
	}
	// Deleted/moved recipients still get the signed mailbox suppression. Never
	// alter a replacement membership belonging to another address or client.
	if !matchesRecipient {
		return nil
	}
	if err := store.RecordConsent(ownerCtx, ConsentWithdraw, ConsentRecord{
		EventID: id.NewShortId(), EmailDigest: digest, Source: source,
		RecipientID: payload.RecipientID, CampaignID: payload.CampaignID,
		AccountID: account, OccurredAt: now.UTC(),
	}); err != nil {
		slog.Default().Warn("campaigns: recorded an unsubscribe but could not append its consent event", "campaign", payload.CampaignID, "error", err)
	}
	return store.SetRecipientSubscription(ownerCtx, payload.RecipientID, "unsubscribed", now.UTC())
}

// ownerActorContext is the package-level twin of the worker's method, so
// the handler does not need a Worker to borrow an identity. It delegates, so
// the package still borrows and marks in one place (worker.go says who passes
// which account).
func ownerActorContext(ctx context.Context, ownerUserID, account string) context.Context {
	return (&Worker{}).ownerActorContext(ctx, ownerUserID, account)
}

type unsubscribePage int

const (
	pageConfirm unsubscribePage = iota
	pageDone
	pageInvalid
	pageRetry
)

// pageFor is what a verified token lets a page borrow: the organization's brand
// and the way back to the member's preferences. A token that did not verify, or
// one minted before tokens named an organization, gets neither: it cannot say
// whose page this is.
func (h *UnsubscribeHandler) pageFor(ctx context.Context, payload UnsubscribePayload) (pageBrand, string) {
	if payload.AccountID == "" || payload.EmailDigest == "" {
		return pageBrand{}, ""
	}
	// The brand is a courtesy on a page that must always work, so its reads get
	// a short deadline of their own: a slow database costs the page its brand,
	// not its answer.
	ctx, cancel := context.WithTimeout(ctx, brandReadTimeout)
	defer cancel()
	brand := h.store.pageBrandFor(memql.ContextWithFreshRead(h.system(ctx)), h.logger, payload.AccountID, h.contact)
	return brand, preferencesLinkFor(h.cfg, h.logger, LinkPayload{OwnerUserID: payload.OwnerUserID, RecipientID: payload.RecipientID, CampaignID: payload.CampaignID, AccountID: payload.AccountID, EmailDigest: payload.EmailDigest})
}

// brandReadTimeout bounds what an unsubscribe page spends reading its brand.
const brandReadTimeout = 3 * time.Second

// render writes a minimal self-contained page. No external assets beyond the
// organization's own logo: this is rendered in a browser reached from a link in
// an email, often on a network that will not load a stylesheet from anywhere
// else.
func (h *UnsubscribeHandler) render(rw http.ResponseWriter, status int, page unsubscribePage, token string) {
	h.renderFor(rw, status, page, token, pageBrand{}, "")
}

func (h *UnsubscribeHandler) renderFor(rw http.ResponseWriter, status int, page unsubscribePage, token string, brand pageBrand, preferencesURL string) {
	var body string
	switch page {
	case pageConfirm:
		detail := "Confirm that you no longer want to receive these emails."
		if brand.Org != "" {
			detail = "Confirm that you no longer want to receive emails from " + html.EscapeString(brand.Org) + "."
		}
		body = `<h1>Unsubscribe</h1><p>` + detail + `</p>` +
			// html.EscapeString directly at the sink rather than through the
			// package helper: this is the one value on this page that came off
			// the wire, so the sanitizer is spelled out where a reader (and a
			// static analyser) sees it next to the interpolation.
			`<form method="POST"><input type="hidden" name="token" value="` + html.EscapeString(token) + `">` +
			`<button type="submit">Unsubscribe me</button></form>`
	case pageRetry:
		body = `<h1>Please try again</h1><p>We could not save your unsubscribe request. Please try this link again shortly.</p>`
	case pageDone:
		body = `<h1>Unsubscribed</h1><p>You will not receive further emails from this sender. ` +
			`It may take a short time for a send already in progress to stop.</p>` + changedYourMind(preferencesURL)
	default:
		body = `<h1>This link is not valid</h1><p>The unsubscribe link could not be verified. ` +
			`It may have been altered in transit. Replying to the message and asking to be removed will also work.</p>`
	}
	writeBrandedPage(rw, status, brand.title("Unsubscribe", "Unsubscribe from %s"), body, brand)
}

// pageCSP is the policy of these pages. images, when given, is the one thing a
// branded page adds: where its logo may load from.
func pageCSP(images string) string {
	return "default-src 'none'; " + images + "style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'"
}

func emailPageHeaders(rw http.ResponseWriter) {
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.Header().Set("Cache-Control", "no-store")
	// A page reached from an email is a page an attacker would like to
	// frame or to have a script injected into. It renders nothing but
	// fixed text and one escaped token, and says so to the browser too.
	rw.Header().Set("X-Content-Type-Options", "nosniff")
	rw.Header().Set("Content-Security-Policy", pageCSP(""))
	rw.Header().Set("Referrer-Policy", "no-referrer")

}

// writeEmailPage keeps every recipient action page independent of scripts,
// cookies and external assets, matching the original unsubscribe surface.
func writeEmailPage(rw http.ResponseWriter, status int, title, body string) {
	writeBrandedPage(rw, status, title, body, pageBrand{})
}

// writeBrandedPage is the shared shell. The brand adds the organization's logo
// above the page and its colour to the button, and widens the policy by images
// from data: and https: and nothing else: no scripts, no fonts, no remote styles.
func writeBrandedPage(rw http.ResponseWriter, status int, title, body string, brand pageBrand) {
	emailPageHeaders(rw)
	style := `body{font:16px/1.5 system-ui,sans-serif;margin:4rem auto;max-width:34rem;padding:0 1rem;overflow-wrap:anywhere}` +
		`h1{font-size:1.6rem;line-height:1.25}button{font:inherit;padding:.6rem 1.1rem;cursor:pointer}button:focus-visible{outline:2px solid currentColor;outline-offset:3px}`
	if brand.Color != "" {
		style += `button{background:` + brand.Color + `;color:` + buttonText(brand.Color) + `;border:0;border-radius:.4rem}`
	}
	logo := ""
	if brand.Logo != "" {
		rw.Header().Set("Content-Security-Policy", pageCSP("img-src data: https:; "))
		style += `.logo{display:block;max-width:14rem;max-height:4rem;margin:0 0 1.5rem}`
		logo = `<img class="logo" src="` + html.EscapeString(brand.Logo) + `" alt="` + html.EscapeString(brand.Org) + `">`
	}
	rw.WriteHeader(status)
	_, _ = rw.Write([]byte(`<!doctype html><html lang="en"><head><meta charset="utf-8">` +
		`<meta name="viewport" content="width=device-width,initial-scale=1"><meta name="color-scheme" content="light dark"><title>` + html.EscapeString(title) + `</title>` +
		`<style>` + style + `</style></head><body><main>` + logo + body + `</main></body></html>`))
}

// changedYourMind is the way back from an unsubscribed page: a link to the
// member's own preferences page, empty when there is none to offer.
func changedYourMind(preferencesURL string) string {
	if preferencesURL == "" {
		return ""
	}
	return `<p>Changed your mind? <a href="` + html.EscapeString(preferencesURL) + `">Manage your email preferences.</a></p>`
}
