package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

func TestMountedStopDrainsAndCancelsToolCalls(t *testing.T) {
	for _, serverType := range []ServerType{ServerTypeHTTP, ServerTypeSSE} {
		for _, tc := range []struct {
			name  string
			force bool
		}{{name: "drain"}, {name: "deadline", force: true}} {
			t.Run(string(serverType)+"/"+tc.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				srv := NewServer("test", "1", WithType(serverType), WithHTTPOptions(mcpserver.WithStateLess(true)))
				defer srv.Close()
				outer := httptest.NewServer(srv)
				defer outer.Close()
				entered, release := make(chan struct{}), make(chan struct{})
				releaseTool := sync.OnceFunc(func() { close(release) })
				defer releaseTool()
				finished := make(chan error, 1)
				srv.AddTool(mcp.NewTool("wait"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					close(entered)
					select {
					case <-release:
					case <-ctx.Done():
					}
					finished <- ctx.Err()
					return mcp.NewToolResultText("done"), nil
				})
				var client *mcpclient.Client
				var err error
				if serverType == ServerTypeSSE {
					client, err = mcpclient.NewSSEMCPClient(outer.URL + "/sse")
				} else {
					client, err = mcpclient.NewStreamableHttpClient(outer.URL + "/mcp")
				}
				if err != nil {
					t.Fatal(err)
				}
				defer client.Close()
				if err := client.Start(ctx); err != nil {
					t.Fatal(err)
				}
				if _, err := client.Initialize(ctx, mcp.InitializeRequest{Params: mcp.InitializeParams{
					ProtocolVersion: mcp.LATEST_LEGACY_PROTOCOL_VERSION,
					ClientInfo:      mcp.Implementation{Name: "test", Version: "1"},
				}}); err != nil {
					t.Fatal(err)
				}
				requestDone := make(chan error, 1)
				go func() {
					_, err := client.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "wait"}})
					requestDone <- err
				}()
				select {
				case <-entered:
				case err := <-requestDone:
					t.Fatalf("request finished before tool started: %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if tc.force {
					stopCtx, stopCancel := context.WithTimeout(ctx, 30*time.Millisecond)
					defer stopCancel()
					if err := srv.Stop(stopCtx); !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("Stop while tool is in flight = %v, want deadline exceeded", err)
					}
				} else {
					stopped := make(chan error, 1)
					go func() { stopped <- srv.Stop(ctx) }()
					<-srv.streamCtx.Done()
					select {
					case err := <-stopped:
						t.Fatalf("Stop returned before the tool finished: %v", err)
					default:
					}
					releaseTool()
					if err := <-stopped; err != nil {
						t.Fatal(err)
					}
				}
				select {
				case err := <-finished:
					if tc.force && !errors.Is(err, context.Canceled) || !tc.force && err != nil {
						t.Fatalf("tool context = %v, force = %t", err, tc.force)
					}
				case <-ctx.Done():
					t.Fatal("tool was not canceled by Stop")
				}
			})
		}
	}
}

func TestStreamableHTTPDiscover20260728(t *testing.T) {
	srv := NewServer("test", "1", WithType(ServerTypeHTTP))
	defer srv.Close()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"test","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)
	req.Header.Set(mcp.HeaderMethod, string(mcp.MethodServerDiscover))
	resp := httptest.NewRecorder()
	srv.ServeHTTP(resp, req)
	var body struct {
		Result struct{ SupportedVersions []string }
	}
	if resp.Code != http.StatusOK || json.Unmarshal(resp.Body.Bytes(), &body) != nil || !slices.Contains(body.Result.SupportedVersions, mcp.ProtocolVersion20260728) {
		t.Fatalf("discovery = %d %s", resp.Code, resp.Body.String())
	}
}

