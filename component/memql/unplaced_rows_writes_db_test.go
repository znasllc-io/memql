package memql

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// The rule for rows with no account on the WRITE path (client approval design,
// step 3; Task D3 of the plan for steps 2 to 4). unplaced_rows.go holds the
// rule and its row half; unplaced_rows_write.go asks that row half of the
// stored row before a write changes it. A leftover, a row of a ruled kind that
// records no account and whose newest version the assignment job has judged,
// is changed only by the person it names as its owner, by the primary owner
// and by the cluster acting for itself.
//
// THE CAST (unplacedWritesCast). hierarchyFixture's people: primary-owner, the
// cluster owner, whom the primary account "self" names, so he is the primary
// owner; and the client's member, among others. Beside them own2, a second
// owner-role person in no account, whom the folder tier's cluster-owner arm
// admits to every folder, and dev, a developer in no account. Account
// recording is on, and the job has finished a pass of folders, notes and
// attachments at vt, an hour ago. A row planted at vt - 1h is OLD, one the job
// has judged; at vt + 1m it is FRESH, one the job has not judged yet.

// unplacedWritesCast is the cast above, and vt.
func unplacedWritesCast(t *testing.T) (*MemQLEngine, time.Time) {
	t.Helper()
	e, _, _ := hierarchyFixture(t)
	seedAccountOwnedBy(t, e, "primary-owner", auth.RoleOwner, "self", "Primary")
	seedPrincipal(t, e, "own2", auth.RoleOwner)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	e.SetAccountStampingEnabled(true)
	t.Cleanup(func() { e.SetAccountStampingEnabled(false) })
	vt := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	for _, concept := range []string{"v1:library:folder", "v1:notes:note", "v1:common:attachment"} {
		seedVerifiedThrough(t, e, concept, vt)
	}
	require.NoError(t, e.refreshUnplacedRowState(context.Background(), e.database()))
	require.Equal(t, "primary-owner", e.unplacedRows.Load().primaryOwner, "fixture: the primary account names primary-owner")
	return e, vt
}

// unplacedWriteFolder plants a folder member owns, recording no account, whose
// only version was written at `at`. The owner is stored canonical, as the
// engine stores an outgoing relationship.
func unplacedWriteFolder(t *testing.T, e *MemQLEngine, id string, at time.Time) {
	t.Helper()
	seedRowAt(t, e, "v1:library:folder", id, "ownerUserId", userRef("member"), "", at, map[string]any{"name": id, "archived": false})
}

// unplacedWriteAttachment plants an attachment member uploaded, recording no
// account, whose only version was written at `at`. Its kind declares no tier,
// so it names no owner the rule could admit: uploadedBy is a record of who
// sent the file, not an owner field.
func unplacedWriteAttachment(t *testing.T, e *MemQLEngine, id string, at time.Time) {
	t.Helper()
	seedRowAt(t, e, "v1:common:attachment", id, "", "", "", at, map[string]any{
		"fileName": id + ".txt", "fileSize": 12, "blobUrl": "https://example.blob.core.windows.net/spaces/" + id,
		"mimeType": "text/plain", "status": "ready", "uploadedBy": "member",
	})
}

// unplacedWriteAttachmentEdit is a raw write over a stored attachment, the
// surface its kind has: no mutation is bound to it.
func unplacedWriteAttachmentEdit(t *testing.T, id, status string) string {
	return rawInsertOf(t, "v1:common:attachment", id, map[string]any{"status": status})
}

// unplacedWriteNewest is the newest stored version of a row, with its own
// time, as the authority read returns it.
func unplacedWriteNewest(t *testing.T, e *MemQLEngine, concept, id string) memorynodes.MemoryNode {
	t.Helper()
	row, found, err := authorityRow(context.Background(), e.database(), concept, id)
	require.NoError(t, err)
	require.True(t, found, "%s %s is not stored", concept, id)
	return row
}

// requireUnplacedWriteLeftNoVersion fails when a refused write left a version
// after before, the row's newest version when the write began.
func requireUnplacedWriteLeftNoVersion(t *testing.T, e *MemQLEngine, before memorynodes.MemoryNode, why string) {
	t.Helper()
	after := unplacedWriteNewest(t, e, before.Concept, before.ID)
	require.True(t, after.CreatedAt.Equal(before.CreatedAt), "%s: a version was written at %s", why, after.CreatedAt)
	require.JSONEq(t, string(before.Payload), string(after.Payload), why)
}

