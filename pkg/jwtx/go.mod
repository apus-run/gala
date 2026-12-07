module github.com/apus-run/gala/pkg/jwtx

go 1.27

require (
	github.com/golang-jwt/jwt/v5 v5.3.1
	github.com/stretchr/testify v1.12.1
	golang.org/x/crypto v0.57.0
)

require go.yaml.in/yaml/v3 v3.0.5 // indirect

replace github.com/apus-run/gala/pkg/jwtx => ../jwtx
