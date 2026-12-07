module github.com/apus-run/gala/components/ginx/examples

go 1.27

require (
	github.com/alicebob/miniredis/v2 v2.40.0
	github.com/apus-run/gala/components/authn v0.17.1
	github.com/apus-run/gala/components/ginx v0.17.1
	github.com/apus-run/gala/components/ginx/middlewares/accesslog v0.17.1
	github.com/apus-run/gala/components/ginx/middlewares/activelimit/locallimit v0.17.1
	github.com/apus-run/gala/components/ginx/middlewares/activelimit/ratelimit v0.17.1
	github.com/apus-run/gala/components/ginx/middlewares/activelimit/redislimit v0.17.1
	github.com/apus-run/gala/components/ginx/middlewares/auth v0.17.1
	github.com/apus-run/gala/components/ginx/middlewares/casbin v0.17.1
	github.com/apus-run/gala/components/ginx/middlewares/circuitbreaker v0.17.1
	github.com/apus-run/gala/components/ginx/middlewares/cors v0.17.1
	github.com/apus-run/gala/components/ginx/middlewares/cost v0.17.1
	github.com/apus-run/gala/components/ginx/middlewares/crawlerdetect v0.17.3
	github.com/apus-run/gala/components/ginx/middlewares/error v0.17.1
	github.com/apus-run/gala/components/ginx/middlewares/gzip v0.17.1
	github.com/apus-run/gala/components/ginx/middlewares/helmet v0.17.1
	github.com/apus-run/gala/components/ginx/middlewares/metrics v0.17.1
	github.com/apus-run/gala/components/ginx/middlewares/recovery v0.17.1
	github.com/apus-run/gala/components/ginx/middlewares/requstid v0.17.1
	github.com/apus-run/gala/components/ginx/middlewares/secure v0.17.1
	github.com/apus-run/gala/components/ginx/middlewares/static v0.17.1
	github.com/apus-run/gala/components/ginx/middlewares/timeout v0.17.1
	github.com/apus-run/gala/components/ginx/middlewares/tracing v0.17.1
	github.com/apus-run/gala/components/sse v0.17.1
	github.com/apus-run/gala/pkg/errcode v0.17.4
	github.com/gin-gonic/gin v1.12.0
	github.com/redis/go-redis/v9 v9.23.0
	github.com/stretchr/testify v1.12.1
)

require (
	github.com/andybalholm/brotli v1.2.6 // indirect
	github.com/apus-run/gala/components/ecache v0.17.1 // indirect
	github.com/apus-run/gala/components/token v0.17.1 // indirect
	github.com/apus-run/gala/pkg/jwtx v0.17.1 // indirect
	github.com/apus-run/gala/pkg/lang v0.17.1 // indirect
	github.com/apus-run/gala/pkg/option v0.17.1 // indirect
	github.com/beorn7/perks v1.0.1 // indirect
	github.com/bytedance/gopkg v0.1.3 // indirect
	github.com/bytedance/sonic v1.15.0 // indirect
	github.com/bytedance/sonic/loader v0.5.0 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/cloudwego/base64x v0.1.6 // indirect
	github.com/fatih/color v1.19.0 // indirect
	github.com/gabriel-vasile/mimetype v1.4.12 // indirect
	github.com/gin-contrib/sse v1.1.0 // indirect
	github.com/go-logr/logr v1.4.3 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/go-playground/locales v0.14.1 // indirect
	github.com/go-playground/universal-translator v0.18.1 // indirect
	github.com/go-playground/validator/v10 v10.30.1 // indirect
	github.com/goccy/go-json v0.10.5 // indirect
	github.com/goccy/go-yaml v1.19.2 // indirect
	github.com/golang-jwt/jwt/v5 v5.3.1 // indirect
	github.com/gorilla/websocket v1.5.3 // indirect
	github.com/json-iterator/go v1.1.12 // indirect
	github.com/klauspost/compress v1.20.3 // indirect
	github.com/klauspost/cpuid/v2 v2.4.0 // indirect
	github.com/leodido/go-urn v1.4.0 // indirect
	github.com/mattn/go-colorable v0.1.15 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/modern-go/concurrent v0.0.0-20180306012644-bacd9c7ef1dd // indirect
	github.com/modern-go/reflect2 v1.0.2 // indirect
	github.com/munnerz/goautoneg v0.0.0-20191010083416-a7dc8b61c822 // indirect
	github.com/pelletier/go-toml/v2 v2.2.4 // indirect
	github.com/prometheus/client_golang v1.23.2 // indirect
	github.com/prometheus/client_model v0.6.2 // indirect
	github.com/prometheus/common v0.66.1 // indirect
	github.com/prometheus/procfs v0.16.1 // indirect
	github.com/quic-go/qpack v0.6.0 // indirect
	github.com/quic-go/quic-go v0.59.0 // indirect
	github.com/twitchyliquid64/golang-asm v0.15.1 // indirect
	github.com/ugorji/go/codec v1.3.1 // indirect
	github.com/unrolled/secure v1.17.0 // indirect
	github.com/yuin/gopher-lua v1.1.1 // indirect
	go.mongodb.org/mongo-driver/v2 v2.5.0 // indirect
	go.opentelemetry.io/auto/sdk v1.2.1 // indirect
	go.opentelemetry.io/contrib v1.37.0 // indirect
	go.opentelemetry.io/otel v1.44.0 // indirect
	go.opentelemetry.io/otel/metric v1.44.0 // indirect
	go.opentelemetry.io/otel/trace v1.44.0 // indirect
	go.uber.org/atomic v1.12.0 // indirect
	go.yaml.in/yaml/v2 v2.4.2 // indirect
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	golang.org/x/arch v0.22.0 // indirect
	golang.org/x/crypto v0.57.0 // indirect
	golang.org/x/net v0.60.0 // indirect
	golang.org/x/sys v0.48.0 // indirect
	golang.org/x/text v0.42.0 // indirect
	golang.org/x/time v0.14.0 // indirect
	google.golang.org/protobuf v1.36.11 // indirect
)

