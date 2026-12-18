package grpc

import (
	"context"
	"errors"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const defaultHiddenErrorMessage = "internal server error"

// HideErrorCallback is invoked before a non-public error is replaced with a
// redacted status, allowing callers to log or report the original error.
// HideErrorCallback 在敏感错误被脱敏替换前调用，便于记录或上报原始错误。
type HideErrorCallback func(ctx context.Context, fullMethod string, origErr error)

// HideErrorOption configures [HideErrorsUnaryInterceptor] and
// [HideErrorsStreamInterceptor] | HideErrorOption 配置错误脱敏拦截器。
type HideErrorOption func(*hideErrorConfig)

type hideErrorConfig struct {
	message  string
	onHidden HideErrorCallback
}

// WithHideErrorMessage overrides the generic client-facing message used when
// redacting internal errors (default: "internal server error").
// WithHideErrorMessage 覆盖脱敏后的通用对外提示文案（默认 "internal server error"）。
func WithHideErrorMessage(msg string) HideErrorOption {
	return func(c *hideErrorConfig) {
		c.message = msg
	}
}

// WithHideErrorCallback registers a callback invoked with the original error
// whenever an error is redacted | WithHideErrorCallback 注册脱敏前记录原始错误的回调。
func WithHideErrorCallback(fn HideErrorCallback) HideErrorOption {
	return func(c *hideErrorConfig) {
		c.onHidden = fn
	}
}

func newHideErrorConfig(opts ...HideErrorOption) hideErrorConfig {
	cfg := hideErrorConfig{message: defaultHiddenErrorMessage}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.message == "" {
		cfg.message = defaultHiddenErrorMessage
	}
	return cfg
}

// HideErrorsUnaryInterceptor redacts wrapped status errors, wrapped/joined
// context errors, and plain Go errors so internal details (SQL, addresses,
// credentials) never leak to gRPC clients.
// HideErrorsUnaryInterceptor 对包装的 status 错误、包装/组合的 context 错误以及普通 Go 错误
// 进行脱敏，防止内部 SQL、地址或连接串泄露给 gRPC 客户端。
func HideErrorsUnaryInterceptor(opts ...HideErrorOption) grpc.UnaryServerInterceptor {
	cfg := newHideErrorConfig(opts...)
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		resp, err := handler(ctx, req)
		replaced, out := hideGRPCError(err, cfg.message)
		if replaced && cfg.onHidden != nil {
			fullMethod := ""
			if info != nil {
				fullMethod = info.FullMethod
			}
			cfg.onHidden(ctx, fullMethod, err)
		}
		return resp, out
	}
}

// HideErrorsStreamInterceptor is the streaming counterpart of
// [HideErrorsUnaryInterceptor] | HideErrorsStreamInterceptor 是流式 RPC 版本的错误脱敏拦截器。
func HideErrorsStreamInterceptor(opts ...HideErrorOption) grpc.StreamServerInterceptor {
	cfg := newHideErrorConfig(opts...)
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		err := handler(srv, ss)
		replaced, out := hideGRPCError(err, cfg.message)
		if replaced && cfg.onHidden != nil {
			fullMethod := ""
			if info != nil {
				fullMethod = info.FullMethod
			}
			cfg.onHidden(ss.Context(), fullMethod, err)
		}
		return out
	}
}

// hideGRPCError preserves bare gRPC status errors and bare context errors,
// while redacting wrapped status errors (preserving their code, downgrading
// wrapped codes.OK to codes.Internal), wrapped/joined context errors, and
// plain Go errors.
func hideGRPCError(err error, msg string) (replaced bool, out error) {
	if err == nil {
		return false, nil
	}
	if msg == "" {
		msg = defaultHiddenErrorMessage
	}

	if st, ok := status.FromError(err); ok {
		// Pass through bare, non-OK gRPC status errors only. Wrapped status errors,
		// codes.OK status errors, and GRPCStatus() wrappers that carry an underlying
		// cause (e.g. errorsx.FromError(internalErr)) must be redacted.
		if _, direct := err.(interface{ GRPCStatus() *status.Status }); direct &&
			st.Code() != codes.OK && !hasWrappedCause(err) {
			return false, err
		}
		if st.Code() == codes.OK {
			return true, status.Error(codes.Internal, msg)
		}
		return true, status.Error(st.Code(), msg)
	}

	for _, ctxErr := range []error{context.Canceled, context.DeadlineExceeded} {
		if !errors.Is(err, ctxErr) {
			continue
		}
		// Direct equality rather than errors.Unwrap(err) == nil so errors.Join(ctxErr, internalErr)
		// (which implements Unwrap() []error) cannot bypass redaction.
		if err == ctxErr { //nolint:errorlint // Only the bare context error is safe to pass through.
			return false, err
		}
		return true, status.FromContextError(ctxErr).Err()
	}

	return true, status.Error(codes.Internal, msg)
}

func hasWrappedCause(err error) bool {
	if errors.Unwrap(err) != nil {
		return true
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, sub := range joined.Unwrap() {
			if sub != nil {
				return true
			}
		}
	}
	return false
}
