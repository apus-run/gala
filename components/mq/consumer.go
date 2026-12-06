package mq

import (
	"context"

	"github.com/apus-run/gala/pkg/scope"
)

// Consumer receives messages from a broker and dispatches them to a handler
// | Consumer 从 broker 接收消息并分发给处理器.
//
//go:generate mockgen -destination=mocks/consumer.go -package=mocks . Consumer
type Consumer interface {
	// Start begins consuming | Start 开始消费.
	Start() error
	// Close releases the consumer and its resources | Close 释放消费者及其资源.
	Close() error
	// RegisterHandler sets the handler invoked for each message | RegisterHandler 设置每条消息触发的处理器.
	RegisterHandler(ConsumerHandler)
}

// ConsumerHandler processes messages delivered by a Consumer | ConsumerHandler 处理 Consumer 投递的消息.
type ConsumerHandler interface {
	// HandleMessage processes one message; a non-nil error typically prevents
	// acknowledgement | HandleMessage 处理一条消息；返回非 nil 错误通常阻止确认.
	HandleMessage(context.Context, *MessageExt) error
}

// WithScope wraps a handler so each delivery, including a redelivery, starts
// a fresh work unit and inherits the caller's deadline and context values.
// A nil handler stays nil for the consumer's registration checks.
//
//	consumer.RegisterHandler(mq.WithScope(handler))
func WithScope(handler ConsumerHandler) ConsumerHandler {
	if handler == nil {
		return nil
	}
	return scopedHandler{next: handler}
}

type scopedHandler struct {
	next ConsumerHandler
}

func (h scopedHandler) HandleMessage(ctx context.Context, msg *MessageExt) error {
	return h.next.HandleMessage(scope.New(ctx), msg)
}
