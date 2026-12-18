package grpc

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/apus-run/gala/server"
)

func TestServerOptionsApplyIgnoresNil(t *testing.T) {
	opts := NewOptions(nil, WithAddress("127.0.0.1:0"), nil)
	opts.Apply(nil, WithNetwork("tcp"), nil)
	if opts.addr != "127.0.0.1:0" || opts.network != "tcp" {
		t.Fatalf("unexpected opts: addr=%q network=%q", opts.addr, opts.network)
	}
}

func TestListenAndEndpointDoesNotLatchError(t *testing.T) {
	srv := NewServer(WithNetwork("invalid-network"), WithAddress("127.0.0.1:0"))
	if _, err := srv.Endpoint(); err == nil {
		t.Fatal("expected initial Endpoint() failure for invalid network")
	}

	srv.opts.network = "tcp"
	defer srv.Close()

	ep, err := srv.Endpoint()
	if err != nil {
		t.Fatalf("retry Endpoint() failed with latched error: %v", err)
	}
	if ep == nil || ep.Host == "" {
		t.Fatalf("unexpected endpoint: %v", ep)
	}
}

func TestCallContextDeduplicatesMixedCaseNativeMetadata(t *testing.T) {
	ctx := server.WithRequestMetadata(t.Context(), server.RequestMetadata{
		server.HeaderTraceID: {"forwarded-trace"},
		server.HeaderUserID:  {"forwarded-user"},
	})
	ctx = server.ForwardRequestMetadata(ctx, server.HeaderTraceID, server.HeaderUserID)
	// Simulate caller constructing metadata.MD literal with non-lowercase key.
	ctx = metadata.NewOutgoingContext(ctx, metadata.MD{
		"X-App-Trace-Id": {"native-trace"},
	})

	wire, injected := callContext(ctx)
	if !injected {
		t.Fatal("expected injected=true when user id is still forwarded")
	}
	md, ok := metadata.FromOutgoingContext(wire)
	if !ok {
		t.Fatal("expected outgoing metadata on wire context")
	}
	if len(md) != 2 {
		t.Fatalf("unexpected outgoing metadata keys (possible duplicate): %v", md)
	}
	if got := md.Get(server.HeaderTraceID); len(got) != 1 || got[0] != "native-trace" {
		t.Fatalf("trace key = %v, want [native-trace]", got)
	}
	if got := md.Get(server.HeaderUserID); len(got) != 1 || got[0] != "forwarded-user" {
		t.Fatalf("forwarded user key = %v, want [forwarded-user]", got)
	}

	// When every forwarded key is overridden by mixed-case native metadata, callContext is a no-op.
	ctxOnlyTrace := server.WithRequestMetadata(t.Context(), server.RequestMetadata{
		server.HeaderTraceID: {"forwarded-trace"},
	})
	ctxOnlyTrace = server.ForwardRequestMetadata(ctxOnlyTrace, server.HeaderTraceID)
	ctxOnlyTrace = metadata.NewOutgoingContext(ctxOnlyTrace, metadata.MD{
		"X-App-Trace-Id": {"native-trace"},
	})
	if _, injected := callContext(ctxOnlyTrace); injected {
		t.Fatal("expected injected=false when all forwarded keys are overridden by native metadata")
	}
}

type stubClientStream struct {
	grpc.ClientStream
	ctx context.Context
}

func (s stubClientStream) Context() context.Context { return s.ctx }

type stubClientConn struct {
	invokeCtx context.Context
	streamErr error
}

func (c *stubClientConn) Invoke(ctx context.Context, _ string, _, _ any, _ ...grpc.CallOption) error {
	c.invokeCtx = ctx
	return nil
}

func (c *stubClientConn) NewStream(ctx context.Context, _ *grpc.StreamDesc, _ string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
	if c.streamErr != nil {
		return nil, c.streamErr
	}
	return stubClientStream{ctx: ctx}, nil
}

