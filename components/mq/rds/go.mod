module github.com/apus-run/gala/components/mq/rds

go 1.27

require (
	github.com/alicebob/miniredis/v2 v2.40.0
	github.com/apus-run/gala/components/mq v0.17.1
	github.com/redis/go-redis/v9 v9.23.0
)

require (
	github.com/apus-run/gala/pkg/scope v0.18.0 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/yuin/gopher-lua v1.1.1 // indirect
	go.uber.org/atomic v1.12.0 // indirect
	golang.org/x/sys v0.48.0 // indirect
)

replace github.com/apus-run/gala/components/mq => ../

replace github.com/apus-run/gala/pkg/scope => ../../../pkg/scope
