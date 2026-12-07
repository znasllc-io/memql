module github.com/znasllc-io/memql

go 1.26.8

toolchain go1.27.4

require (
	github.com/Azure/azure-sdk-for-go/sdk/azidentity v1.15.0
	github.com/Azure/azure-sdk-for-go/sdk/storage/azblob v1.8.4
	github.com/a-h/templ v0.3.1118
	github.com/google/go-containerregistry v0.22.1
	github.com/google/uuid v1.6.0
	github.com/maxmind/mmdbwriter v1.2.0
	github.com/stretchr/testify v1.12.1
	github.com/tliron/commonlog v0.2.21
	github.com/tliron/glsp v0.2.2
	github.com/uptrace/bun v1.3.0
	github.com/uptrace/bun/dialect/pgdialect v1.3.0
	github.com/uptrace/bun/driver/pgdriver v1.3.0
	github.com/yuin/goldmark v1.8.7
	github.com/znasllc-io/memql/component/calls v0.0.0
	github.com/znasllc-io/memql/component/events v0.0.0
	github.com/znasllc-io/memql/component/grpc/gen v0.0.0
	github.com/znasllc-io/memql/component/healing v0.0.0
	github.com/znasllc-io/memql/component/node/gen v0.0.0
	github.com/znasllc-io/memql/component/observe v0.0.0-00010101000000-000000000000
	github.com/znasllc-io/memql/component/pipelines v0.0.0
	github.com/znasllc-io/memql/component/procedure v0.0.0
	golang.org/x/sync v0.25.0
	google.golang.org/grpc v1.85.0
	google.golang.org/protobuf v1.36.12
	gopkg.in/yaml.v3 v3.0.1
)

require (
	cel.dev/cel-go v0.33.4 // indirect
	filippo.io/age v1.4.0 // indirect
	filippo.io/hpke v0.4.0 // indirect
	github.com/AzureAD/microsoft-authentication-library-for-go v1.10.1 // indirect
	github.com/kylelemons/godebug v1.1.0 // indirect
	github.com/oschwald/maxminddb-golang/v2 v2.9.1 // indirect
	github.com/pandatix/go-abnf v0.5.5 // indirect
	github.com/pb33f/go-yaml v0.1.0 // indirect
	github.com/pkg/browser v0.0.0-20240102092130-5ac0b6a4141c // indirect
	github.com/skip2/go-qrcode v0.0.0-20200617195104-da1b6568686e // indirect
	github.com/teambition/rrule-go v1.8.2 // indirect
	go.opentelemetry.io/auto/sdk v1.2.2 // indirect
	go.opentelemetry.io/otel/log v1.48.0 // indirect
	go.opentelemetry.io/otel/metric v1.48.0 // indirect
	go4.org/netipx v0.0.0-20260823151212-3075585bcbeb // indirect
)

