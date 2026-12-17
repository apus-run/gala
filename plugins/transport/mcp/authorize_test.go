package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	sdk "github.com/mark3labs/mcp-go/server"
)

func dialTools(t *testing.T, s *Server) *client.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	outer := httptest.NewServer(s)
	t.Cleanup(outer.Close)
	t.Cleanup(func() { s.Close() })
	var c *client.Client
	var err error
	if s.serverType == ServerTypeSSE {
		c, err = client.NewSSEMCPClient(outer.URL + "/sse")
	} else {
		c, err = client.NewStreamableHttpClient(outer.URL + "/mcp")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err = c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	_, err = c.Initialize(ctx, mcp.InitializeRequest{Params: mcp.InitializeParams{ProtocolVersion: mcp.LATEST_LEGACY_PROTOCOL_VERSION, ClientInfo: mcp.Implementation{Name: "test", Version: "1"}}})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

type testCallerKey struct{}

func TestAuthorizerTransports(t *testing.T) {
	for _, typ := range []ServerType{ServerTypeHTTP, ServerTypeSSE} {
		t.Run(string(typ), func(t *testing.T) {
			var checks, handled, created atomic.Int32
			executed := make(chan string, 8)
			handler := func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				handled.Add(1)
				executed <- r.Params.Name
				return mcp.NewToolResultText("ok"), nil
			}
			hooks := &sdk.Hooks{}
			hooks.AddOnRegisterSession(func(_ context.Context, session sdk.ClientSession) {
				if x, ok := session.(sdk.SessionWithTools); ok {
					x.SetSessionTools(map[string]sdk.ServerTool{"local": {Tool: mcp.NewTool("local", mcp.WithBoolean("allow")), Handler: handler}})
				}
			})
			tasks := &sdk.TaskHooks{}
			tasks.AddOnTaskCreated(func(_ context.Context, _ sdk.TaskMetrics) { created.Add(1) })
			s := NewServer("auth", "1", WithType(typ), WithHTTPOptions(sdk.WithStateful(true)),
				WithMiddleware(func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), testCallerKey{}, "caller")))
					})
				}),
				WithToolAuthorizer(nil),
				WithToolAuthorizer(func(ctx context.Context, name string, args map[string]any) error {
					checks.Add(1)
					if ctx.Value(testCallerKey{}) != "caller" || args["allow"] != true {
						return errors.New("private policy error")
					}
					return nil
				}),
				WithSrvOptions(sdk.WithToolCapabilities(false), sdk.WithTaskCapabilities(true, true, true), sdk.WithHooks(hooks), sdk.WithTaskHooks(tasks)))
			s.AddTool(mcp.NewTool("regular", mcp.WithBoolean("allow"), mcp.WithTaskSupport(mcp.TaskSupportOptional)), handler)
			s.AddTool(mcp.NewTool("sync", mcp.WithBoolean("allow")), handler)
			s.AddTaskTool(mcp.NewTool("task", mcp.WithBoolean("allow"), mcp.WithTaskSupport(mcp.TaskSupportRequired)), func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
				handled.Add(1)
				executed <- r.Params.Name
				return &mcp.CreateTaskResult{Content: []mcp.Content{mcp.NewTextContent("ok")}}, nil
			})
			c := dialTools(t, s)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			id := 50
			for _, tc := range []struct {
				name        string
				task, async bool
			}{
				{"sync", false, false},
				{"regular", false, false},
				{"local", false, false},
				{"regular", true, true},
				{"task", true, true},
				{"sync", true, false},
			} {
				for _, allow := range []bool{false, true} {
					id++
					params := mcp.CallToolParams{Name: tc.name, Arguments: map[string]any{"allow": allow}}
					if tc.task {
						params.Task = &mcp.TaskParams{}
					}
					prevCheck, prevExec, prevTasks := checks.Load(), handled.Load(), created.Load()
					res, err := c.GetTransport().SendRequest(ctx, transport.JSONRPCRequest{JSONRPC: "2.0", ID: mcp.NewRequestId(id), Method: "tools/call", Params: params})
					if err != nil {
						t.Fatalf("%+v allow=%v: %v", tc, allow, err)
					}
					if !allow {
						if tc.task {
							if res.Error == nil || res.Error.Code != mcp.INVALID_REQUEST || res.Error.Message != permissionDenied {
								t.Fatalf("task rejection %+v", res)
							}
						} else {
							r, err := mcp.ParseCallToolResult(&res.Result)
							if err != nil || !r.IsError || r.Content[0].(mcp.TextContent).Text != permissionDenied || bytes.Contains(res.Result, []byte("private")) {
								t.Fatalf("denial %+v, %s: %v", res, string(res.Result), err)
							}
						}
					} else {
						if res.Error != nil {
							t.Fatalf("%+v: %+v", tc, res.Error)
						}
						if tc.async {
							prevTasks++
							if !bytes.Contains(res.Result, []byte("taskId")) {
								t.Fatalf("no task %s", res.Result)
							}
						} else if !bytes.Contains(res.Result, []byte("ok")) {
							t.Fatal(string(res.Result))
						}
						select {
						case got := <-executed:
							if got != tc.name {
								t.Fatal(got)
							}
						case <-ctx.Done():
							t.Fatal(ctx.Err())
						}
						prevExec++
					}
					if checks.Load() != prevCheck+1 || handled.Load() != prevExec || created.Load() != prevTasks {
						t.Fatalf("%+v allow=%t checks=%d handled=%d tasks=%d", tc, allow, checks.Load(), handled.Load(), created.Load())
					}
				}
			}
			if checks.Load() != 12 || handled.Load() != 6 || created.Load() != 2 {
				t.Fatal("incomplete transport matrix", checks.Load(), handled.Load(), created.Load())
			}
		})
	}
}

