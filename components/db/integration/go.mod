module github.com/apus-run/gala/components/db/integration

go 1.27

replace (
	github.com/apus-run/gala/components/db => ..
	github.com/apus-run/gala/components/db/repo => ../repo
)

require (
	github.com/apus-run/gala/components/db v0.20.0
	github.com/apus-run/gala/components/db/page v0.18.1
	github.com/apus-run/gala/components/db/repo v0.20.0
	github.com/apus-run/gala/components/db/where v0.18.1
	github.com/apus-run/gala/pkg/numeric v0.20.0
	github.com/apus-run/gala/pkg/optional v0.20.0
	github.com/apus-run/gala/pkg/sqljson v0.20.0
	github.com/stretchr/testify v1.12.1
	gorm.io/driver/mysql v1.6.0
	gorm.io/driver/postgres v1.6.0
	gorm.io/driver/sqlite v1.6.0
	gorm.io/gorm v1.31.1
	gorm.io/plugin/dbresolver v1.6.2
)

require (
	filippo.io/edwards25519 v1.2.0 // indirect
	github.com/go-sql-driver/mysql v1.10.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/pgx/v5 v5.13.0 // indirect
	github.com/jackc/puddle/v2 v2.2.3 // indirect
	github.com/jinzhu/inflection v1.0.0 // indirect
	github.com/jinzhu/now v1.1.5 // indirect
	github.com/mattn/go-sqlite3 v1.14.22 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
	golang.org/x/sync v0.23.0 // indirect
	golang.org/x/text v0.42.0 // indirect
)

replace github.com/apus-run/gala/pkg/sqljson => ../../../pkg/sqljson

replace github.com/apus-run/gala/pkg/numeric => ../../../pkg/numeric

replace github.com/apus-run/gala/pkg/optional => ../../../pkg/optional
