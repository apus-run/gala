module github.com/apus-run/gala/pkg/encoding/yaml

go 1.27

require (
	github.com/apus-run/gala/pkg/encoding v0.17.1
	gopkg.in/yaml.v3 v3.0.1
)

require github.com/kr/text v0.2.0 // indirect

replace github.com/apus-run/gala/pkg/encoding => ..
