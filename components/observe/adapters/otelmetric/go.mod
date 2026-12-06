module github.com/apus-run/gala/components/observe/adapters/otelmetric

go 1.27

require (
	github.com/apus-run/gala/components/observe/metrics v0.18.0
	go.opentelemetry.io/otel v1.38.0
	go.opentelemetry.io/otel/metric v1.38.0
	go.opentelemetry.io/otel/sdk/metric v1.38.0
)

require (
	github.com/apus-run/gala/pkg/lazy v0.18.0 // indirect
	github.com/go-logr/logr v1.4.3 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/google/uuid v1.6.0 // indirect
	go.opentelemetry.io/auto/sdk v1.1.0 // indirect
	go.opentelemetry.io/otel/sdk v1.38.0 // indirect
	go.opentelemetry.io/otel/trace v1.38.0 // indirect
	golang.org/x/sys v0.35.0 // indirect
)

replace (
	github.com/apus-run/gala/components/observe/metrics => ../../metrics
	github.com/apus-run/gala/pkg/lazy => ../../../../pkg/lazy
)
