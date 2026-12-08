package server_test

import (
	"context"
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
		req, err := http.NewRequestWithContext(selected, http.MethodGet, downstream.URL, nil)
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
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	receiver := metadataReceiver{received: make(chan metadata.MD, 1)}
	srv := grpc.NewServer()
	pb.RegisterGreeterServer(srv, receiver)
	go srv.Serve(lis)
	defer srv.Stop()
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
			if _, err := client.SayHello(tc.ctx, &pb.HelloRequest{}); err != nil {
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
			req := httptest.NewRequestWithContext(tc.call, http.MethodGet, "/hello/world", nil)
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