func TestServer(t *testing.T) {
	var (
		ctx = context.Background()
		srv = NewServer("test", "v1.0.0", Address(":0"))
	)
	go func() {
		if err := srv.Start(ctx); err != nil {
			panic(err)
		}
	}()
	time.Sleep(time.Second)
	if err := srv.Stop(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestEndpointUsesListenerAddress(t *testing.T) {
	srv := NewServer("test", "v1.0.0", Address("127.0.0.1:0"))

	endpoint, err := srv.Endpoint()
	if err != nil {
		t.Fatal(err)
	}
	if endpoint.Scheme != "http" {
		t.Fatalf("endpoint scheme = %q, want http", endpoint.Scheme)
	}

	host, port, err := net.SplitHostPort(endpoint.Host)
	if err != nil {
		t.Fatal(err)
	}
	if host != "127.0.0.1" {
		t.Fatalf("endpoint host = %q, want 127.0.0.1", host)
	}
	if port == "" || port == "0" {
		t.Fatalf("endpoint port = %q, want allocated port", port)
	}

	if err := srv.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// TestInFlightRequestSurvivesStartContextCancel verifies that canceling the
// Start lifecycle context does not abort an in-flight request before Stop
// finishes draining.
// TestInFlightRequestSurvivesStartContextCancel 验证取消 Start 生命周期上下文
// 不会在 Stop 排空完成前提前中断在途请求。
func TestInFlightRequestSurvivesStartContextCancel(t *testing.T) {
	type key struct{}
	wantDeadline := time.Now().Add(5 * time.Second)
	ctx, cancel := context.WithDeadline(t.Context(), wantDeadline)
	defer cancel()
	lifecycle, stopLifecycle := context.WithCancel(context.WithValue(ctx, key{}, "request"))
	defer stopLifecycle()

	entered, release := make(chan struct{}), make(chan struct{})
	srv := NewServer("test", "1", Address("127.0.0.1:0"), Middleware(func(_ http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(entered)
			<-release
			gotDeadline, hasDeadline := r.Context().Deadline()
			if r.Context().Err() != nil || r.Context().Value(key{}) != "request" || !hasDeadline || !gotDeadline.Equal(wantDeadline) {
				http.Error(w, "lost request context or deadline", http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})
	}))
	ep, err := srv.Endpoint()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Start(lifecycle) }()
	respCh := make(chan error, 1)
	go func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.String(), nil)
		if err != nil {
			respCh <- err
			return
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			respCh <- err
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			respCh <- http.ErrHandlerTimeout
			return
		}
		respCh <- nil
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("handler did not start")
	}
	stopLifecycle()
	stopDone := make(chan error, 1)
	go func() { stopDone <- srv.Stop(ctx) }()
	close(release)
	if err := <-respCh; err != nil {
		t.Fatalf("in-flight request failed: %v", err)
	}
	if err := <-stopDone; err != nil {
		t.Fatalf("Stop() = %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("Start() = %v", err)
	}
}

// TestStartAfterStopReleasesPort verifies that a late Start after Stop never
// leaves a bound listener open.
// TestStartAfterStopReleasesPort 验证 Stop 之后的晚到 Start 不会泄漏监听端口。
func TestStartAfterStopReleasesPort(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}

	srv := NewServer("test", "1", Address(addr))
	if err := srv.Stop(context.Background()); err != nil {
		t.Fatalf("Stop() = %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start() = %v", err)
	}
	if _, err := srv.Endpoint(); !errors.Is(err, http.ErrServerClosed) {
		t.Fatalf("Endpoint() after Stop = %v, want http.ErrServerClosed", err)
	}

	rebound, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("port %s leaked after Stop->Start->Endpoint: %v", addr, err)
	}
	_ = rebound.Close()
}

// TestStopRejectsAndCancelsLateSSE verifies that an SSE request arriving right
// as Stop begins does not block Shutdown waiting for the client to disconnect.
// TestStopRejectsAndCancelsLateSSE 验证停机期间到达的 SSE 请求不会阻塞 Shutdown
// 等待客户端断开。
func TestStopRejectsAndCancelsLateSSE(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	sseGate := make(chan struct{})
	enteredMiddleware := make(chan struct{})
	srv := NewServer("test", "1", Address("127.0.0.1:0"), Middleware(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/sse" {
				close(enteredMiddleware)
				<-sseGate
			}
			next.ServeHTTP(w, r)
		})
	}))
	ep, err := srv.Endpoint()
	if err != nil {
		t.Fatal(err)
	}
	startDone := make(chan error, 1)
	go func() { startDone <- srv.Start(ctx) }()

	reqDone := make(chan int, 1)
	go func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.String()+"/sse", nil)
		if err != nil {
			reqDone <- -1
			return
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			reqDone <- 0
			return
		}
		defer resp.Body.Close()
		_, _ = io.ReadAll(resp.Body)
		reqDone <- resp.StatusCode
	}()

	select {
	case <-enteredMiddleware:
	case <-ctx.Done():
		t.Fatal("SSE request did not reach middleware")
	}

	stopDone := make(chan error, 1)
	go func() { stopDone <- srv.Stop(context.Background()) }()
	for !srv.stopping.Load() {
		select {
		case <-ctx.Done():
			t.Fatal("Stop() did not begin")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	close(sseGate)

	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("Stop() = %v", err)
		}
	case <-ctx.Done():
		t.Fatal("Stop() hung waiting for late SSE request")
	}
	if err := <-startDone; err != nil {
		t.Fatalf("Start() = %v", err)
	}
	if code := <-reqDone; code != http.StatusServiceUnavailable && code != 0 {
		t.Fatalf("late SSE status = %d, want 503 or closed", code)
	}
}

