//go:build agent

package app

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/automations"
	"github.com/znasllc-io/memql/component/language/parser"
)

func TestGoalPlanBindsOnlyDirectArguments(t *testing.T) {
	vars := map[string]any{"requestId": "reviewed-id", "requestId + suffix": "another-id"}
	for _, tc := range []struct {
		source string
		want   any
		known  bool
	}{
		{"args.requestId", "reviewed-id", true},
		{"args.missing", nil, false},
		{"args.requestId + suffix", nil, false},
		{"actor.requestId", nil, false},
		{"args.nested.requestId", nil, false},
	} {
		t.Run(tc.source, func(t *testing.T) {
			node, err := parser.ParseV1Expression(tc.source)
			require.NoError(t, err)
			for _, leaf := range []any{map[string]any{"$expr": tc.source}, &automations.ExprLeaf{Src: tc.source, Node: node}} {
				value, known := bindGoalValue(leaf, vars)
				require.Equal(t, tc.known, known)
				require.Equal(t, tc.want, value)
			}
		})
	}
	value, known := bindGoalValue("args.requestId", vars)
	require.True(t, known)
	require.Equal(t, "args.requestId", value, "a literal string remains a literal")
}
