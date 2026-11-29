package memql

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// WHAT PINS A READ TO ONE ROW (latest_scan_point.go), without a database. A
// read that is wrongly pinned loses every other row its filter admits, so each
// shape that must not pin is here beside the ones that do. The db-gated
// TestOnlyAMandatoryIdEqualityPinsARead holds the same rule to the rows a read
// returns.
func TestLatestPointIDIsOnlyAMandatoryEqualityOnTheId(t *testing.T) {
	const concept = "v1:platform:missingCapability"
	const one, two = concept + ":one", concept + ":two"
	id := func(op ComparisonOperator, value any) *ComparisonExpression {
		return &ComparisonExpression{Field: FieldReference{Raw: "id", Parts: []string{"id"}}, Operator: op, Value: value}
	}
	and := func(l, r ExpressionNode) ExpressionNode { return &LogicalExpression{Op: LogicalAnd, Left: l, Right: r} }
	or := func(l, r ExpressionNode) ExpressionNode { return &LogicalExpression{Op: LogicalOr, Left: l, Right: r} }
	bound := irConceptEq(concept)
	concatenated := id(OpEq, "one")
	concatenated.TextConcat = &textConcatOperand{}
	// A spec whose body names an id: the body's id is not the read's own.
	specs := func(name string) ExpressionNode {
		if name == "pinnedElsewhere" {
			return id(OpEq, one)
		}
		return nil
	}

	for name, tc := range map[string]struct {
		expr ExpressionNode
		want string // "" when the read is not pinned
	}{
		"an equality on the full id":           {and(bound, id(OpEq, one)), one},
		"an equality on the bare id":           {and(bound, id(OpEq, "one")), one},
		"spaces around the concept and the id": {and(irConceptEq(" "+concept+" "), id(OpEq, " one ")), one},
		"the equality beside an inequality":    {and(and(bound, id(OpEq, one)), id(OpNe, two)), one},
		"the equality beside a payload term":   {and(and(bound, irPayloadCmp("status", OpEq, "open")), id(OpEq, one)), one},
		"the same equality twice":              {and(and(bound, id(OpEq, one)), id(OpEq, "one")), one},
		"two equalities naming different ids":  {and(and(bound, id(OpEq, one)), id(OpEq, two)), ""},
		"no mandatory concept":                 {id(OpEq, one), ""},
		"the concept under a disjunction":      {and(or(bound, irConceptEq("v1:todos:todo")), id(OpEq, one)), ""},
		"the equality under a disjunction":     {and(bound, or(id(OpEq, one), id(OpEq, two))), ""},
		"the equality negated":                 {and(bound, irNot(id(OpEq, one))), ""},
		"an inequality alone":                  {and(bound, id(OpNe, one)), ""},
		"a membership of one id":               {and(bound, id(OpIn, []any{one})), ""},
		"an id of another concept":             {and(bound, id(OpEq, "v1:todos:todo:one")), ""},
		"the id compared with another field":   {and(bound, id(OpEq, &FieldOperand{Field: FieldReference{Raw: "payload.parentId", Parts: []string{"payload", "parentId"}}})), ""},
		"the id inside a text concatenation":   {and(bound, concatenated), ""},
		"an id only a spec's body names":       {and(bound, &SpecReferenceExpression{Name: "pinnedElsewhere"}), ""},
		"an id a spec names beside the read's": {and(and(bound, &SpecReferenceExpression{Name: "pinnedElsewhere"}), id(OpEq, two)), two},
		"a concept and nothing about the id":   {and(bound, irPayloadCmp("status", OpEq, "open")), ""},
	} {
		t.Run(name, func(t *testing.T) {
			got, pinned := latestPointID(tc.expr, specs)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.want != "", pinned)
		})
	}
}

// The scan asks the function for the pinned id and the read's instant as
// values, never as text spliced into the statement.
func TestLatestPointScanCallsTheFunctionWithItsValues(t *testing.T) {
	const concept = "v1:platform:missingCapability"
	e := &MemQLEngine{}
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector()), pgdialect.New())
	pinned := func(short string) ExpressionNode {
		return &LogicalExpression{Op: LogicalAnd, Left: irConceptEq(concept),
			Right: &ComparisonExpression{Field: FieldReference{Raw: "id", Parts: []string{"id"}}, Operator: OpEq, Value: short}}
	}
	const columns = `SELECT "mn"."id", "mn"."createdAt", "mn"."createdBy", "mn"."concept", "mn"."type", "mn"."schema", "mn"."payload", "mn"."metadata", "mn"."provenance" FROM `
	var rows []memorynodes.MemoryNode

	latest := e.latestPointScan(db, &rows, pinned("one"), nil)
	require.NotNil(t, latest)
	require.Equal(t, columns+`public.memql_latest_node('v1:platform:missingCapability:one'::text, NULL::timestamptz) AS mn`, latest.String())

	asOf := time.Date(2026, 7, 1, 2, 0, 30, 0, time.FixedZone("west", -7*3600))
	at := e.latestPointScan(db, &rows, pinned("one"), &asOf)
	require.NotNil(t, at)
	require.Equal(t, columns+`public.memql_latest_node('v1:platform:missingCapability:one'::text, '2026-07-01 09:00:30+00:00'::timestamptz) AS mn`, at.String(),
		"the read's instant, in UTC")

	quoted := e.latestPointScan(db, &rows, pinned("it's"), nil)
	require.NotNil(t, quoted)
	require.Equal(t, columns+`public.memql_latest_node('v1:platform:missingCapability:it''s'::text, NULL::timestamptz) AS mn`, quoted.String(),
		"a quote in an id stays inside its literal")

	require.Nil(t, e.latestPointScan(db, &rows, irConceptEq(concept), nil), "a read that pins no row builds no scan here")
}
