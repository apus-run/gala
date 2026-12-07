module github.com/apus-run/gala/components/task/cron/examples/scopedjob

go 1.27

require (
	github.com/apus-run/gala/components/task v0.18.1
	github.com/apus-run/gala/pkg/scope v0.18.1
)

replace (
	github.com/apus-run/gala/components/task => ../../..
	github.com/apus-run/gala/pkg/scope => ../../../../../pkg/scope
)
