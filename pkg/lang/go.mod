module github.com/apus-run/gala/pkg/lang

go 1.27

require (
	github.com/apus-run/gala/pkg/scope v0.18.0
	github.com/davecgh/go-spew v1.1.2-0.20180830191138-d8f796af33cc
	github.com/guregu/null v4.0.0+incompatible
	github.com/json-iterator/go v1.1.12
	github.com/mitchellh/go-wordwrap v1.0.1
	github.com/panjf2000/ants/v2 v2.11.3
	github.com/pkg/errors v0.9.1
	github.com/spf13/cast v1.10.0
	github.com/stretchr/testify v1.11.1
	github.com/tkuchiki/go-timezone v0.2.3
)

require (
	github.com/google/go-cmp v0.7.0 // indirect
	github.com/modern-go/concurrent v0.0.0-20180306012644-bacd9c7ef1dd // indirect
	github.com/modern-go/reflect2 v1.0.2 // indirect
	github.com/pmezard/go-difflib v1.0.1-0.20181226105442-5d4384ee4fb2 // indirect
	github.com/rogpeppe/go-internal v1.14.1 // indirect
	golang.org/x/sync v0.19.0 // indirect
	gopkg.in/check.v1 v1.0.0-20201130134442-10cb98267c6c // indirect
	gopkg.in/yaml.v3 v3.0.1 // indirect
)

replace github.com/apus-run/gala/pkg/lang => ../lang

replace github.com/apus-run/gala/pkg/scope => ../scope
