package retry

import (
	"math"
	"sync"
	"time"
)

const (
	defaultBudgetTTL          = 10 * time.Second
	defaultBudgetRatio        = 0.2
	defaultBudgetMinPerSecond = 10
)

// BudgetConfig configures a [Budget] that caps retry volume relative to
// first-attempt traffic | BudgetConfig 配置用于限制重试比例的 [Budget]。
//
// Over the rolling TTL window (rounded up to whole seconds, minimum 1s), a
// retry is allowed while:
//
//	withdrawals + 1 <= Ratio * deposits + MinPerSecond * ttlSeconds
//
// Negative or NaN Ratio values are treated as 0. If both Ratio and MinPerSecond
// resolve to 0, default values (Ratio 0.2, MinPerSecond 10) are applied so a
// zero BudgetConfig never silently disables all retries.
type BudgetConfig struct {
	// Ratio is the maximum number of retries per first attempt (default 0.2).
	// Ratio 是每次首次尝试允许的重试比例（默认 0.2）。
	Ratio float64
	// MinPerSecond is the baseline retries allowed per second regardless of traffic (default 10).
	// MinPerSecond 是低流量下每秒保底允许的重试次数（默认 10）。
	MinPerSecond int
	// TTL is the rolling window duration (default 10s, rounded up to whole seconds, minimum 1s).
	// TTL 是滑动统计窗口时长（默认 10s，向上取整到整秒，最小 1s）。
	TTL time.Duration
}

// Budget limits retries across concurrent callers sharing an upstream dependency
// to prevent retry storms | Budget 在共享同一上游的并发调用间限制重试配额，防止重试风暴。
//
// Call [Budget.Deposit] once per top-level call before its first attempt (never
// inside the retry loop), [Budget.TryWithdraw] before waiting for each retry,
// and [Budget.Refund] if that wait is canceled before the retry runs.
type Budget struct {
	mu    sync.Mutex
	ratio float64
	floor float64
	slots []budgetSlot
	now   func() time.Time
	start time.Time
}

type budgetSlot struct {
	second      int64
	deposits    int
	withdrawals int
}

// NewBudget constructs a [Budget] from cfg | NewBudget 按 cfg 构造 [Budget]。
func NewBudget(cfg BudgetConfig) *Budget {
	return newBudget(cfg, time.Now)
}

func newBudget(cfg BudgetConfig, now func() time.Time) *Budget {
	ttl := cfg.TTL
	if ttl <= 0 {
		ttl = defaultBudgetTTL
	}

	seconds := max(int(math.Ceil(ttl.Seconds())), 1)

	// Use "> 0" rather than max(cfg.Ratio, 0) so NaN becomes 0 instead of propagating.
	ratio := 0.0
	if cfg.Ratio > 0 {
		ratio = cfg.Ratio
	}
	minPerSecond := max(cfg.MinPerSecond, 0)

	if ratio == 0 && minPerSecond == 0 {
		ratio = defaultBudgetRatio
		minPerSecond = defaultBudgetMinPerSecond
	}

	return &Budget{
		ratio: ratio,
		floor: float64(minPerSecond * seconds),
		slots: make([]budgetSlot, seconds),
		now:   now,
		start: now(),
	}
}

// Deposit records one top-level first attempt | Deposit 记录一次顶层首次尝试。
func (b *Budget) Deposit() {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.current().deposits++
}

// Allows reports whether the budget currently has room for one more retry
// without consuming it | Allows 返回当前配额是否允许再进行一次重试（不扣减配额）。
func (b *Budget) Allows() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.hasRoom(b.current())
}

// TryWithdraw consumes one retry from the budget if room is available,
// returning the slot second for a potential [Budget.Refund].
// TryWithdraw 尝试扣减一次重试配额并返回槽位序号供 [Budget.Refund] 归还。
func (b *Budget) TryWithdraw() (second int64, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	slot := b.current()
	if !b.hasRoom(slot) {
		return 0, false
	}

	slot.withdrawals++
	return slot.second, true
}

// Refund returns a previously withdrawn retry to its slot if that slot is still
// within the active window | Refund 在槽位尚未过期时归还已扣减的重试配额。
func (b *Budget) Refund(second int64) {
	if second < 0 {
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if s := &b.slots[second%int64(len(b.slots))]; s.second == second && s.withdrawals > 0 {
		s.withdrawals--
	}
}

func (b *Budget) hasRoom(current *budgetSlot) bool {
	sec := current.second

	var deposits, withdrawals int
	for i := range b.slots {
		if s := &b.slots[i]; sec-s.second < int64(len(b.slots)) {
			deposits += s.deposits
			withdrawals += s.withdrawals
		}
	}

	return float64(withdrawals+1) <= b.ratio*float64(deposits)+b.floor
}

func (b *Budget) current() *budgetSlot {
	sec := int64(b.now().Sub(b.start) / time.Second)
	if sec < 0 {
		sec = 0
	}

	s := &b.slots[sec%int64(len(b.slots))]
	if s.second != sec {
		*s = budgetSlot{second: sec}
	}

	return s
}