// unplacedWriteOperatorContext is a stream the operator credential admitted:
// the owner-role actor `cluster:operator`, which names no person and carries no
// Synthetic flag (the interceptor stamps claims, and FallbackFromClaims builds
// the actor from them), on all three surfaces a write reads.
func unplacedWriteOperatorContext() context.Context {
	claims := map[string]any{"sub": "cluster:operator", "role": string(auth.RoleOwner)}
	ctx := auth.ContextWithClaims(context.Background(), claims)
	ctx = auth.ContextWithToken(ctx, auth.BuildTokenInfo(claims))
	return auth.ContextWithAccess(ctx, &auth.AccessContext{UserId: "cluster:operator", Role: auth.RoleOwner})
}

func TestALeftoverIsChangedOnlyByItsOwnerThePrimaryOwnerOrTheCluster(t *testing.T) {
	e, vt := unplacedWritesCast(t)
	old := vt.Add(-time.Hour)
	const folder = "v1:library:folder"
	own2 := func() context.Context { return ownSession(t, e, "own2", auth.RoleOwner) }
	dev := func() context.Context { return ownSession(t, e, "dev", auth.RoleDeveloper) }

	// Refused, each on a leftover of its own, and nothing is written. want nil
	// is a refusal the folder's own tier gives first: the developer is neither
	// the owner nor a cluster owner, and the rule is asked after the tier.
	for i, tc := range []struct {
		name string
		ctx  func() context.Context
		want error
	}{
		{"own2, whom the cluster-owner escape admits to every folder", own2, ErrUnplacedRowRefused},
		{"own2's server, stamped internal origin", func() context.Context { return auth.ContextWithInternalOrigin(own2()) }, ErrUnplacedRowRefused},
		{"server work in own2's name, stamped internal origin", func() context.Context { return auth.ContextWithInternalOrigin(borrowedRequest(e, "own2")) }, ErrUnplacedRowRefused},
		{"a developer", dev, nil},
		{"a developer's server, stamped internal origin", func() context.Context { return auth.ContextWithInternalOrigin(dev()) }, ErrUnplacedRowRefused},
	} {
		id := fmt.Sprintf("folder-refused-%d", i)
		unplacedWriteFolder(t, e, id, old)
		before := unplacedWriteNewest(t, e, folder, id)
		err := writeOn(e, tc.ctx(), renameFolderCall(id, "Renamed by "+tc.name))
		if tc.want != nil {
			require.ErrorIs(t, err, tc.want, "%s changed a leftover", tc.name)
		} else {
			require.Error(t, err, "%s changed a leftover", tc.name)
		}
		requireUnplacedWriteLeftNoVersion(t, e, before, tc.name)
	}

	// Taking a leftover or placing it is a change too, judged on the row as it
	// is stored and not on the row the write would make. Judged after the merge,
	// own2 would be its owner, or the row would record an account, and either
	// would pass the very rule the write is changing.
	unplacedWriteFolder(t, e, "folder-taken", old)
	before := unplacedWriteNewest(t, e, folder, "folder-taken")
	require.ErrorIs(t, writeOn(e, own2(), rawInsertOf(t, folder, "folder-taken", map[string]any{"ownerUserId": "own2", "name": "Mine now"})),
		ErrUnplacedRowRefused, "own2 took a leftover by naming himself its owner")
	require.ErrorIs(t, writeOn(e, own2(), rawInsertOf(t, folder, "folder-taken", map[string]any{"accountId": "self", "name": "Placed"})),
		ErrUnplacedRowRefused, "own2 placed a leftover by naming an account")
	requireUnplacedWriteLeftNoVersion(t, e, before, "a leftover own2 tried to take or place")

	// Accepted, each on a leftover of its own.
	for i, tc := range []struct {
		name string
		ctx  func() context.Context
	}{
		{"member, its owner, in her own session", func() context.Context { return ownSession(t, e, "member", auth.Role("viewer")) }},
		{"server work in member's name, stamped internal origin", func() context.Context { return auth.ContextWithInternalOrigin(borrowedRequest(e, "member")) }},
		{"primary-owner, the primary owner, in his own session", func() context.Context { return ownSession(t, e, "primary-owner", auth.RoleOwner) }},
		{"server work in the primary owner's name, stamped internal origin", func() context.Context {
			return auth.ContextWithInternalOrigin(borrowedRequest(e, "primary-owner"))
		}},
		{"a system actor", func() context.Context { return auth.ContextWithSystemActor(context.Background(), "unplaced-writes") }},
		{"the cluster's own synthetic actor", groupSeedCtx},
		{"the operator credential", unplacedWriteOperatorContext},
	} {
		id := fmt.Sprintf("folder-accepted-%d", i)
		unplacedWriteFolder(t, e, id, old)
		require.NoError(t, writeOn(e, tc.ctx(), renameFolderCall(id, "Renamed")), "%s was refused a leftover", tc.name)
		require.Equal(t, "Renamed", storedVersionOf(t, e, folder, id)["name"], tc.name)
	}
}

