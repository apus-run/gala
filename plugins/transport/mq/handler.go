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
	subOpts := applySubOptions(opts...)
	raw, err := buildTypedHandler(srv, handler, &subOpts)
	if err != nil {
		return err
	}
	return srv.registerHandler(cfg, raw, subOpts)
}

// RegisterConsumerSubscriber registers a typed message subscriber bound to an
// externally constructed mq.Consumer under key.
// RegisterConsumerSubscriber 为外部传入的 mq.Consumer 注册泛型强类型订阅处理器。
func RegisterConsumerSubscriber[T any](
	srv *Server,
	key string,
	consumer mq.Consumer,
	handler TypedHandler[T],
	opts ...SubOption,
) error {
	subOpts := applySubOptions(opts...)
	raw, err := buildTypedHandler(srv, handler, &subOpts)
	if err != nil {
		return err
	}
	return srv.registerConsumer(key, consumer, raw, subOpts)
}

func buildTypedHandler[T any](
	srv *Server,
	handler TypedHandler[T],
	subOpts *subOptions,
) (mq.ConsumerHandler, error) {
	if srv == nil {
		return nil, ErrNilServer
	}
	if handler == nil {
		return nil, ErrNilHandler
	}

	codec := resolveCodec(subOpts.codec, subOpts.codecName)
	if codec == nil && subOpts.codecName == "" {
		codec = resolveCodec(srv.opts.codec, srv.opts.codecName)
	}
	if codec == nil {
		return nil, ErrNilCodec
	}

	return handlerFunc(func(ctx context.Context, msg *mq.MessageExt) error {
		if msg == nil {
			return ErrNilMessage
		}
		var payload T
		if err := codec.Unmarshal(msg.Body, &payload); err != nil {
			return fmt.Errorf("mq transport: unmarshal topic %q (%s): %w", msg.Topic, codec.Name(), err)
		}
		return handler(ctx, msg, &payload)
	}), nil
}

func (s *Server) wrapHandler(handler mq.ConsumerHandler, subMWs []middleware.Middleware) mq.ConsumerHandler {
	wrapped := handler

	if n := len(s.opts.middlewares) + len(subMWs); n > 0 {
		mws := make([]middleware.Middleware, 0, n)
		mws = append(mws, s.opts.middlewares...)
		mws = append(mws, subMWs...)
		nextHandler := wrapped
		endpoint := middleware.Chain(mws[0], mws[1:]...)(func(ctx context.Context, req any) (any, error) {
			msg, _ := req.(*mq.MessageExt)
			return nil, nextHandler.HandleMessage(ctx, msg)
		})
		wrapped = handlerFunc(func(ctx context.Context, msg *mq.MessageExt) error {
			_, err := endpoint(ctx, msg)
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
