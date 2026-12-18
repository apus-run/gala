package gateway

import (
	"context"
	"net/http"
	"slices"

	"google.golang.org/grpc/metadata"

	"github.com/apus-run/gala/server"
)

// Paralus Gateway annotations | Paralus 网关注解.
const (
	// GatewayRequest marks a request that passed the gateway | 标记经过网关的请求.
	GatewayRequest = "x-gateway-request"
	// GatewayURL is the escaped request path | 请求的转义路径.
	GatewayURL = "x-gateway-url"
	// GatewaySessionCookie is the session cookie name | 会话 cookie 名.
	GatewaySessionCookie = "ory_kratos_session"
	// GatewayAPIKey carries the session token | 会话令牌 header.
	GatewayAPIKey = "X-Session-Token"
	// APIKey carries the key id | 携带 key id 的请求头.
	APIKey = "X-API-KEYID" //nolint:gosec // HTTP header name, not a credential.
	// APIKeyToken carries the api token | api 令牌 header.
	APIKeyToken = "X-API-TOKEN" //nolint:gosec // HTTP header name, not a credential.
	// GatewayMethod is the HTTP method | HTTP 方法.
	GatewayMethod = "x-gateway-method"
	// UserAgent is the client user agent | 客户端 User-Agent.
	UserAgent = "x-gateway-user-agent"
	// Host is the request host | 请求 Host.
	Host = "x-gateway-host"
	// RemoteAddr is the client address | 客户端地址.
	RemoteAddr = "x-gateway-remote-addr"
)

// ParalusGatewayAnnotator adds paralus gateway specific annotations, skipping
// empty values and safely handling nil requests.
// ParalusGatewayAnnotator 注入 paralus 网关特有的元数据，自动跳过空值并安全处理 nil 请求.
var ParalusGatewayAnnotator AnnotatorFunc = func(_ context.Context, r *http.Request) metadata.MD {
	md := metadata.MD{}
	if r == nil {
		return md
	}
	set := func(k, v string) {
		if v != "" {
			md.Set(k, v)
		}
	}
	md.Set(GatewayRequest, "true")
	if r.URL != nil {
		set(GatewayURL, r.URL.EscapedPath())
	}
	set(GatewayAPIKey, r.Header.Get(GatewayAPIKey))
	set(APIKey, r.Header.Get(APIKey))
	set(APIKeyToken, r.Header.Get(APIKeyToken))
	set(GatewayMethod, r.Method)
	set(UserAgent, r.UserAgent())
	set(Host, r.Host)
	set(RemoteAddr, r.RemoteAddr)
	return md
}

// DefaultMetadataHeaders are the standard gala request-metadata headers
// forwarded from HTTP requests into gRPC incoming metadata by
// [DefaultMetadataAnnotator].
// DefaultMetadataHeaders 是 [DefaultMetadataAnnotator] 默认从 HTTP 请求头透传到
// gRPC metadata 的标准 gala 请求元数据头。
var DefaultMetadataHeaders = []string{
	server.HeaderTraceID,
	server.HeaderUserID,
	server.HeaderColorTag,
}

// HeaderAnnotator returns an [AnnotatorFunc] that copies the specified HTTP
// request headers into lowercase gRPC metadata keys, preserving repeated values in order.
// HeaderAnnotator 返回一个 [AnnotatorFunc]，将指定 HTTP 请求头按小写键名透传到
// gRPC metadata，保留重复值及其顺序。
func HeaderAnnotator(headers ...string) AnnotatorFunc {
	keys := slices.Clone(headers)
	return func(_ context.Context, r *http.Request) metadata.MD {
		if r == nil {
			return nil
		}
		return metadata.MD(server.SelectRequestHeaders(keys, r.Header.Values))
	}
}

// DefaultMetadataAnnotator explicitly opts into forwarding [DefaultMetadataHeaders] from HTTP requests
// into gRPC metadata.
// 显式启用 DefaultMetadataAnnotator 时，将 [DefaultMetadataHeaders] 从 HTTP 请求透传到 gRPC metadata。
var DefaultMetadataAnnotator = HeaderAnnotator(DefaultMetadataHeaders...)
