package server_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/apus-run/gala/server"
	"github.com/apus-run/gala/server/gateway"
	galagrpc "github.com/apus-run/gala/server/grpc"
	galahttp "github.com/apus-run/gala/server/http"
	pb "github.com/apus-run/gala/server/internal/testdata/helloworld"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

// metadataReceiver captures the values actually delivered to the downstream RPC.
// metadataReceiver 记录下游 RPC 实际收到的元数据。
type metadataReceiver struct {
	pb.UnimplementedGreeterServer
	received chan metadata.MD
}

func (s metadataReceiver) SayHello(ctx context.Context, _ *pb.HelloRequest) (*pb.HelloReply, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	s.received <- md
	return &pb.HelloReply{}, nil
}

// SayHelloStream keeps the stream live while tests derive another call from its context.
// SayHelloStream 保持流有效，供测试从流上下文派生新的下游调用。
func (s metadataReceiver) SayHelloStream(stream pb.Greeter_SayHelloStreamServer) error {
	md, _ := metadata.FromIncomingContext(stream.Context())
	s.received <- md
	<-stream.Context().Done()
	return stream.Context().Err()
}

// TestOutgoingTransports exercises HTTP, gRPC and the generated gateway route on real transports.
// TestOutgoingTransports 通过实际网络请求验证 HTTP、gRPC 和网关生成的路由。
func TestOutgoingTransports(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	values := []string{"first", "", "first"}
	incoming := http.Header{"X-Tags": values, "X-Private": {"local"}, "X-Override": {"incoming"}}
	ctx, _ = server.ExtractRequestHeaders(ctx, []string{"X-Tags", "X-Private", "X-Override"}, incoming.Values)
	selected := server.ForwardRequestMetadata(ctx, "X-TAGS", "x-override")
	t.Run("HTTP", func(t *testing.T) {
		captured := make(chan http.Header, 1)
		downstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			captured <- r.Header.Clone()
			w.WriteHeader(http.StatusNoContent)
		}))
		defer downstream.Close()
		req, err := http.NewRequestWithContext(selected, http.MethodGet, downstream.URL, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Override", "explicit")
		resp, err := downstream.Client().Do(galahttp.WithOutgoingMetadata(req))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		got := <-captured
		if !slices.Equal(got.Values("X-Tags"), values) || len(got.Values("X-Private")) != 0 || got.Get("X-Override") != "explicit" || len(req.Header.Values("X-Tags")) != 0 {
			t.Fatalf("received %v, original %v", got, req.Header)
		}
	})
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	receiver := metadataReceiver{received: make(chan metadata.MD, 1)}
	srv := grpc.NewServer()
	pb.RegisterGreeterServer(srv, receiver)
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(lis) }()
	defer func() {
		srv.Stop()
		if serveErr := <-serveDone; serveErr != nil && !errors.Is(serveErr, grpc.ErrServerStopped) {
			t.Error(serveErr)
		}
	}()
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	t.Run("gRPC", func(t *testing.T) {
		call := metadata.AppendToOutgoingContext(selected, "x-override", "explicit", "x-other", "keep")
		_, err := pb.NewGreeterClient(galagrpc.WithOutgoingMetadata(conn)).SayHello(call, &pb.HelloRequest{})
		if err != nil {
			t.Fatal(err)
		}
		got := <-receiver.received
		if !slices.Equal(got.Get("x-tags"), values) || len(got.Get("x-private")) != 0 || !slices.Equal(got.Get("x-override"), []string{"explicit"}) || !slices.Equal(got.Get("x-other"), []string{"keep"}) {
			t.Fatalf("received %v", got)
		}
	})
	// Reselect from an active stream, including a native override identical to a previously forwarded value.
	// 从活跃流重新选键，包含与先前透传值相同的原生覆盖值。
	t.Run("gRPC reselection", func(t *testing.T) {
		streamCtx, endStream := context.WithCancel(metadata.AppendToOutgoingContext(selected, "x-native", "retain"))
		defer endStream()
		client := pb.NewGreeterClient(galagrpc.WithOutgoingMetadata(conn))
		stream, err := client.SayHelloStream(streamCtx)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-receiver.received:
			if !slices.Equal(got.Get("x-tags"), values) {
				t.Fatalf("stream values = %q", got.Get("x-tags"))
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		base := stream.Context()
		other := server.ForwardRequestMetadata(base, "x-private")
		changed := server.WithOutgoingMetadataValues(base, "x-tags", "new", "new", "")
		empty := server.ForwardRequestMetadata(base)
		explicit := metadata.AppendToOutgoingContext(empty, "x-tags", "first")
		for _, tc := range []struct {
			ctx           context.Context
			tags, private []string
		}{
			{other, nil, []string{"local"}}, {changed, []string{"new", "new", ""}, nil}, {empty, nil, nil}, {explicit, []string{"first"}, nil},
		} {
			if _, err := client.SayHello(tc.ctx, &pb.HelloRequest{}); err != nil { //nolint:contextcheck // Test uses the distinct contexts selected from an active stream.
				t.Fatal(err)
			}
			got := <-receiver.received
			if !slices.Equal(got.Get("x-tags"), tc.tags) || !slices.Equal(got.Get("x-private"), tc.private) || !slices.Equal(got.Get("x-native"), []string{"retain"}) {
				t.Fatalf("unexpected wire metadata: %v", got)
			}
		}
	})

	for _, tc := range []struct {
		name    string
		call    context.Context
		options []gateway.ServerOption
		want    []string
	}{
		{"gateway default", ctx, nil, nil},
		{"gateway selection", selected, nil, values},
		{"gateway allowlist", ctx, []gateway.ServerOption{gateway.WithAnnotators(gateway.HeaderAnnotator("X-Tags", "Authorization"))}, values},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := []gateway.ServerOption{gateway.WithConn(conn), gateway.WithRegisterServiceHandlers(pb.RegisterGreeterHandler)}
			gw, err := gateway.NewServer(ctx, append(opts, tc.options...)...)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequestWithContext(tc.call, http.MethodGet, "/hello/world", http.NoBody) //nolint:contextcheck // Each case supplies its selected metadata context.
			req.Header = incoming.Clone()
			req.Header["Authorization"] = []string{"first", "second", "first"}
			req.Header.Set(server.HeaderUserID, "local-user")
			req.Header.Set("Grpc-Metadata-X-Private", "local")
			res := httptest.NewRecorder()
			gw.Handler.ServeHTTP(res, req)
			if res.Code != http.StatusOK {
				t.Fatalf("gateway status %d: %s", res.Code, res.Body.String())
			}
			got := <-receiver.received
			if !slices.Equal(got.Get("authorization"), req.Header.Values("Authorization")) {
				t.Errorf("Authorization = %q", got.Get("authorization"))
			}
			if !slices.Equal(got.Get("x-tags"), tc.want) || len(got.Get("x-private")) != 0 || len(got.Get(server.HeaderUserID)) != 0 {
				t.Fatalf("received %v", got)
			}
		})
	}
}

