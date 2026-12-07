module github.com/apus-run/gala/components/mq/kafka

go 1.27

require (
	github.com/apus-run/gala/components/mq v0.17.1
	github.com/twmb/franz-go v1.22.2
	github.com/twmb/franz-go/pkg/kfake v0.0.0-20261013022759-7b6cac30a57a
	github.com/twmb/franz-go/pkg/kmsg v1.15.0
)

require (
	github.com/apus-run/gala/pkg/scope v0.18.0 // indirect
	github.com/klauspost/compress v1.20.3 // indirect
	github.com/pierrec/lz4/v4 v4.1.33 // indirect
	golang.org/x/crypto v0.57.0 // indirect
)

replace github.com/apus-run/gala/components/mq => ../

replace github.com/apus-run/gala/pkg/scope => ../../../pkg/scope
