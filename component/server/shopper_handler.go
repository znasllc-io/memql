package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
)

// shopperExtensionWriteFailures counts submissions whose pack row was
// written and whose client row was not (design record 2026-09-21, D5).
//
// A COUNTER RATHER THAN A REFUSAL, because the request succeeded from the
// shopper's point of view and did so deliberately. This is the signal that
// says a trade desk is looking at applications missing their client fields,
// which is otherwise visible only to whoever opens one.
var shopperExtensionWriteFailures = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "memql_shopper_extension_write_failed_total",
	Help: "Shopper submissions whose pack row was written and whose client extension row was not.",
}, []string{"pack", "form"})

// shopper_handler.go -- THE BFF HALF OF THE SHOPPER SURFACE (epic
// memql#5532, issue memql#5551).
//
// # The header is a POINTER, never an assertion
//
// The edge stamps which site a request arrived on, which store is in effect
// and whose authority to borrow, having stripped any copy the client sent.
// That the route is classified servedButNotExternallyRouted -- no front
// door rule exists for it, so the edge is the only way in -- is DEFENCE IN
// DEPTH and deliberately not the only control, because a control whose
// whole strength is "nothing else should be able to call this" is one
// misrouted Ingress away from being no control at all.
//
// So this handler re-derives everything from the graph:
//
//  1. THE OWNER IS CHECKED, NOT BELIEVED. The site row is read UNDER the
//     named user's own actor and is no site unless the row's own owner is
//     that user (app, readSiteAsOwner), because v1:platform:site also admits
//     a member of the site's account. A forged owner refuses itself. An owner
//     the site's client account does not count is read under a borrow marked
//     for that account (readSiteAsOwner says why).
//  2. THE SURFACE MUST BE ON, on the row, not in the header.
//  3. THE STORE MUST BE ONE THE SITE IS BOUND TO -- binding.storeId or
//     previewBinding.storeId -- so a stamp cannot aim a row at somebody
//     else's store. A site with no binding must present no store, which is
//     the same rule read from the other end.
//
// The most a forged header can therefore achieve is a request that the
// merchant's own storefront could already make.
//
// # What a shopper sees
//
// A FORM ANSWERS 303, ALWAYS, and to a page the PACK DECLARED -- so a
// refusal renders in the merchant's own design saying what happened, rather
// than in ours. The reason rides ?reason=<code> on the declared error page.
// That is why so little HTML lives here: the edge renders a page only for
// the refusals it makes BEFORE a declaration is in hand (shopper_page.go
// there explains why it must), and everything this handler refuses has a
// declaration and therefore somewhere better to send a person.
//
// The one exception is a request naming a form that does not resolve at
// all: there is no declared page to redirect to, so it is a bare 404. A
// shopper cannot reach that by filling in a form -- it means the pack is
// disabled or the name is wrong, which is a deploy-time fact.
//
// A READ ANSWERS JSON, so its refusals are JSON and no page is involved.
//
// # Why this is HTTP at all
//
// A plain HTML form post is a form post or it is not one. The first
// product's wholesale form is method="post" so a federal tax identifier
// never reaches a query string, a browser history entry or an access log,
// and its own comment forbids downgrading it to a JS submit handler because
// the served policy is script-src 'self'. There is no gRPC form of that
// conversation, exactly as there is none for /unsubscribe or a tracking
// pixel: the other party dictates the wire, and here the other party is a
// browser with no JavaScript and no MemQL identity.

// shopperReasonParam carries the refusal code to the merchant's own error
// page. A CODE RATHER THAN A SENTENCE, because the sentence is the
// merchant's to write in their own voice and their own language.
const shopperReasonParam = "reason"

// The refusal codes a declared form can answer with. Stable strings: a
// storefront renders copy per code, so renaming one silently changes what a
// shopper reads.
const (
	shopperReasonInvalid     = "invalid"     // a declared field failed its own rule
	shopperReasonTooLarge    = "too_large"   // the body exceeded the cap
	shopperReasonUnavailable = "unavailable" // the surface, site or store did not check out
	shopperReasonFailed      = "failed"      // the write was refused downstream
)

