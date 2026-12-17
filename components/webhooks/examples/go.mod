module github.com/apus-run/gala/components/webhooks/examples

go 1.27

require (
	github.com/alicebob/miniredis/v2 v2.40.0
	github.com/apus-run/gala/components/db v0.21.0
	github.com/apus-run/gala/components/mq v0.20.0
	github.com/apus-run/gala/components/mq/rds v0.21.0
	github.com/apus-run/gala/components/rdb v0.21.0
	github.com/apus-run/gala/components/webhooks v0.21.0
	github.com/apus-run/gala/components/webhooks/provider/db v0.21.0
	github.com/apus-run/gala/components/webhooks/provider/mq v0.21.0
	github.com/apus-run/gala/components/webhooks/provider/rdb v0.21.0
	github.com/apus-run/gala/pkg/crypt v0.21.0
	github.com/glebarez/sqlite v1.11.0
	github.com/jackc/pgx/v5 v5.13.0
	github.com/standard-webhooks/standard-webhooks/libraries v1.4.2
	gorm.io/driver/postgres v1.6.0
	gorm.io/gorm v1.31.1
)

require (
	github.com/apus-run/gala/components/retry v0.21.0 // indirect
	github.com/apus-run/gala/pkg/lang v0.20.0 // indirect
	github.com/apus-run/gala/pkg/safego v0.20.0 // indirect
	github.com/apus-run/gala/pkg/scope v0.18.2 // indirect
	github.com/apus-run/gala/pkg/sqljson v0.20.0 // indirect
	github.com/apus-run/gala/pkg/ssrf v0.21.0 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/dustin/go-humanize v1.0.1 // indirect
	github.com/glebarez/go-sqlite v1.22.0 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.3 // indirect
	github.com/jinzhu/inflection v1.0.0 // indirect
	github.com/jinzhu/now v1.1.5 // indirect
	github.com/mattn/go-isatty v0.0.20 // indirect
	github.com/ncruces/go-strftime v0.1.9 // indirect
	github.com/redis/go-redis/v9 v9.23.0 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	github.com/yuin/gopher-lua v1.1.1 // indirect
	go.uber.org/atomic v1.12.0 // indirect
	golang.org/x/exp v0.0.0-20250620022241-b7579e27df2b // indirect
	golang.org/x/sync v0.23.0 // indirect
	golang.org/x/sys v0.48.0 // indirect
	golang.org/x/text v0.42.0 // indirect
	gorm.io/plugin/dbresolver v1.6.2 // indirect
	modernc.org/libc v1.66.10 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.11.0 // indirect
	modernc.org/sqlite v1.42.2 // indirect
)

replace (
	github.com/apus-run/gala/components/db => ../../db
	github.com/apus-run/gala/components/mq => ../../mq
	github.com/apus-run/gala/components/mq/rds => ../../mq/rds
	github.com/apus-run/gala/components/rdb => ../../rdb
	github.com/apus-run/gala/components/retry => ../../retry
	github.com/apus-run/gala/components/webhooks => ..
	github.com/apus-run/gala/components/webhooks/provider/db => ../provider/db
	github.com/apus-run/gala/components/webhooks/provider/mq => ../provider/mq
	github.com/apus-run/gala/components/webhooks/provider/rdb => ../provider/rdb
	github.com/apus-run/gala/pkg/crypt => ../../../pkg/crypt
	github.com/apus-run/gala/pkg/safego => ../../../pkg/safego
	github.com/apus-run/gala/pkg/sqljson => ../../../pkg/sqljson
	github.com/apus-run/gala/pkg/ssrf => ../../../pkg/ssrf
)
