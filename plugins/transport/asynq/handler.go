package asynq

import (
	"context"
	"fmt"

	"github.com/hibiken/asynq"

	"github.com/apus-run/gala/pkg/encoding"
)

// TypedHandler 是强类型异步任务处理函数。
type TypedHandler[T any] func(ctx context.Context, task *asynq.Task, payload *T) error

// RegisterHandler 为 Server 注册泛型强类型任务处理器。
func RegisterHandler[T any](
	srv *Server,
	pattern string,
	handler TypedHandler[T],
	opts ...TaskOption,
) error {
	if srv == nil {
		return ErrNilServer
	}
	if handler == nil {
		return ErrNilHandler
	}

	to := applyTaskOptions(opts...)
	codec := resolveCodec(to.codec, to.codecName)
	if codec == nil && to.codecName == "" {
		codec = resolveCodec(srv.opts.codec, srv.opts.codecName)
	}
	if codec == nil {
		return ErrNilCodec
	}

	retryOnDecodeErr := srv.opts.retryOnDecodeError
	raw := asynq.HandlerFunc(func(ctx context.Context, task *asynq.Task) error {
		var payload T
		if err := codec.Unmarshal(task.Payload(), &payload); err != nil {
			if retryOnDecodeErr {
				return err
			}
			return fmt.Errorf("%w: %w", asynq.SkipRetry, err)
		}
		return handler(ctx, task, &payload)
	})

	return srv.handle(pattern, raw, to.middlewares)
}

// NewTask 将强类型载荷编码为 *asynq.Task（codec 为 nil 时回退默认 json）。
func NewTask[T any](typename string, payload T, codec encoding.Codec, opts ...asynq.Option) (*asynq.Task, error) {
	if typename == "" {
		return nil, ErrEmptyPattern
	}
	if codec == nil {
		codec = encoding.GetCodec("json")
	}
	data, err := codec.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return asynq.NewTask(typename, data, opts...), nil
}

// Enqueue 编码强类型载荷并通过 *asynq.Client 投递任务。
func Enqueue[T any](
	ctx context.Context,
	client *asynq.Client,
	typename string,
	payload T,
	codec encoding.Codec,
	opts ...asynq.Option,
) (*asynq.TaskInfo, error) {
	if client == nil {
		return nil, ErrNilClient
	}
	task, err := NewTask(typename, payload, codec, opts...)
	if err != nil {
		return nil, err
	}
	return client.EnqueueContext(ctx, task)
}
