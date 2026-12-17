module github.com/apus-run/gala/components/webhooks

go 1.27

require (
	github.com/apus-run/gala/components/retry v0.21.0
	github.com/apus-run/gala/pkg/lang v0.20.0
	github.com/apus-run/gala/pkg/safego v0.20.0
	github.com/apus-run/gala/pkg/scope v0.18.2
	github.com/apus-run/gala/pkg/ssrf v0.21.0
	github.com/standard-webhooks/standard-webhooks/libraries v1.4.2
)

replace (
	github.com/apus-run/gala/components/retry => ../retry
	github.com/apus-run/gala/pkg/safego => ../../pkg/safego
	github.com/apus-run/gala/pkg/ssrf => ../../pkg/ssrf
)