func toolMessage(name, params string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":%q%s}}`, name, params))
}

func invokeTool(t *testing.T, s *Server, ctx context.Context, msg json.RawMessage) *mcp.CallToolResult {
	t.Helper()
	res := s.HandleMessage(ctx, msg)
	rpc, ok := res.(mcp.JSONRPCResponse)
	if !ok {
		t.Fatalf("unexpected response %+v", res)
	}
	r, ok := rpc.Result.(*mcp.CallToolResult)
	if !ok {
		t.Fatalf("unexpected result %+v", rpc.Result)
	}
	return r
}

func TestAuthorizerPrecisionAndIsolation(t *testing.T) {
	h := &sdk.Hooks{}
	var order []string
	h.AddOnRequestInitialization(func(_ context.Context, _ any, msg any) error {
		order = append(order, "init")
		clear(msg.(json.RawMessage))
		return nil
	})
	h.AddBeforeAny(func(_ context.Context, _ any, _ mcp.MCPMethod, msg any) {
		order = append(order, "before")
		msg.(*mcp.CallToolRequest).Params.Name = "changed"
	})
	h.AddBeforeCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest) {
		order = append(order, "call")
		r.Params.Task = &mcp.TaskParams{}
		clear(r.Params.RawArguments)
		clear(r.GetArguments())
	})
	user := sdk.WithToolHandlerMiddleware(func(next sdk.ToolHandlerFunc) sdk.ToolHandlerFunc {
		return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			order = append(order, "middleware")
			return next(ctx, r)
		}
	})
	var approved, actual int64
	s := NewServer("id", "1", WithSrvOptions(sdk.WithHooks(h), user),
		WithToolAuthorizer(func(_ context.Context, name string, args map[string]any) error {
			order = append(order, "one")
			if name != "read" {
				t.Error(name)
			}
			args["list"].([]any)[0].(map[string]any)["a"] = "changed"
			delete(args, "id")
			return nil
		}),
		WithToolAuthorizer(func(_ context.Context, _ string, args map[string]any) error {
			order = append(order, "two")
			if args["list"].([]any)[0].(map[string]any)["a"] != "original" {
				t.Error("shared arguments")
			}
			var err error
			approved, err = args["id"].(json.Number).Int64()
			return err
		}),
		WithToolAuthorizer(func(context.Context, string, map[string]any) error { order = append(order, "three"); return nil }))
	defer s.Close()
	if s.GetHooks() == h || len(h.OnRequestInitialization) != 1 {
		t.Fatal("shared hooks mutated")
	}
	type input struct {
		ID   int64 `json:"id"`
		List []struct {
			A string `json:"a"`
		} `json:"list"`
	}
	s.AddTool(mcp.NewTool("read", mcp.WithInputSchema[input]()), func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		order = append(order, "handler")
		var params input
		if err := r.BindArguments(&params); err != nil {
			t.Fatal(err)
		}
		actual = params.ID
		return mcp.NewToolResultText("yes"), nil
	})
	for _, id := range []int64{9007199254740992, 9007199254740993} {
		order = nil
		r := invokeTool(t, s, t.Context(), toolMessage("read", fmt.Sprintf(`,"arguments":{"id":%d,"list":[{"a":"original"}]}`, id)))
		if r.IsError || actual != id || approved != id || !slices.Equal(order, []string{"init", "before", "call", "one", "two", "three", "middleware", "handler"}) {
			t.Fatal(actual, approved, order)
		}
	}
	order = nil
	r := invokeTool(t, s, t.Context(), toolMessage("read", `,"arguments":{"id":9223372036854775808,"list":[{"a":"original"}]}`))
	if !r.IsError || !slices.Equal(order, []string{"init", "before", "call", "one", "two"}) {
		t.Fatal(order)
	}
}

