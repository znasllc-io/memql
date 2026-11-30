package groups

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

// domainjoin_db_test.go -- JoinsOnArrival against real account rows (client
// approval design, step 4; Task E2).
//
// The stub in domainjoin_test.go answers the domain query from a map, so an
// unverified domain and a domain with joining off are both just absent there.
// Here they are rows that accountForDomainJoin's own filter refuses, which is
// the half of "answers what domain join would do" a stub cannot show.

// writeJoinAccount writes one client account, owned by the client's own person
// (an account needs an active owner), with its domain in the given state.
func writeJoinAccount(t *testing.T, eng *memql.MemQLEngine, id, domain, status, domainStatus string, joining bool) {
	t.Helper()
	ctx := SystemActorContext(context.Background())
	_, err := eng.Execute(ctx, `insert("v1:identity:user", id="client-owner", payload={"displayName":"Client owner", "primaryEmail":"client-owner@example.test", "role":"viewer", "active":true})`)
	require.NoError(t, err)
	q := fmt.Sprintf(`insert("v1:accounts:account", id=%s, payload={"name":%s, "ownerUserId":"client-owner", "status":%s, "domain":%s, "domainStatus":%s, "joinOnDomain":%t})`,
		langparser.QuoteString(id), langparser.QuoteString(id), langparser.QuoteString(status),
		langparser.QuoteString(domain), langparser.QuoteString(domainStatus), joining)
	_, err = eng.Execute(ctx, q)
	require.NoError(t, err, q)
}

func TestJoinsOnArrivalReadsTheAccountRowsTheJoinReads(t *testing.T) {
	eng, _ := connectionLocalEngine(t, "domain join on arrival")
	i := New(setupDBEngine{eng}, nil)
	seed := SystemActorContext(context.Background())

	for _, a := range []struct {
		id, domain, status, domainStatus string
		joining                          bool
		groupStatus                      string
	}{
		{"joins", "joins.test", StatusActive, "verified", true, StatusActive},
		{"unproven", "unproven.test", StatusActive, "unverified", false, StatusActive},
		{"closed", "closed.test", StatusActive, "verified", false, StatusActive},
		{"groupgone", "groupgone.test", StatusActive, "verified", true, StatusArchived},
		{"archived", "archived.test", StatusArchived, "verified", true, StatusActive},
	} {
		writeJoinAccount(t, eng, a.id, a.domain, a.status, a.domainStatus, a.joining)
		require.NoError(t, i.store.WriteGroup(seed, Group{ID: AccountGroupID(a.id), Name: a.id, Kind: KindAccount, AccountID: a.id, Status: a.groupStatus}))
	}

	for _, tc := range []struct{ email, want string }{
		{"person@joins.test", "joins"},
		{"person@unproven.test", ""},  // the domain is only a string somebody typed
		{"person@closed.test", ""},    // proven, but nobody asked for everyone on it
		{"person@groupgone.test", ""}, // the group would grant nothing
		{"person@archived.test", ""},  // an archived account takes nobody
		{"person@nowhere.test", ""},   // no account names the domain
	} {
		got, err := i.JoinsOnArrival(context.Background(), tc.email)
		require.NoError(t, err, tc.email)
		require.Equal(t, tc.want, got, tc.email)

		joined, err := i.ApplyDomainJoin(seed, "u-"+tc.email, tc.email, true)
		require.NoError(t, err, tc.email)
		if tc.want == "" {
			require.Empty(t, joined, "%s: the placement joined %q where the question said no account", tc.email, joined)
		} else {
			require.Equal(t, AccountGroupID(tc.want), joined, "%s: the placement and the question disagree", tc.email)
		}
	}
}

// THE QUESTION CROSSES REPLICAS. An operator switches joining off on one node
// (Accounts runs on the bff); the arrival is checked on another (the identity
// node). Each node holds its own result cache, evicted by a broadcast that two
// engines in one process do not share -- so this is the case where only a
// read the CALL SITE marks fresh can answer from the rows, and what is pinned
// is that the mark reaches the engine through JoinsOnArrival's store reads.
// app's arrivalPlaced is the call site that marks it (groups_placement_test.go).
func TestJoinsOnArrivalSeesAnotherReplicasChange(t *testing.T) {
	writerEngine, db := connectionLocalEngine(t, "domain join across replicas")
	// A second engine over the SAME connection reads the same connection-local
	// tables and keeps a cache of its own: two replicas sharing Postgres and
	// nothing else.
	readerEngine, err := memql.New(db)
	require.NoError(t, err)
	readerEngine.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, readerEngine.Init(memorynodes.DefaultRegistry()))

	writer := New(setupDBEngine{writerEngine}, nil)
	reader := New(setupDBEngine{readerEngine}, nil)
	seed := SystemActorContext(context.Background())
	writeJoinAccount(t, writerEngine, "acme", "acme.test", StatusActive, "verified", true)
	require.NoError(t, writer.store.WriteGroup(seed, Group{ID: AccountGroupID("acme"), Name: "acme", Kind: KindAccount, AccountID: "acme", Status: StatusActive}))

	// The reader answers once WITHOUT the mark, which is what leaves a cached
	// answer on that node for the fresh read below to ignore.
	got, err := reader.JoinsOnArrival(context.Background(), "person@acme.test")
	require.NoError(t, err)
	require.Equal(t, "acme", got)

	writeJoinAccount(t, writerEngine, "acme", "acme.test", StatusActive, "verified", false)

	fresh := memql.ContextWithFreshRead(context.Background())
	got, err = reader.JoinsOnArrival(fresh, "person@acme.test")
	require.NoError(t, err)
	require.Empty(t, got, "the other replica switched joining off; a fresh read on this one must see it")
}
