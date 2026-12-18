package gala

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"runtime/debug"
	"sync"
	"time"
)

var _ Task = (*Tick)(nil)

// ErrTickStopping is returned by [Tick.Start] when a previous run is still
// draining in [Tick.Stop].
// ErrTickStopping 在前一次运行仍处于 [Tick.Stop] 排空阶段时由 [Tick.Start] 返回。
var ErrTickStopping = errors.New("gala: tick is stopping")

// Tick is an in-process periodic [Task] that runs [Tick.Run] at a fixed delay
// after each previous execution finishes, so runs never overlap. Pass *Tick
// directly to [WithTasks]:
//
//	app := gala.New(
//		gala.WithServers(httpServer),
//		gala.WithTasks(&gala.Tick{
//			Name:          "flush-metrics",
//			Every:         10 * time.Second,
//			Jitter:        2 * time.Second,
//			RunOnShutdown: true,
//			Run:           metrics.Flush,
//			OnError:       reportTickError,
//		}),
//	)
//
// # Best Practices | 最佳实践
//
//   - Use Tick for per-replica in-process loops (flushing in-memory buffers,
//     exporting metrics, refreshing local state). For calendar schedules or
//     single-leader execution across replicas, use components/task/cron instead.
//     Tick 适用于每副本独立运行的进程内周期任务（内存缓冲刷盘、指标上报、本地状态刷新）；
//     需要 cron 表达式或跨副本互斥执行时，请使用 components/task/cron。
//   - Set Jitter (typically 10%–20% of Every) in multi-replica deployments so
//     instances started together do not hit downstream dependencies in lockstep.
//     多副本部署时建议设置 Jitter（通常为 Every 的 10%–20%），避免实例同时启动产生共振峰值。
//   - Always propagate ctx inside Run and honor ctx.Done(), so Stop can unwind
//     an in-flight run promptly instead of exhausting WithTaskStopTimeout.
//     Run 内必须透传并响应 ctx.Done()，确保停机时在途任务能及时退出而不耗尽停止预算。
//   - Enable RunOnShutdown for buffered flushers and keep Run idempotent. Note
//     that Gala stops tasks before servers, so if final flushing must wait for
//     in-flight requests to finish, flush in AfterStop as well.
//     内存缓冲刷盘类任务建议开启 RunOnShutdown 并保持 Run 幂等；注意 Gala 先停
//     Task 再停 Server，若需等在途请求全部结束后再最终落盘，应在 AfterStop 中补刷一次。
//   - Provide OnError in production to wire metrics/alerting; periodic errors
//     and recovered panics are otherwise only logged via slog.ErrorContext and
//     do not stop the loop. Configure all fields before Start and do not copy a
//     Tick after first use.
//     生产环境建议配置 OnError 接入监控告警（默认仅通过 slog.ErrorContext 记日志且不中断循环）。
//     所有字段须在 Start 前配置完毕，首次使用后请勿复制。
//
// Tick 是进程内周期 [Task]，每次执行完成后等待 [Tick.Every] 再执行下一次，
// 天然不会重叠。可直接作为 *Tick 传给 [WithTasks]。启动前配置，首次使用后请勿复制。
type Tick struct {
	// Name identifies the tick in logs and validation errors | Name 用于日志与校验报错标识。
	Name string
	// Every is the delay between the end of one run and the start of the next.
	// Must be positive | Every 是两次执行之间的间隔（从上次结束起算），必须大于 0。
	Every time.Duration
	// Jitter randomly shifts each wait within [Every-Jitter, Every+Jitter] so
	// replicas do not tick in lockstep. Must satisfy 0 <= Jitter < Every.
	// Jitter 将每次等待随机偏移到 [Every-Jitter, Every+Jitter]，避免多副本共振，
	// 须满足 0 <= Jitter < Every。
	Jitter time.Duration
	// Immediately triggers the first run right after Start without blocking Start.
	// Immediately 为 true 时在 Start 后立即触发首次执行（不阻塞 Start）。
	Immediately bool
	// RunOnShutdown runs [Tick.Run] one final time during Stop after any in-flight
	// tick completes, if the stop budget permits. Gala stops tasks before servers.
	// 停机预算允许时，在当前 Tick 结束后用 Stop 的 ctx 再执行一次。
	// 此时服务器仍可能处理在途请求。
	RunOnShutdown bool
	// Run is the periodic callback. Required | Run 为周期执行的回调函数（必填）。
	Run func(ctx context.Context) error
	// OnError handles errors and recovered panics from periodic runs. When nil,
	// failures are logged with slog.ErrorContext.
	// OnError 处理周期执行返回的错误与恢复的 panic；为空时默认使用 slog.ErrorContext。
	OnError func(ctx context.Context, err error)

	mu     sync.Mutex
	active *tickRun
}

type tickRun struct {
	cancel       context.CancelFunc
	done         chan struct{} // periodic loop has exited
	stopped      chan struct{} // closed once shutdown finalization finishes
	finalDone    chan struct{} // closed if a finalizer aborts before starting Run
	stopping     bool          // set by the first Stop
	finalStarted bool          // true once RunOnShutdown (or final cleanup) has been claimed
	stopWaiters  int           // active Stop calls currently draining this run
	err          error
}

func (r *tickRun) completeWithoutFinal() {
	if !r.finalStarted {
		r.finalStarted = true
		close(r.stopped)
	}
}

