package webhooks

import (
	"context"
	"time"
)

// Publisher records events for delivery. It is the only interface business
// code needs | Publisher 记录待投递事件，业务代码只需要这一个接口.
type Publisher interface {
	// Publish validates ev and atomically records it and its tenant's matching
	// deliveries. Enforce a unique Event.Key. An exact replay (Event.Equal)
	// succeeds without new deliveries or notifications. A different type or
	// payload for the same key returns ErrEventConflict and changes nothing.
	// Retain a private copy of the payload.
	//
	// When ctx carries a transaction that the Store understands, the event
	// joins it and becomes visible only on commit. Publish returns an error
	// wrapping ErrInvalidEvent for an event that can never be accepted.
	//
	// Publish 校验后原子保存事件和同租户匹配的投递，复制原始载荷。以 (Tenant, ID)
	// 唯一约束保证并发幂等。完全相同的重发成功且无副作用，类型或载荷不同返回
	// ErrEventConflict。加入 ctx 中可识别的事务，提交后才可见。非法事件返回 ErrInvalidEvent。
	Publish(ctx context.Context, ev Event) error
}

// Store owns delivery state. All claims atomically check eligibility
// and issue a fresh lease per delivery, including under concurrent calls.
// Use the store's clock. Return independent snapshots. Expiry is exclusive.
// Worker operations must commit before returning. Database stores reject
// an ambient transaction on the same provider with ErrInTransaction.
// Store 持有投递状态。两种认领方式均用存储时钟原子检查资格、签发新租约并返回独立快照。
// 到达截止时刻即失租，并发调用也须满足相同约束。
type Store interface {
	// ClaimDue leases up to Limit pending, due, unleased deliveries of enabled,
	// unthrottled endpoints. Enforce capacity within each batch. Ordered stores must
	// determine the earliest unfinished delivery before filtering by due time.
	// ClaimDue 校验 req 后最多认领 Limit 条，批内也要更新端点额度。保序存储先确定
	// 每个端点最早未完成的投递，再判断时间和租约，不能跳过退避中的队首。
	ClaimDue(ctx context.Context, req ClaimRequest) ([]*Delivery, error)

	// Complete atomically checks the current token and expiry, validates out
	// against a, consumes the lease, records one attempt and applies out.
	// Return ErrLeaseLost or ErrInvalidOutcome without changing state on failure.
	// Endpoint throttles cover new deliveries too and never shorten an existing
	// throttle. Only terminal HTTP or network failures can trip the breaker.
	// Complete 在同一事务内校验令牌、有效期和 Outcome，消耗租约，记录尝试并执行决定。
	// 失租或无效结算不改变状态。端点限流覆盖新投递且只可延长。可选累计熔断在此事务处理。
	Complete(ctx context.Context, d *Delivery, a Attempt, out Outcome) error

	// Release consumes the same live lease as Complete and makes d pending
	// after delay without consuming an attempt. Stale leases return ErrLeaseLost.
	// Release 把 d 放回待投递集合，delay 之后到期，不消耗尝试次数；
	// 与 Complete 一样可返回 ErrLeaseLost。
	Release(ctx context.Context, d *Delivery, delay time.Duration) error
}

// ClaimRequest applies to both polling and hints | ClaimRequest 供轮询和提示认领共用。
type ClaimRequest struct {
	// DeliveryIDs narrows the candidate set. Nil polls all endpoints. An
	// explicit empty slice selects nothing. Ignore unknown and duplicate IDs.
	// DeliveryIDs 为 nil 时轮询全部，非 nil 空切片不认领。忽略未知或重复 ID。
	DeliveryIDs []string
	// Limit cannot exceed the worker slots reserved before claiming.
	// Limit 不得超过认领前已取得的工作名额。
	Limit int
	// Lease must cover sending and writeback | Lease 须覆盖发送与写回。
	Lease time.Duration
}

// Validate rejects unbounded or expired-on-arrival claims.
// Validate 拒绝无效的认领数量和租约。
func (r ClaimRequest) Validate() error {
	if r.Limit <= 0 || r.Lease <= 0 {
		return ErrInvalidClaim
	}
	return nil
}

// PublishNotifier is an optional capability of a Store: telling the Engine
// that new deliveries exist. fn is called after the publishing transaction
// has committed, never inside it, and may be called from any goroutine.
// Calling OnPublish again replaces fn.
//
// PublishNotifier 是 Store 的可选能力：通知 Engine 有新的投递。fn 在发布所在事务
// 提交之后调用，绝不在事务内；可在任意 goroutine 调用。再次调用 OnPublish 会替换 fn。
type PublishNotifier interface {
	OnPublish(fn func(deliveryIDs []string))
}
