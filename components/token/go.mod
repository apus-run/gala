module github.com/apus-run/gala/components/token

go 1.27

require (
	github.com/apus-run/gala/pkg/jwtx v0.17.1
	github.com/apus-run/gala/pkg/option v0.17.1
	github.com/golang-jwt/jwt/v5 v5.3.1
	github.com/stretchr/testify v1.12.1
)

require (
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	golang.org/x/crypto v0.57.0 // indirect
)

replace github.com/apus-run/gala/components/token => ../token

// 本地开发用：jwtx 发新 tag 后删掉这行，把上面的 require 提到该版本
replace github.com/apus-run/gala/pkg/jwtx => ../../pkg/jwtx
