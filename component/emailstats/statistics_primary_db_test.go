package emailstats

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/statsperiod"
)

// statistics_primary_db_test.go -- what a primary person's email statistics
// count since client approval (allowedAccounts says why): the facts older
// than organization attribution, the primary account and the client accounts
// that admitted them, and nothing of a client that did not, an orphaned
// account's facts among them. Everybody the client boundary does not judge
// reads as before.
//
// Each kind of fact is sent under a campaign of its own and in a number of its
// own, so a read's campaigns say which kinds it counted and its total says
// that it counted nothing else.

// sentKind is one kind of fact, and whether the read under test counts it.
type sentKind struct {
	name, account, campaign string
	sent                    int
	counted                 bool
}

// campaignIDs is the campaigns a payload lists.
func campaignIDs(p map[string]any) map[string]bool {
	out := map[string]bool{}
	rows, _ := p["campaigns"].([]any)
	for _, row := range rows {
		if m, ok := row.(map[string]any); ok {
			if id, ok := m["id"].(string); ok {
				out[id] = true
			}
		}
	}
	return out
}

// accountRows is the organizations a payload lists, each with its sends, in
// the order listed.
func accountRows(p map[string]any) string {
	rows, _ := p["accounts"].([]any)
	parts := make([]string, 0, len(rows))
	for _, row := range rows {
		m, _ := row.(map[string]any)
		id, _ := m["id"].(string)
		sent, _ := m["sent"].(float64)
		parts = append(parts, fmt.Sprintf("%s=%g", id, sent))
	}
	return strings.Join(parts, "; ")
}

// A PRIMARY PERSON, THROUGH THE ENGINE'S OWN GRANT. A developer placed in one
// client account reads, naming nothing, the facts of no organization, the
// primary account's and that client's, and not a client that never placed them
// nor an account whose row is gone. Asked of the handler with the engine as the
// GrantResolver, so the grant is the one ResolveAccessGrant answers
// (PrimaryStaff, and the primary account and the client in AccountIDs). A
// client's own member and the cluster acting for itself are the controls: the
// boundary does not judge them, and they read what they read before client
// approval.
func TestAPrimaryPersonReadsTheUnattributedFactsAndTheAccountsTheyAreIn(t *testing.T) {
	eng, db := statsEngine(t)
	f := newStatsFixture(t)
	in, out, orphan, own := f.id("client-in"), f.id("client-out"), f.id("orphan"), f.id("member-org")
	developer, member := f.id("developer"), f.id("member")
	// placeStaffIn also stores the developer's role: a bare context is judged by
	// it. The second client account has an owner and the Email app and places
	// nobody from the primary side. The orphan has facts and no account row.
	placeStaffIn(t, in, developer, auth.RoleDeveloper)
	dbtest.SeedClientAccount(t, db.DB, out, "Statistics organization", out+"-owner", "app:email")
	joinOrganization(t, eng, own, member)
	kinds := []sentKind{
		{"the facts of no organization", "", f.id("camp-none"), 7, true},
		{"the primary account's facts", primaryAccount, f.id("camp-self"), 11, true},
		{"a client account that placed them", in, f.id("camp-in"), 3, true},
		{"a client account that did not", out, f.id("camp-out"), 17, false},
		{"an orphaned account's facts", orphan, f.id("camp-orphan"), 5, false},
		{"a client's own member's organization", own, f.id("camp-member"), 13, false},
	}
	for _, k := range kinds {
		f.times(k.sent, kindSent, day("2041-06-12"), statFact{account: k.account, campaign: k.campaign})
	}

	i := NewIntegration(eng, func() *bun.DB { return f.db }, quietLogger())
	i.now = func() time.Time { return statsNow }
	got := call(t, i, callerCtx(developer, auth.RoleDeveloper), map[string]any{"period": "7d"})
	listed := campaignIDs(got)
	for _, k := range kinds {
		t.Run(k.name, func(t *testing.T) {
			if listed[k.campaign] != k.counted {
				t.Errorf("the developer's read lists %s's campaign: %v, want %v (campaigns %v)", k.name, listed[k.campaign], k.counted, listedCampaigns(listed))
			}
		})
	}
	if sent := totalSent(got); sent != 21.0 {
		t.Errorf("the developer's read: %v sent, want 21: no organization's 7, the primary account's 11 and their client's 3, and nothing else", sent)
	}
	// Two organizations are in scope, so each has a row; the facts of no
	// organization are no organization's row.
	if rows := accountRows(got); rows != primaryAccount+"=11; "+in+"=3" {
		t.Errorf("the developer's organizations: %s, want the primary account and their client, and no row for the facts of no organization", rows)
	}
	// Naming organizations names no facts of no organization.
	if sent := totalSent(call(t, i, callerCtx(developer, auth.RoleDeveloper), map[string]any{"accountIds": []any{in, out, orphan}, "period": "7d"})); sent != 3.0 {
		t.Errorf("the developer naming their client, another and the orphan: %v sent, want their client's 3", sent)
	}

	// THE CONTROLS. A client's own member reads their organization alone, never
	// the facts of no organization; the cluster acting for itself reads every
	// organization's and those facts, the orphan's included.
	if sent := totalSent(call(t, i, callerCtx(member, auth.RoleWriter), map[string]any{"period": "7d"})); sent != 13.0 {
		t.Errorf("a client's member: %v sent, want their organization's 13", sent)
	}
	cluster := auth.ContextWithAccess(context.Background(), auth.SystemActor("email-statistics-test"))
	if sent := totalSent(call(t, i, cluster, map[string]any{"period": "7d"})); sent != 56.0 {
		t.Errorf("the cluster acting for itself: %v sent, want all 56", sent)
	}
}

