package app

import (
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/server"
)

// sessionAccountsFor is the engine as the HTTP routes' session account source,
// or nil interface when this node has no engine (a typed nil would pass the
// handlers' nil check and fail on first use).
func sessionAccountsFor(engine *memql.MemQLEngine) server.HTTPSessionAccounts {
	if engine == nil {
		return nil
	}
	return engine
}
