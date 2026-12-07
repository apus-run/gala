module github.com/apus-run/gala/components/mail/resend

go 1.27

require (
	github.com/apus-run/gala/components/mail v0.18.1
	github.com/resend/resend-go/v3 v3.10.1
)

require (
	github.com/stretchr/testify v1.12.1 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
)

// TODO(release): 核心 v0.10.0 发布后删除本 replace（见设计文档 §12/§20，ADR-010）。
