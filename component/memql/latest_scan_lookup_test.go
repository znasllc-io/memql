package memql

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"
)

// latestScanKeysSQL renders the keys query latestScanKeys builds for expr.
// Building a bun query opens no connection, so no database is needed.
func latestScanKeysSQL(t *testing.T, expr ExpressionNode, asOf *time.Time) string {
	t.Helper()
	e := &MemQLEngine{db: bun.NewDB(sql.OpenDB(pgdriver.NewConnector()), pgdialect.New())}
	keys := e.latestScanKeys(context.Background(), expr, asOf)
	if keys == nil {
		return ""
	}
	return keys.String()
}

// WHICH TERMS MAY NARROW THE ENUMERATION. Only a required equality or membership
// on a payload field a lookup index serves for the concept, with
// a value that is SET -- a lookup finds the versions carrying a value, and an
// unset field is carried by every version written before it was set, so the
// versions "lacking" a value are history, not matches.
//
// AND ONLY THOSE TERMS ARE READ IN IT, of the finest grain served
// (latestLookupKeys): an unindexed equality beside a lookup field is decided on
// the latest version, and the coarse run owner yields to the run's goal. The
// db-gated TestWorkRunReadsDoNotScanTheOwnersHistory measures what each saves.
func TestLatestScanKeysLookUpOnlyMandatorySetTermsOnALookupField(t *testing.T) {
	recipient := irConceptEq("v1:campaigns:recipient")
	digest := irPayloadCmp("emailDigest", OpEq, "d1")
	audience := irPayloadCmp("audienceId", OpEq, "v1:campaigns:audience:a")
	run := irConceptEq("v1:work:run")
	owner := irPayloadCmp("ownerUserId", OpEq, "v1:identity:user:owner")
	goal := irPayloadCmp("goalId", OpEq, "v1:work:goal:target")
	and := func(l, r ExpressionNode) ExpressionNode { return &LogicalExpression{Op: LogicalAnd, Left: l, Right: r} }
	or := func(l, r ExpressionNode) ExpressionNode { return &LogicalExpression{Op: LogicalOr, Left: l, Right: r} }

	for name, tc := range map[string]struct {
		expr   ExpressionNode
		want   []string
		absent []string
	}{
		"a lookup field":                   {and(recipient, digest), []string{`((payload->>'emailDigest') = 'd1')`}, nil},
		"an Azure provider receipt":        {and(irConceptEq("v1:email:sendOperation"), irPayloadCmp("providerMessageId", OpEq, "message-id")), []string{`((payload->>'providerMessageId') = 'message-id')`}, nil},
		"beside an unindexed equality":     {and(and(recipient, audience), digest), []string{`((payload->>'emailDigest') = 'd1')`}, []string{`(payload->>'audienceId')`}},
		"a coarse field beside a fine one": {and(and(run, owner), goal), []string{`((payload->>'goalId') = 'v1:work:goal:target')`}, []string{`(payload->>'ownerUserId')`}},
		"a coarse field alone":             {and(and(run, owner), irPayloadCmp("status", OpEq, "running")), []string{`((payload->>'ownerUserId') = 'v1:identity:user:owner')`}, []string{`(payload->>'status')`}},
		"a whitespace value is a value":    {and(recipient, irPayloadCmp("emailDigest", OpEq, " ")), []string{`((payload->>'emailDigest') = ' ')`}, nil},
		"under a disjunction":              {and(recipient, or(digest, audience)), nil, nil},
		"under a negation":                 {and(recipient, irNot(digest)), nil, nil},
		"an inequality":                    {and(recipient, irPayloadCmp("emailDigest", OpNe, "d1")), nil, nil},
		"the empty string is unset":        {and(recipient, irPayloadCmp("emailDigest", OpEq, "")), nil, nil},
		"nil is unset":                     {and(recipient, irPayloadCmp("emailDigest", OpEq, nil)), nil, nil},
		"one member":                       {and(recipient, irPayloadCmp("emailDigest", OpIn, []any{"d1"})), []string{`((payload->>'emailDigest') = 'd1')`}, nil},
		"multiple members":                 {and(recipient, irPayloadCmp("emailDigest", OpIn, []any{"d1", "d2"})), []string{`((payload->>'emailDigest') IN ('d1', 'd2'))`}, nil},
		"string slice members":             {and(recipient, irPayloadCmp("emailDigest", OpIn, []string{"d1", "d2"})), []string{`((payload->>'emailDigest') IN ('d1', 'd2'))`}, nil},
		"members under a disjunction":      {and(recipient, or(irPayloadCmp("emailDigest", OpIn, []any{"d1"}), audience)), nil, nil},
		"members under a negation":         {and(recipient, irNot(irPayloadCmp("emailDigest", OpIn, []any{"d1"}))), nil, nil},
		"excluded members":                 {and(recipient, irPayloadCmp("emailDigest", OpOut, []any{"d1"})), nil, nil},
		"unset among members":              {and(recipient, irPayloadCmp("emailDigest", OpIn, []any{"d1", ""})), nil, nil},
		"nil among members":                {and(recipient, irPayloadCmp("emailDigest", OpIn, []any{"d1", nil})), nil, nil},
		"mixed member types":               {and(recipient, irPayloadCmp("emailDigest", OpIn, []any{"d1", 5})), nil, nil},
		"no members":                       {and(recipient, irPayloadCmp("emailDigest", OpIn, []any{})), nil, nil},
		"a number":                         {and(recipient, irPayloadCmp("emailDigest", OpEq, 5)), nil, nil},
		"a nested path":                    {and(recipient, irPayloadCmp("profile.emailDigest", OpEq, "d1")), nil, nil},
		"no lookup index for the field":    {and(recipient, audience), nil, nil},
		"no lookup index for the concept":  {and(irConceptEq("v1:campaigns:audience"), digest), nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			keys := latestScanKeysSQL(t, tc.expr, nil)
			require.NotEmpty(t, keys, "a concept-bound read still enumerates its latest keys")
			if tc.want == nil {
				require.NotContains(t, keys, "payload", "history enumeration must not read historical JSON values without a lookup index")
				return
			}
			for _, term := range tc.want {
				require.Contains(t, keys, term)
			}
			for _, term := range tc.absent {
				require.NotContains(t, keys, term, "a term the lookup reads but no index serves reads every version's payload")
			}
		})
	}
	require.Empty(t, latestScanKeysSQL(t, digest, nil), "without a mandatory concept there is nothing to enumerate")
}