func TestARowTheJobHasNotJudgedIsWrittenAsBefore(t *testing.T) {
	e, vt := unplacedWritesCast(t)
	old, fresh := vt.Add(-time.Hour), vt.Add(time.Minute)
	const folder = "v1:library:folder"
	own2 := func() context.Context { return ownSession(t, e, "own2", auth.RoleOwner) }

	// A folder written after the job's last look may still be assigned, so
	// it is written as on main: the cluster-owner escape admits own2.
	unplacedWriteFolder(t, e, "folder-fresh", fresh)
	require.NoError(t, writeOn(e, own2(), renameFolderCall("folder-fresh", "Renamed by own2")))
	require.Equal(t, "Renamed by own2", storedVersionOf(t, e, folder, "folder-fresh")["name"])
	unplacedWriteAttachment(t, e, "attachment-fresh", fresh)
	require.NoError(t, writeOn(e, ownSession(t, e, "dev", auth.RoleDeveloper), unplacedWriteAttachmentEdit(t, "attachment-fresh", "error")))
	require.Equal(t, "error", storedVersionOf(t, e, "v1:common:attachment", "attachment-fresh")["status"])

	// A row that records an account is no leftover, however old.
	seedRowAt(t, e, folder, "folder-self", "ownerUserId", userRef("member"), "self", old, map[string]any{"name": "folder-self", "archived": false})
	require.NoError(t, writeOn(e, own2(), renameFolderCall("folder-self", "Renamed by own2")))
	require.Equal(t, "Renamed by own2", storedVersionOf(t, e, folder, "folder-self")["name"])

	// A node held by the stamping switch applies no rule.
	unplacedWriteFolder(t, e, "folder-held", old)
	e.SetAccountStampingEnabled(false)
	require.NoError(t, writeOn(e, own2(), renameFolderCall("folder-held", "Renamed on a held node")))
	e.SetAccountStampingEnabled(true)

	// Nor does a kind whose first pass has not finished.
	unplacedWriteFolder(t, e, "folder-before-the-pass", old)
	seedVerifiedThrough(t, e, folder, time.Time{})
	require.NoError(t, e.refreshUnplacedRowState(context.Background(), e.database()))
	require.NoError(t, writeOn(e, own2(), renameFolderCall("folder-before-the-pass", "Renamed before the pass")))
}

func TestACreateIsNotJudged(t *testing.T) {
	e, _ := unplacedWritesCast(t)
	own2 := func() context.Context { return ownSession(t, e, "own2", auth.RoleOwner) }

	// A new row has no version the job could have judged.
	require.NoError(t, writeOn(e, own2(), `mutation createLibraryFolder(folderId: "folder-new", name: "New")`))
	require.Equal(t, "New", storedVersionOf(t, e, "v1:library:folder", "folder-new")["name"])
	// Nor on a kind with no owner for the rule to admit.
	require.NoError(t, writeOn(e, own2(), rawInsertOf(t, "v1:common:attachment", "attachment-new", map[string]any{
		"fileName": "new.txt", "blobUrl": "https://example.blob.core.windows.net/spaces/attachment-new", "mimeType": "text/plain",
		"status": "processing", "uploadedBy": "own2",
	})))
	require.Equal(t, "processing", storedVersionOf(t, e, "v1:common:attachment", "attachment-new")["status"])
}

