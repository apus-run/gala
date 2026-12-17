module github.com/apus-run/gala/components/rmap

go 1.27

require (
	github.com/apus-run/gala/components/rdb v0.21.0
	github.com/apus-run/gala/pkg/safego v0.20.0
	github.com/redis/go-redis/v9 v9.23.0
	github.com/stretchr/testify v1.12.1
)

require (
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	go.uber.org/atomic v1.12.0 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
	golang.org/x/sys v0.48.0 // indirect
)

replace github.com/apus-run/gala/pkg/safego => ../../pkg/safego

replace github.com/apus-run/gala/components/rdb => ../rdb
