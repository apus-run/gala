//go:build integration

package asynq_test

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"

	galaasynq "github.com/apus-run/gala/plugins/transport/asynq"
)

type pingPayload struct {
	Message string `json:"message"`
}

func TestIntegrationQueueIsolationAndShutdownDeadline(t *testing.T) {
	addr := os.Getenv("ASYNQ_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("set ASYNQ_TEST_REDIS_ADDR to a disposable Redis instance")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	shared := galaasynq.WithAsynqConfig(asynq.Config{TaskCheckInterval: 20 * time.Millisecond})
	worker := func(q string) *galaasynq.Server {
		return galaasynq.NewServer(galaasynq.WithRedisAddr(addr), galaasynq.WithQueues(map[string]int{q: 1}),
			galaasynq.WithConcurrency(1), galaasynq.WithShutdownTimeout(3*time.Second), shared)
	}
	first := worker("first-" + rand.Text())
	defer first.Close()
	queue := "second-" + rand.Text()
	srv := worker(queue)
	defer srv.Close()
	entered := make(chan struct{})
	canceled := make(chan time.Time, 1)
	if err := srv.HandleFunc("integration:wait", func(ctx context.Context, _ *asynq.Task) error {
		close(entered)
		<-ctx.Done()
		canceled <- time.Now()
		return ctx.Err()
	}); err != nil {
		t.Fatal(err)
	}
	started := make(chan error, 1)
	go func() { started <- srv.Start(ctx) }()
	select {
	case <-srv.Ready():
	case err := <-started:
		t.Fatalf("startup failed: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	client := asynq.NewClient(asynq.RedisClientOpt{Addr: addr})
	defer client.Close()
	if _, err := client.EnqueueContext(ctx, asynq.NewTask("integration:wait", nil), asynq.Queue(queue), asynq.MaxRetry(0)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("second worker failed to consume its own queue")
	}
	stopCtx, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	deadline, _ := stopCtx.Deadline()
	if err := srv.Stop(stopCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stop() = %v, want deadline exceeded", err)
	}
	select {
	case at := <-canceled:
		if at.Before(deadline) {
			t.Fatal("worker canceled the task before the grace deadline")
		}
	case <-time.After(time.Second):
		t.Fatal("worker left a task running past the grace deadline")
	}
	if err := srv.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-started; err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationRedisEnqueueConsumeAndShutdown(t *testing.T) {
	addr := os.Getenv("ASYNQ_TEST_REDIS_ADDR")
	if addr == "" {
		addr = "127.0.0.1:6379"
	}
	checkRedisDelivery(t, asynq.RedisClientOpt{Addr: addr})
}

func TestIntegrationRedisClusterDelivery(t *testing.T) {
	addrs := os.Getenv("ASYNQ_TEST_CLUSTER_ADDRS")
	if addrs == "" {
		t.Skip("set ASYNQ_TEST_CLUSTER_ADDRS to disposable Cluster seeds")
	}
	checkRedisDelivery(t, galaasynq.RedisClusterConnOpt{
		RedisClusterClientOpt:      asynq.RedisClusterClientOpt{Addrs: strings.Split(addrs, ",")},
		ClusterStateReloadInterval: 2 * time.Second,
	})
}

func checkRedisDelivery(t *testing.T, opt asynq.RedisConnOpt) {
	t.Helper()
	queue := "integration-" + rand.Text()
	srv := galaasynq.NewServer(
		galaasynq.WithRedisConnOpt(opt),
		galaasynq.WithQueues(map[string]int{queue: 1}),
		galaasynq.WithConcurrency(2),
		galaasynq.WithShutdownTimeout(3*time.Second),
	)

	gotCh := make(chan string, 1)
	if err := galaasynq.RegisterHandler[pingPayload](srv, "integration:ping", func(_ context.Context, _ *asynq.Task, p *pingPayload) error {
		gotCh <- p.Message
		return nil
	}); err != nil {
		t.Fatalf("RegisterHandler failed: %v", err)
	}

	startErrCh := make(chan error, 1)
	go func() { startErrCh <- srv.Start(context.Background()) }()

	select {
	case <-srv.Ready():
	case err := <-startErrCh:
		t.Fatalf("Start failed before Ready: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Ready()")
	}

	client := asynq.NewClient(opt)
	defer client.Close()
	inspector := asynq.NewInspector(opt)
	defer inspector.Close()

	info, err := galaasynq.Enqueue(context.Background(), client, "integration:ping", pingPayload{Message: "pong"}, nil, asynq.Queue(queue), asynq.Retention(time.Minute))
	if err != nil {
		t.Fatalf("Enqueue failed: %v", err)
	}

	select {
	case got := <-gotCh:
		if got != "pong" {
			t.Fatalf("got payload %q, want pong", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for task consumption")
	}

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer waitCancel()
	if _, err := galaasynq.WaitResult(waitCtx, inspector, info.Queue, info.ID, 50*time.Millisecond); err != nil {
		t.Fatalf("WaitResult failed: %v", err)
	}

	sched := galaasynq.NewScheduler(galaasynq.WithSchedulerRedisConnOpt(opt))
	entryID, err := galaasynq.RegisterPeriodicTask(sched, "@every 1h", "integration:ping", pingPayload{Message: "periodic"}, asynq.Queue(queue))
	if err != nil {
		t.Fatalf("RegisterPeriodicTask failed: %v", err)
	}
	schedErrCh := make(chan error, 1)
	go func() { schedErrCh <- sched.Start(context.Background()) }()
	select {
	case <-sched.Ready():
	case err := <-schedErrCh:
		t.Fatalf("Scheduler Start failed: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Scheduler Ready()")
	}
	if err := sched.Unregister(entryID); err != nil {
		t.Fatalf("Scheduler Unregister failed: %v", err)
	}
	schedStopCtx, schedStopCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer schedStopCancel()
	if err := sched.Stop(schedStopCtx); err != nil {
		t.Fatalf("Scheduler Stop failed: %v", err)
	}
	if err := <-schedErrCh; err != nil {
		t.Fatalf("Scheduler Start returned error: %v", err)
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Stop(stopCtx); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	if err := <-startErrCh; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

// These checks temporarily reject writes and pause a disposable Redis node.
func TestIntegrationSchedulerWriteHealth(t *testing.T) {
	addr := os.Getenv("ASYNQ_TEST_FAULT_ADDR")
	seeds := os.Getenv("ASYNQ_TEST_FAULT_CLUSTER")
	if addr == "" && seeds == "" {
		t.Skip("requires a disposable Redis fault fixture")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	queue := "scheduler-" + rand.Text()
	var opt asynq.RedisConnOpt = asynq.RedisClientOpt{Addr: addr}
	if seeds != "" {
		opt = galaasynq.RedisClusterConnOpt{RedisClusterClientOpt: asynq.RedisClusterClientOpt{Addrs: strings.Split(seeds, ",")}}
	}
	client := opt.MakeRedisClient().(redis.UniversalClient)
	defer client.Close()
	primary := client
	if cluster, ok := client.(*redis.ClusterClient); ok {
		target, err := cluster.MasterForKey(ctx, "asynq:{"+queue+"}:pending")
		if err != nil {
			t.Fatal(err)
		}
		primary = target
	}
	const config = "min-replicas-to-write"
	previous, err := primary.ConfigGet(ctx, config).Result()
	if err != nil {
		t.Fatal(err)
	}
	set := func(value string) {
		t.Helper()
		if err := primary.ConfigSet(ctx, config, value).Err(); err != nil {
			t.Fatal(err)
		}
	}
	defer set(previous[config])
	results := make(chan error, 16)
	sched := galaasynq.NewScheduler(galaasynq.WithSchedulerRedisConnOpt(opt),
		galaasynq.WithSchedulerOpts(&asynq.SchedulerOpts{PostEnqueueFunc: func(_ *asynq.TaskInfo, e error) { results <- e }}))
	defer sched.Close()
	if _, err := galaasynq.RegisterPeriodicTask(sched, "@every 1s", "integration:periodic", pingPayload{"ok"}, asynq.Queue(queue)); err != nil {
		t.Fatal(err)
	}
	set("2")
	if err := sched.Start(ctx); err == nil || !strings.Contains(err.Error(), "NOREPLICAS") || sched.Health() {
		t.Fatalf("unwritable startup: %v, health=%v", err, sched.Health())
	}
	select {
	case <-sched.Ready():
		t.Fatal("unwritable scheduler advertised ready")
	default:
	}
	set(previous[config])
	exit := make(chan error, 1)
	go func() { exit <- sched.Start(ctx) }()
	await := func(healthy bool) {
		t.Helper()
		for {
			select {
			case err := <-results:
				if err != nil && !strings.Contains(err.Error(), "NOREPLICAS") {
					t.Fatal(err)
				}
				if (err == nil) == healthy && sched.Health() == healthy {
					return
				}
			case err := <-exit:
				t.Fatalf("scheduler stopped: %v", err)
			case <-ctx.Done():
				t.Fatalf("waiting for scheduler health=%v: %v", healthy, ctx.Err())
			}
		}
	}
	await(true)
	set("2")
	await(false)
	set(previous[config])
	await(true)
	if err := sched.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-exit; err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationWaitResultMissingAndDeadline(t *testing.T) {
	addr := os.Getenv("ASYNQ_TEST_FAULT_ADDR")
	if addr == "" {
		t.Skip("requires a disposable Redis fault fixture")
	}
	opt := asynq.RedisClientOpt{Addr: addr}
	client := asynq.NewClient(opt)
	defer client.Close()
	inspector := asynq.NewInspector(opt)
	defer inspector.Close()
	queue := "wait-" + rand.Text()
	task, err := client.Enqueue(asynq.NewTask("test:wait", nil), asynq.Queue(queue), asynq.Retention(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := inspector.DeleteTask(queue, task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := galaasynq.WaitResult(t.Context(), inspector, queue, task.ID, 0); !errors.Is(err, asynq.ErrTaskNotFound) {
		t.Fatalf("deleted unprocessed task: %v", err)
	}
	raw := redis.NewClient(&redis.Options{Addr: addr})
	defer raw.Close()
	if err := raw.Do(t.Context(), "CLIENT", "PAUSE", 500, "ALL").Err(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = galaasynq.WaitResult(ctx, inspector, queue, task.ID, 0)
	if took := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || took > 250*time.Millisecond {
		t.Fatalf("blocked inspector: elapsed=%v err=%v", took, err)
	}
}