// ShopperSiteReader is the narrow read the handler needs.
//
// An interface in this package's own terms rather than the engine's, for
// the reason every handler here takes one: the tests fake it, and
// component/server is a tiered module that cannot reach component/edge or
// the root module's types.
type ShopperSiteReader interface {
	// ShopperSite resolves a site row UNDER ownerUserId's own actor.
	// A miss is (nil, nil): a site the named user cannot read is not an
	// error, it is a request that gets what an unauthenticated one gets.
	ShopperSite(ctx context.Context, siteID, ownerUserID string) (*ShopperSite, error)
}

// ShopperSite is the projection this handler decides on.
//
// FIVE FIELDS, and the omissions are the point. There is no bundleRef, no
// settings and no title here: a handler that cannot see them cannot leak
// them into a public response by accident.
type ShopperSite struct {
	ID             string
	ShopperForms   bool
	StoreID        string
	PreviewStoreID string
	// AccountID is the account the site belongs to, as the site row records
	// it, or "" for a site with none, which is a legitimate state. It is never
	// answered to anybody. It has two uses. It says which account a declared
	// construct acts in (shopperContext), so what a shopper submits is
	// recorded in the account of the storefront they submitted it on. And it
	// is handed, as the argument memql.ShopperAccountIDArg, to the construct
	// of a form that asks for it and to an extension whose mutation declares
	// it, so the rows they write carry the organization whose people may read
	// them; a site with none writes those rows with none.
	AccountID string
}

// ShopperHandler serves a pack's declared forms and reads.
type ShopperHandler struct {
	engine MemQLExecutor
	sites  ShopperSiteReader
	logger *slog.Logger
}

func NewShopperHandler(engine MemQLExecutor, sites ShopperSiteReader, logger *slog.Logger) *ShopperHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &ShopperHandler{engine: engine, sites: sites, logger: logger}
}

var _ http.Handler = (*ShopperHandler)(nil)

func (h *ShopperHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasPrefix(r.URL.Path, memql.ShopperFormPathPrefix):
		h.serveForm(w, r)
	case strings.HasPrefix(r.URL.Path, memql.ShopperReadPathPrefix):
		h.serveRead(w, r)
	default:
		http.NotFound(w, r)
	}
}

// shopperStamp is what the edge said, before any of it is believed.
type shopperStamp struct {
	siteID  string
	storeID string
	owner   string
}

func readShopperStamp(r *http.Request) (shopperStamp, bool) {
	s := shopperStamp{
		siteID:  strings.TrimSpace(r.Header.Get(memql.ShopperSiteHeader)),
		storeID: strings.TrimSpace(r.Header.Get(memql.ShopperStoreHeader)),
		owner:   strings.TrimSpace(r.Header.Get(memql.ShopperOwnerHeader)),
	}
	// FAILS CLOSED WITH NO CREDENTIALS, which is exactly what membership in
	// HandlerAuthorizedPaths() certifies: a request carrying no stamp at all
	// -- the shape a direct caller would send -- reaches no read and no
	// write.
	return s, s.siteID != "" && s.owner != ""
}

// resolveSite re-derives the site from the graph and refuses every way the
// stamp can fail to check out.
func (h *ShopperHandler) resolveSite(ctx context.Context, stamp shopperStamp) *ShopperSite {
	if h.sites == nil {
		return nil
	}
	site, err := h.sites.ShopperSite(ctx, stamp.siteID, stamp.owner)
	if err != nil {
		h.logger.Warn("shopper surface: resolving the site failed",
			"component", "server", "site", stamp.siteID, "err", err)
		return nil
	}
	if site == nil || !site.ShopperForms {
		return nil
	}
	// THE STORE MUST BE ONE THIS SITE IS BOUND TO, and an unbound site must
	// present none. Both directions, because "empty passes" would let a
	// storefront's rows be written with no scope at all and "any value
	// passes" would let them be written under somebody else's store.
	bound := site.StoreID != "" || site.PreviewStoreID != ""
	if (bound && stamp.storeID == "") || (stamp.storeID != site.StoreID && stamp.storeID != site.PreviewStoreID) {
		h.logger.Warn("shopper surface: refusing a store this site is not bound to",
			"component", "server", "site", site.ID)
		return nil
	}
	return site
}

