package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database"
	"github.com/znasllc-io/memql/component/database/dbtest"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/identity/verifier"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/secret"
	"github.com/znasllc-io/memql/component/server"
	"github.com/znasllc-io/memql/core/dslfs"
	"github.com/znasllc-io/memql/dsl"
	"github.com/znasllc-io/memql/integrations/calls"
)

// transport_site_owner_db_test.go -- the three public surfaces on a deployable whose owner
// is somebody its account does not count (Task B9, row 22 of the client approval build).
// Nothing changes a row's owner, so a site in a client account can name a primary person
// the account removed or never placed, and the client boundary refuses that person the
// site's own row. Each surface reads the site as the owner the edge stamped before it
// trusts the stamp, so unmarked every shopper form, access code and call on such a
// deployable would answer as if there were no site (readSiteAsOwner).
//
// The cast: dev, a primary developer in no client account, who owns the site; dev2, another
// primary developer in no client account; acme, a client account owned by clientOwner, a
// viewer; devIn, a primary developer acme placed as a Developer, who owns a second site
// there; member, a viewer acme placed as a Member. WITH NO BUILD TAG, for
// access_surface_db_test.go's reason. Postgres-gated.

// siteReadCounter is an engine as readSiteAsOwner asks it, counting how often the engine's
// own read of a site's account was made.
type siteReadCounter struct {
	exec     server.MemQLExecutor
	accounts interface {
		RecordedAccountOfRow(ctx context.Context, concept, id string) (string, bool, error)
	}
	reads *atomic.Int32
}

func (c siteReadCounter) Execute(ctx context.Context, query string) (any, error) {
	return c.exec.Execute(ctx, query)
}

func (c siteReadCounter) RecordedAccountOfRow(ctx context.Context, concept, rowID string) (string, bool, error) {
	if concept == siteConcept {
		c.reads.Add(1)
	}
	return c.accounts.RecordedAccountOfRow(ctx, concept, rowID)
}

// ownerBoundaryCast is one test's people, account and sites.
type ownerBoundaryCast struct {
	dev, dev2, devIn, clientOwner, member, acme string
	site, inSite, pkg                           string
}

func newOwnerBoundaryCast(w *accessWorld) ownerBoundaryCast {
	w.t.Helper()
	s := w.suffix
	c := ownerBoundaryCast{
		dev: "ob-dev-" + s, dev2: "ob-dev2-" + s, devIn: "ob-dev-in-" + s, clientOwner: "ob-client-owner-" + s,
		member: "ob-member-" + s, acme: "acme-" + s, site: "ob-site-" + s, inSite: "ob-in-site-" + s, pkg: "ob-pkg-" + s,
	}
	w.principal(c.dev, auth.RoleDeveloper)
	w.principal(c.dev2, auth.RoleDeveloper)
	w.principal(c.devIn, auth.RoleDeveloper)
	w.principal(c.clientOwner, auth.Role("viewer"))
	w.principal(c.member, auth.Role("viewer"))
	dbtest.SeedClientAccount(w.t, w.rig.db.DB, c.acme, "Acme", c.clientOwner, "app:email", "app:pipelines", "app:deployables")
	c.place(w, c.devIn, auth.AccountDeveloper)
	c.place(w, c.member, auth.AccountMember)
	w.insert("v1:platform:package", c.pkg, map[string]any{
		"name": c.pkg, "sourceKind": "repo", "status": "active", "ownerUserId": c.dev, "accountId": c.acme,
		"dslDomains": []string{accessE2EDomain},
	})
	for site, owner := range map[string]string{c.site: c.dev, c.inSite: c.devIn} {
		w.insert("v1:platform:site", site, map[string]any{
			"hostname": site + ".example.test", "kind": "spa", "status": "live", "bundleRef": "blob://sites/" + site + "/v1/",
			"ownerUserId": "v1:identity:user:" + owner, "accountId": c.acme,
			"packageId": "v1:platform:package:" + c.pkg, "packageDeployableName": accessE2EDeployable,
			"shopperForms": true, "calls": true,
		})
	}
	return c
}

