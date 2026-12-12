package timeutils

import (
	"context"
	"errors"
	"time"
)

// Sleep returns nil after d elapses. If ctx is done, the returned error matches
// both ctx.Err() and context.Cause(ctx) with [errors.Is]. A nonpositive d skips the wait.
// Sleep 等待 d 后返回 nil。若上下文结束，返回的错误可用 errors.Is 同时匹配
// ctx.Err() 和 context.Cause(ctx)。d 非正时立即检查上下文并返回。
func Sleep(ctx context.Context, d time.Duration) error {
	if d > 0 {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
		}
	}

	err := ctx.Err()
	if err == nil {
		return nil
	}
	cause := context.Cause(ctx)
	if errors.Is(cause, err) {
		return cause
	}
	return errors.Join(err, cause)
}

// TimerC obtains the time channel from a timer. This function is `nil`-safe: in case of a `nil` timer, a `nil` channel
// is returned (which is legal to read from, but reading will block forever).
// TimerC 从 timer 取出时间 channel。该函数对 `nil` 安全：timer 为 `nil` 时返回
// `nil` channel（读取合法，但会永远阻塞）。
func TimerC(t *time.Timer) <-chan time.Time {
	if t == nil {
		return nil
	}
	return t.C
}

// StopTimer stops a timer if present. Stopping an expired or stopped timer
// is safe. Go 1.23 and later do not require draining the timer channel.
// StopTimer 允许传入 nil，也允许重复停止已到期或已停止的计时器。
func StopTimer(t *time.Timer) {
	if t != nil {
		t.Stop()
	}
}
