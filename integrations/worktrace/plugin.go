package worktrace

import (
	"fmt"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/memql"
)

// init self-registers the workTrace integration as an always-on plug-in.
// Anchored from app/plugins_core.go (next to harnessRecall) so every
// node-type binary with a database exposes workTrace -- the trace
// assembler is product-agnostic and reads the work journal's run / step /
// observation stream straight from the graph.
//
// No BindPluginToPack: the harness pack is gone (work spine A1), and this
// is an ordinary always-on integration now.
//
// Returns (nil, nil) to opt out cleanly when the binary has no DB handle
// (the trace builtin then resolves to "no handler" rather than failing
// startup), mirroring harnessrecall.
//
// REFUSES TO CONSTRUCT WITHOUT AdmitSourceRow. The trace is a hand-rolled
// read, so the per-row gate is the whole of what decides who may read a
// run's history (integrations/CLAUDE.md), and "cannot tell" must never
// resolve to "everybody may".
func init() {
	memql.RegisterPlugin("workTrace", func(pctx memql.PluginContext) (memql.IntegrationProvider, error) {
		if pctx.BunDB == nil {
			// No database getter on this node-type binary; the trace
			// reader has nothing to read. Opt out cleanly.
			return nil, nil
		}
		if pctx.AdmitSourceRow == nil {
			return nil, fmt.Errorf("workTrace plug-in: no AdmitSourceRow in plugin context")
		}
		integ := New(pctx.Logger)
		integ.SetDBGetter(func() *bun.DB {
			return pctx.BunDB()
		})
		integ.SetRowAdmission(pctx.AdmitSourceRow)
		return integ, nil
	})
}
