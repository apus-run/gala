package grpc_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	testpb "google.golang.org/grpc/interop/grpc_testing"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/apus-run/gala/components/observe/examples/grpc/metricsgrpc"
	"github.com/apus-run/gala/components/observe/examples/grpc/tracinggrpc"
	"github.com/apus-run/gala/components/observe/metrics/metricstest"
	"github.com/apus-run/gala/components/observe/tracing"
	"github.com/apus-run/gala/components/observe/tracing/tracingtest"
)

const method = "/shop.OrderService/Get"

type orderHealth struct {
	*health.Server
	traceID chan string
}

func (s *orderHealth) Check(ctx context.Context, req *healthpb.HealthCheckRequest) (*healthpb.HealthCheckResponse, error) {
	s.traceID <- tracing.TraceID(ctx)
	return s.Server.Check(ctx, req)
}

func connect(t *testing.T, server *grpc.Server, opts ...grpc.DialOption) *grpc.ClientConn {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go server.Serve(lis)
	t.Cleanup(server.Stop)
	opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	conn, err := grpc.NewClient(lis.Addr().String(), opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func TestUnaryClientToServer(t *testing.T) {
	tr, mr := tracingtest.New(), metricstest.New()
	topts := []tracinggrpc.Option{tracinggrpc.WithTracerProvider(tr), tracinggrpc.WithPropagator(tr)}
	mopt := metricsgrpc.WithMeterProvider(mr)
	server := grpc.NewServer(grpc.ChainUnaryInterceptor(
		tracinggrpc.UnaryServerInterceptor(topts...), metricsgrpc.UnaryServerInterceptor(mopt),
	))
	svc := &orderHealth{Server: health.NewServer(), traceID: make(chan string, 1)}
	healthpb.RegisterHealthServer(server, svc)
	conn := connect(t, server,
		grpc.WithChainUnaryInterceptor(tracinggrpc.UnaryClientInterceptor(topts...), metricsgrpc.UnaryClientInterceptor(mopt)),
	)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{Service: "orders"})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("unregistered service: got %v, want NotFound", err)
	}

	spans := tr.Spans()
	if len(spans) != 2 {
		t.Fatalf("spans = %+v", spans)
	}
	serverSpan, clientSpan := spans[0], spans[1]
	if serverSpan.Kind != tracing.SpanKindServer || clientSpan.Kind != tracing.SpanKindClient ||
		serverSpan.ParentID != clientSpan.SpanID || serverSpan.TraceID != clientSpan.TraceID || <-svc.traceID != clientSpan.TraceID {
		t.Fatalf("trace not propagated: client=%+v server=%+v", clientSpan, serverSpan)
	}
	if serverSpan.Name != "grpc.health.v1.Health/Check" || serverSpan.Attrs["rpc.service"] != "grpc.health.v1.Health" ||
		serverSpan.Attrs["rpc.method"] != "Check" || serverSpan.Attrs["rpc.grpc.status_code"] != "5" {
		t.Fatalf("server span = %+v", serverSpan)
	}
	if serverSpan.Status == tracing.StatusError || clientSpan.Status != tracing.StatusError {
		t.Fatalf("NotFound: server=%v client=%v", serverSpan.Status, clientSpan.Status)
	}
	for _, name := range []string{"rpc.server.call.duration", "rpc.client.call.duration"} {
		if points := mr.Points(name); len(points) != 1 || points[0].Attrs["rpc.grpc.status_code"] != "5" {
			t.Errorf("%s = %+v", name, points)
		}
	}
}