func TestRequestBaseContext(t *testing.T) {
	type ctxKey struct{}
	lifecycle := context.WithValue(context.Background(), ctxKey{}, "lifecycle")
	if got := server.RequestBaseContext(lifecycle); got != lifecycle {
		t.Fatalf("RequestBaseContext(lifecycle) = %v, want lifecycle", got)
	}

	base := context.WithValue(context.Background(), ctxKey{}, "base")
	wrapped := server.WithRequestBaseContext(lifecycle, base)
	if got := server.RequestBaseContext(wrapped); got != base {
		t.Fatalf("RequestBaseContext(wrapped) = %v, want base", got)
	}
}

func TestCompileHeaderKeys(t *testing.T) {
	keys := server.CompileHeaderKeys([]string{"", "X-App-Trace-Id"}, func(s string) string { return "CANON:" + s })
	if len(keys) != 1 || keys[0].Lookup != "CANON:X-App-Trace-Id" || keys[0].Lower != "x-app-trace-id" {
		t.Fatalf("CompileHeaderKeys(custom) = %+v", keys)
	}
	lowerKeys := server.CompileHeaderKeys([]string{"", "X-App-User-Id"}, nil)
	if len(lowerKeys) != 1 || lowerKeys[0].Lookup != "x-app-user-id" || lowerKeys[0].Lower != "x-app-user-id" {
		t.Fatalf("CompileHeaderKeys(nil) = %+v", lowerKeys)
	}
}

func TestExtractHeaderMap(t *testing.T) {
	base := context.Background()

	t.Run("empty keys or src returns original ctx", func(t *testing.T) {
		if ctx, ok := server.ExtractHeaderMap(base, nil, map[string][]string{"A": {"1"}}); ok || ctx != base {
			t.Fatalf("empty keys: got (%v, %v), want (base, false)", ctx, ok)
		}
		if ctx, ok := server.ExtractHeaderMap(base, []server.HeaderKey{{Lookup: "A", Lower: "a"}}, nil); ok || ctx != base {
			t.Fatalf("empty src: got (%v, %v), want (base, false)", ctx, ok)
		}
	})

	t.Run("no match and empty lookup returns original ctx", func(t *testing.T) {
		keys := []server.HeaderKey{{Lookup: ""}, {Lookup: "X-Missing", Lower: "x-missing"}}
		if ctx, ok := server.ExtractHeaderMap(base, keys, map[string][]string{"Other": {"v"}}); ok || ctx != base {
			t.Fatalf("no match: got (%v, %v), want (base, false)", ctx, ok)
		}
	})

	t.Run("inline buffer and fallback lowercase", func(t *testing.T) {
		src := map[string][]string{
			"X-App-Trace-Id": {"t1", "t2"},
			"X-Custom":       {"c1"},
		}
		keys := []server.HeaderKey{
			{Lookup: ""},
			{Lookup: "X-App-Trace-Id", Lower: server.HeaderTraceID},
			{Lookup: "X-Missing", Lower: "x-missing"},
			{Lookup: "X-Custom"}, // empty Lower falls back to strings.ToLower
		}
		ctx, ok := server.ExtractHeaderMap(base, keys, src)
		if !ok {
			t.Fatal("expected match")
		}
		// Mutate source slice to confirm defensive copy.
		src["X-App-Trace-Id"][0] = "mutated"

		if got := server.GetRequestMetadataValues(ctx, "X-APP-TRACE-ID"); !slices.Equal(got, []string{"t1", "t2"}) {
			t.Fatalf("trace values = %v, want [t1 t2]", got)
		}
		if got := server.GetRequestMetadata(ctx, "X-CUSTOM"); got != "c1" {
			t.Fatalf("custom = %q, want c1", got)
		}
	})

	t.Run("heap buffer when total values exceed inline capacity", func(t *testing.T) {
		src := map[string][]string{
			"H1": {"a", "b"},
			"H2": {"c", "d", "e"},
		}
		keys := []server.HeaderKey{
			{Lookup: "H1", Lower: "h1"},
			{Lookup: "H2", Lower: "h2"},
		}
		ctx, ok := server.ExtractHeaderMap(base, keys, src)
		if !ok {
			t.Fatal("expected match")
		}
		if got := server.GetRequestMetadataValues(ctx, "h1"); !slices.Equal(got, []string{"a", "b"}) {
			t.Fatalf("h1 = %v, want [a b]", got)
		}
		if got := server.GetRequestMetadataValues(ctx, "h2"); !slices.Equal(got, []string{"c", "d", "e"}) {
			t.Fatalf("h2 = %v, want [c d e]", got)
		}
	})
}