require (
	buf.build/gen/go/bufbuild/protovalidate/protocolbuffers/go v1.36.12-20261204210525-474a40234d2e.2 // indirect
	buf.build/go/protovalidate v1.4.1 // indirect
	buf.build/go/protoyaml v0.8.0 // indirect
	cel.dev/expr v0.26.0 // indirect
	github.com/Azure/azure-sdk-for-go/sdk/storage/internal v0.1.0 // indirect
	github.com/anthropics/anthropic-sdk-go v1.84.0 // indirect
	github.com/antlr4-go/antlr/v4 v4.13.1 // indirect
	github.com/apache/arrow-go/v18 v18.9.0 // indirect
	github.com/aymerick/douceur v0.2.0 // indirect
	github.com/benbjohnson/clock v1.3.5 // indirect
	github.com/bep/debounce v1.2.1 // indirect
	github.com/coder/websocket v1.8.15 // indirect
	github.com/dennwc/iters v1.2.2 // indirect
	github.com/dgraph-io/ristretto v0.2.0 // indirect
	github.com/docker/cli v29.10.1+incompatible // indirect
	github.com/docker/docker-credential-helpers v0.9.13 // indirect
	github.com/frostbyte73/core v0.1.1 // indirect
	github.com/fxamacker/cbor/v2 v2.10.0 // indirect
	github.com/gammazero/deque v1.2.4 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/go-pdf/fpdf v0.9.0 // indirect
	github.com/go-viper/mapstructure/v2 v2.5.0 // indirect
	github.com/go-webauthn/webauthn v0.18.2 // indirect
	github.com/go-webauthn/x v0.4.1 // indirect
	github.com/goccy/go-json v0.12.0 // indirect
	github.com/golang-jwt/jwt/v5 v5.4.0 // indirect
	github.com/google/flatbuffers v25.12.19+incompatible // indirect
	github.com/google/go-tpm v0.9.8 // indirect
	github.com/gorilla/css v1.0.1 // indirect
	github.com/jxskiss/base62 v1.1.0 // indirect
	github.com/klauspost/compress v1.20.5 // indirect
	github.com/klauspost/cpuid/v2 v2.4.2 // indirect
	github.com/kljensen/snowball v0.10.0 // indirect
	github.com/ledongthuc/pdf v0.0.0-20261125152515-e8918f005efa // indirect
	github.com/lib/pq v1.12.3 // indirect
	github.com/lithammer/shortuuid/v4 v4.3.0 // indirect
	github.com/livekit/mageutil v0.0.0-20250511045019-0f1ff63f7731 // indirect
	github.com/livekit/mediatransportutil v0.0.0-20261116220501-6af81419a977 // indirect
	github.com/livekit/protocol v1.56.0
	github.com/livekit/psrpc v0.8.2 // indirect
	github.com/livekit/server-sdk-go/v2 v2.20.1
	github.com/magefile/mage v1.17.2 // indirect
	github.com/microcosm-cc/bluemonday v1.0.27 // indirect
	github.com/openai/openai-go/v3 v3.111.0 // indirect
	github.com/opencontainers/go-digest v1.0.0 // indirect
	github.com/opencontainers/image-spec v1.1.1 // indirect
	github.com/oschwald/geoip2-golang v1.13.0
	github.com/philhofer/fwd v1.2.1 // indirect
	github.com/pierrec/lz4/v4 v4.1.35 // indirect
	github.com/pion/datachannel v1.6.4 // indirect
	github.com/pion/dtls/v3 v3.1.16 // indirect
	github.com/pion/ice/v4 v4.4.10 // indirect
	github.com/pion/interceptor v0.1.53 // indirect
	github.com/pion/logging v0.2.4 // indirect
	github.com/pion/mdns/v2 v2.2.2 // indirect
	github.com/pion/opus v0.1.1-0.20260923000601-86ced7318333 // indirect
	github.com/pion/randutil v0.1.0 // indirect
	github.com/pion/rtcp v1.2.20 // indirect
	github.com/pion/rtp v1.10.6 // indirect
	github.com/pion/sctp v1.12.2 // indirect
	github.com/pion/sdp/v3 v3.0.20 // indirect
	github.com/pion/srtp/v3 v3.1.3 // indirect
	github.com/pion/stun/v4 v4.0.1 // indirect
	github.com/pion/transport/v5 v5.1.6 // indirect
	github.com/pion/turn/v5 v5.1.4 // indirect
	github.com/pion/webrtc/v4 v4.2.29
	github.com/prometheus/client_golang v1.25.0 // indirect
	github.com/prometheus/client_model v0.6.3 // indirect
	github.com/puzpuzpuz/xsync/v4 v4.5.1 // indirect
	github.com/robfig/cron/v3 v3.0.1 // indirect
	github.com/santhosh-tekuri/jsonschema/v5 v5.3.1 // indirect
	github.com/sirupsen/logrus v1.10.2 // indirect
	github.com/tinylib/msgp v1.6.5 // indirect
	github.com/twitchtv/twirp v8.1.3+incompatible // indirect
	github.com/wlynxg/anet v0.0.5 // indirect
	github.com/x448/float16 v0.8.4 // indirect
	github.com/zeebo/xxh3 v1.1.0 // indirect
	github.com/zeozeozeo/gomplerate v0.0.0-20250404113140-0fbb236df825 // indirect
	go.uber.org/atomic v1.12.0 // indirect
	go.uber.org/multierr v1.11.0 // indirect
	go.uber.org/zap v1.28.0 // indirect
	go.uber.org/zap/exp v0.3.0 // indirect
	golang.org/x/crypto v0.60.0 // indirect
	golang.org/x/exp v0.0.0-20261124000051-d6646c509b6d // indirect
	golang.org/x/image v0.48.0 // indirect
	golang.org/x/time v0.16.0 // indirect
	golang.org/x/tools v0.53.0 // indirect
	google.golang.org/genproto/googleapis/api v0.0.0-20261202194610-22e8acf14972 // indirect
	nhooyr.io/websocket v1.8.17 // indirect
)

