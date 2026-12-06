module github.com/apus-run/gala/components/task/cron/examples/scopedjob

go 1.27

require (
	github.com/apus-run/gala/components/task v0.0.0
	github.com/apus-run/gala/pkg/scope v0.0.0
)

replace (
	github.com/apus-run/gala/components/task => ../../..
	github.com/apus-run/gala/pkg/scope => ../../../../../pkg/scope
)
