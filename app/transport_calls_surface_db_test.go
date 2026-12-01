package app

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/server"
)

// transport_calls_surface_db_test.go -- the calls surface's one read of its own, against a
// real engine and a real Postgres: the site, read under the stamped owner. The handler's
// tests fake this read, so what the site's tier really admits, and that siteById really
// projects the calls switch, are said here and nowhere else before the edge's end-to-end
// test. Postgres-gated: a skip is what an unreachable database produces, and
// MEMQL_REQUIRE_DB=1 turns it into a failure.

func TestCallsSiteReadAnswersWhatTheTierAdmits(t *testing.T) {
	eng, db := workTemplateDBEngineAndDB(t)
	world := newAccessWorld(t, &accessSurfaceRig{eng: eng, db: db})
	surface := &callsSurface{engine: &callsEngineAdapter{engine: eng}}
	ctx := context.Background()

	on := "cs-on-" + world.suffix
	world.insert("v1:platform:site", on, map[string]any{
		"hostname": on + ".example.test", "kind": "spa", "status": "draft", "bundleRef": "blob://sites/" + on + "/v1/",
		"ownerUserId": "v1:identity:user:" + world.owner, "accountId": world.account,
		"packageId": "v1:platform:package:" + world.pkg, "packageDeployableName": "meetings", "calls": true,
	})

	t.Run("the owner reads the site and its switch", func(t *testing.T) {
		site, err := surface.SiteAsOwner(ctx, on, world.owner)
		require.NoError(t, err)
		require.Equal(t, &server.CallsSite{ID: on, OwnerUserID: world.owner, AccountID: world.account, DeployableName: "meetings", Calls: true}, site,
			"ids bare and the switch and the account projected: siteById's shape has to carry calls, or every site reads as off")
	})

	// THE ACCOUNT ARM ADMITS A MEMBER OF THE SITE'S ORGANIZATION, so the row coming back
	// proves nothing about the stamp. The read the surfaces share compares the row's owner
	// with the stamp (readSiteAsOwner), so a forged owner who is a member reads as no site
	// there, and the handler's own comparison stays behind it.
	t.Run("a member of the site's organization is no owner of it", func(t *testing.T) {
		call, err := langparser.RenderCall("siteById", map[string]any{"siteId": on})
		require.NoError(t, err)
		result, err := eng.Execute(memql.ContextWithFreshRead(auth.ContextWithUserActor(ctx, world.member)), "query "+call)
		require.NoError(t, err)
		require.Len(t, memql.MaterializeRows(result), 1, "the account arm no longer admits a member; the comparison is then belt and braces")
		site, err := surface.SiteAsOwner(ctx, on, world.member)
		require.NoError(t, err)
		require.Nil(t, site, "a stamp naming a member of the site's account was taken for its owner")
	})

	t.Run("a stranger reads nothing", func(t *testing.T) {
		site, err := surface.SiteAsOwner(ctx, on, world.stranger)
		require.NoError(t, err)
		require.Nil(t, site)
	})

	t.Run("a site written before the switch existed is off", func(t *testing.T) {
		site, err := surface.SiteAsOwner(ctx, world.site, world.owner)
		require.NoError(t, err)
		require.NotNil(t, site)
		require.False(t, site.Calls)
	})
}
