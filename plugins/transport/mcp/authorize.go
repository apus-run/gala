package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"unicode"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

const permissionDenied = "permission denied"

// ToolAuthorizer decides whether the caller in ctx may invoke tool. Each
// authorizer receives its own argument tree, with numbers as json.Number.
// Only exact field names declared by the tool are admitted. Check required
// fields and types explicitly. An error denies execution.
type ToolAuthorizer func(ctx context.Context, tool string, args map[string]any) error

// WithToolAuthorizer appends a check, ignoring nil. Checks run in registration
// order and stop on denial. Task requests are checked before task creation.
// Applications must install identity middleware and trusted SDK callbacks
// before serving, and must not rewrite identities or authorized inputs.
func WithToolAuthorizer(fn ToolAuthorizer) ServerOption {
	return ServerOptionFunc(func(s *Server) {
		if fn != nil {
			s.authorizers = append(s.authorizers, fn)
		}
	})
}

// mcp-go's native task handler never enters ToolHandlerMiddleware. Install
// this after all user server options so a user WithHooks cannot replace it.
func (s *Server) installTaskAdmission(server *mcpserver.MCPServer) {
	var hooks mcpserver.Hooks
	if h := server.GetHooks(); h != nil {
		hooks = *h
	}
	initializers := hooks.OnRequestInitialization
	hooks.OnRequestInitialization = []mcpserver.OnRequestInitializationFunc{s.admitTask}
	for _, hook := range initializers {
		hooks.AddOnRequestInitialization(func(ctx context.Context, id, message any) error {
			// The SDK decodes the same buffer again after these callbacks.
			return hook(ctx, id, slices.Clone(message.(json.RawMessage)))
		})
	}
	// Before callbacks are observers. Keep them from mutating a checked task,
	// or turning an unchecked synchronous request into an asynchronous one.
	hooks.OnBeforeAny = slices.Clone(hooks.OnBeforeAny)
	for i, hook := range hooks.OnBeforeAny {
		hooks.OnBeforeAny[i] = func(ctx context.Context, id any, method mcp.MCPMethod, msg any) {
			if req, ok := msg.(*mcp.CallToolRequest); ok {
				msg = observerRequest(req)
			}
			hook(ctx, id, method, msg)
		}
	}
	hooks.OnBeforeCallTool = slices.Clone(hooks.OnBeforeCallTool)
	for i, hook := range hooks.OnBeforeCallTool {
		hooks.OnBeforeCallTool[i] = func(ctx context.Context, id any, r *mcp.CallToolRequest) { hook(ctx, id, observerRequest(r)) }
	}
	mcpserver.WithHooks(&hooks)(server)
}

func observerRequest(r *mcp.CallToolRequest) *mcp.CallToolRequest {
	// Copy the complete wire request, including task TTL, metadata and
	// nested input responses. Never fall back to sharing mutable fields.
	var out mcp.CallToolRequest
	if data, err := json.Marshal(r); err == nil {
		_ = json.Unmarshal(data, &out)
	}
	out.Header = r.Header.Clone()
	return &out
}

func (s *Server) admitTask(ctx context.Context, _ any, message any) error {
	data, ok := message.(json.RawMessage)
	var envelope struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if !ok || json.Unmarshal(data, &envelope) != nil {
		return errors.New(permissionDenied)
	}
	if envelope.Method != string(mcp.MethodToolsCall) {
		return nil
	}
	// Leave ordinary call validation and INVALID_PARAMS errors to the SDK.
	var params struct {
		Task json.RawMessage `json:"task"`
	}
	if json.Unmarshal(envelope.Params, &params) != nil || len(params.Task) == 0 || string(params.Task) == "null" {
		return nil
	}
	var req mcp.CallToolRequest
	if json.Unmarshal(data, &req) != nil {
		return errors.New(permissionDenied)
	}
	if s.serverType == ServerTypeSSE {
		// The SSE transport has already acknowledged the POST.
		tracked := trackLegacyRequest(s, func(ctx context.Context, r mcp.CallToolRequest) (bool, error) { return s.allowed(ctx, r), nil })
		approved, _ := tracked(ctx, req)
		if !approved {
			return errors.New(permissionDenied)
		}
		return nil
	}
	if !s.allowed(ctx, req) {
		return errors.New(permissionDenied)
	}
	return nil
}

func (s *Server) allowed(ctx context.Context, r mcp.CallToolRequest) (ok bool) {
	// An authorizer panic must not escape through the SDK's diagnostic errors.
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	raw := r.Params.RawArguments
	if len(raw) == 0 {
		if r.Params.Arguments != nil {
			return false
		}
		raw = json.RawMessage("{}")
	}
	if !jsontext.Value(raw).IsValid() {
		return false
	}
	for i, fn := range s.authorizers {
		var args map[string]any
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if decoder.Decode(&args) != nil || args == nil {
			return false
		}
		// Check the names once, before any policy sees the original input.
		// Later callbacks receive independent decodes of these same bytes.
		if i == 0 && len(args) != 0 && !s.inputFields(ctx, r.Params.Name).accepts(args) {
			return false
		}
		if fn(ctx, r.Params.Name, args) != nil {
			return false
		}
	}
	return ctx.Err() == nil
}