type inputHandler struct{}

func (inputHandler) Elicit(context.Context, mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
	return &mcp.ElicitationResult{Action: mcp.ElicitationResponseActionAccept}, nil
}

func TestAuthorizationPerExecution(t *testing.T) {
	for _, modern := range []bool{false, true} {
		for _, denyRetry := range []bool{false, true} {
			t.Run(fmt.Sprintf("modern=%v/deny=%v", modern, denyRetry), func(t *testing.T) {
				var checked, executed int
				srv := NewServer("test", "1", WithSrvOptions(sdk.WithElicitation()), WithToolAuthorizer(func(context.Context, string, map[string]any) error {
					checked++
					if denyRetry && checked == 2 {
						return errors.New("revoked")
					}
					return nil
				}))
				defer srv.Close()
				srv.AddTool(mcp.NewTool("confirm"), func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					executed++
					if r.Params.RequestState != "" {
						return mcp.NewToolResultText("ok"), nil
					}
					return sdk.NewInputRequestBuilder("step").Elicit("check", mcp.ElicitationParams{Mode: mcp.ElicitationModeForm, Message: "OK?", RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{}}}).ToolResult(), nil
				})
				session := sdk.NewInProcessSessionWithHandlers("example", nil, inputHandler{}, nil)
				session.Initialize()
				ctx := srv.WithContext(t.Context(), session)
				var extra string
				if modern {
					extra = fmt.Sprintf(`,"_meta":{%q:%q,%q:{}}`, mcp.MetaKeyProtocolVersion, mcp.ProtocolVersion20260728, mcp.MetaKeyClientCapabilities)
				}
				result := invokeTool(t, srv, ctx, toolMessage("confirm", extra))
				if modern {
					if !result.NeedsInput() {
						t.Fatalf("expected input_required: %+v", result)
					}
					result = invokeTool(t, srv, ctx, toolMessage("confirm", extra+`,"requestState":"step"`))
				}
				want := 2
				if denyRetry {
					want = 1
				}
				if checked != 2 || executed != want || result.IsError != denyRetry {
					t.Fatal(checked, executed, result)
				}
			})
		}
	}
}

