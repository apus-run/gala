//go:build integration

package asynq_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/hibiken/asynq"

	galaasynq "github.com/apus-run/gala/plugins/transport/asynq"
)

type pingPayload struct {
	Message string `json:"message"`
}

func TestIntegrationRedisEnqueueConsumeAndShutdown(t *testing.T) {
	addr := os.Getenv("ASYNQ_TEST_REDIS_ADDR")
	if addr == "" {
		addr = "127.0.0.1:6379"
	}

	srv := galaasynq.NewServer(
		galaasynq.WithRedisAddr(addr),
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

	client := asynq.NewClient(asynq.RedisClientOpt{Addr: addr})
	defer client.Close()

	if _, err := galaasynq.Enqueue(context.Background(), client, "integration:ping", pingPayload{Message: "pong"}, nil); err != nil {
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

	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Stop(stopCtx); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	if err := <-startErrCh; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}