require (
	github.com/Azure/azure-sdk-for-go/sdk/azcore v1.24.0
	github.com/Azure/azure-sdk-for-go/sdk/internal v1.13.0 // indirect
	github.com/a-h/parse v0.0.42 // indirect
	github.com/andybalholm/brotli v1.3.0 // indirect
	github.com/aymanbagabas/go-osc52/v2 v2.0.1 // indirect
	github.com/bahlo/generic-list-go v0.2.0 // indirect
	github.com/beorn7/perks v1.0.1 // indirect
	github.com/buger/jsonparser v1.6.1 // indirect
	github.com/cenkalti/backoff/v4 v4.3.0 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/cli/browser v1.3.0 // indirect
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/fatih/color v1.19.0 // indirect
	github.com/fsnotify/fsnotify v1.10.1 // indirect
	github.com/gorilla/websocket v1.5.4-0.20250319132907-e064f32e3674 // indirect
	github.com/iancoleman/strcase v0.3.0 // indirect
	github.com/invopop/jsonschema v0.14.0 // indirect
	github.com/jinzhu/inflection v1.0.0 // indirect
	github.com/lucasb-eyer/go-colorful v1.4.1 // indirect
	github.com/mattn/go-colorable v0.1.16 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/muesli/termenv v0.16.0 // indirect
	github.com/munnerz/goautoneg v0.0.0-20191010083416-a7dc8b61c822 // indirect
	github.com/natefinch/atomic v1.0.1 // indirect
	github.com/oschwald/maxminddb-golang v1.13.1 // indirect
	github.com/pb33f/ordered-map/v2 v2.3.2 // indirect
	github.com/petermattis/goid v0.0.0-20261202000921-637b57f4e54c // indirect
	github.com/pkg/errors v0.9.1 // indirect
	github.com/prometheus/common v0.74.0 // indirect
	github.com/prometheus/procfs v0.23.0 // indirect
	github.com/puzpuzpuz/xsync/v3 v3.5.1 // indirect
	github.com/rivo/uniseg v0.4.7 // indirect
	github.com/sasha-s/go-deadlock v0.3.9 // indirect
	github.com/segmentio/ksuid v1.0.4 // indirect
	github.com/sourcegraph/jsonrpc2 v0.2.5 // indirect
	github.com/standard-webhooks/standard-webhooks/libraries v0.0.1 // indirect
	github.com/tidwall/gjson v1.21.2 // indirect
	github.com/tidwall/match v1.2.0 // indirect
	github.com/tidwall/pretty v1.3.1 // indirect
	github.com/tidwall/sjson v1.2.12 // indirect
	github.com/tliron/go-kutil v0.4.0 // indirect
	github.com/tmthrgd/go-hex v0.0.0-20190904060850-447a3041c3bc // indirect
	github.com/vmihailenco/msgpack/v5 v5.4.1 // indirect
	github.com/vmihailenco/tagparser/v2 v2.0.0 // indirect
	github.com/znasllc-io/memql/component/accountexport v0.0.0
	github.com/znasllc-io/memql/component/actions v0.0.0
	github.com/znasllc-io/memql/component/architecture v0.0.0
	github.com/znasllc-io/memql/component/auth v0.0.0
	github.com/znasllc-io/memql/component/automations v0.0.0
	github.com/znasllc-io/memql/component/bus v0.0.0
	github.com/znasllc-io/memql/component/bus/gen v0.0.0 // indirect
	github.com/znasllc-io/memql/component/compose v0.0.0
	github.com/znasllc-io/memql/component/config v0.0.0
	github.com/znasllc-io/memql/component/database v0.0.0
	github.com/znasllc-io/memql/component/deploycontrol v0.0.0
	github.com/znasllc-io/memql/component/envregistry v0.0.0
	github.com/znasllc-io/memql/component/fileprocessor v0.0.0
	github.com/znasllc-io/memql/component/frontdoor v0.0.0
	github.com/znasllc-io/memql/component/grpc v0.0.0
	github.com/znasllc-io/memql/component/identity v0.0.0
	github.com/znasllc-io/memql/component/identity/admin v0.0.0
	github.com/znasllc-io/memql/component/inbound v0.0.0
	github.com/znasllc-io/memql/component/language v0.0.0
	github.com/znasllc-io/memql/component/language/annotations v0.0.0
	github.com/znasllc-io/memql/component/language/ast v0.0.0
	github.com/znasllc-io/memql/component/language/dslclause v0.0.0
	github.com/znasllc-io/memql/component/memql v0.0.0
	github.com/znasllc-io/memql/component/metadata v0.0.0
	github.com/znasllc-io/memql/component/metrics v0.0.0
	github.com/znasllc-io/memql/component/node v0.0.0
	github.com/znasllc-io/memql/component/outbound v0.0.0
	github.com/znasllc-io/memql/component/planner v0.0.0
	github.com/znasllc-io/memql/component/provenance v0.0.0 // indirect
	github.com/znasllc-io/memql/component/retention v0.0.0
	github.com/znasllc-io/memql/component/router v0.0.0
	github.com/znasllc-io/memql/component/safety v0.0.0
	github.com/znasllc-io/memql/component/secret v0.0.0
	github.com/znasllc-io/memql/component/server v0.0.0
	github.com/znasllc-io/memql/component/service v0.0.0
	github.com/znasllc-io/memql/component/skills v0.0.0 // indirect
	github.com/znasllc-io/memql/component/utcp v0.0.0
	github.com/znasllc-io/memql/component/work v0.0.0
	github.com/znasllc-io/memql/component/worker v0.0.0
	github.com/znasllc-io/memql/component/workjournal v0.0.0
	github.com/znasllc-io/memql/core v0.0.0
	github.com/znasllc-io/memql/docs v0.0.0 // indirect
	github.com/znasllc-io/memql/dsl v0.0.0
	github.com/znasllc-io/memql/integrations v0.0.0
	github.com/znasllc-io/memql/integrations/email v0.0.0
	github.com/znasllc-io/memql/integrations/openai v0.0.0
	github.com/znasllc-io/memql/integrations/stt v0.0.0
	go.opentelemetry.io/otel v1.48.0 // indirect
	go.opentelemetry.io/otel/trace v1.48.0 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
	golang.org/x/mod v0.43.0 // indirect
	golang.org/x/net v0.63.0
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/term v0.48.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20261202194610-22e8acf14972 // indirect
	mellium.im/sasl v0.3.2 // indirect
)

