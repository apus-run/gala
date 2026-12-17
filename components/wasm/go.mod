module github.com/apus-run/gala/components/wasm

go 1.27

require (
	github.com/apus-run/gala/pkg/ssrf v0.21.0
	github.com/tetratelabs/wazero v1.12.0
)

require golang.org/x/sys v0.48.0 // indirect

replace github.com/apus-run/gala/pkg/ssrf => ../../pkg/ssrf