func TestMetadataConvenienceHelpersAndEdgeBranches(t *testing.T) {
	ctx := context.Background()

	// Empty context lookups.
	if got := server.GetRequestMetadata(ctx, server.HeaderTraceID); got != "" {
		t.Fatalf("empty GetRequestMetadata = %q, want empty", got)
	}

	// No-op edge branches.
	if same := server.AppendRequestMetadata(ctx, "k"); same != ctx {
		t.Fatal("AppendRequestMetadata with no values should return original ctx")
	}
	if same := server.WithRequestMetadata(ctx, nil); same != ctx {
		t.Fatal("WithRequestMetadata(nil) should return original ctx")
	}
	if same := server.WithOutgoingMetadataValues(ctx, "", "v"); same != ctx {
		t.Fatal("WithOutgoingMetadataValues with empty key should return original ctx")
	}
	if got, ok := server.ExtractRequestHeaders(ctx, []string{"", "x-missing"}, func(string) []string { return nil }); ok || got != ctx {
		t.Fatalf("ExtractRequestHeaders no match = (%v, %v)", got, ok)
	}
	if sel := server.SelectRequestHeaders([]string{"", "x-missing"}, func(string) []string { return nil }); sel != nil {
		t.Fatalf("SelectRequestHeaders no match = %v, want nil", sel)
	}

	// TraceID / UserID / ColorTag helpers.
	ctx = server.WithTraceID(ctx, "trace-1")
	ctx = server.WithUserID(ctx, "user-2")
	ctx = server.WithColorTag(ctx, "blue")
	if server.GetTraceID(ctx) != "trace-1" || server.GetUserID(ctx) != "user-2" || server.GetColorTag(ctx) != "blue" {
		t.Fatalf("got (%q, %q, %q), want (trace-1, user-2, blue)", server.GetTraceID(ctx), server.GetUserID(ctx), server.GetColorTag(ctx))
	}

	// Outgoing set and delete.
	ctx = server.WithOutgoingMetadataValues(ctx, "X-Out", "v1")
	ctx = server.WithOutgoingMetadataValues(ctx, "X-Out")
	if md := server.OutgoingMetadataFromContext(ctx); len(md) != 0 {
		t.Fatalf("outgoing after delete = %v, want empty", md)
	}

	// Repeating an application key in WithoutRequestMetadata must not delete a same-named transport header.
	hCtx, _ := server.ExtractRequestHeaders(context.Background(), []string{"X-Foo"}, func(string) []string {
		return []string{"hdr"}
	})
	hCtx = server.WithRequestMetadataValues(hCtx, "X-Foo", "app")
	hCtx = server.WithoutRequestMetadata(hCtx, "X-Foo", "X-Foo")
	if got := server.GetRequestMetadata(hCtx, "X-Foo"); got != "hdr" {
		t.Fatalf("GetRequestMetadata after duplicate delete = %q, want hdr", got)
	}

	// Bulk WithRequestMetadata (>16 entries) uses O(N) map index and overwrites existing keys.
	bulk := make(server.RequestMetadata, 20)
	for i := range 20 {
		k := "k-" + string(rune('a'+i))
		bulk[k] = []string{k}
	}
	bCtx := server.WithRequestMetadataValues(context.Background(), "k-a", "old")
	bCtx = server.WithRequestMetadata(bCtx, bulk)
	if got := server.GetRequestMetadata(bCtx, "k-a"); got != "k-a" {
		t.Fatalf("bulk overwrite k-a = %q, want k-a", got)
	}
	if got := server.GetRequestMetadata(bCtx, "k-t"); got != "k-t" {
		t.Fatalf("bulk insert k-t = %q, want k-t", got)
	}
}
