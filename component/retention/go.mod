// Part of the memql module split (memql#3228). Carved out of the root module so
// the integrations module can depend on it without depending on the root:
// integrations/calls' transcript tests import this package so its native purge
// is registered, and a test import is a module requirement. Without this
// module, `GOWORK=off go mod tidy` in integrations resolves the import to the
// published root module from the proxy (scripts/ci/module-integrity.sh).
module github.com/znasllc-io/memql/component/retention

go 1.26.8

toolchain go1.27.4

require (
	github.com/stretchr/testify v1.12.1
	github.com/uptrace/bun v1.3.0
	github.com/uptrace/bun/dialect/pgdialect v1.3.0
	github.com/uptrace/bun/driver/pgdriver v1.3.0
	github.com/znasllc-io/memql/component/auth v0.0.0
	github.com/znasllc-io/memql/component/automations v0.0.0
	github.com/znasllc-io/memql/component/calls v0.0.0
	github.com/znasllc-io/memql/component/database v0.0.0
	github.com/znasllc-io/memql/component/memql v0.0.0
	github.com/znasllc-io/memql/component/metrics v0.0.0
	github.com/znasllc-io/memql/core v0.0.0
	github.com/znasllc-io/memql/integrations v0.0.0
)

require (
	github.com/Azure/azure-sdk-for-go/sdk/azcore v1.24.0 // indirect
	github.com/Azure/azure-sdk-for-go/sdk/internal v1.13.0 // indirect
	github.com/Azure/azure-sdk-for-go/sdk/storage/azblob v1.8.4 // indirect
	github.com/Azure/azure-sdk-for-go/sdk/storage/internal v0.1.0 // indirect
	github.com/anthropics/anthropic-sdk-go v1.84.0 // indirect
	github.com/apache/arrow-go/v18 v18.9.0 // indirect
	github.com/bahlo/generic-list-go v0.2.0 // indirect
	github.com/beorn7/perks v1.0.1 // indirect
	github.com/buger/jsonparser v1.6.1 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/coder/websocket v1.8.15 // indirect
	github.com/dgraph-io/ristretto v0.2.0 // indirect
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/goccy/go-json v0.12.0 // indirect
	github.com/golang-jwt/jwt/v5 v5.4.0 // indirect
	github.com/google/flatbuffers v25.12.19+incompatible // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/invopop/jsonschema v0.14.0 // indirect
	github.com/jinzhu/inflection v1.0.0 // indirect
	github.com/klauspost/compress v1.20.5 // indirect
	github.com/klauspost/cpuid/v2 v2.4.2 // indirect
	github.com/kljensen/snowball v0.10.0 // indirect
	github.com/lib/pq v1.12.3 // indirect
	github.com/munnerz/goautoneg v0.0.0-20191010083416-a7dc8b61c822 // indirect
	github.com/openai/openai-go/v3 v3.111.0 // indirect
	github.com/pandatix/go-abnf v0.5.5 // indirect
	github.com/pb33f/go-yaml v0.1.0 // indirect
	github.com/pb33f/ordered-map/v2 v2.3.2 // indirect
	github.com/pierrec/lz4/v4 v4.1.35 // indirect
	github.com/pkg/errors v0.9.1 // indirect
	github.com/prometheus/client_golang v1.25.0 // indirect
	github.com/prometheus/client_model v0.6.3 // indirect
	github.com/prometheus/common v0.74.0 // indirect
	github.com/prometheus/procfs v0.23.0 // indirect
	github.com/puzpuzpuz/xsync/v3 v3.5.1 // indirect
	github.com/robfig/cron/v3 v3.0.1 // indirect
	github.com/santhosh-tekuri/jsonschema/v5 v5.3.1 // indirect
	github.com/standard-webhooks/standard-webhooks/libraries v0.0.1 // indirect
	github.com/teambition/rrule-go v1.8.2 // indirect
	github.com/tidwall/gjson v1.21.2 // indirect
	github.com/tidwall/match v1.2.0 // indirect
	github.com/tidwall/pretty v1.3.1 // indirect
	github.com/tidwall/sjson v1.2.12 // indirect
	github.com/tmthrgd/go-hex v0.0.0-20190904060850-447a3041c3bc // indirect
	github.com/vmihailenco/msgpack/v5 v5.4.1 // indirect
	github.com/vmihailenco/tagparser/v2 v2.0.0 // indirect
	github.com/zeebo/xxh3 v1.1.0 // indirect
	github.com/zeozeozeo/gomplerate v0.0.0-20250404113140-0fbb236df825 // indirect
	github.com/znasllc-io/memql/component/actions v0.0.0 // indirect
	github.com/znasllc-io/memql/component/bus v0.0.0 // indirect
	github.com/znasllc-io/memql/component/bus/gen v0.0.0 // indirect
	github.com/znasllc-io/memql/component/config v0.0.0 // indirect
	github.com/znasllc-io/memql/component/deploycontrol v0.0.0 // indirect
	github.com/znasllc-io/memql/component/envregistry v0.0.0 // indirect
	github.com/znasllc-io/memql/component/events v0.0.0 // indirect
	github.com/znasllc-io/memql/component/frontdoor v0.0.0 // indirect
	github.com/znasllc-io/memql/component/grpc/gen v0.0.0 // indirect
	github.com/znasllc-io/memql/component/identity v0.0.0 // indirect
	github.com/znasllc-io/memql/component/language v0.0.0 // indirect
	github.com/znasllc-io/memql/component/language/annotations v0.0.0 // indirect
	github.com/znasllc-io/memql/component/language/ast v0.0.0 // indirect
	github.com/znasllc-io/memql/component/language/dslclause v0.0.0 // indirect
	github.com/znasllc-io/memql/component/provenance v0.0.0 // indirect
	github.com/znasllc-io/memql/component/safety v0.0.0 // indirect
	github.com/znasllc-io/memql/component/secret v0.0.0 // indirect
	github.com/znasllc-io/memql/component/work v0.0.0 // indirect
	github.com/znasllc-io/memql/docs v0.0.0 // indirect
	github.com/znasllc-io/memql/dsl v0.0.0 // indirect
	go.opentelemetry.io/auto/sdk v1.2.2 // indirect
	go.opentelemetry.io/otel v1.48.0 // indirect
	go.opentelemetry.io/otel/log v1.48.0 // indirect
	go.opentelemetry.io/otel/metric v1.48.0 // indirect
	go.opentelemetry.io/otel/trace v1.48.0 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
	golang.org/x/crypto v0.60.0 // indirect
	golang.org/x/exp v0.0.0-20261124000051-d6646c509b6d // indirect
	golang.org/x/net v0.63.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20261202194610-22e8acf14972 // indirect
	google.golang.org/grpc v1.85.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
	gopkg.in/yaml.v3 v3.0.1 // indirect
	mellium.im/sasl v0.3.2 // indirect
)

