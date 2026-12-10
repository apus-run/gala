package grpc

import (
	"context"
	"crypto/tls"
	"net"
	"slices"

	"google.golang.org/grpc"

	"github.com/apus-run/gala/server"
)

// RegisterFunc registers services on a gRPC registrar | RegisterFunc 在 gRPC registrar 上注册服务.
type RegisterFunc func(grpc.ServiceRegistrar)

// ServerOption 是一个函数类型，用于设置 ServerOptions 的各个字段。
// ServerOption is a function type that sets the fields of ServerOptions.
type ServerOption interface {
	apply(*ServerOptions)
}

// ServerOptionFunc adapts a plain function to ServerOption.
// ServerOptionFunc 把普通函数适配为 ServerOption.
type ServerOptionFunc func(*ServerOptions)

// apply runs the adapted function | apply 执行被适配的函数.
func (f ServerOptionFunc) apply(o *ServerOptions) { f(o) }

// ServerOptions 定义了服务器的配置选项。
// ServerOptions holds the server configuration.
type ServerOptions struct {
	// baseCtx 是服务器的基础上下文。
	// baseCtx is the base context of the server.
	baseCtx context.Context
	// network 指定服务器监听的网络类型，如 "tcp" 或 "udp"。
	// network is the listening network type, e.g. "tcp" or "udp".
	network string
	// addr 指定服务器监听的地址。
	// addr is the listening address.
	addr string
	// lis is the server listener | lis 是服务器的监听器.
	lis net.Listener
	// grpcOpts 指定 gRPC 服务器的选项。
	// grpcOpts are the gRPC server options.
	grpcOpts []grpc.ServerOption
	// tlsConf 指定 TLS 配置。
	// tlsConf is the TLS configuration.
	tlsConf *tls.Config

	// disableReflection 指定是否禁用 gRPC 反射服务。
	// disableReflection disables the gRPC reflection service.
	disableReflection bool
	// hideInternalErrors 指定是否启用生产环境内部错误脱敏拦截器（默认关闭）。
	// hideInternalErrors enables redacting internal errors before sending them to clients.
	hideInternalErrors bool
	// metadataHeaders lists incoming metadata keys to extract; an empty list disables extraction.
	// metadataHeaders 指定要提取的入站元数据键；空列表禁用提取。
	metadataHeaders []string
}

// DefaultOptions returns a new ServerOptions holding the package defaults | DefaultOptions 返回持有包默认值的 ServerOptions.
func DefaultOptions() *ServerOptions {
	return &ServerOptions{
		baseCtx:         context.Background(),
		network:         "tcp",
		addr:            ":0",
		metadataHeaders: slices.Clone(server.DefaultMetadataHeaders),
	}
}

// NewServerOptions returns a new ServerOptions with the package defaults.
// NewServerOptions 返回带包默认值的 ServerOptions.
//
// Deprecated: use DefaultOptions | 已废弃，改用 DefaultOptions.
func NewServerOptions() *ServerOptions { return DefaultOptions() }

// NewOptions builds ServerOptions from the defaults, then applies opts in order | NewOptions 从默认值出发按顺序应用 opts 构造 ServerOptions.
func NewOptions(opts ...ServerOption) *ServerOptions {
	o := DefaultOptions()
	o.Apply(opts...)
	return o
}

// Apply 按顺序原地应用选项，不重置默认值、不做校验。
// Apply applies the options in place, in order; it neither resets defaults nor validates.
func (o *ServerOptions) Apply(opts ...ServerOption) {
	for _, opt := range opts {
		if opt != nil {
			opt.apply(o)
		}
	}
}

// WithNetwork 设置服务器监听的网络类型。
// WithNetwork sets the listening network type.
func WithNetwork(network string) ServerOption {
	return ServerOptionFunc(func(options *ServerOptions) { options.network = network })
}

// WithAddress 设置服务器监听的地址。
// WithAddress sets the listening address.
func WithAddress(address string) ServerOption {
	return ServerOptionFunc(func(options *ServerOptions) { options.addr = address })
}

// WithTlsConfig 设置服务器的 TLS 配置。
// WithTlsConfig sets the server TLS configuration.
func WithTlsConfig(tlsConfig *tls.Config) ServerOption {
	return ServerOptionFunc(func(options *ServerOptions) { options.tlsConf = tlsConfig })
}

// WithDisableReflection disables the gRPC reflection service | WithDisableReflection 禁用 gRPC 反射服务.
func WithDisableReflection(disableReflection bool) ServerOption {
	return ServerOptionFunc(func(options *ServerOptions) { options.disableReflection = disableReflection })
}

// WithListener 设置服务器的监听器。
// WithListener sets the server listener.
func WithListener(listener net.Listener) ServerOption {
	return ServerOptionFunc(func(options *ServerOptions) { options.lis = listener })
}

// WithBaseContext 设置服务器的基础上下文。
// WithBaseContext supplies fallback values and cancellation to RPCs. Values on the RPC
// take precedence over Start context values, which take precedence over this base.
// RPC 自身的值优先，其次是 Start 上下文，最后回退到此基础上下文；基础上下文的取消会传递给 RPC。
func WithBaseContext(baseCtx context.Context) ServerOption {
	return ServerOptionFunc(func(options *ServerOptions) { options.baseCtx = baseCtx })
}

// WithGrpcOptions appends gRPC server options. Use grpc.ChainUnaryInterceptor
// or grpc.ChainStreamInterceptor to access baseCtx and extracted RequestMetadata
// from custom interceptors.
// WithGrpcOptions 设置 gRPC 服务器的选项。若需在自定义拦截器中访问 baseCtx
// 与自动提取的 RequestMetadata，请使用 grpc.ChainUnaryInterceptor / grpc.ChainStreamInterceptor。
func WithGrpcOptions(grpcOpts ...grpc.ServerOption) ServerOption {
	return ServerOptionFunc(func(options *ServerOptions) {
		options.grpcOpts = append(options.grpcOpts, grpcOpts...)
	})
}

// WithMetadataHeaders sets the incoming gRPC metadata keys automatically
// extracted into [server.RequestMetadata]. Passing no keys disables extraction.
// WithMetadataHeaders 设置自动提取到 [server.RequestMetadata] 的入站 gRPC 元数据键；
// 不传参数时禁用自动提取。
func WithMetadataHeaders(headers ...string) ServerOption {
	return ServerOptionFunc(func(options *ServerOptions) {
		options.metadataHeaders = slices.Clone(headers)
	})
}

// WithHideInternalErrors enables or disables production error redaction for
// unary and streaming RPCs (default false). When enabled, the redaction
// interceptor is mounted after baseContextInterceptor and before options.grpcOpts,
// logging original redacted errors via slog.ErrorContext.
// WithHideInternalErrors 开关生产环境内部错误脱敏（默认关闭）。启用时挂载在
// baseContextInterceptor 之后、options.grpcOpts 之前，并默认通过 slog.ErrorContext 记录原始错误。
func WithHideInternalErrors(hide bool) ServerOption {
	return ServerOptionFunc(func(options *ServerOptions) {
		options.hideInternalErrors = hide
	})
}
