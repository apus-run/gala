module github.com/apus-run/gala/pkg/lang

go 1.27

require (
	github.com/apus-run/gala/pkg/optional v0.20.0
	github.com/apus-run/gala/pkg/result v0.20.0
	github.com/davecgh/go-spew v1.1.2-0.20180830191138-d8f796af33cc
	github.com/mitchellh/go-wordwrap v1.0.1
	github.com/stretchr/testify v1.12.1
)

require go.yaml.in/yaml/v3 v3.0.6 // indirect

replace github.com/apus-run/gala/pkg/optional => ../optional

replace github.com/apus-run/gala/pkg/result => ../result