func TestFilteredRPCPropagatesParent(t *testing.T) {
	tr := tracingtest.New()
	opts := []tracinggrpc.Option{tracinggrpc.WithTracerProvider(tr), tracinggrpc.WithPropagator(tr),
		tracinggrpc.WithFilter(func(m string) bool { return m != method })}
	ctx, parent := tr.Tracer("app").Start(t.Context(), "parent")
	defer parent.End()
	md := metadata.Pairs("tenant", "one")
	ctx = metadata.NewOutgoingContext(ctx, md)
	incoming := func(ctx context.Context) context.Context {
		headers, _ := metadata.FromOutgoingContext(ctx)
		if len(headers.Get("traceparent")) != 1 || len(headers.Get("tenant")) != 1 {
			t.Fatalf("outgoing metadata = %v", headers)
		}
		return metadata.NewIncomingContext(t.Context(), headers)
	}
	check := func(ctx context.Context) {
		if got := tracing.SpanFromContext(ctx).SpanContext(); got != parent.SpanContext() {
			t.Errorf("server parent = %+v, want %+v", got, parent.SpanContext())
		}
	}
	invoke := func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
		_, err := tracinggrpc.UnaryServerInterceptor(opts...)(incoming(ctx), nil, &grpc.UnaryServerInfo{FullMethod: method},
			func(ctx context.Context, _ any) (any, error) { check(ctx); return nil, nil })
		return err
	}
	if err := tracinggrpc.UnaryClientInterceptor(opts...)(ctx, method, nil, nil, nil, invoke); err != nil {
		t.Fatal(err)
	}
	stream := func(ctx context.Context, _ *grpc.StreamDesc, _ *grpc.ClientConn, _ string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
		err := tracinggrpc.StreamServerInterceptor(opts...)(nil, fakeServerStream{ctx: incoming(ctx)}, &grpc.StreamServerInfo{FullMethod: method},
			func(_ any, ss grpc.ServerStream) error { check(ss.Context()); return nil })
		return nil, err
	}
	if _, err := tracinggrpc.StreamClientInterceptor(opts...)(ctx, nil, nil, method, stream); err != nil {
		t.Fatal(err)
	}
	if len(md.Get("traceparent")) != 0 || len(tr.Spans()) != 0 {
		t.Fatalf("caller metadata=%v, extra spans=%v", md, tr.Spans())
	}
}

type fakeServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func TestMetadataCarrierKeys(t *testing.T) {
	md := metadata.Pairs("tenant", "first", "tenant", "second")
	c := tracinggrpc.MetadataCarrier(md)
	c.Set("Traceparent", "upstream")
	keys := c.Keys()
	slices.Sort(keys)
	if c.Get("TENANT") != "first" || c.Get("missing") != "" || c.Get("traceparent") != "upstream" ||
		!slices.Equal(keys, []string{"tenant", "traceparent"}) {
		t.Fatalf("metadata=%v keys=%v", md, keys)
	}
}

func TestMetricsFilterForwardsUnaryAndStreamCalls(t *testing.T) {
	rec := metricstest.New()
	opts := []metricsgrpc.Option{metricsgrpc.WithMeterProvider(rec), metricsgrpc.WithFilter(func(s string) bool { return s != "health" })}
	ctx := t.Context()
	want := status.Error(codes.Unavailable, "offline")
	unary := metricsgrpc.UnaryServerInterceptor(opts...)
	reply, err := unary(ctx, "req", &grpc.UnaryServerInfo{FullMethod: "health"}, func(_ context.Context, req any) (any, error) { return req, want })
	if reply != "req" || err != want {
		t.Fatal(reply, err)
	}
	server := metricsgrpc.StreamServerInterceptor(opts...)
	ss := fakeServerStream{ctx: ctx}
	handle := func(_ any, _ grpc.ServerStream) error { return want }
	if err := server(nil, ss, &grpc.StreamServerInfo{FullMethod: "health"}, handle); err != want {
		t.Fatal(err)
	}
	if err := metricsgrpc.UnaryClientInterceptor(opts...)(ctx, "health", nil, nil, nil, func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error { return want }); err != want {
		t.Fatal(err)
	}
	_, err = metricsgrpc.StreamClientInterceptor(opts...)(ctx, nil, nil, "health", func(context.Context, *grpc.StreamDesc, *grpc.ClientConn, string, ...grpc.CallOption) (grpc.ClientStream, error) {
		return nil, want
	})
	if err != want {
		t.Fatal(err)
	}
	if len(rec.Points("rpc.server.call.duration")) != 0 || len(rec.Points("rpc.client.call.duration")) != 0 {
		t.Fatal("filtered RPCs produced metrics")
	}
	if err := server(nil, ss, &grpc.StreamServerInfo{FullMethod: "watch"}, handle); err != want {
		t.Fatal(err)
	}
	points := rec.Points("rpc.server.call.duration")
	if len(points) != 1 || points[0].Attrs["rpc.service"] != "unknown" || points[0].Attrs["rpc.method"] != "watch" || points[0].Attrs["rpc.grpc.status_code"] != "14" {
		t.Fatalf("stream duration=%+v", points)
	}
}

