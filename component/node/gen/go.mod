// The `wire` tier (memql#3240, design D3 in docs/internal/ops/ci-design.md).
//
// L0: zero dependencies on anything else in this repository. See
// component/grpc/gen/go.mod for the tier's rationale.
module github.com/znasllc-io/memql/component/node/gen

go 1.26.8

toolchain go1.27.4

require (
	google.golang.org/grpc v1.85.0
	google.golang.org/protobuf v1.36.12
)

require (
	golang.org/x/net v0.63.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20261202194610-22e8acf14972 // indirect
)
