module github.com/apus-run/gala/components/authn

go 1.27

require (
	github.com/alicebob/miniredis/v2 v2.40.0
	github.com/apus-run/gala/components/token v0.17.1
	github.com/apus-run/gala/pkg/jwtx v0.17.1
	github.com/apus-run/gala/pkg/option v0.17.1
	github.com/go-sql-driver/mysql v1.10.0
	github.com/golang-jwt/jwt/v5 v5.3.1
	github.com/jackc/pgx/v5 v5.13.0
	github.com/redis/go-redis/v9 v9.23.0
	github.com/stretchr/testify v1.12.1
)

require (
	filippo.io/edwards25519 v1.2.0 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.3 // indirect
	github.com/yuin/gopher-lua v1.1.1 // indirect
	go.uber.org/atomic v1.12.0 // indirect
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	golang.org/x/crypto v0.57.0 // indirect
	golang.org/x/sync v0.23.0 // indirect
	golang.org/x/sys v0.48.0 // indirect
	golang.org/x/text v0.42.0 // indirect
)

// 本地开发用：jwtx 发新 tag 后删掉这行，把上面的 require 提到该版本
replace github.com/apus-run/gala/pkg/jwtx => ../../pkg/jwtx

// 本地开发用：components/token 与 pkg/jwtx 发新 tag 后删掉这两行，把 require 提到对应版本
replace github.com/apus-run/gala/components/token => ../token
