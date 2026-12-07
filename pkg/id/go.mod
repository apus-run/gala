module github.com/apus-run/gala/pkg/id

go 1.27

require (
	github.com/sony/sonyflake/v2 v2.2.0
	github.com/stretchr/testify v1.12.1
)

require go.yaml.in/yaml/v3 v3.0.5 // indirect

replace github.com/apus-run/gala/pkg/id => ../id
