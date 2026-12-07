module github.com/apus-run/gala/pkg/rid

go 1.27

replace github.com/apus-run/gala/pkg/id => ../id

require (
	github.com/apus-run/gala/pkg/id v0.17.1
	github.com/stretchr/testify v1.12.1
)

require (
	github.com/sony/sonyflake/v2 v2.2.0 // indirect
	go.yaml.in/yaml/v3 v3.0.5 // indirect
)

replace github.com/apus-run/gala/pkg/rid => ../rid
