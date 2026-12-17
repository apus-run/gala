// Package integration exercises the same guest as a workflow step and an
// authenticated MCP tool without adding application dependencies to either.
package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/apus-run/gala/components/authn"
	"github.com/apus-run/gala/components/observe/adapters/oteltrace"
	"github.com/apus-run/gala/components/observe/tracing"
	"github.com/apus-run/gala/components/wasm"
	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/memory"
	galamcp "github.com/apus-run/gala/plugins/transport/mcp"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"go.opentelemetry.io/otel/propagation"
)

func TestSandboxConsumers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "guest.wasm")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", path, "../testdata/command/main.go")
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "GOWORK=off", "CGO_ENABLED=0")
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile command: %s: %v", data, err)
	}
	code, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := wasm.New(t.Context(), wasm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close(context.Background())
	run := func(ctx context.Context, input string) (string, error) {
		payload, err := json.Marshal(input)
		if err != nil {
			return "", err
		}
		raw, err := runtime.Run(ctx, code, payload)
		if err != nil {
			return "", err
		}
		var out string
		err = json.Unmarshal(raw, &out)
		return out, err
	}

	t.Run("workflow", func(t *testing.T) {
		ctx := t.Context()
		ref := workflows.NewRef[string, string](workflows.DefinitionKey{Name: "wasm.echo", Version: 1})
		c, err := workflows.NewClient(memory.New())
		if err != nil {
			t.Fatal(err)
		}
		w, err := c.NewWorker(ref.Bind(workflows.Step("echo", run)))
		if err != nil {
			t.Fatal(err)
		}
		started, err := c.StartOnce(ctx, ref, workflows.UniqueKey{Value: "run-1"}, "workflow")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = w.Advance(ctx, started.Run.ID()); err != nil {
			t.Fatal(err)
		}
		if got, err := started.Run.Result(ctx); err != nil || got != "workflow" {
			t.Fatal(got, err)
		}
	})

	for _, mode := range []galamcp.ServerType{galamcp.ServerTypeSSE, galamcp.ServerTypeHTTP} {
		t.Run(string(mode), func(t *testing.T) {
			propagator := oteltrace.NewPropagator(propagation.TraceContext{})
			auth := authn.NewMiddleware(func(ctx context.Context, r *http.Request) (string, error) {
				caller := r.Header.Get("X-Test-Identity")
				if caller == "" {
					return "", errors.New("no identity")
				}
				return caller, nil
			})
			srv := galamcp.NewServer("sandbox", "1", galamcp.WithType(mode), galamcp.WithMiddleware(auth.Wrap),
				galamcp.WithMiddleware(func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						ctx := propagator.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
						next.ServeHTTP(w, r.WithContext(ctx))
					})
				}),
				galamcp.WithToolAuthorizer(func(ctx context.Context, name string, args map[string]any) error {
					id, ok := authn.FromContext[string](ctx)
					if !ok || name != "echo" || args["owner"] != id || args["trace"] != tracing.TraceID(ctx) {
						return errors.New("not allowed")
					}
					return nil
				}))
			srv.AddTool(mcp.NewTool("echo", mcp.WithString("owner"), mcp.WithString("trace")), func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				id, _ := authn.FromContext[string](ctx)
				out, err := run(ctx, id+"/"+tracing.TraceID(ctx))
				if err != nil {
					return nil, err
				}
				return mcp.NewToolResultText(out), nil
			})
			outer := httptest.NewServer(srv)
			defer outer.Close()
			defer srv.Close()

			var wg sync.WaitGroup
			for i := 1; i <= 4; i++ {
				wg.Go(func() {
					id, trace := fmt.Sprintf("user-%d", i), fmt.Sprintf("%032x", i)
					headers := map[string]string{"X-Test-Identity": id, "Traceparent": "00-" + trace + "-0123456789abcdef-01"}
					var c *client.Client
					var err error
					if mode == galamcp.ServerTypeSSE {
						c, err = client.NewSSEMCPClient(outer.URL+"/sse", transport.WithHeaders(headers))
					} else {
						c, err = client.NewStreamableHttpClient(outer.URL+"/mcp", transport.WithHTTPHeaders(headers))
					}
					if err != nil {
						t.Error(err)
						return
					}
					ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
					defer cancel()
					defer c.Close()
					if err = c.Start(ctx); err != nil {
						t.Error(err)
						return
					}
					if _, err = c.Initialize(ctx, mcp.InitializeRequest{Params: mcp.InitializeParams{ProtocolVersion: mcp.LATEST_LEGACY_PROTOCOL_VERSION, ClientInfo: mcp.Implementation{Name: "test", Version: "1"}}}); err != nil {
						t.Error(err)
						return
					}
					for _, owner := range []string{"other", id} {
						res, err := c.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"owner": owner, "trace": trace}}})
						if err != nil || res.IsError != (owner != id) {
							t.Errorf("owner=%s, result=%v, err=%v", owner, res, err)
							return
						}
						if owner == id && res.Content[0].(mcp.TextContent).Text != id+"/"+trace {
							t.Error("identity or trace crossed between callers")
						}
					}
				})
			}
			wg.Wait()
		})
	}
}