// TestStopCancelsActiveSSEStream verifies that an already-established SSE
// stream is canceled when Stop runs even with an unbounded context.
// TestStopCancelsActiveSSEStream 验证已建立的 SSE 长连接在无超时 Stop 时也会被
// 立即取消而不会阻塞 Shutdown。
func TestStopCancelsActiveSSEStream(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	srv := NewServer("test", "1", Address("127.0.0.1:0"))
	ep, err := srv.Endpoint()
	if err != nil {
		t.Fatal(err)
	}
	startDone := make(chan error, 1)
	go func() { startDone <- srv.Start(ctx) }()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.String()+"/sse", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("active SSE status = %d, want 200", resp.StatusCode)
	}

	readDone := make(chan error, 1)
	go func() {
		_, err := io.ReadAll(resp.Body)
		readDone <- err
	}()

	stopDone := make(chan error, 1)
	go func() { stopDone <- srv.Stop(context.Background()) }()

	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("Stop() = %v", err)
		}
	case <-ctx.Done():
		t.Fatal("Stop() hung waiting for active SSE stream")
	}
	select {
	case <-readDone:
	case <-ctx.Done():
		t.Fatal("active SSE stream did not close after Stop()")
	}
	if err := <-startDone; err != nil {
		t.Fatalf("Start() = %v", err)
	}
}

// TestStopCancelsLateRegisteredSSE verifies that an SSE request that passed
// ServeHTTP's entry check before Stop began, and finishes session registration
// only after SSEServer.Shutdown has already closed existing sessions, is still
// canceled via sseCtx so Stop returns before the client disconnects.
// TestStopCancelsLateRegisteredSSE 验证在 Stop 开始前已通过 ServeHTTP 入口检查、
// 并在 SSEServer.Shutdown 完成本轮会话清理后才登记的 SSE 请求，仍会被 sseCtx 取消，
// 使 Stop 在客户端主动断开前正常返回。
func TestStopCancelsLateRegisteredSSE(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	inSessionGen := make(chan struct{})
	shutdownEntered := make(chan struct{})
	srv := NewServer("test", "1", Address("127.0.0.1:0"), SSEOptions(
		mcpserver.WithSessionIDGenerator(func(context.Context, *http.Request) (string, error) {
			close(inSessionGen)
			<-shutdownEntered
			return "late-sse-session", nil
		}),
	))
	srv.srv.RegisterOnShutdown(func() {
		close(shutdownEntered)
	})

	ep, err := srv.Endpoint()
	if err != nil {
		t.Fatal(err)
	}
	startDone := make(chan error, 1)
	go func() { startDone <- srv.Start(ctx) }()

	reqDone := make(chan error, 1)
	go func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.String()+"/sse", nil)
		if err != nil {
			reqDone <- err
			return
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			reqDone <- err
			return
		}
		defer resp.Body.Close()
		_, err = io.ReadAll(resp.Body)
		reqDone <- err
	}()

	select {
	case <-inSessionGen:
	case <-ctx.Done():
		t.Fatal("SSE request did not reach WithSessionIDGenerator")
	}

	stopDone := make(chan error, 1)
	go func() { stopDone <- srv.Stop(context.Background()) }()

	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("Stop() = %v", err)
		}
	case <-ctx.Done():
		t.Fatal("Stop() hung waiting for late-registered SSE session")
	}
	if err := <-startDone; err != nil {
		t.Fatalf("Start() = %v", err)
	}
	select {
	case <-reqDone:
	case <-ctx.Done():
		t.Fatal("late-registered SSE response stream did not close after Stop()")
	}
}

