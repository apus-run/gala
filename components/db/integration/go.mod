module github.com/apus-run/gala/components/db/integration

go 1.27

replace (
	github.com/apus-run/gala/components/db => ..
	github.com/apus-run/gala/components/db/repo => ../repo
)

require (
	github.com/apus-run/gala/components/db v0.21.0
	github.com/apus-run/gala/components/db/page v0.18.1
	github.com/apus-run/gala/components/db/repo v0.21.0
	github.com/apus-run/gala/components/db/where v0.18.1
	github.com/apus-run/gala/pkg/numeric v0.20.0
	github.com/apus-run/gala/pkg/optional v0.20.0
	github.com/apus-run/gala/pkg/sqljson v0.20.0
	github.com/glebarez/sqlite v1.11.0
	github.com/stretchr/testify v1.12.1
	gorm.io/driver/mysql v1.6.0
	gorm.io/driver/postgres v1.6.0
	gorm.io/driver/sqlite v1.6.0
	gorm.io/gorm v1.31.1
	gorm.io/plugin/dbresolver v1.6.2
)

require (
	filippo.io/edwards25519 v1.2.0 // indirect
	github.com/apus-run/gala/components/retry v0.21.0 // indirect
	github.com/dustin/go-humanize v1.0.1 // indirect
	github.com/glebarez/go-sqlite v1.22.0 // indirect
	github.com/go-sql-driver/mysql v1.10.0 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/pgx/v5 v5.13.0 // indirect
	github.com/jackc/puddle/v2 v2.2.3 // indirect
	github.com/jinzhu/inflection v1.0.0 // indirect
	github.com/jinzhu/now v1.1.5 // indirect
	github.com/mattn/go-isatty v0.0.20 // indirect
	github.com/mattn/go-sqlite3 v1.14.22 // indirect
	github.com/ncruces/go-strftime v0.1.9 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
	golang.org/x/exp v0.0.0-20250620022241-b7579e27df2b // indirect
	golang.org/x/sync v0.23.0 // indirect
	golang.org/x/sys v0.36.0 // indirect
	golang.org/x/text v0.42.0 // indirect
	modernc.org/libc v1.66.10 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.11.0 // indirect
	modernc.org/sqlite v1.42.2 // indirect
)

replace github.com/apus-run/gala/pkg/sqljson => ../../../pkg/sqljson

replace github.com/apus-run/gala/pkg/numeric => ../../../pkg/numeric

replace github.com/apus-run/gala/pkg/optional => ../../../pkg/optional

replace github.com/apus-run/gala/components/retry => ../../retry
