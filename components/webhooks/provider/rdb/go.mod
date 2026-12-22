module github.com/apus-run/gala/components/webhooks/provider/rdb

go 1.27.5

require (
	github.com/alicebob/miniredis/v2 v2.40.0
	github.com/apus-run/gala/components/rdb v0.21.0
	github.com/apus-run/gala/components/webhooks v0.21.0
	github.com/apus-run/gala/pkg/lang v0.20.0
	github.com/redis/go-redis/v9 v9.23.0
)

require (
	github.com/apus-run/gala/components/retry v0.21.0 // indirect
	github.com/apus-run/gala/pkg/safego v0.20.0 // indirect
	github.com/apus-run/gala/pkg/scope v0.18.2 // indirect
	github.com/apus-run/gala/pkg/ssrf v0.21.0 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/standard-webhooks/standard-webhooks/libraries v1.4.2 // indirect
	github.com/yuin/gopher-lua v1.1.1 // indirect
	go.uber.org/atomic v1.12.0 // indirect
	golang.org/x/sys v0.49.0 // indirect
)

replace (
	github.com/apus-run/gala/components/rdb => ../../../rdb
	github.com/apus-run/gala/components/retry => ../../../retry
	github.com/apus-run/gala/components/webhooks => ../..
	github.com/apus-run/gala/pkg/safego => ../../../../pkg/safego
	github.com/apus-run/gala/pkg/ssrf => ../../../../pkg/ssrf
)