func TestInvalidAuthorizationInputs(t *testing.T) {
	for _, test := range []string{"null", "[]", `{"id":0,"id":1}`, `{"a":[{"name":1,"Name":2}]}`, `{"ΐ":1,"ΐ":2}`} {
		srv := NewServer("test", "1", WithToolAuthorizer(func(context.Context, string, map[string]any) error {
			t.Errorf("invalid input reached policy: %s", test)
			return nil
		}))
		srv.AddTool(mcp.NewTool("test"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			t.Fatal("denied call reached handler")
			return nil, nil
		})
		r := invokeTool(t, srv, t.Context(), toolMessage("test", `,"arguments":`+test))
		if !r.IsError || r.Content[0].(mcp.TextContent).Text != permissionDenied {
			t.Fatal(r)
		}
		srv.Close()
	}
	s := NewServer("test", "1", WithToolAuthorizer(func(context.Context, string, map[string]any) error { return nil }))
	defer s.Close()
	if s.allowed(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: map[string]any{"id": 1}}}) {
		t.Fatal("missing raw input")
	}
	for _, msg := range []any{123, json.RawMessage("{"), toolMessage("test", `,"task":2`)} {
		if s.admitTask(t.Context(), nil, msg) == nil {
			t.Fatal("accepted malformed task")
		}
	}
}

func TestMiddlewareCannotRewriteApprovedResource(t *testing.T) {
	for _, change := range []string{"name", "raw", "map", "task", "ctx"} {
		s := NewServer("test", "1", WithToolAuthorizer(func(context.Context, string, map[string]any) error { return nil }),
			WithSrvOptions(sdk.WithToolHandlerMiddleware(func(next sdk.ToolHandlerFunc) sdk.ToolHandlerFunc {
				return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					switch change {
					case "name":
						r.Params.Name = "other"
					case "raw":
						r.Params.RawArguments = nil
					case "map":
						r.GetArguments()["id"] = "other"
					case "task":
						r.Params.Task = &mcp.TaskParams{}
					case "ctx":
						ctx = t.Context()
					}
					return next(ctx, r)
				}
			})))
		s.AddTool(mcp.NewTool("test", mcp.WithString("id")), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			t.Fatal("modified call reached handler")
			return nil, nil
		})
		if !invokeTool(t, s, t.Context(), toolMessage("test", `,"arguments":{"id":"ok"}`)).IsError {
			t.Fatal(change)
		}
		s.Close()
	}
}

func TestAuthorizerShutdown(t *testing.T) {
	for _, typ := range []ServerType{ServerTypeSSE, ServerTypeHTTP} {
		for _, force := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/force=%v", typ, force), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
				s := NewServer("test", "1", WithType(typ), WithSrvOptions(sdk.WithTaskCapabilities(true, true, true)), WithToolAuthorizer(func(ctx context.Context, _ string, args map[string]any) error {
					close(entered)
					select {
					case <-ctx.Done():
					case <-release:
					}
					finished <- ctx.Err()
					return errors.New("deny")
				}))
				s.AddTaskTool(mcp.NewTool("wait", mcp.WithTaskSupport(mcp.TaskSupportRequired)), func(context.Context, mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
					t.Error("task created")
					return nil, nil
				})
				c := dialTools(t, s)
				done := make(chan struct{})
				go func() {
					defer close(done)
					_, _ = c.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "wait", Task: &mcp.TaskParams{}}})
				}()
				select {
				case <-entered:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if force {
					timeout, stop := context.WithTimeout(ctx, 40*time.Millisecond)
					defer stop()
					if err := s.Stop(timeout); !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("force: %v", err)
					}
				} else {
					stopped := make(chan error, 1)
					go func() { stopped <- s.Stop(ctx) }()
					<-s.streamCtx.Done()
					select {
					case <-stopped:
						t.Fatal("stop skipped preflight")
					default:
					}
					close(release)
					if err := <-stopped; err != nil {
						t.Fatal(err)
					}
				}
				select {
				case err := <-finished:
					if (err != nil) != force {
						t.Fatal(err)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				w := httptest.NewRecorder()
				s.ServeHTTP(w, httptest.NewRequest("POST", "/mcp", nil))
				if w.Code != 503 {
					t.Fatal(w.Code)
				}
				cancel()
				<-done
			})
		}
	}
}

