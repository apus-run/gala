package mq

import (
	"context"
	"fmt"
	"strings"

	"github.com/apus-run/gala/components/mq"
	"github.com/apus-run/gala/server"
	"github.com/apus-run/gala/server/middleware"
)

// TypedHandler processes a decoded message payload alongside its raw MessageExt.
// TypedHandler 处理已反序列化的强类型消息载荷及原始 MessageExt 元数据。
type TypedHandler[T any] func(ctx context.Context, msg *mq.MessageExt, payload *T) error

type handlerFunc func(context.Context, *mq.MessageExt) error

func (f handlerFunc) HandleMessage(ctx context.Context, msg *mq.MessageExt) error {
	return f(ctx, msg)
}

// RegisterSubscriber registers a typed message subscriber on srv.
// Incoming message bodies are unmarshaled into *T via the configured
// pkg/encoding.Codec and automatically wrapped with mq.WithScope (unless
// disabled via WithDisableScope).
// RegisterSubscriber 在 srv 上注册泛型强类型订阅处理器，自动使用 pkg/encoding.Codec
// 反序列化消息体为 *T，并默认套用 mq.WithScope 隔离每次投递的工作单元。
func RegisterSubscriber[T any](
	srv *Server,
	cfg mq.ConsumerConfig,
	handler TypedHandler[T],
	opts ...SubOption,
) error {
	if srv == nil {
		return ErrNilServer
	}
	if handler == nil {
		return ErrNilHandler
	}

	subOpts := applySubOptions(opts...)
	codec := subOpts.codec
	if codec == nil {
		codec = srv.opts.resolveCodec()
	}
	if codec == nil {
		return ErrNilCodec
	}

	raw := handlerFunc(func(ctx context.Context, msg *mq.MessageExt) error {
		if msg == nil {
			return ErrNilMessage
		}
		var payload T
		if err := codec.Unmarshal(msg.Body, &payload); err != nil {
			return fmt.Errorf("mq transport: unmarshal topic %q (%s): %w", msg.Topic, codec.Name(), err)
		}
		return handler(ctx, msg, &payload)
	})

	return srv.RegisterHandler(cfg, raw, opts...)
}

func (s *Server) wrapHandler(handler mq.ConsumerHandler, subMWs []middleware.Middleware) mq.ConsumerHandler {
	wrapped := handler

	mws := combineMiddlewares(s.opts.middlewares, subMWs)
	if len(mws) > 0 {
		chain := middleware.Chain(mws[0], mws[1:]...)
		nextHandler := wrapped
		wrapped = handlerFunc(func(ctx context.Context, msg *mq.MessageExt) error {
			_, err := chain(func(ctx context.Context, _ any) (any, error) {
				return nil, nextHandler.HandleMessage(ctx, msg)
			})(ctx, msg)
			return err
		})
	}

	if len(s.headerKeys) > 0 {
		keys := s.headerKeys
		nextHandler := wrapped
		wrapped = handlerFunc(func(ctx context.Context, msg *mq.MessageExt) error {
			if msg != nil && len(msg.Properties) > 0 {
				ctx = extractProperties(ctx, keys, msg.Properties)
			}
			return nextHandler.HandleMessage(ctx, msg)
		})
	}

	if !s.opts.disableScope {
		wrapped = mq.WithScope(wrapped)
	}
	return wrapped
}

func combineMiddlewares(serverMWs, subMWs []middleware.Middleware) []middleware.Middleware {
	total := len(serverMWs) + len(subMWs)
	if total == 0 {
		return nil
	}
	out := make([]middleware.Middleware, 0, total)
	out = append(out, serverMWs...)
	out = append(out, subMWs...)
	return out
}

func extractProperties(ctx context.Context, keys []server.HeaderKey, props map[string]string) context.Context {
	for _, k := range keys {
		if k.Lower == "" {
			continue
		}
		if v, ok := lookupProperty(props, k.Lower); ok {
			ctx = server.WithRequestMetadataValues(ctx, k.Lower, v)
		}
	}
	return ctx
}

func lookupProperty(props map[string]string, lowerKey string) (string, bool) {
	if v, ok := props[lowerKey]; ok {
		return v, true
	}
	for k, v := range props {
		if strings.EqualFold(k, lowerKey) {
			return v, true
		}
	}
	return "", false
}
