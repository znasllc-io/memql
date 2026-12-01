package app

import (
	"context"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/server"
)

// transport_site_owner.go -- the one read the three public surfaces make of a deployable
// under its owner: a shopper's form (transport_shopper_surface.go), an access code's call
// (transport_access_surface.go) and a call (transport_calls_surface.go).
//
// NO BUILD TAG, for transport_access_surface.go's reason: the db-gated lane compiles this
// package untagged, so the read the three surfaces share is tested there.

// siteConcept is the kind the surfaces read.
const siteConcept = "v1:platform:site"

// siteAccountReader is the engine's own read of the account a row records
// (memql.MemQLEngine.RecordedAccountOfRow). An engine a surface holds without it has the
// plain read only, as before.
type siteAccountReader interface {
	RecordedAccountOfRow(ctx context.Context, concept, id string) (account string, found bool, err error)
}

// readSiteAsOwner reads the site siteID under owner's borrowed authority, the read each
// surface makes before it trusts the edge's stamp. read decorates the borrowed context
// the way the surface's own read always has (nil for none). It answers the row and the
// context it was read under, which a surface reads the site's package under too; a site
// that is not this person's is (nil, nil, nil), never an error. It is the app's ONE
// BORROW that marks (Task B9 of the client approval build, row 22).
//
// THE PLAIN READ FIRST. For a site whose owner is in its account, or is somebody the
// client boundary does not judge, it answers, and nothing more is read or marked.
//
// THEN THE SITE'S ACCOUNT, WHEN IT CAME BACK EMPTY. Nothing changes a row's owner, so a
// site in a client account can name, as its owner, a primary person the account removed
// or never placed, and the boundary refuses that person the site's own row: every
// shopper form, access code and call on the deployable would answer as if there were no
// site. Nobody is reading (a member of the public is on the other end), so the borrow is
// the row's own work: the engine reads the account the site records itself, one row by
// id and never as anybody (siteAccountReader, the server's own word, not the request's),
// the borrow is marked as unattended work for it, and the read is made again. That costs
// two more reads for such a site, at most two for a stamp naming somebody who does not own
// it, and one for a site that does not exist, which the edge's rate limits bound; none
// otherwise.
//
// THEN THE OWNER, ALWAYS. The row's owner must be the stamped owner, compared bare, or
// the answer is no site. The stamp is a pointer, not a credential: the site's tier admits
// a member of its account through the account arm, plain or marked, so a row found is not
// yet a row this person owns, and the mark must not make a member look like the owner. The
// access and calls handlers compare again; the shopper surface had no comparison of its
// own until this one.
//
// A NEW CALLER is a new surface reading a site marked, and changes this function's count
// on the gate's list (unattended_callers_test.go at the repository root, which asks the
// owner's decision for every caller).
func readSiteAsOwner(ctx context.Context, engine server.MemQLExecutor, siteID, owner string, read func(context.Context) context.Context) (map[string]any, context.Context, error) {
	siteID, owner = memql.BareShortId(strings.TrimSpace(siteID)), memql.BareShortId(strings.TrimSpace(owner))
	if siteID == "" || owner == "" || engine == nil {
		// A blank owner returns ctx unchanged from ContextWithUserActor, so this read would
		// otherwise run as whoever the request happened to be.
		return nil, nil, nil
	}
	if read == nil {
		read = func(c context.Context) context.Context { return c }
	}
	call, err := langparser.RenderCall("siteById", map[string]any{"siteId": siteID})
	if err != nil {
		return nil, nil, err
	}
	borrowed := auth.ContextWithUserActor(ctx, owner)
	asOwner := read(borrowed)
	row, err := firstSiteRow(asOwner, engine, call)
	if err != nil {
		return nil, nil, err
	}
	if row == nil {
		accounts, ok := engine.(siteAccountReader)
		if !ok {
			return nil, nil, nil
		}
		account, _, err := accounts.RecordedAccountOfRow(ctx, siteConcept, siteID)
		if err != nil || account == "" {
			// A failed read is an error and never a miss. No such site, and a site in no
			// account, are the plain read's answer, which a mark could not change.
			return nil, nil, err
		}
		asOwner = read(auth.ContextWithUnattendedAccount(borrowed, account))
		if row, err = firstSiteRow(asOwner, engine, call); err != nil || row == nil {
			return nil, nil, err
		}
	}
	if accessBareField(row, "ownerUserId") != owner {
		return nil, nil, nil
	}
	return row, asOwner, nil
}

// firstSiteRow runs the read and answers its first row, or nil for none.
func firstSiteRow(ctx context.Context, engine server.MemQLExecutor, call string) (map[string]any, error) {
	result, err := engine.Execute(ctx, "query "+call)
	if err != nil {
		return nil, err
	}
	rows := memql.MaterializeRows(result)
	if len(rows) == 0 {
		return nil, nil
	}
	return rows[0], nil
}

// freshRowsOnly is how the access and calls surfaces have always read the site: answered
// by the database, because the switch, the owner and the account are what their decision
// rests on and a sibling replica's eviction is asynchronous, and the row's own fields only,
// because what the row is related to adds nothing to that decision.
func freshRowsOnly(ctx context.Context) context.Context {
	return memql.ContextWithRootsOnlyRead(memql.ContextWithFreshRead(ctx))
}

// engineSiteReads is the engine as readSiteAsOwner asks it, for the shopper surface, which
// holds the engine itself rather than an adapter of its own.
type engineSiteReads struct{ engine *memql.MemQLEngine }

func (e engineSiteReads) Execute(ctx context.Context, query string) (any, error) {
	return e.engine.Execute(ctx, query)
}

func (e engineSiteReads) RecordedAccountOfRow(ctx context.Context, concept, id string) (string, bool, error) {
	return e.engine.RecordedAccountOfRow(ctx, concept, id)
}