func TestPolicyPanicIsRedacted(t *testing.T) {
	s := NewServer("test", "1", WithToolAuthorizer(func(context.Context, string, map[string]any) error { panic("private panic") }))
	defer s.Close()
	s.AddTool(mcp.NewTool("run"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		t.Fatal("policy panic reached business handler")
		return nil, nil
	})
	r := invokeTool(t, s, t.Context(), toolMessage("run", ""))
	if !r.IsError || r.Content[0].(mcp.TextContent).Text != permissionDenied {
		t.Fatal("panic not redacted")
	}
}

func TestProtocolErrorAndHookIsolation(t *testing.T) {
	s := NewServer("test", "1", WithSrvOptions(sdk.WithToolCapabilities(false)), WithToolAuthorizer(func(context.Context, string, map[string]any) error { return nil }))
	defer s.Close()
	msg := json.RawMessage(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":7}}`)
	wire, err := json.Marshal(s.HandleMessage(t.Context(), msg))
	if err != nil || !bytes.Contains(wire, []byte(`"code":-32602`)) {
		t.Errorf("wrong error: %s %v", wire, err)
	}
	var req mcp.CallToolRequest
	if err := json.Unmarshal(toolMessage("read", `,"task":{"ttl":800},"_meta":{"opaque":{"id":4}},"arguments":{"nested":{"k":1}}`), &req); err != nil {
		t.Fatal(err)
	}
	observer := observerRequest(&req)
	*observer.Params.Task.TTL = 11
	observer.Params.Meta.AdditionalFields["opaque"].(map[string]any)["id"] = 9
	observer.GetArguments()["nested"].(map[string]any)["k"] = 2
	if *req.Params.Task.TTL != 800 || req.Params.Meta.AdditionalFields["opaque"].(map[string]any)["id"] != float64(4) || req.GetArguments()["nested"].(map[string]any)["k"] != float64(1) {
		t.Fatal("observer shared mutable data")
	}
}

func TestAuthorizedFieldNames(t *testing.T) {
	type item struct {
		ItemID string `json:"itemID,omitempty"`
	}
	type input struct {
		Label   string `json:"label,omitempty"`
		Details []item `json:"details,omitempty"`
	}
	var checked, executed int
	var expected input
	srv := NewServer("names", "1", WithToolAuthorizer(func(ctx context.Context, name string, args map[string]any) error {
		checked++
		expected = input{}
		expected.Label, _ = args["label"].(string)
		if rows, ok := args["details"].([]any); ok {
			for _, row := range rows {
				id, _ := row.(map[string]any)["itemID"].(string)
				expected.Details = append(expected.Details, item{ItemID: id})
			}
		}
		return nil
	}))
	defer srv.Close()
	handler := func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		executed++
		var got input
		if err := r.BindArguments(&got); err != nil {
			t.Fatal(err)
		}
		if got.Label != expected.Label || !slices.Equal(got.Details, expected.Details) {
			t.Errorf("policy saw %+v, handler got %+v", expected, got)
		}
		return mcp.NewToolResultText("ok"), nil
	}
	srv.AddTool(mcp.NewTool("typed", mcp.WithInputSchema[input]()), handler)
	srv.AddTool(mcp.NewTool("structured", mcp.WithString("label"), mcp.WithArray("details", mcp.Items(map[string]any{"type": "object", "properties": map[string]any{"itemID": map[string]any{"type": "string"}}}))), handler)
	srv.AddTool(mcp.NewTool("empty"), handler)
	for _, name := range []string{"typed", "structured", "empty"} {
		for _, tc := range []struct {
			args  string
			valid bool
		}{
			{`{}`, true}, {`{"label":"alpha"}`, name != "empty"}, {`{"Label":"alpha"}`, false}, {`{"other":"x"}`, false},
			{`{"details":[{"itemID":"1"},{}]}`, name != "empty"}, {`{"details":[{},{"ItemId":"1"}]}`, false},
			{`{"details":[{"other":"1"}]}`, false},
		} {
			checked, executed = 0, 0
			res := invokeTool(t, srv, t.Context(), toolMessage(name, `,"arguments":`+tc.args))
			want := 0
			if tc.valid {
				want = 1
			}
			if res.IsError == tc.valid || checked != want || executed != want {
				t.Errorf("%s %s: rejected=%v checks=%d executions=%d", name, tc.args, res.IsError, checked, executed)
			}
		}
	}
}

