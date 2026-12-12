module github.com/apus-run/gala/components/mq

go 1.27

require (
	github.com/apus-run/gala/pkg/safego v0.20.0
	github.com/apus-run/gala/pkg/scope v0.18.1
	go.uber.org/mock v0.6.0
)

require go.yaml.in/yaml/v3 v3.0.6 // indirect

replace github.com/apus-run/gala/pkg/safego => ../../pkg/safego
