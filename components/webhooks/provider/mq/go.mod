module github.com/apus-run/gala/components/webhooks/provider/mq

go 1.27.5

require (
	github.com/apus-run/gala/components/mq v0.21.3
	github.com/apus-run/gala/components/webhooks v0.21.0
	github.com/apus-run/gala/pkg/lang v0.20.0
)

require (
	github.com/apus-run/gala/components/retry v0.21.0 // indirect
	github.com/apus-run/gala/pkg/safego v0.21.3 // indirect
	github.com/apus-run/gala/pkg/scope v0.18.2 // indirect
	github.com/apus-run/gala/pkg/ssrf v0.21.0 // indirect
	github.com/standard-webhooks/standard-webhooks/libraries v1.4.2 // indirect
)

replace (
	github.com/apus-run/gala/components/mq => ../../../mq
	github.com/apus-run/gala/components/retry => ../../../retry
	github.com/apus-run/gala/components/webhooks => ../..
	github.com/apus-run/gala/pkg/safego => ../../../../pkg/safego
	github.com/apus-run/gala/pkg/ssrf => ../../../../pkg/ssrf
)