func TestWithOutgoingMetadataConn(t *testing.T) {
	raw := &stubClientConn{}
	conn := WithOutgoingMetadata(raw)
	if err := conn.Invoke(context.Background(), "/svc/M", nil, nil); err != nil {
		t.Fatal(err)
	}
	st, err := conn.NewStream(context.Background(), &grpc.StreamDesc{}, "/svc/S")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.(clientStream); ok {
		t.Fatal("did not expect wrapped clientStream")
	}

	ctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs("x-native", "n1"))
	ctx = server.WithOutgoingMetadataValues(ctx, server.HeaderTraceID, "t1")
	if invokeErr := conn.Invoke(ctx, "/svc/M", nil, nil); invokeErr != nil {
		t.Fatal(invokeErr)
	}
	wireMD, _ := metadata.FromOutgoingContext(raw.invokeCtx)
	if !slices.Equal(wireMD.Get(server.HeaderTraceID), []string{"t1"}) || !slices.Equal(wireMD.Get("x-native"), []string{"n1"}) {
		t.Fatalf("wireMD = %v", wireMD)
	}
	st, err = conn.NewStream(ctx, &grpc.StreamDesc{}, "/svc/S")
	if err != nil {
		t.Fatal(err)
	}
	exposedMD, _ := metadata.FromOutgoingContext(st.Context())
	if len(exposedMD.Get(server.HeaderTraceID)) != 0 || !slices.Equal(exposedMD.Get("x-native"), []string{"n1"}) {
		t.Fatalf("exposedMD = %v", exposedMD)
	}
	raw.streamErr = errors.New("dial failed")
	if _, err := conn.NewStream(ctx, &grpc.StreamDesc{}, "/svc/S"); !errors.Is(err, raw.streamErr) {
		t.Fatalf("err = %v", err)
	}
}

func TestGRPCServerOptionsAndLifecycleCoverage(t *testing.T) {
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	opts := NewServerOptions()
	opts.Apply(WithTlsConfig(tlsCfg), WithDisableReflection(true), WithMetadataHeaders("", server.HeaderTraceID))
	if opts.tlsConf != tlsCfg || !opts.disableReflection {
		t.Fatal("options not applied")
	}
	srv := NewServer(WithNetwork("bad-network"), WithAddress("127.0.0.1:0"), WithTlsConfig(tlsCfg), WithDisableReflection(true), WithMetadataHeaders("", server.HeaderTraceID))
	srv.setBaseContext(nil) //nolint:staticcheck // Exercise the documented nil context reset.
	if srv.baseContext() != nil {
		t.Fatal("expected nil baseContext")
	}
	if err := srv.Start(context.Background()); err == nil {
		t.Fatal("expected Start error")
	}
	_ = srv.Close()

	srv2 := NewServer(WithAddress("127.0.0.1:0"), WithDisableReflection(true))
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	_ = srv2.Stop(canceled)
	_ = srv2.Close()

	rootBase, cancelRoot := context.WithCancel(context.Background())
	mid, releaseMid := attachBaseContext(context.Background(), rootBase)
	defer releaseMid()
	rpcCtx, cancelRPC := context.WithTimeout(context.Background(), time.Second)
	defer cancelRPC()
	leaf, releaseLeaf := attachBaseContext(rpcCtx, mid)
	defer releaseLeaf()
	cancelRoot()
	<-leaf.Done()
	if leaf.Err() != context.Canceled {
		t.Fatalf("leaf.Err() = %v", leaf.Err())
	}
}

type fakeOKStatusError struct{}

func (fakeOKStatusError) Error() string              { return "internal detail" }
func (fakeOKStatusError) GRPCStatus() *status.Status { return status.New(codes.OK, "internal detail") }

type fakeWrappedOKError struct{ inner error }

func (e fakeWrappedOKError) Error() string { return "outer context: " + e.inner.Error() }
func (e fakeWrappedOKError) Unwrap() error { return e.inner }

type fakeGRPCStatusWithCauseError struct {
	code  codes.Code
	msg   string
	cause error
}

func (e fakeGRPCStatusWithCauseError) Error() string              { return e.msg }
func (e fakeGRPCStatusWithCauseError) GRPCStatus() *status.Status { return status.New(e.code, e.msg) }
func (e fakeGRPCStatusWithCauseError) Unwrap() error              { return e.cause }

type fakeGRPCStatusWithMultiCauseError struct {
	code   codes.Code
	msg    string
	causes []error
}

func (e fakeGRPCStatusWithMultiCauseError) Error() string { return e.msg }
func (e fakeGRPCStatusWithMultiCauseError) GRPCStatus() *status.Status {
	return status.New(e.code, e.msg)
}
func (e fakeGRPCStatusWithMultiCauseError) Unwrap() []error { return e.causes }