// place gives user a place in acme at role, approved by its owner, written straight into
// the table as dbtest.SeedClientAccount writes the owner's: only account access
// management may write a membership that carries a role, and this package has none to
// call.
func (c ownerBoundaryCast) place(w *accessWorld, user string, role auth.AccountRole) {
	w.t.Helper()
	placed, err := json.Marshal(map[string]any{
		"groupId": "v1:identity:group:acct-" + c.acme, "userId": "v1:identity:user:" + user,
		"accountId": "v1:accounts:account:" + c.acme, "ownerUserId": "", "origin": "added", "status": "active",
		"organizationRole": string(role), "addedBy": c.clientOwner, "clientApprovedBy": c.clientOwner,
	})
	require.NoError(w.t, err)
	placeID := "v1:identity:groupMembership:acct-" + c.acme + "-" + user
	_, err = w.rig.db.ExecContext(context.Background(), `INSERT INTO "MemoryNodes" (id,"createdAt","createdBy",concept,type,schema,payload,provenance) VALUES (?,?,'test-fixture',?,'object','{}',?,'{"kind":"system","name":"test-fixture"}')`,
		placeID, time.Now().UTC().Truncate(time.Microsecond), "v1:identity:groupMembership", string(placed))
	require.NoError(w.t, err)
	w.rows = append(w.rows, placeID)
}

// TestTheSurfacesStillFindASiteWhoseOwnerIsNotInTheAccount: each surface's read, given the
// site and its owner, finds the site; given the site and somebody else, a primary person
// the account counts, one it does not, or a client's own member, finds none. On a site
// whose account admits its member to the row, a stamp naming that member finds none
// either, because the stamp is a pointer and the row's owner has to equal it. For a site
// whose owner the account counts, the plain read answers and the engine's read of the
// site's account is never made.
func TestTheSurfacesStillFindASiteWhoseOwnerIsNotInTheAccount(t *testing.T) {
	rig := bootAccessSurface(t)
	w := newAccessWorld(t, rig)
	c := newOwnerBoundaryCast(w)
	ctx := context.Background()
	reads := &atomic.Int32{}

	shopper := func(site, owner string) map[string]any {
		t.Helper()
		// The read ShopperSite makes (transport_shopper_surface.go, which is bff-tagged and
		// so not compiled on this lane): no decoration of the borrowed context.
		row, _, err := readSiteAsOwner(ctx, siteReadCounter{engineSiteReads{rig.eng}, rig.eng, reads}, site, owner, nil)
		require.NoError(t, err)
		return row
	}
	access := func(site, owner string) *server.AccessSite {
		t.Helper()
		found, err := newAccessStore(siteReadCounter{&AccessEngineAdapter{Engine: rig.eng}, rig.eng, reads}).SiteAsOwner(ctx, site, owner)
		require.NoError(t, err)
		return found
	}
	callsSite := func(site, owner string) *server.CallsSite {
		t.Helper()
		found, err := (&callsSurface{engine: siteReadCounter{&callsEngineAdapter{engine: rig.eng}, rig.eng, reads}}).SiteAsOwner(ctx, site, owner)
		require.NoError(t, err)
		return found
	}

	t.Run("the site and its owner", func(t *testing.T) {
		reads.Store(0)
		row := shopper(c.site, c.dev)
		require.NotNil(t, row, "the shopper surface found no site")
		require.Equal(t, c.acme, memql.BareShortId(row["accountId"].(string)))
		got := access(c.site, c.dev)
		require.NotNil(t, got, "the access surface found no site")
		require.Equal(t, c.dev, got.OwnerUserID)
		require.Equal(t, []string{accessE2EDomain}, got.PackageDomains, "the package was not read under the marked borrow")
		found := callsSite(c.site, c.dev)
		require.NotNil(t, found, "the calls surface found no site")
		require.Equal(t, c.acme, found.AccountID)
		require.EqualValues(t, 3, reads.Load(), "each surface reads the site's account once, after its plain read came back empty")
	})

	t.Run("the site and somebody else", func(t *testing.T) {
		for name, other := range map[string]string{
			"a primary person the account counts": c.devIn, "a primary person it does not": c.dev2, "a client's member": c.member,
		} {
			require.Nil(t, shopper(c.site, other), "the shopper surface took a stamp naming %s", name)
			require.Nil(t, access(c.site, other), "the access surface took a stamp naming %s", name)
			require.Nil(t, callsSite(c.site, other), "the calls surface took a stamp naming %s", name)
		}
		// A ROW FOUND IS NOT YET THE STAMPED PERSON'S. The tier's account arm admits a
		// member of a site's account to the row, under the plain borrow as under a marked
		// one, so the owner is compared: on the world's own site, in an account its member
		// reads through, a stamp naming that member is no site.
		call, err := langparser.RenderCall("siteById", map[string]any{"siteId": w.site})
		require.NoError(t, err)
		result, err := rig.eng.Execute(memql.ContextWithFreshRead(auth.ContextWithUserActor(ctx, w.member)), "query "+call)
		require.NoError(t, err)
		require.Len(t, memql.MaterializeRows(result), 1, "the account no longer admits its member to the site; the owner comparison is then untested")
		require.Nil(t, shopper(w.site, w.member), "the shopper surface took a stamp naming a member of the site's account")
		require.Nil(t, access(w.site, w.member), "the access surface took a stamp naming a member of the site's account")
		require.Nil(t, callsSite(w.site, w.member), "the calls surface took a stamp naming a member of the site's account")
	})

	t.Run("a site whose owner the account counts", func(t *testing.T) {
		reads.Store(0)
		require.NotNil(t, shopper(c.inSite, c.devIn))
		require.NotNil(t, access(c.inSite, c.devIn))
		require.NotNil(t, callsSite(c.inSite, c.devIn))
		require.Zero(t, reads.Load(), "the plain read answered, and the site's account was read anyway")
	})
}

