package accounts

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/memql"
)

func TestAccountExportUsesCurrentConsentForKnownIDsAndDownloads(t *testing.T) {
	f := newExportFixture(t)
	account := f.account(t, "aex-consent", "Client fixture")
	id := f.prepare(t, account, false)["id"].(string)
	args := map[string]any{"exportId": id}
	ctx := person(exportPerson)
	access := true
	f.x.inv.accountAccess = func(_ context.Context, target, part string) bool {
		return access && target == account && part == "export"
	}
	_, err := f.x.handleStatus(ctx, args, 0)
	require.NoError(t, err)
	access = false
	_, err = f.x.handleStatus(ctx, args, 0)
	require.EqualError(t, err, notFound(id).Error())
	_, err = f.x.handleStart(ctx, args, 0)
	require.Error(t, err)
	_, ok, err := f.x.ResolveExportForDownload(ctx, id)
	require.NoError(t, err)
	require.False(t, ok)
	row, _ := f.row(t, id)
	_, err = f.x.OpenExport(ctx, row, 0, -1)
	require.ErrorIs(t, err, errAccountAccess)
	_, err = f.x.handleCancel(ctx, args, 0)
	require.EqualError(t, err, notFound(id).Error())
	_, err = f.x.handleRemove(ctx, args, 0)
	require.EqualError(t, err, notFound(id).Error())
	_, err = f.x.handleList(ctx, map[string]any{"accountId": account}, 0)
	require.ErrorIs(t, err, errAccountAccess)
	_, err = f.x.inv.handleInventory(ctx, map[string]any{"accountId": account}, 0)
	require.ErrorIs(t, err, errAccountAccess)
}

type noticeRecipientFixture struct {
	originRecorder
	account string
}

func (f *noticeRecipientFixture) ClientExportOwnerEmail(_ context.Context, account string) (string, error) {
	f.account = account
	return "fixture@example.invalid", nil
}

func TestClientExportNoticeResolvesOnlyItsOwnOwner(t *testing.T) {
	f := &noticeRecipientFixture{}
	got, err := exportNoticeRecipients(f)(context.Background(), "v1:accounts:account:notice-fixture")
	require.NoError(t, err)
	require.Equal(t, []string{"fixture@example.invalid"}, got)
	require.Equal(t, "notice-fixture", f.account)
	stamped, plain := f.sent()
	require.Empty(t, stamped)
	require.Empty(t, plain)
	_, err = exportNoticeRecipients(f)(context.Background(), "self")
	require.NoError(t, err)
	stamped, _ = f.sent()
	require.Equal(t, []string{ownersRead}, stamped)
}

func TestPrimaryArchiveChecksHistoricalPrivateVersionsAndRequester(t *testing.T) {
	f := newRunFixture(t)
	f.schema(t)
	f.user(t, "u-op", "Primary owner", "owner")
	f.put(t, accountConcept, canonicalPrefix+primaryAccount, 1, "system", map[string]any{"name": "Primary"}, nil)
	id := fileConcept + ":primary-private-history"
	put := func(owner string, at int) {
		f.put(t, fileConcept, id, at, owner, map[string]any{"accountId": "self", "ownerUserId": owner, "name": "version of " + owner}, nil)
	}
	put("private-client-member", 2)
	put("u-op", 3)
	x := f.export(primaryAccount, false)
	_, err := f.run(t, x, "")
	require.ErrorIs(t, err, errAccountAccess)
	require.Empty(t, f.store.committed)
	require.False(t, primaryArchiveReadable(person("u-op"), x), "old self archives have no proof of what the snapshot contained")
	x.Report = []byte(`{"verifiedPrimaryScope": true}`)
	require.True(t, primaryArchiveReadable(person("u-op"), x))
	require.False(t, primaryArchiveReadable(person("different-staff"), x))
}

func TestPrimaryBulkBrowseAndMoveRespectPrivateOwnership(t *testing.T) {
	e, db := moveEngine(t)
	f := newMvFixture(t, db)
	owner := mvPerson(f.owner)
	id := fileConcept + ":primary-sensitive-" + f.s
	f.raw(t, db, fileConcept, id, 1, map[string]any{"accountId": "self", "ownerUserId": "private-client-member", "name": "Private fixture"})
	args := map[string]any{"accountId": "self", "concept": fileConcept, "search": id}
	rows := mvMust(t, owner, e, "accountRows", args)
	require.Empty(t, mvIDs(rows))
	r, err := e.MoveAccountRows(owner, db, memql.MoveRequest{Rows: []memql.AccountRowRef{{Concept: fileConcept, ID: id}}, To: f.a, By: f.owner})
	require.NoError(t, err)
	require.Len(t, r.Refused, 1)
	require.Equal(t, "not_found", r.Refused[0].Reason)
	_, err = mvCall(owner, e, "accountInventory", map[string]any{"accountId": "self"})
	require.ErrorContains(t, err, "account_access_refused")
}