// shopperContext is the context every declared construct of this surface runs
// under: the site owner's BORROWED AUTHORITY, acting in the SITE'S ACCOUNT.
//
// The two are separate facts and only the first comes from the owner. The
// merchant owns what is written through their storefront, so the actor is
// theirs. The account is the site's, read off the row resolveSite re-derived
// under that owner, because the owner's own account is not a reliable stand-in
// for it: an operator owns the storefronts of several clients and acts in the
// primary account, and a person in more than one account acts in the one they
// joined first. Left to the actor, a review a shopper left on one client's site
// would be recorded in an account that client has nothing to do with.
//
// Nothing a request sent reaches either. The owner is the edge's stamp, checked
// by the read it was used to make, and the account is a field of the row that
// read returned. A site with no account states none (an empty id leaves the
// context as it is), and the engine then resolves the account from the borrowed
// owner, as it did before a site's account was stated here.
//
// Never internal origin, for the reason the call sites give.
//
// AND MARKED AS A VISITOR'S (auth.ContextWithVisitorBorrow). The lent authority
// makes a shopper's post look like the merchant acting to everything
// downstream; the mark is what keeps the merchant's own API key from paying for
// a model call a shopper's form started.
//
// AND MARKED AS UNATTENDED WORK for the same account
// (auth.ContextWithUnattendedAccount). Nobody is reading: the client boundary
// must not judge a shopper's post as the merchant, or a storefront an operator
// owns for a client would refuse every shopper because the client never
// admitted that operator. A site with no account marks nothing.
//
// It is the surface's one borrow, and the gate counts its call sites (the form
// and the declared read): a new caller changes that count on the gate's list
// (unattended_callers_test.go at the repository root, which asks the owner's
// decision for every caller).
func shopperContext(ctx context.Context, owner string, site *ShopperSite) context.Context {
	return auth.ContextWithUnattendedAccount(auth.ContextWithVisitorBorrow(
		auth.ContextWithCallAccount(auth.ContextWithUserActor(ctx, owner), site.AccountID)), site.AccountID)
}

// parseShopperRoute splits "{prefix}{pack}/{name}".
func parseShopperRoute(path, prefix string) (pack, name string, ok bool) {
	rest := strings.TrimPrefix(path, prefix)
	pack, name, found := strings.Cut(rest, "/")
	if !found || pack == "" || name == "" || strings.Contains(name, "/") {
		return "", "", false
	}
	return pack, name, true
}