// shopperBoundaryDomain is a throwaway DSL domain with one construct a declared shopper form
// reaches: a row of the site owner's, recorded in the account the form acts in.
const shopperBoundaryDomain = "siteownere2e"

func shopperBoundaryTree() fstest.MapFS {
	concepts := `/// A note a shopper leaves on a storefront: the merchant's row, in the site's account.
@rowAuthz(owner="ownerUserId")
@belongsTo(account)
concept shopperNote {
  ownerUserId  string
  siteId       string
  note         string
  accountId    string
}
`
	mutations := `/// Record a shopper's note as the merchant.
@actor
mutation shopperNote shopperNoteRecord {
  args {
    submissionId string!
    siteId       string!
    note         string!
  }
  insert {
    accept { note }
    stamp {
      id:          args.submissionId
      siteId:      args.siteId
      ownerUserId: actor.userId
    }
  }
}
`
	return fstest.MapFS{
		dslfs.ManifestFile: {Data: []byte(dslfs.Manifest{Language: langparser.LanguageVersion, Edition: langparser.Edition}.Render())},
		"concepts.memql":   {Data: []byte(concepts)},
		"mutations.memql":  {Data: []byte(mutations)},
	}
}

// The form is declared once per process: the registry refuses a duplicate and has no way
// to take one back, and a pack name nothing else uses keeps it out of every other test.
var shopperBoundaryForm sync.Once

// shopperBoundarySites is the shopper surface's reader as the bff wires it, over the read
// under test: readSiteAsOwner, then the fields the handler decides on.
type shopperBoundarySites struct{ eng *memql.MemQLEngine }

func (s shopperBoundarySites) ShopperSite(ctx context.Context, siteID, owner string) (*server.ShopperSite, error) {
	row, _, err := readSiteAsOwner(ctx, engineSiteReads{engine: s.eng}, siteID, owner, nil)
	if err != nil || row == nil {
		return nil, err
	}
	on, _ := row["shopperForms"].(bool)
	return &server.ShopperSite{ID: siteID, ShopperForms: on, AccountID: accessBareField(row, "accountId")}, nil
}