// TestStreamableHTTPInitializeAndStop verifies that ServerTypeHTTP serves MCP
// initialize requests and shuts down cleanly.
// TestStreamableHTTPInitializeAndStop 验证 ServerTypeHTTP 能正常处理 MCP
// initialize 请求并优雅停机。
func TestStreamableHTTPInitializeAndStop(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	srv := NewServer("test", "1.0.0",
		Address("127.0.0.1:0"),
		Type(ServerTypeHTTP),
		HTTPOptions(mcpserver.WithStateLess(true)),
	)
	ep, err := srv.Endpoint()
	if err != nil {
		t.Fatal(err)
	}

	startDone := make(chan error, 1)
	go func() { startDone <- srv.Start(ctx) }()

	for !srv.Health() {
		select {
		case <-ctx.Done():
			t.Fatal("streamable HTTP server did not become healthy")
		default:
			time.Sleep(time.Millisecond)
		}
	}

	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test-client","version":"1.0.0"}}}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.String()+"/mcp", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initialize status = %d, body = %s, want 200", resp.StatusCode, string(respBody))
	}
	if !strings.Contains(string(respBody), `"serverInfo"`) {
		t.Fatalf("initialize body = %s, want serverInfo", string(respBody))
	}

	if err := srv.Stop(ctx); err != nil {
		t.Fatalf("Stop() = %v", err)
	}
	if err := <-startDone; err != nil {
		t.Fatalf("Start() = %v", err)
	}
	if srv.Health() {
		t.Fatal("Health() = true after Stop, want false")
	}
}