func TestHideGRPCError(t *testing.T) {
	t.Parallel()

	bareStatus := status.Error(codes.InvalidArgument, "bad input")
	bareOK := fakeOKStatusError{}
	wrappedStatus := fmt.Errorf("query users table failed: %w", status.Error(codes.NotFound, "row missing"))
	wrappedOK := fakeWrappedOKError{inner: fakeOKStatusError{}}
	causeStatus := fakeGRPCStatusWithCauseError{
		code:  codes.Internal,
		msg:   "sql: dial tcp 10.0.0.5:5432 refused",
		cause: errors.New("dial tcp 10.0.0.5:5432 refused"),
	}
	multiCauseStatus := &fakeGRPCStatusWithMultiCauseError{
		code:   codes.Unavailable,
		msg:    "redis 10.0.0.9:6379 down",
		causes: []error{nil, errors.New("connection reset")},
	}
	emptyMultiCauseStatus := &fakeGRPCStatusWithMultiCauseError{
		code:   codes.NotFound,
		msg:    "public not found",
		causes: []error{nil},
	}
	wrappedCanceled := fmt.Errorf("dial upstream failed: %w", context.Canceled)
	wrappedDeadline := fmt.Errorf("cache node timeout: %w", context.DeadlineExceeded)
	joinedCanceled := errors.Join(context.Canceled, errors.New("internal backend detail"))
	joinedDeadline := errors.Join(context.DeadlineExceeded, errors.New("internal query detail"))
	plainErr := errors.New("storage driver failure")

	tests := []struct {
		name         string
		err          error
		msg          string
		wantReplaced bool
		wantCode     codes.Code
		wantMsg      string
		wantExactErr error
	}{
		{name: "nil", err: nil, wantReplaced: false},
		{name: "bare status", err: bareStatus, wantReplaced: false, wantExactErr: bareStatus},
		{name: "bare OK", err: bareOK, wantReplaced: true, wantCode: codes.Internal, wantMsg: defaultHiddenErrorMessage},
		{name: "wrapped status", err: wrappedStatus, msg: "custom hidden", wantReplaced: true, wantCode: codes.NotFound, wantMsg: "custom hidden"},
		{name: "wrapped OK", err: wrappedOK, wantReplaced: true, wantCode: codes.Internal, wantMsg: defaultHiddenErrorMessage},
		{name: "status with single cause", err: causeStatus, wantReplaced: true, wantCode: codes.Internal, wantMsg: defaultHiddenErrorMessage},
		{name: "status with multi cause", err: multiCauseStatus, wantReplaced: true, wantCode: codes.Unavailable, wantMsg: defaultHiddenErrorMessage},
		{name: "status with empty multi cause", err: emptyMultiCauseStatus, wantReplaced: false, wantExactErr: emptyMultiCauseStatus},
		{name: "bare canceled", err: context.Canceled, wantReplaced: false, wantExactErr: context.Canceled},
		{name: "bare deadline", err: context.DeadlineExceeded, wantReplaced: false, wantExactErr: context.DeadlineExceeded},
		{name: "wrapped canceled", err: wrappedCanceled, wantReplaced: true, wantCode: codes.Canceled, wantMsg: context.Canceled.Error()},
		{name: "wrapped deadline", err: wrappedDeadline, wantReplaced: true, wantCode: codes.DeadlineExceeded, wantMsg: context.DeadlineExceeded.Error()},
		{name: "joined canceled", err: joinedCanceled, wantReplaced: true, wantCode: codes.Canceled, wantMsg: context.Canceled.Error()},
		{name: "joined deadline", err: joinedDeadline, wantReplaced: true, wantCode: codes.DeadlineExceeded, wantMsg: context.DeadlineExceeded.Error()},
		{name: "plain error", err: plainErr, wantReplaced: true, wantCode: codes.Internal, wantMsg: defaultHiddenErrorMessage},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			replaced, out := hideGRPCError(tc.err, tc.msg)
			if replaced != tc.wantReplaced {
				t.Fatalf("replaced = %v, want %v", replaced, tc.wantReplaced)
			}
			if tc.err == nil {
				if out != nil {
					t.Fatalf("out = %v, want nil", out)
				}
				return
			}
			if tc.wantExactErr != nil {
				if out != tc.wantExactErr { //nolint:errorlint // Assert the original error identity.
					t.Fatalf("out = %v, want %v", out, tc.wantExactErr)
				}
				return
			}
			st, ok := status.FromError(out)
			if !ok || st.Code() != tc.wantCode || st.Message() != tc.wantMsg {
				t.Fatalf("status = (%v, %q), want (%v, %q)", st.Code(), st.Message(), tc.wantCode, tc.wantMsg)
			}
		})
	}
}