// A TRAIT AT A TOP-LEVEL AND POSITION REQUIRES WHAT ITS BODY REQUIRES. The DSL
// spells `status == "open"` as the trait isOpen(row) (TestNoInlineTraitablePredicates),
// so the reference is expanded for the enumeration: its body's terms count as the
// read's own, and a partial lookup index whose equality the trait supplies serves
// the read (the calls capacity read). A reference under OR or NOT
// is not required, and an unknown one adds nothing.
func TestLatestScanKeysReadTheTermsATopLevelTraitRequires(t *testing.T) {
	specs := newSpecRegistry()
	require.NoError(t, specs.add(&Spec{Name: "isOpen", Kind: SpecKindRow, Expr: irPayloadCmp("status", OpEq, "open")}))
	e := &MemQLEngine{db: bun.NewDB(sql.OpenDB(pgdriver.NewConnector()), pgdialect.New()), specs: specs}
	keysOf := func(expr ExpressionNode) string {
		t.Helper()
		keys := e.latestScanKeys(context.Background(), expr, nil)
		require.NotNil(t, keys, "a concept-bound read still enumerates its latest keys")
		return keys.String()
	}
	room := irConceptEq("v1:calls:room")
	server := irPayloadCmp("mediaServerId", OpEq, "v1:calls:mediaServer:m1")
	open := &SpecReferenceExpression{Name: "isOpen"}
	and := func(l, r ExpressionNode) ExpressionNode { return &LogicalExpression{Op: LogicalAnd, Left: l, Right: r} }
	or := func(l, r ExpressionNode) ExpressionNode { return &LogicalExpression{Op: LogicalOr, Left: l, Right: r} }
	partial := `(payload->>'status') = 'open'`

	require.Contains(t, keysOf(and(and(room, server), open)), partial,
		"a trait at a top-level AND position did not supply the partial index's equality")
	require.NotContains(t, keysOf(and(and(room, server), or(open, irPayloadCmp("locked", OpEq, true)))), partial,
		"a trait under a disjunction was taken as required")
	require.NotContains(t, keysOf(and(and(room, server), irNot(open))), partial, "a trait under a negation was taken as required")
	require.NotContains(t, keysOf(and(and(room, server), &SpecReferenceExpression{Name: "isNothing"})), partial,
		"an unknown spec added a term")
	// Without the trait the read is served by the index of every version, as before.
	unexpanded := keysOf(and(room, server))
	require.Contains(t, unexpanded, `(payload->>'mediaServerId') = 'v1:calls:mediaServer:m1'`)
	require.NotContains(t, unexpanded, partial)
}

// The lookup answers asOf the way the concept-wide collapse did: the ids
// carrying the value at or before asOf, each at its latest version at or
// before asOf.
func TestLatestScanKeysLookupHonoursAsOf(t *testing.T) {
	asOf := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	keys := latestScanKeysSQL(t, &LogicalExpression{Op: LogicalAnd, Left: irConceptEq("v1:campaigns:recipient"), Right: irPayloadCmp("emailDigest", OpEq, "d1")}, &asOf)
	require.Contains(t, keys, `(payload->>'emailDigest') = 'd1'`)
	require.Equal(t, 2, strings.Count(keys, `"createdAt" <= `), "both the lookup and the latest-version probe stop at asOf: %s", keys)
}
