module github.com/apus-run/gala/components/mq/nsq

go 1.27.5

require (
	github.com/apus-run/gala/components/mq v0.20.0
	github.com/apus-run/gala/pkg/safego v0.20.0
	github.com/nsqio/go-nsq v1.1.0
)

require (
	github.com/apus-run/gala/pkg/scope v0.18.1 // indirect
	github.com/golang/snappy v0.0.4 // indirect
)

replace github.com/apus-run/gala/pkg/safego => ../../../pkg/safego

replace github.com/apus-run/gala/components/mq => ..