// AddTaskTool registers a native task and its input fields for preflight.
func (s *Server) AddTaskTool(tool mcp.Tool, handler mcpserver.TaskToolHandlerFunc) {
	s.AddTaskTools(mcpserver.ServerTaskTool{Tool: tool, Handler: handler})
}

// AddTaskTools registers native tasks. When using WithToolAuthorizer, register
// them through Server before serving so their schemas are available at admission.
func (s *Server) AddTaskTools(tools ...mcpserver.ServerTaskTool) {
	s.MCPServer.AddTaskTools(tools...)
	if len(s.authorizers) != 0 {
		for _, entry := range tools {
			s.taskInputs.Store(entry.Tool.Name, fieldsFor(entry.Tool))
		}
	}
}

// Follow the SDK's session, regular, native task lookup order.
func (s *Server) inputFields(ctx context.Context, name string) *inputFields {
	if session, ok := mcpserver.ClientSessionFromContext(ctx).(mcpserver.SessionWithTools); ok {
		if t, found := session.GetSessionTools()[name]; found {
			return fieldsFor(t.Tool)
		}
	}
	if t := s.GetTool(name); t != nil {
		return fieldsFor(t.Tool)
	}
	fields, _ := s.taskInputs.Load(name)
	input, _ := fields.(*inputFields)
	return input
}

// Only project field names. Type, range and required-field validation remain
// with the application and SDK. Unknown object shapes cannot authorize keys.
type inputFields struct {
	Properties map[string]*inputFields `json:"properties"`
	Items      *inputFields            `json:"items"`
	Defs       map[string]*inputFields `json:"$defs"`
	Ref        string                  `json:"$ref"`
}

func fieldsFor(tool mcp.Tool) *inputFields {
	raw, err := tool.InputSchemaJSON()
	var fields inputFields
	if err != nil || jsonv2.Unmarshal(raw, &fields) != nil || !fields.unambiguous() {
		return nil
	}
	return &fields
}

// Check the declaration once, not once per element of an input array.
// encoding/json may bind differently spelled names to the same field.
func (shape *inputFields) unambiguous() bool {
	if shape == nil {
		return true
	}
	seen := make(map[string]bool, len(shape.Properties))
	for name, field := range shape.Properties {
		folded := strings.Map(foldKeyRune, name)
		if seen[folded] || !field.unambiguous() {
			return false
		}
		seen[folded] = true
	}
	for _, def := range shape.Defs {
		if !def.unambiguous() {
			return false
		}
	}
	return shape.Items.unambiguous()
}

func (root *inputFields) accepts(args map[string]any) bool {
	return root != nil && root.match(root, args)
}

func (root *inputFields) match(shape *inputFields, v any) bool {
	// Resolve local definitions only. Bound chains so a cycle cannot hang a call.
	for n := 0; shape != nil && shape.Ref != ""; n++ {
		name, local := strings.CutPrefix(shape.Ref, "#/$defs/")
		if !local || n >= len(root.Defs) || root.Defs[name] == nil {
			return false
		}
		shape = root.Defs[name]
	}
	switch value := v.(type) {
	case map[string]any:
		if shape == nil {
			return false
		}
		for key, x := range value {
			field := shape.Properties[key]
			if field == nil || !root.match(field, x) {
				return false
			}
		}
	case []any:
		var item *inputFields
		if shape != nil {
			item = shape.Items
		}
		for _, x := range value {
			if !root.match(item, x) {
				return false
			}
		}
	}
	return true
}

// Use the least rune in the SimpleFold cycle, matching strings.EqualFold.
func foldKeyRune(r rune) rune {
	for {
		next := unicode.SimpleFold(r)
		if next <= r {
			return next
		}
		r = next
	}
}

type authorizationKey struct{}
type authorizedCall struct {
	name string
	raw  string
	task bool
	used atomic.Bool
}

func (s *Server) authorizeTool(next mcpserver.ToolHandlerFunc) mcpserver.ToolHandlerFunc {
	// v1.8 builds a new handler chain for each dispatch. A legacy input_required
	// retry enters that same chain again, and needs a fresh decision.
	first := true
	return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		prechecked := first && r.Params.Task != nil
		first = false
		if !prechecked && !s.allowed(ctx, r) {
			return mcp.NewToolResultError(permissionDenied), nil
		}
		call := &authorizedCall{name: r.Params.Name, raw: string(r.Params.RawArguments), task: r.Params.Task != nil}
		return next(context.WithValue(ctx, authorizationKey{}, call), r)
	}
}

// Recheck the immutable input at the inner edge of user tool middleware.
// Both the raw JSON and SDK argument tree are exposed to handlers.
func checkAuthorizedCall(next mcpserver.ToolHandlerFunc) mcpserver.ToolHandlerFunc {
	return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		call, _ := ctx.Value(authorizationKey{}).(*authorizedCall)
		if call == nil || call.used.Swap(true) || call.name != r.Params.Name || call.task != (r.Params.Task != nil) || call.raw != string(r.Params.RawArguments) {
			return mcp.NewToolResultError(permissionDenied), nil
		}
		var original any
		if call.raw != "" {
			_ = json.Unmarshal(r.Params.RawArguments, &original)
		}
		if !reflect.DeepEqual(original, r.Params.Arguments) {
			return mcp.NewToolResultError(permissionDenied), nil
		}
		return next(ctx, r)
	}
}