// Start validates the tick configuration and launches its background loop.
// Start returns immediately without waiting for the first run, and returns
// [ErrTickStopping] if a previous run is still draining in [Tick.Stop].
// Start 校验配置并启动后台周期循环，立即返回而不等待首次执行；若前一次运行仍在
// [Tick.Stop] 排空阶段，返回 [ErrTickStopping]。
func (t *Tick) Start(ctx context.Context) error { //nolint:contextcheck // A nil caller context is supported and treated as background.
	if err := t.validate(); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if run := t.active; run != nil {
		select {
		case <-run.done:
			if run.stopping {
				if run.finalStarted || run.stopWaiters > 0 {
					return ErrTickStopping
				}
				run.completeWithoutFinal()
			}
		default:
			if run.stopping {
				return ErrTickStopping
			}
			return nil
		}
	}

	runCtx, cancel := context.WithCancel(ctx)
	t.active = &tickRun{
		cancel:  cancel,
		done:    make(chan struct{}),
		stopped: make(chan struct{}),
	}
	go t.loop(runCtx, t.active.done)
	return nil
}

// Stop cancels the tick loop, waits for any in-flight run to finish within
// ctx, and executes one final run when [Tick.RunOnShutdown] is true. Stop is
// idempotent and safe to call even if Start was never called; if an earlier
// Stop timed out while cleanup was still running, a subsequent Stop continues
// waiting for the same in-flight run to exit and executes RunOnShutdown with
// its own active ctx if it has not started yet.
// Stop 取消周期循环，在 ctx 预算内等待在途执行结束；若开启 [Tick.RunOnShutdown]
// 则用未过期的 Stop ctx 执行最后一次刷盘。Stop 幂等；若前一次 Stop 超时，后续 Stop
// 仍会等待在途执行退出并在尚未执行最终刷盘时用自身未过期的 ctx 接管执行。
func (t *Tick) Stop(ctx context.Context) error { //nolint:contextcheck // A nil caller context is supported and treated as background.
	if ctx == nil {
		ctx = context.Background()
	}

	t.mu.Lock()
	run := t.active
	if run == nil {
		t.mu.Unlock()
		return nil
	}
	if !run.stopping {
		run.stopping = true
		run.cancel()
	}
	run.stopWaiters++
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		run.stopWaiters--
		t.mu.Unlock()
	}()

	select {
	case <-run.done:
	case <-ctx.Done():
		return ctx.Err()
	}

	for {
		t.mu.Lock()
		if err := ctx.Err(); err != nil {
			t.mu.Unlock()
			return err
		}
		if !run.finalStarted {
			if t.RunOnShutdown {
				run.finalStarted = true
				finalDone := make(chan struct{})
				run.finalDone = finalDone
				go t.finishShutdown(ctx, run, finalDone)
			} else {
				run.completeWithoutFinal()
				if t.active == run {
					t.active = nil
				}
			}
		}
		finalDone := run.finalDone
		t.mu.Unlock()

		select {
		case <-run.stopped:
			return run.err
		case <-finalDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (t *Tick) finishShutdown(ctx context.Context, run *tickRun, finalDone chan struct{}) {
	if ctx.Err() != nil {
		t.mu.Lock()
		run.finalStarted = false
		run.finalDone = nil
		close(finalDone)
		t.mu.Unlock()
		return
	}
	err := t.exec(ctx)
	t.mu.Lock()
	run.err = err
	if t.active == run {
		t.active = nil
	}
	close(run.stopped)
	t.mu.Unlock()
}

func (t *Tick) validate() error {
	label := t.Name
	if label == "" {
		label = "<unnamed>"
	}
	switch {
	case t.Run == nil:
		return fmt.Errorf("gala: tick %q has nil Run function", label)
	case t.Every <= 0:
		return fmt.Errorf("gala: tick %q Every must be positive, got %s", label, t.Every)
	case t.Jitter < 0 || t.Jitter >= t.Every || t.Jitter > math.MaxInt64-t.Every:
		return fmt.Errorf("gala: tick %q Jitter (%s) must satisfy 0 <= Jitter < Every (%s) without overflow", label, t.Jitter, t.Every)
	default:
		return nil
	}
}

func (t *Tick) delay(pick func(time.Duration) time.Duration) time.Duration {
	if t.Jitter <= 0 {
		return t.Every
	}
	return t.Every - t.Jitter + pick(2*t.Jitter+1)
}

func (t *Tick) loop(runCtx context.Context, doneCh chan<- struct{}) {
	defer close(doneCh)

	if t.Immediately && runCtx.Err() == nil {
		t.runOnce(runCtx)
	}

	timer := time.NewTimer(t.delay(rand.N[time.Duration]))
	defer timer.Stop()

	for {
		select {
		case <-runCtx.Done():
			return
		case <-timer.C:
			if runCtx.Err() != nil {
				return
			}
			t.runOnce(runCtx)
			timer.Reset(t.delay(rand.N[time.Duration]))
		}
	}
}

func (t *Tick) runOnce(ctx context.Context) {
	if err := t.exec(ctx); err != nil {
		if t.OnError != nil {
			t.OnError(ctx, err)
			return
		}
		slog.ErrorContext(ctx, "gala: tick failed", "tick", t.Name, "error", err)
	}
}

func (t *Tick) exec(ctx context.Context) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("gala: tick %q panicked: %v\n%s", t.Name, r, debug.Stack())
		}
	}()
	return t.Run(ctx)
}