// TestAShopperFormAnAccessCodeAndACallWorkOnASiteWhoseOwnerIsNotInTheAccount: end to end
// through component/server's three handlers on that site. A declared shopper form writes
// its row; an access code the account's own owner minted unlocks a session and a gated call
// runs; a call is started with a key. Each wrote its rows in acme, naming dev.
func TestAShopperFormAnAccessCodeAndACallWorkOnASiteWhoseOwnerIsNotInTheAccount(t *testing.T) {
	dsl.RegisterTree(shopperBoundaryDomain, shopperBoundaryTree())
	t.Cleanup(func() { dsl.UnregisterTree(shopperBoundaryDomain) })
	shopperBoundaryForm.Do(func() {
		memql.RegisterShopperForm(memql.ShopperForm{
			Pack: shopperBoundaryDomain, Name: "note", Construct: "shopperNoteRecord",
			Fields:     []memql.ShopperField{{Name: "note", Required: true, MaxLength: 200}},
			RedirectOK: "/thanks", RedirectError: "/sorry",
		})
	})
	rig := bootAccessSurface(t)
	t.Setenv(secret.EnvMasterKey, strings.Repeat("6c", 32))
	w := newAccessWorld(t, rig)
	c := newOwnerBoundaryCast(w)
	ctx := context.Background()
	was := rig.eng.AccountStampingEnabled()
	rig.eng.SetAccountStampingEnabled(true)
	t.Cleanup(func() { rig.eng.SetAccountStampingEnabled(was) })
	t.Cleanup(func() {
		_, _ = rig.db.NewDelete().TableExpr(`"MemoryNodes"`).
			Where("payload->>'siteId' IN (?)", bun.In([]string{c.site, "v1:platform:site:" + c.site})).Exec(context.Background())
	})
	// The parts a person needs to mint, held by the account's own group, so the account's
	// owner, a viewer of the cluster, mints as the client's people do.
	grants, members := auth.InstalledGrantSource(), auth.InstalledMembershipSource()
	rig.eng.InstallGrantResolution()
	t.Cleanup(func() { auth.SetGrantSource(grants); auth.SetMembershipSource(members) })
	for _, part := range []string{"app:deployables/access", "app:deployables/calls"} {
		grantID := auth.GrantRowID(auth.SubjectKindGroup, "acct-"+c.acme, auth.VerbExecute, part)
		w.mutate(accessSeedContext(), "writeGrant", map[string]any{
			"grantId": grantID, "subjectKind": auth.SubjectKindGroup, "subjectId": "acct-" + c.acme,
			"verb": auth.VerbExecute, "resourceType": part, "effect": auth.GrantAllow, "grantedBy": "access-surface-seeder",
		})
		w.rows = append(w.rows, "v1:rbac:grant:"+grantID)
	}
	clientOwner := accessPersonContext(c.clientOwner, auth.Role("viewer"))
	owner := "v1:identity:user:" + c.dev
	newest := func(concept, field, value string) map[string]any {
		t.Helper()
		var nodes []memorynodes.MemoryNode
		require.NoError(t, rig.db.NewSelect().Model(&nodes).Where("concept = ?", concept).
			Where("payload->>? IN (?)", field, bun.In([]string{value, siteConcept + ":" + value})).
			Order("createdAt DESC").Limit(1).Scan(ctx))
		require.Len(t, nodes, 1, "no %s was stored", concept)
		var payload map[string]any
		require.NoError(t, json.Unmarshal(nodes[0].Payload, &payload))
		return payload
	}
	inAcme := func(what string, row map[string]any) {
		t.Helper()
		require.Equal(t, c.acme, memql.BareShortId(asString(row["accountId"])), "the %s is not recorded in the site's account", what)
		require.Equal(t, c.dev, memql.BareShortId(asString(row["ownerUserId"])), "the %s does not name the site's owner", what)
	}

	t.Run("a shopper's form", func(t *testing.T) {
		handler := server.NewShopperHandler(&ShopperEngineAdapter{Engine: rig.eng}, shopperBoundarySites{rig.eng}, slog.New(slog.DiscardHandler))
		form := url.Values{"note": {"Lovely boots"}}
		req := httptest.NewRequest(http.MethodPost, memql.ShopperFormPathPrefix+shopperBoundaryDomain+"/note", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set(memql.ShopperSiteHeader, c.site)
		req.Header.Set(memql.ShopperOwnerHeader, owner)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		require.Equal(t, http.StatusSeeOther, rec.Code)
		require.Equal(t, "/thanks", rec.Header().Get("Location"), "the form was refused")
		inAcme("shopper's note", newest("v1:"+shopperBoundaryDomain+":shopperNote", "siteId", c.site))
	})

	t.Run("an access code", func(t *testing.T) {
		code := builtinAs(t, rig.eng, clientOwner, "siteAccessCodeCreate", map[string]any{
			"siteId": c.site, "label": "Reviewers", "gate": "dashboard",
			"expiresAt": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		})["code"].(string)
		body, err := json.Marshal(map[string]string{"code": code})
		require.NoError(t, err)
		rec := w.send(http.MethodPost, "/access/unlock", string(body), "", c.site, owner)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		token := accessE2EToken(t, rec)
		inAcme("access session", newest("v1:platform:siteAccessSession", "siteId", c.site))

		session := w.send(http.MethodGet, "/access/session", "", token, c.site, owner)
		require.Equal(t, http.StatusOK, session.Code, session.Body.String())
		noteID := "ob-note-" + w.suffix
		call, err := json.Marshal(map[string]any{"call": "accessBriefRecord", "args": map[string]any{"noteId": noteID, "note": "Seen"}})
		require.NoError(t, err)
		rec = w.send(http.MethodPost, "/access/call", string(call), token, c.site, owner)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var nodes []memorynodes.MemoryNode
		require.NoError(t, rig.db.NewSelect().Model(&nodes).Where("concept = ?", accessE2EConcept).
			Where("id = ?", accessE2EConcept+":"+noteID).Order("createdAt DESC").Limit(1).Scan(ctx))
		require.Len(t, nodes, 1, "the gated call wrote no row")
		var brief map[string]any
		require.NoError(t, json.Unmarshal(nodes[0].Payload, &brief))
		require.Equal(t, c.dev, memql.BareShortId(asString(brief["ownerUserId"])), "the gated call did not run as the site's owner")
	})

	t.Run("a call", func(t *testing.T) {
		wipe := func() {
			_, _ = rig.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept = ?", "v1:calls:mediaServer").Exec(ctx)
			_, _ = rig.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept = ?", "v1:platform:globalSecret").
				Where("payload->>'name' IN (?)", bun.In([]string{calls.SecretMediaBootstrap, calls.SecretMediaWebhook, calls.SecretKeyPepper})).Exec(ctx)
			_, _ = rig.db.NewDelete().TableExpr("calls_capacity_holds").
				Where("site_id IN (?)", bun.In([]string{c.site, "v1:platform:site:" + c.site})).Exec(ctx)
		}
		wipe()
		t.Cleanup(wipe)
		gates, err := database.NewGatePool(dbtest.DSN(), 0)
		require.NoError(t, err)
		t.Cleanup(func() { _ = gates.Close() })
		integration := calls.New(calls.Deps{
			Engine: callsEdgeEngine{rig.eng}, GateDB: func() *sql.DB { return gates },
			ResolveSystemSecret: rig.eng.ResolveSystemSecret, Logger: slog.New(slog.DiscardHandler),
			// The capacity ledger every opening is decided against (integrations/calls
			// capacity_open.go): a start with no ledger database decides nothing.
			BunDB: func() *bun.DB { return rig.db },
			NewMediaBackend: func(calls.MediaServer, calls.MediaCredential) (calls.MediaBackend, error) {
				return callsEdgeMedia{}, nil
			},
		})
		require.NoError(t, rig.eng.RegisterIntegration(integration))
		_, err = integration.Bootstrap(ctx, calls.MediaConfig{
			Provider: "docker-local", APIURL: "http://m1.media.example.test:7880", PublicURL: "wss://m1.media.example.test",
			Seats: 50, APIKey: "APIboundarykey", APISecret: strings.Repeat("k", 40),
			WebhookKey: "APIboundaryhook", WebhookSecret: strings.Repeat("w", 40),
		})
		require.NoError(t, err)
		a := &App{mux: http.NewServeMux(), engine: rig.eng, Logger: slog.New(slog.DiscardHandler), identityVerifier: &verifier.Verifier{}}
		a.mountCallsSurface()
		surface := a.identityHTTPMiddleware()(a.mux)
		post := func(path, body, cookie string) *httptest.ResponseRecorder {
			t.Helper()
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(memql.CallsStampSiteHeader, c.site)
			req.Header.Set(memql.CallsStampOwnerHeader, owner)
			if cookie != "" {
				req.AddCookie(&http.Cookie{Name: server.CallsCookieName, Value: cookie})
			}
			rec := httptest.NewRecorder()
			surface.ServeHTTP(rec, req)
			return rec
		}

		key := builtinAs(t, rig.eng, clientOwner, "callsTestKeyCreate", map[string]any{"siteId": c.site, "label": "Front desk"})["key"].(string)
		inAcme("calls key", newest("v1:calls:key", "siteId", c.site))
		rec := post("/calls/unlock", `{"key":"`+key+`"}`, "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		cookie := ""
		for _, set := range rec.Result().Cookies() {
			if set.Name == server.CallsCookieName {
				cookie = set.Value
			}
		}
		require.NotEmpty(t, cookie, "the unlock set no session cookie")
		rec = post("/calls/start", `{"name":"Host",`+callsEdgeConfirm+`}`, cookie)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), `"outcome":"admit"`)
		inAcme("calls session", newest("v1:calls:session", "siteId", c.site))
		inAcme("call's room", newest("v1:calls:room", "siteId", c.site))
	})
}

// builtinAs is an act through the engine's dispatch under the given person.
func builtinAs(t *testing.T, eng *memql.MemQLEngine, ctx context.Context, name string, args map[string]any) map[string]any {
	t.Helper()
	call, err := langparser.RenderCall(name, args)
	require.NoError(t, err)
	result, err := eng.Execute(ctx, "builtin "+call)
	require.NoError(t, err, "builtin %s", name)
	rows := memql.MaterializeRows(result)
	require.Len(t, rows, 1, "builtin %s", name)
	return rows[0]
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}