func TestAnUndeclaredLeftoverIsRefusedToEverybodyButThePrimaryOwnerAndTheCluster(t *testing.T) {
	e, vt := unplacedWritesCast(t)
	old, fresh := vt.Add(-time.Hour), vt.Add(time.Minute)
	const attachment = "v1:common:attachment"
	people := []struct {
		name string
		ctx  func() context.Context
	}{
		{"member, who uploaded it", func() context.Context { return ownSession(t, e, "member", auth.Role("viewer")) }},
		{"own2", func() context.Context { return ownSession(t, e, "own2", auth.RoleOwner) }},
		{"own2's server, stamped internal origin", func() context.Context {
			return auth.ContextWithInternalOrigin(ownSession(t, e, "own2", auth.RoleOwner))
		}},
		{"a developer", func() context.Context { return ownSession(t, e, "dev", auth.RoleDeveloper) }},
	}

	// The kind declares no tier, so nothing but the rule decides its writes.
	for i, tc := range people {
		id := fmt.Sprintf("attachment-refused-%d", i)
		unplacedWriteAttachment(t, e, id, old)
		before := unplacedWriteNewest(t, e, attachment, id)
		require.ErrorIs(t, writeOn(e, tc.ctx(), unplacedWriteAttachmentEdit(t, id, "error")), ErrUnplacedRowRefused, "%s changed a leftover", tc.name)
		requireUnplacedWriteLeftNoVersion(t, e, before, tc.name)
	}
	for i, tc := range []struct {
		name string
		ctx  func() context.Context
	}{
		{"primary-owner, the primary owner", func() context.Context { return ownSession(t, e, "primary-owner", auth.RoleOwner) }},
		{"server work in the primary owner's name", func() context.Context { return borrowedRequest(e, "primary-owner") }},
		{"a system actor", func() context.Context { return auth.ContextWithSystemActor(context.Background(), "unplaced-writes") }},
		{"the cluster's own synthetic actor", groupSeedCtx},
	} {
		id := fmt.Sprintf("attachment-accepted-%d", i)
		unplacedWriteAttachment(t, e, id, old)
		require.NoError(t, writeOn(e, tc.ctx(), unplacedWriteAttachmentEdit(t, id, "error")), "%s was refused a leftover", tc.name)
		require.Equal(t, "error", storedVersionOf(t, e, attachment, id)["status"], tc.name)
	}

	// A fresh one is written by everybody, as on main.
	for i, tc := range people {
		id := fmt.Sprintf("attachment-fresh-%d", i)
		unplacedWriteAttachment(t, e, id, fresh)
		require.NoError(t, writeOn(e, tc.ctx(), unplacedWriteAttachmentEdit(t, id, "error")), "%s was refused a row the job has not judged", tc.name)
	}
}

