package asynq

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/hibiken/asynq"

	"github.com/apus-run/gala/server/middleware"
)

type emailPayload struct {
	To string `json:"to"`
}

type stubCodec struct {
	name       string
	marshalErr error
	val        string
}

func (c stubCodec) Marshal(any) ([]byte, error) {
	if c.marshalErr != nil {
		return nil, c.marshalErr
	}
	return []byte(c.val), nil
}

func (c stubCodec) Unmarshal(_ []byte, v any) error {
	if ptr, ok := v.(*emailPayload); ok {
		ptr.To = c.val
		return nil
	}
	return errors.New("unsupported type")
}

func (c stubCodec) Name() string { return c.name }

func TestRegisterHandlerDecodeSkipRetryAndMiddlewares(t *testing.T) {
	var order []string
	serverMW := func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			order = append(order, "server-before")
			res, err := next(ctx, req)
			order = append(order, "server-after")
			return res, err
		}
	}
	taskMW := func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			order = append(order, "task-before")
			res, err := next(ctx, req)
			order = append(order, "task-after")
			return res, err
		}
	}

	srv := NewServer(WithRedisAddr("127.0.0.1:6379"), WithMiddlewares(nil, serverMW))
	var gotTo string
	var seenCtxs []context.Context
	baseCtx := context.Background()
	err := RegisterHandler[emailPayload](srv, "email:welcome", func(ctx context.Context, task *asynq.Task, p *emailPayload) error {
		order = append(order, "handler")
		gotTo = p.To
		seenCtxs = append(seenCtxs, ctx)
		return nil
	}, nil, WithTaskMiddlewares(nil, taskMW))
	if err != nil {
		t.Fatalf("RegisterHandler failed: %v", err)
	}

	task, err := NewTask("email:welcome", emailPayload{To: "a@b.com"}, nil)
	if err != nil {
		t.Fatalf("NewTask failed: %v", err)
	}
	if err := srv.mux.ProcessTask(baseCtx, task); err != nil {
		t.Fatalf("ProcessTask failed: %v", err)
	}
	if err := srv.mux.ProcessTask(baseCtx, task); err != nil {
		t.Fatalf("second ProcessTask failed: %v", err)
	}
	if gotTo != "a@b.com" {
		t.Fatalf("unexpected payload=%q", gotTo)
	}
	if len(seenCtxs) != 2 || seenCtxs[0] == baseCtx || seenCtxs[1] == baseCtx || seenCtxs[0] == seenCtxs[1] {
		t.Fatal("expected distinct scoped context per task execution")
	}
	wantOrder := []string{
		"server-before", "task-before", "handler", "task-after", "server-after",
		"server-before", "task-before", "handler", "task-after", "server-after",
	}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("order=%v, want=%v", order, wantOrder)
	}

	badTask := asynq.NewTask("email:welcome", []byte("{invalid"))
	err = srv.mux.ProcessTask(context.Background(), badTask)
	if !errors.Is(err, asynq.SkipRetry) {
		t.Fatalf("expected asynq.SkipRetry, got %v", err)
	}
}