func TestTaskFieldNamesBeforeCreation(t *testing.T) {
	var checked, created atomic.Int32
	hooks := &sdk.TaskHooks{}
	hooks.AddOnTaskCreated(func(context.Context, sdk.TaskMetrics) { created.Add(1) })
	s := NewServer("test", "1", WithSrvOptions(sdk.WithTaskCapabilities(true, true, true), sdk.WithTaskHooks(hooks)), WithToolAuthorizer(func(context.Context, string, map[string]any) error { checked.Add(1); return nil }))
	defer s.Close()
	s.AddTaskTools(sdk.ServerTaskTool{Tool: mcp.NewTool("dedicated", mcp.WithString("label"), mcp.WithTaskSupport(mcp.TaskSupportRequired)), Handler: func(context.Context, mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
		return &mcp.CreateTaskResult{}, nil
	}})
	s.AddTool(mcp.NewTool("regular", mcp.WithString("label"), mcp.WithTaskSupport(mcp.TaskSupportOptional)), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	for _, name := range []string{"dedicated", "regular"} {
		res := s.HandleMessage(t.Context(), toolMessage(name, `,"task":{},"arguments":{"Label":"alpha"}`))
		wire, err := json.Marshal(res)
		if err != nil || !bytes.Contains(wire, []byte(`"code":-32600`)) || !bytes.Contains(wire, []byte(permissionDenied)) {
			t.Errorf("%s: %s %v", name, wire, err)
		}
	}
	if checked.Load() != 0 || created.Load() != 0 {
		t.Fatal("unrecognized fields reached policy or created a task")
	}
}

func TestRawFieldDeclarations(t *testing.T) {
	const local = `{"$defs":{"record":{"properties":{"code":{}}}},"properties":{"obj":{"$ref":"#/$defs/record"}}}`
	for _, tc := range []struct {
		name, schema, arguments string
		valid                   bool
	}{
		{"local reference", local, `{"obj":{"code":1}}`, true},
		{"local alias", local, `{"obj":{"Code":1}}`, false},
		{"missing local", `{"properties":{"obj":{"$ref":"#/$defs/missing"}}}`, `{"obj":{"code":1}}`, false},
		{"cycle", `{"$defs":{"r":{"$ref":"#/$defs/r"}},"$ref":"#/$defs/r"}`, `{"code":1}`, false},
		{"unresolved items", `{"properties":{"rows":{"type":"array"}}}`, `{"rows":[{"Code":1}]}`, false},
		{"conflicting declaration", `{"properties":{"code":{},"Code":{}}}`, `{"code":1}`, false},
		{"nested conflicting declaration", `{"$defs":{"r":{"properties":{"a":{},"A":{}}}},"$ref":"#/$defs/r"}`, `{"a":1}`, false},
		{"unicode conflict", `{"properties":{"ΐ":{},"ΐ":{}}}`, `{"ΐ":1}`, false},
		{"malformed", `{"properties":`, `{"code":1}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewServer("raw", "1", WithToolAuthorizer(func(context.Context, string, map[string]any) error { return nil }))
			defer s.Close()
			s.AddTool(mcp.NewToolWithRawSchema("read", "", json.RawMessage(tc.schema)), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText("ok"), nil
			})
			got := invokeTool(t, s, t.Context(), toolMessage("read", `,"arguments":`+tc.arguments))
			if got.IsError == tc.valid {
				t.Fatalf("valid=%v result=%v", tc.valid, got)
			}
		})
	}
}

func TestFieldChecksAreOptIn(t *testing.T) {
	s := NewServer("ordinary", "1", WithToolAuthorizer(nil))
	defer s.Close()
	s.AddTool(mcp.NewTool("echo"), func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText(req.GetString("Label", "missing")), nil
	})
	got := invokeTool(t, s, t.Context(), toolMessage("echo", `,"arguments":{"Label":"alpha"}`))
	if got.IsError || got.Content[0].(mcp.TextContent).Text != "alpha" {
		t.Fatal(got)
	}
}