func (h *ShopperHandler) serveForm(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	pack, name, ok := parseShopperRoute(r.URL.Path, memql.ShopperFormPathPrefix)
	if !ok {
		http.NotFound(w, r)
		return
	}
	// THE DECLARATION IS RESOLVED FIRST, because everything after it can be
	// answered with a redirect to a page the declaration names, and a
	// refusal before it cannot.
	form := memql.ShopperFormFor(pack, name)
	if form == nil {
		// No declared page to send anyone to. A shopper cannot reach this by
		// filling in a form: it means the pack is disabled or the name is
		// wrong, both deploy-time facts.
		http.NotFound(w, r)
		return
	}

	// THE EXTENSION, IF A CLIENT DOMAIN DECLARED ONE (design record
	// 2026-09-21). It may be nil, and nil is the overwhelmingly common
	// case: a route nobody extends behaves exactly as it did.
	ext := memql.ShopperExtensionFor(pack, name)

	stamp, stamped := readShopperStamp(r)
	if !stamped {
		http.NotFound(w, r)
		return
	}
	site := h.resolveSite(r.Context(), stamp)
	if site == nil {
		h.redirect(w, r, form.RedirectError, shopperReasonUnavailable)
		return
	}

	// THE REAL CAP, enforced while reading. The edge refused an honestly
	// declared oversize Content-Length; this refuses a dishonest one.
	r.Body = http.MaxBytesReader(w, r.Body, shopperMaxBodyBytes())
	if err := r.ParseForm(); err != nil {
		if strings.Contains(err.Error(), "too large") {
			h.redirect(w, r, form.RedirectError, shopperReasonTooLarge)
			return
		}
		h.redirect(w, r, form.RedirectError, shopperReasonInvalid)
		return
	}

	args, bad := shopperArgs(form.Fields, r.PostForm.Get)
	if bad != "" {
		h.redirect(w, r, form.RedirectError, shopperReasonInvalid)
		return
	}
	// THE EXTENSION'S FIELDS ARE VALIDATED HERE, BEFORE ANY WRITE, and the
	// ordering is the whole of what D5 rests on. A declared field that
	// fails its own rule must refuse the submission with NO row of either
	// kind -- otherwise "the application stands when the client's row
	// fails" would also cover a plain typo, and a shopper correcting one
	// would leave a second application behind every time.
	var extArgs map[string]any
	if ext != nil {
		var extBad string
		extArgs, extBad = shopperArgs(ext.Fields, r.PostForm.Get)
		if extBad != "" {
			h.redirect(w, r, form.RedirectError, shopperReasonInvalid)
			return
		}
	}

	// ONE SUBMISSION, ONE ID, minted HERE because this is the only place
	// that knows the two constructs are halves of one request. The pack's
	// construct uses it as the row id it creates; the extension's mutation
	// points at it.
	//
	// It does not travel BACK from the pack's construct, and that is
	// deliberate: a pack's write capability answers with a receipt that
	// carries no row id, at length and on purpose
	// (packs/wholesalepack/reader.go). The id travels DOWN into both
	// instead, which needs nothing from the pack but a declared argument.
	submissionID := id.NewShortId()

	// STAMPED LAST so nothing a caller sent can reach these keys, whatever
	// the declaration said. The registry already refuses a field with one of
	// these names; this is the second half of that, at the only place it
	// could still go wrong.
	args["storeId"] = stamp.storeID
	args["siteId"] = site.ID
	args[memql.ShopperSubmissionIDArg] = submissionID
	// THE ACCOUNT ONLY FOR A FORM THAT ASKED FOR IT, as an extension is handed
	// it only when its mutation declares it. The name is reserved, so for a
	// form that did not ask nothing posted and nothing stamped puts an
	// accountId among its construct's arguments; the account the construct
	// acts in is on the context below either way.
	if form.AcceptsAccount {
		args[memql.ShopperAccountIDArg] = site.AccountID
	}

	call, err := dslCall(memql.ShopperCallPrefix(form.Kind)+form.Construct, args)
	if err != nil {
		h.logger.Error("shopper surface: could not render the construct call",
			"component", "server", "construct", form.Construct, "err", err)
		h.redirect(w, r, form.RedirectError, shopperReasonFailed)
		return
	}

	// BORROWED AUTHORITY: the merchant owns what is written through their
	// storefront, and the shopper is data on it. Never internal origin --
	// that would put every @serverOnly construct within reach of a public
	// form, which is the opposite of what a narrowly declared surface means.
	// And in the site's account, which shopperContext reads off the row.
	ctx := shopperContext(r.Context(), stamp.owner, site)
	// EVIDENCE ONLY FOR A FORM THAT ASKED FOR IT (X20), on the context and never
	// in the arguments, so nothing posted can stand in for it: the address the
	// edge saw, and the browser's User-Agent cut to its bound.
	if form.Evidence {
		ctx = memql.ContextWithShopperEvidence(ctx, memql.ShopperEvidence{
			ClientAddress: evidenceAddress(r.Header.Get(memql.ShopperClientHeader)),
			UserAgent:     cutUTF8(r.UserAgent(), shopperUserAgentMaxBytes),
		})
	}
	// THE OUTCOME, for a construct that accepts a post and writes nothing
	// (memql.ShopperOutcome): the poster is answered as for any accepted post,
	// and no extension row is written about a submission that does not exist.
	ctx, outcome := memql.ContextWithShopperOutcome(ctx)
	if _, err := h.engine.Execute(ctx, call); err != nil {
		h.logger.Warn("shopper surface: the write was refused",
			"component", "server", "pack", pack, "form", name,
			"site", site.ID, "err", err)
		// A REFUSAL THE FORM DECLARED is told by name, so the merchant's page
		// can say what happened ("this link has expired"); every other error
		// is still "failed" and its text stays in the log.
		reason := shopperReasonFailed
		if code, declared := memql.ShopperRefusalCode(err, form.Refusals); declared {
			reason = code
		}
		h.redirect(w, r, form.RedirectError, reason)
		return
	}

	// THE CLIENT'S OWN ROW, after the pack's and only if the pack's
	// succeeded. A refusal above ends the request: the pack holds the gate
	// -- wholesale's applicationsOpen lives inside its construct -- so a
	// client row written past a refusal would be a row about an application
	// that does not exist. So would one written past a post the construct
	// accepted and did not write; the poster's answer is the same either way.
	if ext != nil && !outcome.Unwritten() {
		h.runExtension(ctx, ext, extArgs, stamp, site, submissionID)
	}
	h.redirect(w, r, form.RedirectOK, "")
}