func (s fakeServerStream) Context() context.Context { return s.ctx }

func TestStreamServerContext(t *testing.T) {
	tr := tracingtest.New()
	icpt := tracinggrpc.StreamServerInterceptor(tracinggrpc.WithTracerProvider(tr))
	err := icpt(nil, fakeServerStream{ctx: context.Background()}, &grpc.StreamServerInfo{FullMethod: method},
		func(_ any, ss grpc.ServerStream) error {
			if tracing.TraceID(ss.Context()) == "" {
				t.Error("stream context has no span")
			}
			return status.Error(codes.Internal, "boom")
		})
	if err == nil {
		t.Fatal("error swallowed")
	}
	if s := tr.Spans()[0]; s.Status != tracing.StatusError {
		t.Fatal("Internal should be a server error")
	}
}

type failingHealth struct {
	healthpb.UnimplementedHealthServer
	err error
}

func (s failingHealth) Check(context.Context, *healthpb.HealthCheckRequest) (*healthpb.HealthCheckResponse, error) {
	return nil, s.err
}

func TestServerContextErrorsMatchWireStatus(t *testing.T) {
	for _, tc := range []struct {
		code codes.Code
		err  error
	}{
		{codes.Canceled, context.Canceled},
		{codes.DeadlineExceeded, fmt.Errorf("storage: %w", context.DeadlineExceeded)},
		{codes.Unavailable, fmt.Errorf("storage: %w", status.Error(codes.Unavailable, "offline"))},
	} {
		t.Run(tc.code.String(), func(t *testing.T) {
			tr, mr := tracingtest.New(), metricstest.New()
			server := grpc.NewServer(grpc.ChainUnaryInterceptor(
				tracinggrpc.UnaryServerInterceptor(tracinggrpc.WithTracerProvider(tr)),
				metricsgrpc.UnaryServerInterceptor(metricsgrpc.WithMeterProvider(mr))))
			healthpb.RegisterHealthServer(server, failingHealth{err: tc.err})
			conn := connect(t, server)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			_, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
			if status.Code(err) != tc.code {
				t.Fatalf("client received %v, want %v", err, tc.code)
			}
			want := strconv.Itoa(int(tc.code))
			spans, points := tr.Spans(), mr.Points("rpc.server.call.duration")
			if len(spans) != 1 || spans[0].Attrs["rpc.grpc.status_code"] != want ||
				len(points) != 1 || points[0].Attrs["rpc.grpc.status_code"] != want {
				t.Fatalf("wire=%s spans=%+v points=%+v", want, spans, points)
			}
			if (spans[0].Status == tracing.StatusError) != (tc.code != codes.Canceled) {
				t.Errorf("server span status = %v", spans[0].Status)
			}
		})
	}
}

type echoService struct {
	testpb.UnimplementedTestServiceServer
}

func (echoService) FullDuplexCall(s testpb.TestService_FullDuplexCallServer) error {
	for {
		_, err := s.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := s.Send(&testpb.StreamingOutputCallResponse{}); err != nil {
			return err
		}
	}
}

func (echoService) StreamingInputCall(s testpb.TestService_StreamingInputCallServer) error {
	for {
		_, err := s.Recv()
		if err == io.EOF {
			return s.SendAndClose(&testpb.StreamingInputCallResponse{})
		}
		if err != nil {
			return err
		}
	}
}