func TestHideErrorsInterceptorsAndServerOrdering(t *testing.T) {
	t.Parallel()

	var gotMethod string
	var gotOrig error
	internalErr := errors.New("internal repository failure")

	unary := HideErrorsUnaryInterceptor(
		nil,
		WithHideErrorMessage(""),
		WithHideErrorCallback(func(_ context.Context, fullMethod string, origErr error) {
			gotMethod = fullMethod
			gotOrig = origErr
		}),
	)
	_, err := unary(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: "/svc/U"}, func(context.Context, any) (any, error) {
		return nil, internalErr
	})
	if status.Code(err) != codes.Internal || status.Convert(err).Message() != defaultHiddenErrorMessage {
		t.Fatalf("unexpected unary err: %v", err)
	}
	if gotMethod != "/svc/U" || gotOrig != internalErr { //nolint:errorlint // Assert the callback receives the original error.
		t.Fatalf("callback got (%q, %v)", gotMethod, gotOrig)
	}
	_, err = unary(context.Background(), nil, nil, func(context.Context, any) (any, error) {
		return nil, internalErr
	})
	if status.Code(err) != codes.Internal {
		t.Fatalf("nil info unary err = %v", err)
	}

	stream := HideErrorsStreamInterceptor(
		WithHideErrorMessage("safe stream"),
		WithHideErrorCallback(func(_ context.Context, fullMethod string, origErr error) {
			gotMethod = fullMethod
			gotOrig = origErr
		}),
	)
	err = stream(nil, stubServerStream{ctx: context.Background()}, &grpc.StreamServerInfo{FullMethod: "/svc/S"}, func(any, grpc.ServerStream) error {
		return internalErr
	})
	if status.Code(err) != codes.Internal || status.Convert(err).Message() != "safe stream" {
		t.Fatalf("unexpected stream err: %v", err)
	}
	if gotMethod != "/svc/S" || gotOrig != internalErr { //nolint:errorlint // Assert the callback receives the original error.
		t.Fatalf("stream callback got (%q, %v)", gotMethod, gotOrig)
	}
	err = stream(nil, stubServerStream{ctx: context.Background()}, nil, func(any, grpc.ServerStream) error {
		return internalErr
	})
	if status.Code(err) != codes.Internal {
		t.Fatalf("nil info stream err = %v", err)
	}

	var (
		innerUnaryTrace  string
		innerStreamTrace string
	)
	srv := NewServer(
		WithAddress("127.0.0.1:0"),
		WithDisableReflection(true),
		WithHideInternalErrors(true),
		WithGrpcOptions(
			grpc.ChainUnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
				innerUnaryTrace = server.GetRequestMetadata(ctx, "x-app-trace-id")
				_, _ = handler(ctx, req)
				return nil, internalErr
			}),
			grpc.ChainStreamInterceptor(func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, _ grpc.StreamHandler) error {
				innerStreamTrace = server.GetRequestMetadata(ss.Context(), "x-app-trace-id")
				return internalErr
			}),
		),
	)
	healthpb.RegisterHealthServer(srv.Server, health.NewServer())
	endpoint, err := srv.Endpoint()
	if err != nil {
		t.Fatal(err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Start(context.Background()) }()
	<-srv.Ready()
	defer func() {
		_ = srv.Stop(context.Background())
		if startErr := <-errCh; startErr != nil {
			t.Error(startErr)
		}
	}()

	conn, err := grpc.NewClient(endpoint.Host, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	ctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs("x-app-trace-id", "trace-xyz"))
	hc := healthpb.NewHealthClient(conn)

	_, err = hc.Check(ctx, &healthpb.HealthCheckRequest{})
	if status.Code(err) != codes.Internal || status.Convert(err).Message() != defaultHiddenErrorMessage {
		t.Fatalf("unary client err = %v", err)
	}
	if innerUnaryTrace != "trace-xyz" {
		t.Fatalf("innerUnaryTrace = %q, want trace-xyz", innerUnaryTrace)
	}

	ws, err := hc.Watch(ctx, &healthpb.HealthCheckRequest{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = ws.Recv()
	if status.Code(err) != codes.Internal || status.Convert(err).Message() != defaultHiddenErrorMessage {
		t.Fatalf("stream client err = %v", err)
	}
	if innerStreamTrace != "trace-xyz" {
		t.Fatalf("innerStreamTrace = %q, want trace-xyz", innerStreamTrace)
	}
}

func TestHideInternalErrorsRejectsSingularInterceptorBypass(t *testing.T) {
	t.Run("unary", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic when combining WithHideInternalErrors(true) with grpc.UnaryInterceptor")
			}
		}()
		NewServer(
			WithDisableReflection(true),
			WithHideInternalErrors(true),
			WithGrpcOptions(grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
				return handler(ctx, req)
			})),
		)
	})
	t.Run("stream", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic when combining WithHideInternalErrors(true) with grpc.StreamInterceptor")
			}
		}()
		NewServer(
			WithDisableReflection(true),
			WithHideInternalErrors(true),
			WithGrpcOptions(grpc.StreamInterceptor(func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
				return handler(srv, ss)
			})),
		)
	})
}