// TestStreamableHTTPStoppingReturns503 verifies that requests arriving after
// stopping begins receive 503 Service Unavailable.
// TestStreamableHTTPStoppingReturns503 验证 Streamable HTTP 模式下停机期间的
// 新请求会收到 503 Service Unavailable。
func TestStreamableHTTPStoppingReturns503(t *testing.T) {
	srv := NewServer("test", "1.0.0", Address("127.0.0.1:0"), Type(ServerTypeHTTP))
	srv.stopping.Store(true)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`))
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("stopping status = %d, want 503", rec.Code)
	}
}

// TestStreamableHTTPCloseReleasesPreboundListener verifies Close releases a
// listener bound by Endpoint() when Start never ran.
// TestStreamableHTTPCloseReleasesPreboundListener 验证未调用 Start 时，Close
// 会释放 Endpoint() 预绑定的监听端口。
func TestStreamableHTTPCloseReleasesPreboundListener(t *testing.T) {
	srv := NewServer("test", "1.0.0", Address("127.0.0.1:0"), Type(ServerTypeHTTP))
	ep, err := srv.Endpoint()
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}
	rebound, err := net.Listen("tcp", ep.Host)
	if err != nil {
		t.Fatalf("port %s leaked after Close: %v", ep.Host, err)
	}
	_ = rebound.Close()
}

// TestTypeDefaultAndFallback verifies ServerType defaults to SSE and ignores
// unknown types or nil options.
// TestTypeDefaultAndFallback 验证默认传输模式为 SSE，且未知类型或 nil 选项会安全回退。
func TestTypeDefaultAndFallback(t *testing.T) {
	srv := NewServer("test", "1.0.0", nil, Type(ServerType("unknown")), Middleware(nil))
	if srv.serverType != ServerTypeSSE {
		t.Fatalf("serverType = %q, want %q", srv.serverType, ServerTypeSSE)
	}
	if _, ok := srv.transport.(*mcpserver.SSEServer); !ok {
		t.Fatalf("transport type = %T, want *mcpserver.SSEServer", srv.transport)
	}

	httpSrv := NewServer("test", "1.0.0", Type(ServerTypeHTTP))
	if httpSrv.serverType != ServerTypeHTTP {
		t.Fatalf("serverType = %q, want %q", httpSrv.serverType, ServerTypeHTTP)
	}
	if _, ok := httpSrv.transport.(*mcpserver.StreamableHTTPServer); !ok {
		t.Fatalf("transport type = %T, want *mcpserver.StreamableHTTPServer", httpSrv.transport)
	}
}

func TestEndpointDefensiveCopyAndNilContext(t *testing.T) {
	explicit := &url.URL{
		Scheme: "https",
		User:   url.UserPassword("alice", "secret"),
		Host:   "127.0.0.1:8443",
	}
	srv := NewServer("test", "1.0.0", Address("127.0.0.1:0"), WithEndpoint(nil), Endpoint(explicit))

	// Mutating caller's URL and Userinfo after NewServer must not affect Endpoint().
	explicit.Host = "127.0.0.1:9999"
	*explicit.User = *url.UserPassword("mallory", "pwned")
	ep1, err := srv.Endpoint()
	if err != nil {
		t.Fatalf("Endpoint() = %v", err)
	}
	if ep1.Host != "127.0.0.1:8443" || ep1.User.Username() != "alice" {
		t.Fatalf("Endpoint() = (%q, user=%v), want (127.0.0.1:8443, alice)", ep1.Host, ep1.User)
	}

	// Mutating the returned URL must not corrupt future Endpoint() calls.
	ep1.Host = "127.0.0.1:7777"
	*ep1.User = *url.User("bob")
	ep2, err := srv.Endpoint()
	if err != nil {
		t.Fatalf("second Endpoint() = %v", err)
	}
	if ep2.Host != "127.0.0.1:8443" || ep2.User.Username() != "alice" {
		t.Fatalf("second Endpoint() = (%q, user=%v), want (127.0.0.1:8443, alice)", ep2.Host, ep2.User)
	}

	// Start(nil) and Stop(nil) must not panic, and Ready() must close once serving.
	select {
	case <-srv.Ready():
		t.Fatal("Ready() closed before Start()")
	default:
	}

	startDone := make(chan error, 1)
	go func() { startDone <- srv.Start(nil) }()
	select {
	case <-srv.Ready():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Ready()")
	}
	if !srv.Health() {
		t.Fatal("Health() = false after Ready()")
	}
	if err := srv.Stop(nil); err != nil {
		t.Fatalf("Stop(nil) = %v", err)
	}
	if err := <-startDone; err != nil {
		t.Fatalf("Start(nil) = %v", err)
	}
}

func TestWithOptionsDefaultsAndMiddlewareChaining(t *testing.T) {
	// Verify production-safe HTTP defaults on NewServer.
	defSrv := NewServer("test", "1.0.0")
	t.Cleanup(func() { _ = defSrv.Close() })
	if defSrv.srv.ReadHeaderTimeout != defaultReadHeaderTimeout {
		t.Fatalf("ReadHeaderTimeout = %v, want %v", defSrv.srv.ReadHeaderTimeout, defaultReadHeaderTimeout)
	}
	if defSrv.srv.IdleTimeout != defaultIdleTimeout {
		t.Fatalf("IdleTimeout = %v, want %v", defSrv.srv.IdleTimeout, defaultIdleTimeout)
	}
	if defSrv.srv.MaxHeaderBytes != defaultMaxHeaderBytes {
		t.Fatalf("MaxHeaderBytes = %d, want %d", defSrv.srv.MaxHeaderBytes, defaultMaxHeaderBytes)
	}

	// Verify With* option aliases, custom HTTP limits, and outermost-first middleware order.
	var order []string
	epURL := &url.URL{Scheme: "https", Host: "127.0.0.1:9443"}
	srv := NewServer("test", "1.0.0",
		WithAddress("127.0.0.1:0"),
		WithEndpoint(epURL),
		WithType(ServerTypeHTTP),
		WithReadHeaderTimeout(2*time.Second),
		WithIdleTimeout(15*time.Second),
		WithMaxHeaderBytes(4096),
		WithSrvOptions(mcpserver.WithToolCapabilities(true)),
		WithSSEOptions(),
		WithHTTPOptions(mcpserver.WithStateLess(true)),
		WithMiddleware(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				order = append(order, "outer")
				next.ServeHTTP(w, r)
			})
		}),
		WithMiddleware(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				order = append(order, "inner")
				next.ServeHTTP(w, r)
			})
		}),
	)
	t.Cleanup(func() { _ = srv.Close() })

	if srv.srv.ReadHeaderTimeout != 2*time.Second || srv.srv.IdleTimeout != 15*time.Second || srv.srv.MaxHeaderBytes != 4096 {
		t.Fatalf("custom limits = (%v, %v, %d), want (2s, 15s, 4096)", srv.srv.ReadHeaderTimeout, srv.srv.IdleTimeout, srv.srv.MaxHeaderBytes)
	}
	ep, err := srv.Endpoint()
	if err != nil || ep.String() != epURL.String() {
		t.Fatalf("Endpoint() = (%v, %v), want %v", ep, err, epURL)
	}

	rec := httptest.NewRecorder()
	srv.srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/not-found", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if len(order) != 2 || order[0] != "outer" || order[1] != "inner" {
		t.Fatalf("middleware order = %v, want [outer inner]", order)
	}
	order = nil
	srv.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/not-found", nil))
	if len(order) != 2 || order[0] != "outer" || order[1] != "inner" {
		t.Fatalf("middleware order for mounted handler = %v, want [outer inner]", order)
	}
}

func TestRequestLimitsAndOriginPolicy(t *testing.T) {
	const allowedOrigin = "https://mcp.example.test"
	srv := NewServer("test", "1", WithType(ServerTypeHTTP), WithMaxRequestBytes(8), WithAllowedOrigins(allowedOrigin))
	t.Cleanup(func() { _ = srv.Close() })
	if srv.address != "127.0.0.1:8000" || srv.srv.ReadTimeout != defaultRequestReadTimeout {
		t.Fatal("default listener or request deadline was not configured")
	}
	for _, tc := range []struct {
		name    string
		origin  string
		chunked bool
		want    int
	}{
		{name: "non-browser request", want: http.StatusRequestEntityTooLarge},
		{name: "allowed browser origin", origin: allowedOrigin, want: http.StatusRequestEntityTooLarge},
		{name: "streamed request body", origin: allowedOrigin, chunked: true, want: http.StatusRequestEntityTooLarge},
		{name: "unapproved origin", origin: "https://other.example.test", want: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("123456789"))
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.chunked {
				req.ContentLength = -1
			}
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
		})
	}
}

func TestRequestReadTimeoutAndBodyErrors(t *testing.T) {
	const timeout = 3 * time.Second
	srv := NewServer("read", "1", WithType(ServerTypeHTTP),
		WithRequestReadTimeout(timeout), WithRequestReadTimeout(0), WithRequestReadTimeout(-1))
	t.Cleanup(func() { _ = srv.Close() })
	if srv.srv.ReadTimeout != timeout || srv.requestReadTimeout != timeout {
		t.Fatalf("listener timeout %v, mounted timeout %v, want %v", srv.srv.ReadTimeout, srv.requestReadTimeout, timeout)
	}
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"deadline", os.ErrDeadlineExceeded, http.StatusRequestTimeout},
		{"truncated body", io.ErrUnexpectedEOF, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := io.MultiReader(strings.NewReader(`{"jsonrpc":`), iotest.ErrReader(tc.err))
			req := httptest.NewRequest(http.MethodPost, "/mcp", body)
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != tc.want || strings.TrimSpace(rec.Body.String()) != http.StatusText(tc.want) {
				t.Fatalf("response = %d %q, want %d and its status text", rec.Code, rec.Body.String(), tc.want)
			}
		})
	}
}

func TestSSETracksResourceAndPromptAfterPost(t *testing.T) {
	srv := NewServer("legacy", "1", WithType(ServerTypeSSE))
	t.Cleanup(func() { _ = srv.Close() })
	inFlight := func() int {
		srv.mu.Lock()
		defer srv.mu.Unlock()
		return srv.inFlight
	}
	var calls []string
	srv.AddResource(mcp.NewResource("test://status", "Status"), func(ctx context.Context, r mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		if inFlight() != 1 || ctx.Err() != nil {
			t.Error("resource handler is not tracked as an active request")
		}
		calls = append(calls, "resource")
		return []mcp.ResourceContents{mcp.TextResourceContents{URI: r.Params.URI, Text: "ready"}}, nil
	})
	srv.AddPrompt(mcp.NewPrompt("status"), func(ctx context.Context, _ mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		if inFlight() != 1 || ctx.Err() != nil {
			t.Error("prompt handler is not tracked as an active request")
		}
		calls = append(calls, "prompt")
		return mcp.NewGetPromptResult("status", nil), nil
	})
	// The legacy transport acknowledges POST before handing the message to
	// the SDK. Deliver it directly to exercise that second admission check.
	messages := []json.RawMessage{
		json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"test://status"}}`),
		json.RawMessage(`{"jsonrpc":"2.0","id":2,"method":"prompts/get","params":{"name":"status"}}`),
	}
	for _, msg := range messages {
		resp := srv.HandleMessage(t.Context(), msg)
		if _, ok := resp.(mcp.JSONRPCResponse); !ok || inFlight() != 0 {
			t.Fatalf("unexpected response or undrained request: %+v", resp)
		}
	}
	if err := srv.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, msg := range messages {
		resp := srv.HandleMessage(t.Context(), msg)
		if _, ok := resp.(mcp.JSONRPCError); !ok || inFlight() != 0 {
			t.Fatalf("late request not rejected: %+v", resp)
		}
	}
	if !slices.Equal(calls, []string{"resource", "prompt"}) {
		t.Fatalf("handler calls = %v", calls)
	}
}