// THE RULE'S EDGES, over grants written out: whether organizations were named,
// whether the boundary judges the reader, whether their grant names the
// primary account, how the facts of no organization are authorized, and when a
// read lists its organizations.
func TestAPrimaryPersonsUnattributedFactsFollowTheirGrant(t *testing.T) {
	f := newStatsFixture(t)
	client, other := f.id("client"), f.id("other")
	f.times(7, kindSent, day("2041-06-12"), statFact{campaign: f.id("camp-none")})
	f.times(11, kindSent, day("2041-06-12"), statFact{account: primaryAccount, campaign: f.id("camp-self")})
	f.times(3, kindSent, day("2041-06-12"), statFact{account: client, campaign: f.id("camp-client")})
	f.times(17, kindSent, day("2041-06-12"), statFact{account: other, campaign: f.id("camp-other")})
	judged := memql.AccessGrant{PrimaryStaff: true, AccountIDs: []string{primaryAccount, client}}

	for _, tc := range []struct {
		name      string
		grant     memql.AccessGrant
		requested []string
		want      string
	}{
		{"a primary person naming nothing", judged, nil, "21"},
		{"a primary person sending an empty list", judged, []string{}, "21"},
		{"a primary person in the primary account alone", memql.AccessGrant{PrimaryStaff: true, AccountIDs: []string{primaryAccount}}, nil, "18"},
		{"a primary person naming the primary account", judged, []string{primaryAccount}, "11"},
		{"a primary person naming their client and another", judged, []string{client, other}, "3"},
		// A primary person whose stored role could not be read: the engine gives
		// them nothing, or the one account their work is marked for, and never
		// the primary account.
		{"a primary person whose role could not be read", memql.AccessGrant{PrimaryStaff: true}, nil, "null"},
		{"a primary person whose role could not be read, in marked work", memql.AccessGrant{PrimaryStaff: true, AccountIDs: []string{client}}, nil, "3"},
		// Somebody the boundary does not judge whose grant names the primary
		// account reads it, as before, and nothing older.
		{"a person the boundary does not judge", memql.AccessGrant{AccountIDs: []string{primaryAccount, client}}, nil, "14"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := num(f.read(tc.grant, tc.requested, statsperiod.Last7Days).Totals.Sent); got != tc.want {
				t.Errorf("%s: %s sent, want %s", tc.name, got, tc.want)
			}
		})
	}
	t.Run("a blank list names nothing for a primary person either", func(t *testing.T) {
		wantNothing(t, "a primary person naming a blank", f.read(judged, []string{""}, statsperiod.Last7Days))
	})

	// The facts of no organization are asked about as no organization: a
	// denial of that answer takes them away and leaves the organizations, and
	// a failure to resolve it fails the read rather than answering without them.
	t.Run("they are authorized as no organization", func(t *testing.T) {
		g := &selectiveStatisticsGrants{fakeGrants: fakeGrants{judged}, denied: map[string]bool{"/" + auth.ResourceData: true}}
		s, err := readStatistics(context.Background(), f.db, judged, nil, statsperiod.Last7Days, statsNow, g, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := num(s.Totals.Sent); got != "14" {
			t.Errorf("no organization's data denied: %s sent, want the primary account's 11 and the client's 3", got)
		}
		ctx, failures := auth.ContextWithReadFailures(context.Background())
		if _, err := readStatistics(ctx, f.db, judged, nil, statsperiod.Last7Days, statsNow, failsOnNoOrganization{fakeGrants{judged}}, failures); err == nil || !strings.Contains(err.Error(), "authorization could not be resolved") {
			t.Errorf("a failure to authorize the facts of no organization answered %v, want the read refused", err)
		}
	})

	// One organization and the facts of no organization are one organization:
	// no row is listed, as for anybody who reads one organization.
	t.Run("they never make a read list its organizations", func(t *testing.T) {
		alone := f.read(memql.AccessGrant{PrimaryStaff: true, AccountIDs: []string{primaryAccount}}, nil, statsperiod.Last7Days)
		if len(alone.Accounts) != 0 {
			t.Errorf("the primary account and the facts of no organization: rows %s, want none", figuresLine(alone.Accounts))
		}
		both := f.read(judged, nil, statsperiod.Last7Days)
		if line := figuresLine(both.Accounts); line != strings.Join([]string{
			primaryAccount + " sent=11 uniqueOpens=0 uniqueClicks=0 openRate=0 clickRate=0",
			client + " sent=3 uniqueOpens=0 uniqueClicks=0 openRate=0 clickRate=0",
		}, "; ") {
			t.Errorf("the primary account and a client: rows %s, want those two and no row for the facts of no organization", line)
		}
	})
}

// failsOnNoOrganization admits every question and notes a failed read only
// when it is asked about no organization.
type failsOnNoOrganization struct{ fakeGrants }

func (g failsOnNoOrganization) OrganizationCapable(ctx context.Context, account, verb, resource string) bool {
	if account == unattributedAccount {
		auth.NoteReadFailure(ctx, errors.New("the evidence about no organization is unavailable"))
	}
	return true
}

// listedCampaigns is a set's members in order, for a failure message.
func listedCampaigns(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