tool github.com/a-h/templ/cmd/templ

replace github.com/znasllc-io/memql/component/grpc/gen => ./component/grpc/gen

replace github.com/znasllc-io/memql/component/node/gen => ./component/node/gen

replace github.com/znasllc-io/memql/component/bus/gen => ./component/bus/gen

replace github.com/znasllc-io/memql/core => ./core

replace github.com/znasllc-io/memql/component/architecture => ./component/architecture

replace github.com/znasllc-io/memql/component/metrics => ./component/metrics

replace github.com/znasllc-io/memql/component/planner => ./component/planner

replace github.com/znasllc-io/memql/component/pipelines => ./component/pipelines

replace github.com/znasllc-io/memql/component/procedure => ./component/procedure

replace github.com/znasllc-io/memql/component/provenance => ./component/provenance

replace github.com/znasllc-io/memql/component/secret => ./component/secret

replace github.com/znasllc-io/memql/component/auth => ./component/auth

replace github.com/znasllc-io/memql/component/safety => ./component/safety

replace github.com/znasllc-io/memql/component/skills => ./component/skills

replace github.com/znasllc-io/memql/component/workjournal => ./component/workjournal

replace github.com/znasllc-io/memql/component/fileprocessor => ./component/fileprocessor

replace github.com/znasllc-io/memql/component/healing => ./component/healing

