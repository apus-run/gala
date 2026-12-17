module github.com/apus-run/gala/components/wasm/integration

go 1.27.5

require (
	github.com/apus-run/gala/components/authn v0.18.2
	github.com/apus-run/gala/components/observe/adapters/oteltrace v0.18.1
	github.com/apus-run/gala/components/observe/tracing v0.18.1
	github.com/apus-run/gala/components/wasm v0.21.0
	github.com/apus-run/gala/components/workflows v0.18.3
	github.com/apus-run/gala/plugins/transport/mcp v0.21.1
	github.com/mark3labs/mcp-go v1.8.0
	go.opentelemetry.io/otel v1.44.0
)

require (
	github.com/apus-run/gala v0.19.2 // indirect
	github.com/apus-run/gala/components/token v0.18.1 // indirect
	github.com/apus-run/gala/pkg/ctxkey v0.18.1 // indirect
	github.com/apus-run/gala/pkg/jwtx v0.18.1 // indirect
	github.com/apus-run/gala/pkg/lazy v0.18.1 // indirect
	github.com/apus-run/gala/pkg/option v0.18.1 // indirect
	github.com/apus-run/gala/pkg/ssrf v0.21.0 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/go-logr/logr v1.4.3 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/golang-jwt/jwt/v5 v5.3.1 // indirect
	github.com/google/jsonschema-go v0.4.2 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/santhosh-tekuri/jsonschema/v6 v6.0.2 // indirect
	github.com/spf13/cast v1.10.0 // indirect
	github.com/tetratelabs/wazero v1.12.0 // indirect
	github.com/yosida95/uritemplate/v3 v3.0.2 // indirect
	go.opentelemetry.io/auto/sdk v1.2.1 // indirect
	go.opentelemetry.io/otel/metric v1.44.0 // indirect
	go.opentelemetry.io/otel/trace v1.44.0 // indirect
	golang.org/x/crypto v0.57.0 // indirect
	golang.org/x/sys v0.48.0 // indirect
	golang.org/x/text v0.42.0 // indirect
	golang.org/x/tools v0.51.0 // indirect
)

replace (
	github.com/apus-run/gala/components/authn => ../../authn
	github.com/apus-run/gala/components/observe/adapters/oteltrace => ../../observe/adapters/oteltrace
	github.com/apus-run/gala/components/observe/tracing => ../../observe/tracing
	github.com/apus-run/gala/components/wasm => ..
	github.com/apus-run/gala/components/workflows => ../../workflows
	github.com/apus-run/gala/pkg/ssrf => ../../../pkg/ssrf
	github.com/apus-run/gala/plugins/transport/mcp => ../../../plugins/transport/mcp
)