replace (
	github.com/apus-run/gala/components/authn => ../../authn
	github.com/apus-run/gala/components/ginx => ../
	github.com/apus-run/gala/components/ginx/middlewares/accesslog => ../middlewares/accesslog
	github.com/apus-run/gala/components/ginx/middlewares/activelimit/locallimit => ../middlewares/activelimit/locallimit
	github.com/apus-run/gala/components/ginx/middlewares/activelimit/ratelimit => ../middlewares/activelimit/ratelimit
	github.com/apus-run/gala/components/ginx/middlewares/activelimit/redislimit => ../middlewares/activelimit/redislimit
	github.com/apus-run/gala/components/ginx/middlewares/auth => ../middlewares/auth
	github.com/apus-run/gala/components/ginx/middlewares/casbin => ../middlewares/casbin
	github.com/apus-run/gala/components/ginx/middlewares/circuitbreaker => ../middlewares/circuitbreaker
	github.com/apus-run/gala/components/ginx/middlewares/cors => ../middlewares/cors
	github.com/apus-run/gala/components/ginx/middlewares/cost => ../middlewares/cost
	github.com/apus-run/gala/components/ginx/middlewares/crawlerdetect => ../middlewares/crawlerdetect
	github.com/apus-run/gala/components/ginx/middlewares/error => ../middlewares/error
	github.com/apus-run/gala/components/ginx/middlewares/gzip => ../middlewares/gzip
	github.com/apus-run/gala/components/ginx/middlewares/helmet => ../middlewares/helmet
	github.com/apus-run/gala/components/ginx/middlewares/metrics => ../middlewares/metrics
	github.com/apus-run/gala/components/ginx/middlewares/recovery => ../middlewares/recovery
	github.com/apus-run/gala/components/ginx/middlewares/requstid => ../middlewares/requstid
	github.com/apus-run/gala/components/ginx/middlewares/secure => ../middlewares/secure
	github.com/apus-run/gala/components/ginx/middlewares/static => ../middlewares/static
	github.com/apus-run/gala/components/ginx/middlewares/timeout => ../middlewares/timeout
	github.com/apus-run/gala/components/ginx/middlewares/tracing => ../middlewares/tracing
	github.com/apus-run/gala/components/sse => ../../sse
	github.com/apus-run/gala/pkg/errcode => ../../../pkg/errcode
)

replace gopkg.in/fsnotify.v1 => github.com/fsnotify/fsnotify v1.4.9
