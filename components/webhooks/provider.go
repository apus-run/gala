package webhooks

import (
	"context"
	"time"
)

// Handler consumes one wake-up hint. It has no result: once a hint has been
// consumed it is finished, and what became of the delivery is recorded in the
// Store, never reported back through the Provider.
//
// Handlers return promptly. The Engine queues only the ID, dropping it when
// full or malformed. Workers share slots with polling, reserve capacity before
// claiming, and check Delivery.CanStart before sending. Never hold a lease
// while waiting for a slot or retain the handler's ctx after return.
//
// Handler 消费一条唤醒提示，没有返回值：提示被消费即完成，投递结果记录在 Store 中，
// 不经 Provider 回传。Handler 仅将 ID 交给有界队列，满载或格式错误可直接丢弃。
// 与轮询共用名额，先取得名额再认领，发送前检查 Delivery.CanStart。
// 禁止持租排队，Handler 返回后不得继续使用其 ctx。
type Handler func(ctx context.Context, deliveryID string)

// Provider carries "this delivery may be due" hints to the Engine. It is a
// wake-up transport, not a source of truth: hints may be dropped, duplicated,
// reordered, early or late, and the Engine stays correct regardless because
// the Store re-checks eligibility and polling covers lost hints. A healthy
// backend must make progress on repeated immediate pushes.
//
// A Provider does not own the lifecycle of what lies beneath it. Whoever
// created the underlying consumer, queue server or connection starts and
// stops it, as an http.Handler leaves that to its http.Server.
//
// Provider 传递“某条投递可能到期了”的提示。它是唤醒通道而非事实来源：提示可丢、
// 可重复、可乱序、可早到、可晚到。Store 重新核对资格，轮询兜底。健康后端应能
// 送达反复推送的即时提示。Provider 不拥有底层的生命周期：谁创建了底层的
// 消费者、队列 server 或连接，谁负责启停（如同 http.Handler 把它留给 http.Server）。
type Provider interface {
	// Push registers a hint for deliveryID. An at that is not after now means
	// as soon as possible. For a later at the implementation may deliver the
	// hint then, deliver it immediately, or drop it. Push must not block for
	// want of a consumer, and may return an error when ctx is done.
	//
	// Push 为 deliveryID 登记一条提示。at 不晚于当前时间表示尽快；晚于当前时间时，
	// 实现可以到点送达、立即送达或直接丢弃。Push 不得因无人消费而阻塞；
	// ctx 结束时可返回错误。
	Push(ctx context.Context, deliveryID string, at time.Time) error

	// Subscribe registers h. It may be called once, and before consumption
	// starts. A second call returns an error wrapping ErrAlreadySubscribed.
	// It does not start consumption. h may be called concurrently. Isolate
	// handler panics and stop calling h once the consumer has stopped.
	//
	// Subscribe 登记 h。只能调用一次，且早于消费开始；第二次调用返回包装
	// ErrAlreadySubscribed 的错误。它不启动消费。h 可能被并发调用，
	// 须隔离单次回调的 panic，底层消费者停止之后不再调用。
	Subscribe(h Handler) error
}