func TestRegisterHandlerErrorsRetryAndCodecs(t *testing.T) {
	if err := RegisterHandler[emailPayload](nil, "t", func(context.Context, *asynq.Task, *emailPayload) error { return nil }); !errors.Is(err, ErrNilServer) {
		t.Fatalf("nil server = %v, want ErrNilServer", err)
	}

	srv := NewServer(
		WithRedisAddr("127.0.0.1:6379"),
		WithCodecName("nonexistent"),
		WithRetryOnDecodeError(true),
		WithDisableScope(true),
	)
	if err := RegisterHandler[emailPayload](srv, "t", nil); !errors.Is(err, ErrNilHandler) {
		t.Fatalf("nil handler = %v, want ErrNilHandler", err)
	}
	if err := RegisterHandler[emailPayload](srv, "t", func(context.Context, *asynq.Task, *emailPayload) error { return nil }); !errors.Is(err, ErrNilCodec) {
		t.Fatalf("unknown server codec = %v, want ErrNilCodec", err)
	}
	if err := RegisterHandler[emailPayload](srv, "t", func(context.Context, *asynq.Task, *emailPayload) error { return nil }, WithTaskCodecName("missing")); !errors.Is(err, ErrNilCodec) {
		t.Fatalf("unknown task codec = %v, want ErrNilCodec", err)
	}

	// Valid task codec name overrides missing server codec; retryOnDecodeError keeps raw error.
	var unscopedCtx context.Context
	if err := RegisterHandler[emailPayload](srv, "t:json", func(ctx context.Context, _ *asynq.Task, _ *emailPayload) error {
		unscopedCtx = ctx
		return nil
	}, WithTaskCodecName(" JSON ")); err != nil {
		t.Fatalf("RegisterHandler with task codec name: %v", err)
	}
	bad := asynq.NewTask("t:json", []byte("{bad"))
	err := srv.mux.ProcessTask(context.Background(), bad)
	if err == nil || errors.Is(err, asynq.SkipRetry) {
		t.Fatalf("expected raw decode error without SkipRetry, got %v", err)
	}
	base := context.Background()
	if err := srv.mux.ProcessTask(base, asynq.NewTask("t:json", []byte(`{"to":"x"}`))); err != nil {
		t.Fatalf("ProcessTask valid json: %v", err)
	}
	if unscopedCtx != base {
		t.Fatal("expected original context when WithDisableScope(true)")
	}

	// WithTaskCodec(nil) is ignored; explicit WithTaskCodec takes precedence over WithTaskCodecName.
	var customTo string
	if err := RegisterHandler[emailPayload](srv, "t:custom", func(_ context.Context, _ *asynq.Task, p *emailPayload) error {
		customTo = p.To
		return nil
	}, WithTaskCodecName("json"), WithTaskCodec(nil), WithTaskCodec(stubCodec{name: "stub", val: "from-stub"})); err != nil {
		t.Fatalf("RegisterHandler with task codec: %v", err)
	}
	if err := srv.mux.ProcessTask(context.Background(), asynq.NewTask("t:custom", nil)); err != nil {
		t.Fatalf("ProcessTask custom codec: %v", err)
	}
	if customTo != "from-stub" {
		t.Fatalf("customTo = %q, want from-stub", customTo)
	}

	// Direct nil task hits ErrNilTask in both fast path and middleware path.
	noopMW := func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) { return next(ctx, req) }
	}
	rawSrv := NewServer(WithRedisAddr("127.0.0.1:6379"), WithCodec(stubCodec{name: "s", val: "v"}))
	if err := rawSrv.Handle("t:nil", asynq.HandlerFunc(func(_ context.Context, task *asynq.Task) error {
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	nilTaskHandler := rawSrv.wrapHandler(asynq.HandlerFunc(func(context.Context, *asynq.Task) error { return nil }), nil)
	if err := nilTaskHandler.ProcessTask(context.Background(), nil); !errors.Is(err, ErrNilTask) {
		t.Fatalf("wrapHandler nil task (fast path) = %v, want ErrNilTask", err)
	}
	mwNilTaskHandler := rawSrv.wrapHandler(asynq.HandlerFunc(func(context.Context, *asynq.Task) error { return nil }), []middleware.Middleware{noopMW})
	if err := mwNilTaskHandler.ProcessTask(context.Background(), nil); !errors.Is(err, ErrNilTask) {
		t.Fatalf("wrapHandler nil task (middleware path) = %v, want ErrNilTask", err)
	}

	// Also exercise typed closure nil-task guard directly.
	typedSrv := NewServer(WithRedisAddr("127.0.0.1:6379"))
	var captured asynq.Handler
	if err := RegisterHandler[emailPayload](typedSrv, "t:typednil", func(context.Context, *asynq.Task, *emailPayload) error { return nil }); err != nil {
		t.Fatal(err)
	}
	captured, _ = typedSrv.mux.Handler(asynq.NewTask("t:typednil", nil))
	if err := captured.ProcessTask(context.Background(), nil); !errors.Is(err, ErrNilTask) {
		t.Fatalf("typed handler nil task = %v, want ErrNilTask", err)
	}
}

func TestNewTaskAndEnqueue(t *testing.T) {
	if _, err := NewTask("", emailPayload{To: "a"}, nil); !errors.Is(err, ErrEmptyPattern) {
		t.Fatalf("empty typename = %v, want ErrEmptyPattern", err)
	}
	errMarshal := errors.New("marshal boom")
	if _, err := NewTask("t", emailPayload{To: "a"}, stubCodec{name: "bad", marshalErr: errMarshal}); !errors.Is(err, errMarshal) {
		t.Fatalf("marshal error = %v, want errMarshal", err)
	}

	if _, err := Enqueue(context.Background(), nil, "t", emailPayload{To: "a"}, nil); !errors.Is(err, ErrNilClient) {
		t.Fatalf("nil client = %v, want ErrNilClient", err)
	}

	client := asynq.NewClient(asynq.RedisClientOpt{
		Addr:        "127.0.0.1:1",
		DialTimeout: 20 * time.Millisecond,
	})
	defer client.Close()

	if _, err := Enqueue(context.Background(), client, "", emailPayload{To: "a"}, nil); !errors.Is(err, ErrEmptyPattern) {
		t.Fatalf("enqueue empty typename = %v, want ErrEmptyPattern", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := Enqueue(ctx, client, "email:send", emailPayload{To: "a@b.com"}, nil); err == nil {
		t.Fatal("expected connection error when enqueuing to closed port")
	}
}