// TestTheWriteAndTheReadAgree is Review Focus 3's "a read and a write agree".
// For each actor of the rule's read test, over a leftover and a fresh row of a
// kind with an owner arm (a folder) and of one without (an attachment), a write
// onto the row is accepted exactly when a read shows it.
//
// The read is the row gate of every read (admitRowAuthzNode, through
// gateAdmitsStored), asked of the row as the authority read returns it, with
// its own createdAt, apart from the write's own read. Since Task D2 that gate
// asks the rule's row half (unplacedRowAllowed) after the kind's tier, so it is
// the whole of what a read of the row decides. A write that judged the row by
// any other time than its newest version's would disagree on one of the two
// ages.
func TestTheWriteAndTheReadAgree(t *testing.T) {
	e, vt := unplacedWritesCast(t)
	rows := []struct {
		kind  string
		at    time.Time
		plant func(t *testing.T, e *MemQLEngine, id string, at time.Time)
		edit  func(id string) string
	}{
		{"v1:library:folder", vt.Add(-time.Hour), unplacedWriteFolder, func(id string) string { return renameFolderCall(id, "Renamed") }},
		{"v1:library:folder", vt.Add(time.Minute), unplacedWriteFolder, func(id string) string { return renameFolderCall(id, "Renamed") }},
		{"v1:common:attachment", vt.Add(-time.Hour), unplacedWriteAttachment, func(id string) string { return unplacedWriteAttachmentEdit(t, id, "error") }},
		{"v1:common:attachment", vt.Add(time.Minute), unplacedWriteAttachment, func(id string) string { return unplacedWriteAttachmentEdit(t, id, "error") }},
	}
	actors := []struct {
		name string
		ctx  func() context.Context
	}{
		{"member", func() context.Context { return ownSession(t, e, "member", auth.Role("viewer")) }},
		{"primary-owner", func() context.Context { return ownSession(t, e, "primary-owner", auth.RoleOwner) }},
		{"the cluster's own synthetic actor", groupSeedCtx},
		{"a system actor", func() context.Context { return auth.ContextWithSystemActor(context.Background(), "unplaced-writes") }},
		{"own2", func() context.Context { return ownSession(t, e, "own2", auth.RoleOwner) }},
		{"a developer", func() context.Context { return ownSession(t, e, "dev", auth.RoleDeveloper) }},
	}
	refusedSomewhere, acceptedSomewhere := false, false
	for a, actor := range actors {
		for r, row := range rows {
			id := fmt.Sprintf("agree-%d-%d", a, r)
			row.plant(t, e, id, row.at)
			read := gateAdmitsStored(t, e, actor.ctx(), row.kind, id)
			err := writeOn(e, actor.ctx(), row.edit(id))
			require.Equal(t, read, err == nil, "%s on %s written at %s: the read admits it %v, the write answered %v", actor.name, row.kind, row.at, read, err)
			refusedSomewhere = refusedSomewhere || !read
			acceptedSomewhere = acceptedSomewhere || read
		}
	}
	require.True(t, refusedSomewhere && acceptedSomewhere, "fixture: the cases compare no refusal with no acceptance")

	// ONE REQUEST, ONE STATE. A request decides on the snapshot it first took
	// (unplacedRequest), so a write made in the request that read the row
	// answers as that read did, though the job moved on in between. A request
	// that begins after the node read the later pass judges by it.
	unplacedWriteFolder(t, e, "folder-one-request", vt.Add(time.Minute))
	request := ownSession(t, e, "own2", auth.RoleOwner)
	require.True(t, gateAdmitsStored(t, e, request, "v1:library:folder", "folder-one-request"), "own2 reads a row the job has not judged")
	// A later pass that has judged the row: the rule cuts at the pass's time
	// less the job's late-commit slack (unplacedCut), so the pass is placed a
	// minute past the row plus that slack.
	seedVerifiedThrough(t, e, "v1:library:folder", vt.Add(2*time.Minute+assignmentLateCommitSlack))
	require.NoError(t, e.refreshUnplacedRowState(context.Background(), e.database()))
	require.ErrorIs(t, writeOn(e, ownSession(t, e, "own2", auth.RoleOwner), renameFolderCall("folder-one-request", "Renamed in the next request")),
		ErrUnplacedRowRefused, "a request that began after the later pass was read")
	require.NoError(t, writeOn(e, request, renameFolderCall("folder-one-request", "Renamed in the request that read it")),
		"the write of one request decided on a later state than its read")
}

// TestAnotherReplicaRefusesALeftoverWriteAfterItsRefresh is the decision on two
// replicas over one database. Each judges a write by its own copy of the job's
// progress, as it judges a read. A copy that is older cuts fewer rows, never
// more, so a replica that has not read the pass yet writes as the cluster did
// before it, and refuses once it has.
func TestAnotherReplicaRefusesALeftoverWriteAfterItsRefresh(t *testing.T) {
	a, b := unplacedReplicas(t)
	ctx := context.Background()
	seedPrincipal(t, a, "primary-owner", auth.RoleOwner)
	seedPrincipal(t, a, "own2", auth.RoleOwner)
	seedPrincipal(t, a, "member", auth.Role("viewer"))
	seedAccountOwnedBy(t, a, "primary-owner", auth.RoleOwner, "self", "Primary")
	vt := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	seedVerifiedThrough(t, a, "v1:library:folder", vt)
	require.NoError(t, a.refreshUnplacedRowState(ctx, a.database()))
	for _, id := range []string{"folder-on-a", "folder-on-b", "folder-on-b-after"} {
		unplacedWriteFolder(t, a, id, vt.Add(-time.Hour))
	}

	require.ErrorIs(t, writeOn(a, ownSession(t, a, "own2", auth.RoleOwner), renameFolderCall("folder-on-a", "Renamed on A")), ErrUnplacedRowRefused,
		"A has read the pass")
	require.NoError(t, writeOn(b, ownSession(t, b, "own2", auth.RoleOwner), renameFolderCall("folder-on-b", "Renamed on B")),
		"B has not read the pass, and writes as the cluster did before it")
	require.NoError(t, b.refreshUnplacedRowState(ctx, b.database()))
	require.ErrorIs(t, writeOn(b, ownSession(t, b, "own2", auth.RoleOwner), renameFolderCall("folder-on-b-after", "Renamed on B after")), ErrUnplacedRowRefused,
		"B refuses once it has read the pass")
	require.NoError(t, writeOn(b, ownSession(t, b, "member", auth.Role("viewer")), renameFolderCall("folder-on-b-after", "Renamed by its owner on B")))
}
