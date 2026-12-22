module github.com/apus-run/gala/pkg/result

go 1.27

require (
	github.com/apus-run/gala/pkg/optional v0.21.3
	github.com/stretchr/testify v1.12.1
)

require go.yaml.in/yaml/v3 v3.0.6 // indirect

replace github.com/apus-run/gala/pkg/optional => ../optional