replace github.com/znasllc-io/memql/component/actions => ../actions

replace github.com/znasllc-io/memql/component/auth => ../auth

replace github.com/znasllc-io/memql/component/automations => ../automations

replace github.com/znasllc-io/memql/component/bus => ../bus

replace github.com/znasllc-io/memql/component/bus/gen => ../bus/gen

replace github.com/znasllc-io/memql/component/calls => ../calls

replace github.com/znasllc-io/memql/component/config => ../config

replace github.com/znasllc-io/memql/component/database => ../database

replace github.com/znasllc-io/memql/component/deploycontrol => ../deploycontrol

replace github.com/znasllc-io/memql/component/envregistry => ../envregistry

replace github.com/znasllc-io/memql/component/events => ../events

replace github.com/znasllc-io/memql/component/frontdoor => ../frontdoor

replace github.com/znasllc-io/memql/component/grpc/gen => ../grpc/gen

replace github.com/znasllc-io/memql/component/identity => ../identity

replace github.com/znasllc-io/memql/component/language => ../language

replace github.com/znasllc-io/memql/component/language/annotations => ../language/annotations

replace github.com/znasllc-io/memql/component/language/ast => ../language/ast

replace github.com/znasllc-io/memql/component/language/dslclause => ../language/dslclause

replace github.com/znasllc-io/memql/component/memql => ../memql

replace github.com/znasllc-io/memql/component/metrics => ../metrics

replace github.com/znasllc-io/memql/component/provenance => ../provenance

replace github.com/znasllc-io/memql/component/safety => ../safety

replace github.com/znasllc-io/memql/component/secret => ../secret

replace github.com/znasllc-io/memql/component/work => ../work

replace github.com/znasllc-io/memql/core => ../../core

replace github.com/znasllc-io/memql/docs => ../../docs

replace github.com/znasllc-io/memql/dsl => ../../dsl

replace github.com/znasllc-io/memql/integrations => ../../integrations

replace github.com/znasllc-io/memql/component/healing => ../healing
