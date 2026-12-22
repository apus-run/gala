module github.com/apus-run/gala/components/idgen

go 1.27

require (
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/yuin/gopher-lua v1.1.1 // indirect
	go.uber.org/atomic v1.12.0 // indirect
	golang.org/x/sys v0.49.0 // indirect
)

require (
	github.com/alicebob/miniredis/v2 v2.40.0
	github.com/apus-run/gala/components/rdb v0.21.3
	github.com/redis/go-redis/v9 v9.23.0
	go.uber.org/mock v0.6.0
)

replace github.com/apus-run/gala/components/rdb => ../rdb
