module github.com/apus-run/gala/components/mq/nsq

go 1.27

require (
	github.com/apus-run/gala/components/mq v0.17.1
	github.com/apus-run/gala/pkg/lang v0.17.1
	github.com/nsqio/go-nsq v1.1.0
)

require (
	github.com/apus-run/gala/pkg/scope v0.18.0 // indirect
	github.com/golang/snappy v0.0.4 // indirect
	github.com/panjf2000/ants/v2 v2.11.3 // indirect
	github.com/pkg/errors v0.9.1 // indirect
	github.com/stretchr/testify v1.12.1 // indirect
	golang.org/x/sync v0.23.0 // indirect
)

replace github.com/apus-run/gala/components/mq => ../

replace github.com/apus-run/gala/pkg/scope => ../../../pkg/scope