replace github.com/znasllc-io/memql/component/bus => ./component/bus

replace github.com/znasllc-io/memql/component/calls => ./component/calls

replace github.com/znasllc-io/memql/component/compose => ./component/compose

replace github.com/znasllc-io/memql/component/config => ./component/config

replace github.com/znasllc-io/memql/component/metadata => ./component/metadata

replace github.com/znasllc-io/memql/component/events => ./component/events

replace github.com/znasllc-io/memql/component/observe => ./component/observe

replace github.com/znasllc-io/memql/component/language/annotations => ./component/language/annotations

replace github.com/znasllc-io/memql/component/language/ast => ./component/language/ast

replace github.com/znasllc-io/memql/component/language/dslclause => ./component/language/dslclause

replace github.com/znasllc-io/memql/component/language => ./component/language

replace github.com/znasllc-io/memql/component/database => ./component/database

replace github.com/znasllc-io/memql/docs => ./docs

replace github.com/znasllc-io/memql/component/envregistry => ./component/envregistry

replace github.com/znasllc-io/memql/dsl => ./dsl

replace github.com/znasllc-io/memql/component/accountexport => ./component/accountexport

replace github.com/znasllc-io/memql/component/actions => ./component/actions

replace github.com/znasllc-io/memql/component/memql => ./component/memql

replace github.com/znasllc-io/memql/integrations/email => ./integrations/email

replace github.com/znasllc-io/memql/component/identity => ./component/identity

replace github.com/znasllc-io/memql/component/deploycontrol => ./component/deploycontrol

replace github.com/znasllc-io/memql/component/identity/admin => ./component/identity/admin

replace github.com/znasllc-io/memql/component/node => ./component/node

replace github.com/znasllc-io/memql/integrations/openai => ./integrations/openai

replace github.com/znasllc-io/memql/integrations/stt => ./integrations/stt

replace github.com/znasllc-io/memql/component/router => ./component/router

replace github.com/znasllc-io/memql/component/service => ./component/service

replace github.com/znasllc-io/memql/component/work => ./component/work

replace github.com/znasllc-io/memql/component/worker => ./component/worker

replace github.com/znasllc-io/memql/component/utcp => ./component/utcp

replace github.com/znasllc-io/memql/component/outbound => ./component/outbound

replace github.com/znasllc-io/memql/component/automations => ./component/automations

replace github.com/znasllc-io/memql/integrations => ./integrations

replace github.com/znasllc-io/memql/component/server => ./component/server

replace github.com/znasllc-io/memql/component/inbound => ./component/inbound

replace github.com/znasllc-io/memql/component/grpc => ./component/grpc

replace github.com/znasllc-io/memql/component/frontdoor => ./component/frontdoor

replace github.com/znasllc-io/memql/component/retention => ./component/retention
