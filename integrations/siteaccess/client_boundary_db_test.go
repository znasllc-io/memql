package siteaccess

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
)

// client_boundary_db_test.go -- a deployable whose owner is somebody its account does not
// count (Task B9, row 24 of the client approval build). Nothing changes a row's owner, so a
// site in a client account can name a primary person the account removed or never placed.
// The two creates this store makes as the site's owner, a code and a session, are filed in
// the site's account, so without a mark the client boundary refuses that person both, and
// no code holder could get in. The store's one borrow marks them (store.go, asOwner).
//
// The cast: dev, a primary developer in no client account, who owns the site and its
// package; acme, a client account owned by clientOwner, a viewer, who mints the code
// through the account. Account recording is on, so a session is filed in acme as it is on
// a live installation.

func TestAnAccessSessionIsWrittenOnASiteWhoseOwnerIsNotInTheAccount(t *testing.T) {
	w := newWorld(t, "boundary")
	if w == nil {
		return
	}
	dev, clientOwner, acme := "ac-dev-"+w.suffix, "ac-client-owner-"+w.suffix, "acme-"+w.suffix
	w.principal(dev, auth.RoleDeveloper)
	w.principal(clientOwner, auth.Role("viewer"))
	dbtest.SeedClientAccount(t, w.db.DB, acme, "Acme", clientOwner, "app:email", "app:pipelines", "app:deployables")
	pkg, site := "ac-pkg-boundary-"+w.suffix, "ac-site-boundary-"+w.suffix
	w.insert("v1:platform:package", pkg, map[string]any{
		"name": pkg, "sourceKind": "repo", "status": "active", "ownerUserId": dev, "accountId": acme, "dslDomains": []string{w.domain},
	})
	w.siteRow(site, map[string]any{
		"ownerUserId": "v1:identity:user:" + dev, "accountId": acme, "packageId": "v1:platform:package:" + pkg,
	})
	was := w.eng.AccountStampingEnabled()
	w.eng.SetAccountStampingEnabled(true)
	t.Cleanup(func() { w.eng.SetAccountStampingEnabled(was) })
	ctx := context.Background()

	// The code: minted by the account's own owner, written as the site's owner.
	codeID, _ := w.mint(actorContext(clientOwner, auth.Role("viewer")), map[string]any{"siteId": site})
	code := w.row(codeID)
	require.Equal(t, acme, bare(code["accountId"]), "the code is not filed in the site's account")
	require.Equal(t, dev, bare(code["ownerUserId"]), "the code does not name the site's owner")

	// The session, as the access handler opens one for a visitor with that code.
	token := memql.AccessSessionTokenDigest("boundary-session-" + w.suffix)
	opened := Session{SiteID: site, CodeID: codeID, Generation: 1, IssuedAt: time.Now()}
	store := NewGraphStore(liveEngine{w.eng})
	err := store.CreateSession(ctx, dev, "", opened, token)
	require.ErrorIs(t, err, memql.ErrClientAccountNotJoined, "an unmarked session was filed in a client account its owner is not in")
	require.NoError(t, store.CreateSession(ctx, dev, acme, opened, token))

	session, err := store.SessionByTokenHash(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, session, "the session was not stored")
	var nodes []memorynodes.MemoryNode
	require.NoError(t, w.db.NewSelect().Model(&nodes).Where("concept = ?", sessionConcept).
		Where("id = ?", sessionConcept+":"+session.ID).Order("createdAt DESC").Limit(1).Scan(ctx))
	require.Len(t, nodes, 1)
	stored := payloadOf(t, nodes[0])
	require.Equal(t, acme, bare(stored["accountId"]), "the session is not filed in the site's account")
	require.Equal(t, dev, bare(stored["ownerUserId"]), "the session does not name the site's owner")
}
