module github.com/apus-run/gala/components/db/repo

go 1.27.5

require (
	github.com/apus-run/gala/components/db v0.21.3
	github.com/apus-run/gala/components/db/page v0.18.1
	github.com/stretchr/testify v1.12.1
	gorm.io/driver/sqlite v1.6.0
	gorm.io/gorm v1.31.1
)

require (
	github.com/apus-run/gala/components/retry v0.21.0 // indirect
	github.com/jinzhu/inflection v1.0.0 // indirect
	github.com/jinzhu/now v1.1.5 // indirect
	github.com/mattn/go-sqlite3 v1.14.22 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
	golang.org/x/text v0.43.0 // indirect
	gorm.io/plugin/dbresolver v1.6.2 // indirect
)

replace github.com/apus-run/gala/components/db => ..

replace github.com/apus-run/gala/pkg/sqljson => ../../../pkg/sqljson

replace github.com/apus-run/gala/components/retry => ../../retry