// runExtension writes the client's own fields, and NEVER changes what the
// shopper is told (design record 2026-09-21, D5 -- the owner's answer).
//
// A failure here leaves the pack's row standing and still answers the
// success page. The reasoning the owner accepted: the trade desk gets an
// application it can act on with its client fields visibly blank, and a
// person emails the applicant for the missing one. The alternative sends
// somebody who has just typed seventeen fields to an error page, from
// which they resubmit -- and a pack with no dedupe on its rows turns one
// business into two, one with fields and one without. That is a worse
// outcome from the same fault. (A pack that declines such a resubmission
// answers it as accepted with no row through memql.ShopperOutcome, and then no
// extension row follows it either.)
//
// It is also the stance the pack itself already takes one level up: when
// entitlement provisioning fails, "the application STAYS APPROVED -- an
// approval is a decision somebody made, and a push that failed is not a
// reason to undo it".
//
// The failure is not silent. It is an ERROR log carrying the submission id,
// which is the id of the pack row that is now missing its companion, plus a
// counter an operator can alert on.
func (h *ShopperHandler) runExtension(ctx context.Context, ext *memql.ShopperExtension,
	extArgs map[string]any, stamp shopperStamp, site *ShopperSite, submissionID string) {
	if extArgs == nil {
		extArgs = map[string]any{}
	}
	// The SAME stamps, for the same reasons. The extension's row carries the
	// store it was written against (design D9) exactly as the pack's does,
	// or a client row written under preview would be visible to the live
	// storefront's reads.
	extArgs["storeId"] = stamp.storeID
	extArgs["siteId"] = site.ID
	extArgs[memql.ShopperSubmissionIDArg] = submissionID
	// THE ORGANIZATION ONLY WHEN THE MUTATION ASKS FOR IT. One that declares
	// no accountId argument is handed none and still writes.
	if ext.AcceptsAccount {
		extArgs[memql.ShopperAccountIDArg] = site.AccountID
	}

	call, err := dslCall(ext.Construct, extArgs)
	if err != nil {
		h.logExtensionFailure(ext, submissionID, err)
		return
	}
	// THE SAME BORROWED AUTHORITY the pack's construct ran under, and never
	// internal origin. A client's mutation reached from a public form is
	// exactly as privileged as a pack's, which is to say: the merchant's
	// own authority, and no @serverOnly construct within reach.
	if _, err := h.engine.Execute(ctx, call); err != nil {
		h.logExtensionFailure(ext, submissionID, err)
	}
}

func (h *ShopperHandler) logExtensionFailure(ext *memql.ShopperExtension, submissionID string, err error) {
	shopperExtensionWriteFailures.WithLabelValues(ext.Pack, ext.Form).Inc()
	h.logger.Error("shopper surface: the client's own fields were not written, and the pack's row stands",
		"component", "server", "pack", ext.Pack, "form", ext.Form,
		"domain", ext.Domain, "construct", ext.Construct,
		"submissionId", submissionID, "err", err)
}