func TestMergedCancelContextLatchesFirstError(t *testing.T) {
	base, cancelBase := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelBase()
	rpcCtx, cancelRPC := context.WithCancel(context.Background())

	merged, release := attachBaseContext(rpcCtx, base)
	defer release()

	if err := merged.Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("first Err() = %v, want context.Canceled", err)
	}
	if cause := context.Cause(merged); !errors.Is(cause, context.DeadlineExceeded) {
		t.Fatalf("first Cause() = %v, want context.DeadlineExceeded", cause)
	}
	// Canceling rpcCtx later must not flip the already-reported Err() or Cause().
	cancelRPC()
	if err := merged.Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Err() after rpcCtx cancel = %v, want context.Canceled", err)
	}
	if cause := context.Cause(merged); !errors.Is(cause, context.DeadlineExceeded) {
		t.Fatalf("Cause() after rpcCtx cancel = %v, want context.DeadlineExceeded", cause)
	}

	// Verify all 8 timing combinations of rpcFirst/baseFirst x observation points
	// preserve the first custom cancel cause.
	rpcCause := errors.New("rpc custom cause")
	baseCause := errors.New("base custom cause")

	for _, baseFirst := range []bool{false, true} {
		for _, mode := range []string{"done_before", "cause_between", "err_between", "cause_after_propagated"} {
			name := mode
			if baseFirst {
				name = "base_first/" + name
			} else {
				name = "rpc_first/" + name
			}
			t.Run(name, func(t *testing.T) {
				b, cancelB := context.WithCancelCause(context.Background())
				defer cancelB(nil)
				r, cancelR := context.WithCancelCause(context.Background())
				defer cancelR(nil)
				m, rel := attachBaseContext(r, b)
				defer rel()

				if mode == "done_before" {
					_ = m.Done()
				}
				if baseFirst {
					cancelB(baseCause)
					// err_between flushes base cancellation synchronously without waiting for AfterFunc;
					// other modes wait for async context.AfterFunc propagation before canceling rpcCtx.
					if mode != "err_between" {
						<-m.Done()
					}
				} else {
					cancelR(rpcCause)
				}
				switch mode {
				case "cause_between":
					_ = context.Cause(m)
				case "err_between":
					_ = m.Err()
				}
				if baseFirst {
					cancelR(rpcCause)
				} else {
					cancelB(baseCause)
				}

				wantCause := rpcCause
				if baseFirst {
					wantCause = baseCause
				}
				if got := context.Cause(m); !errors.Is(got, wantCause) {
					t.Fatalf("Cause() = %v, want %v", got, wantCause)
				}
				if got := m.Err(); !errors.Is(got, context.Canceled) {
					t.Fatalf("Err() = %v, want context.Canceled", got)
				}
			})
		}
	}
}