func TestClientStreamCompletion(t *testing.T) {
	for _, tc := range []struct {
		name string
		code codes.Code
	}{
		{"EOF", codes.OK},
		{"SingleReply", codes.OK},
		{"Cancel", codes.Canceled},
		{"CloseConnection", codes.Canceled},
		{"CreationError", codes.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr, mr := tracingtest.New(), metricstest.New()
			server := grpc.NewServer()
			testpb.RegisterTestServiceServer(server, echoService{})
			conn := connect(t, server, grpc.WithChainStreamInterceptor(
				tracinggrpc.StreamClientInterceptor(tracinggrpc.WithTracerProvider(tr)),
				metricsgrpc.StreamClientInterceptor(metricsgrpc.WithMeterProvider(mr))))
			client := testpb.NewTestServiceClient(conn)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			finished := make(chan error, 1)
			onFinish := grpc.OnFinish(func(err error) { finished <- err })

			switch tc.name {
			case "CreationError":
				conn.Close()
				if _, err := client.FullDuplexCall(ctx, onFinish); status.Code(err) != tc.code {
					t.Fatalf("stream creation returned %v", err)
				}
			case "SingleReply":
				stream, err := client.StreamingInputCall(ctx, onFinish)
				if err != nil {
					t.Fatal(err)
				}
				if err := stream.Send(&testpb.StreamingInputCallRequest{}); err != nil {
					t.Fatal(err)
				}
				if _, err := stream.CloseAndRecv(); err != nil {
					t.Fatal(err)
				}
			default:
				stream, err := client.FullDuplexCall(ctx, onFinish)
				if err != nil {
					t.Fatal(err)
				}
				if err := stream.Send(&testpb.StreamingOutputCallRequest{}); err != nil {
					t.Fatal(err)
				}
				if _, err := stream.Recv(); err != nil {
					t.Fatal(err)
				}
				if len(tr.Spans()) != 0 || len(mr.Points("rpc.client.call.duration")) != 0 {
					t.Fatal("telemetry ended before the stream")
				}
				switch tc.name {
				case "EOF":
					if err := stream.CloseSend(); err != nil {
						t.Fatal(err)
					}
					if _, err := stream.Recv(); err != io.EOF {
						t.Fatalf("last recv = %v", err)
					}
				case "Cancel":
					cancel()
				case "CloseConnection":
					conn.Close()
					if ctx.Err() != nil {
						t.Fatalf("caller context unexpectedly ended: %v", ctx.Err())
					}
				}
			}
			if tc.name != "CreationError" {
				select {
				case err := <-finished:
					if status.Code(err) != tc.code {
						t.Fatalf("gRPC finished with %v", err)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("stream did not finish")
				}
			}
			want := strconv.Itoa(int(tc.code))
			spans, points := tr.Spans(), mr.Points("rpc.client.call.duration")
			if len(spans) != 1 || spans[0].Attrs["rpc.grpc.status_code"] != want ||
				len(points) != 1 || points[0].Attrs["rpc.grpc.status_code"] != want {
				t.Fatalf("want one completion with code %s: spans=%+v points=%+v", want, spans, points)
			}
		})
	}
}

func TestServerPanicRecordsInternal(t *testing.T) {
	tr, mr := tracingtest.New(), metricstest.New()
	wantCode := strconv.Itoa(int(codes.Internal))

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("unary panic swallowed")
			}
		}()
		unaryT := tracinggrpc.UnaryServerInterceptor(tracinggrpc.WithTracerProvider(tr))
		unaryM := metricsgrpc.UnaryServerInterceptor(metricsgrpc.WithMeterProvider(mr))
		_, _ = unaryT(t.Context(), nil, &grpc.UnaryServerInfo{FullMethod: method}, func(ctx context.Context, req any) (any, error) {
			return unaryM(ctx, req, &grpc.UnaryServerInfo{FullMethod: method}, func(context.Context, any) (any, error) {
				panic("boom")
			})
		})
	}()

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("stream panic swallowed")
			}
		}()
		streamT := tracinggrpc.StreamServerInterceptor(tracinggrpc.WithTracerProvider(tr))
		streamM := metricsgrpc.StreamServerInterceptor(metricsgrpc.WithMeterProvider(mr))
		_ = streamT(nil, fakeServerStream{ctx: t.Context()}, &grpc.StreamServerInfo{FullMethod: method}, func(srv any, ss grpc.ServerStream) error {
			return streamM(srv, ss, &grpc.StreamServerInfo{FullMethod: method}, func(any, grpc.ServerStream) error {
				panic("stream boom")
			})
		})
	}()

	spans, points := tr.Spans(), mr.Points("rpc.server.call.duration")
	if len(spans) != 2 || len(points) != 2 {
		t.Fatalf("spans=%+v points=%+v", spans, points)
	}
	for i := range 2 {
		if spans[i].Status != tracing.StatusError || spans[i].Attrs["rpc.grpc.status_code"] != wantCode {
			t.Errorf("span[%d] = %+v, want error status with code %s", i, spans[i], wantCode)
		}
		if points[i].Attrs["rpc.grpc.status_code"] != wantCode {
			t.Errorf("point[%d] = %+v, want code %s", i, points[i], wantCode)
		}
	}
}