func (h *ShopperHandler) serveRead(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	pack, name, ok := parseShopperRoute(r.URL.Path, memql.ShopperReadPathPrefix)
	if !ok {
		http.NotFound(w, r)
		return
	}
	read := memql.ShopperReadFor(pack, name)
	if read == nil {
		http.NotFound(w, r)
		return
	}
	stamp, stamped := readShopperStamp(r)
	if !stamped {
		http.NotFound(w, r)
		return
	}
	site := h.resolveSite(r.Context(), stamp)
	if site == nil {
		http.NotFound(w, r)
		return
	}

	// A PRIVATE READ is never cached and leaks no referrer, whatever it
	// answers -- set before the first byte, so refusals carry it too.
	if read.Private {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
	}
	args, bad := shopperArgs(read.Fields, r.URL.Query().Get)
	if bad != "" {
		writeShopperJSONError(w, http.StatusBadRequest, shopperReasonInvalid)
		return
	}
	args["storeId"] = stamp.storeID
	args["siteId"] = site.ID

	call, err := dslCall(memql.ShopperCallPrefix(read.Kind)+read.Construct, args)
	if err != nil {
		writeShopperJSONError(w, http.StatusInternalServerError, shopperReasonFailed)
		return
	}
	// The same context a form's construct runs under, account included: a
	// declared read may be a builtin, and what a builtin writes is recorded in
	// the site's account like anything else that arrives through the site.
	result, err := h.engine.Execute(shopperContext(r.Context(), stamp.owner, site), call)
	if err != nil {
		h.logger.Warn("shopper surface: the read was refused",
			"component", "server", "pack", pack, "read", name, "site", site.ID, "err", err)
		// 422 for a refusal the read declared: the request was understood and
		// the answer is a reason the caller can act on, not a fault.
		if code, declared := memql.ShopperRefusalCode(err, read.Refusals); declared {
			writeShopperJSONError(w, http.StatusUnprocessableEntity, code)
			return
		}
		writeShopperJSONError(w, http.StatusBadGateway, shopperReasonFailed)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	// A PUBLIC READ ON A MERCHANT'S ORIGIN. It is cacheable for a short
	// while because a storefront renders it on every product page, and it is
	// explicitly not private: nothing here is per-visitor, because there is
	// no visitor identity in the first place.
	if !read.Private {
		w.Header().Set("Cache-Control", "public, max-age=60")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// ExecuteResult keeps its output private: encoding the wrapper would
	// expose engine bookkeeping and omit the actual rows. Materialize the
	// selected query output or builtin node set, retaining node payloads.
	rows := memql.MaterializeRows(result)
	if rows == nil {
		rows = []map[string]any{}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": rows})
}

// shopperUserAgentMaxBytes bounds the User-Agent an Evidence form is handed.
const shopperUserAgentMaxBytes = 512

// evidenceAddress is the edge's address header as an IP address in its
// canonical spelling, or "" when it is not one: the edge sets only an address,
// and anything else is recorded as nothing rather than as text.
func evidenceAddress(raw string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(raw))
	if err != nil || addr.Zone() != "" {
		return ""
	}
	return addr.Unmap().String()
}

// cutUTF8 is s cut to at most max bytes, at the start of the character the
// bound falls in, so the cut never leaves half of one.
func cutUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
}

// shopperArgs validates the declared fields against a value source and
// builds the construct's arguments.
//
// AN UNDECLARED INPUT IS DROPPED, NOT REFUSED, and the asymmetry is
// deliberate: a browser posts what the page contains, so a hidden CSRF
// token, an honeypot field or a stray input the merchant added would turn
// every submission into a server error if an unknown name were fatal. A
// DECLARED field that fails its own rule IS refused, because that is the
// merchant's own contract being broken and the shopper can fix it.
func shopperArgs(fields []memql.ShopperField, get func(string) string) (map[string]any, string) {
	args := make(map[string]any, len(fields))
	for _, f := range fields {
		raw := strings.TrimSpace(get(f.Name))
		if raw == "" {
			if f.Required {
				return nil, f.Name
			}
			continue
		}
		if len(raw) > f.EffectiveMaxLength() {
			return nil, f.Name
		}
		if len(f.Enum) > 0 && !containsString(f.Enum, raw) {
			return nil, f.Name
		}
		if !f.MatchesFormat(raw) {
			return nil, f.Name
		}
		if f.Numeric {
			n, err := strconv.Atoi(raw)
			if err != nil {
				return nil, f.Name
			}
			args[f.Name] = n
			continue
		}
		args[f.Name] = raw
	}
	return args, ""
}

func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// redirect answers the 303 a plain form post needs.
//
// 303 rather than 302, because the reply to a POST must be fetched with GET
// -- a 302 leaves the method to the browser's discretion and a re-POST on
// refresh would write the row twice.
func (h *ShopperHandler) redirect(w http.ResponseWriter, r *http.Request, target, reason string) {
	if reason != "" {
		sep := "?"
		if strings.Contains(target, "?") {
			sep = "&"
		}
		target += sep + shopperReasonParam + "=" + reason
	}
	// The target came from the pack's declaration, which the registry
	// validated as site-relative at registration time. Nothing the request
	// sent reaches it.
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func writeShopperJSONError(w http.ResponseWriter, status int, reason string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(fmt.Sprintf(`{"error":%q}`, reason)))
}

// shopperMaxBodyBytes mirrors the edge's cap. Read from the same env var so
// an operator sets one number; the two checks answer different questions
// (an honest Content-Length, and the bytes actually sent).
func shopperMaxBodyBytes() int64 {
	raw := strings.TrimSpace(os.Getenv("MEMQL_SHOPPER_FORM_MAX_BYTES"))
	if raw == "" {
		return 64 << 10
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		return 64 << 10
	}
	return n
}
