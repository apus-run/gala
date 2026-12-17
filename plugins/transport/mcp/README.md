# transport/mcp

将 `mark3labs/mcp-go` 服务适配为 Gala 传输服务，实现 `server.Server`、`server.Endpointer`、`server.Readier`、`io.Closer` 与 `http.Handler` 契约。

`Server` 内嵌 `*mcpserver.MCPServer`，可直接注册 MCP Tools、Resources 与 Prompts；支持 **SSE（默认）** 与 **Streamable HTTP** 两种 HTTP 传输模式，默认绑定回环地址并内置 `Origin` 校验、请求体大小/读超时限制与在途请求排空。

## 安装

```bash
go get github.com/apus-run/gala/plugins/transport/mcp
```

## 适用场景

- **将现有 Go 微服务暴露为 AI Agent 工具**：在 Gala 服务中内嵌 MCP Server，把数据库查询、工单操作、内部知识库检索等能力标准化暴露给 Claude Desktop、Cursor、IDE Agent 或自研 LLM 编排层。
- **与业务 API 同进程共存**：与 `transport/gin`、业务定时任务等一起挂载到 `gala.New(gala.WithServers(...))`，共享依赖注入、配置管理与优雅停机。
- **需要安全可控的远程 MCP 端点**：通过 `WithMiddleware` 接入鉴权/审计，通过 `WithAllowedOrigins` 防护浏览器 DNS Rebinding / 跨站攻击。

## 快速开始

```go
package main

import (
	"context"
	"fmt"

	mcplib "github.com/mark3labs/mcp-go/mcp"

	"github.com/apus-run/gala"
	galamcp "github.com/apus-run/gala/plugins/transport/mcp"
)

func main() {
	srv := galamcp.NewServer(
		"calc-mcp",
		"1.0.0",
		galamcp.WithAddress("127.0.0.1:8000"),
		galamcp.WithType(galamcp.ServerTypeHTTP), // 或使用默认 ServerTypeSSE
	)

	// 直接在内嵌的 *mcpserver.MCPServer 上注册工具
	addTool := mcplib.NewTool("add",
		mcplib.WithDescription("计算两数之和"),
		mcplib.WithNumber("a", mcplib.Required()),
		mcplib.WithNumber("b", mcplib.Required()),
	)
	srv.AddTool(addTool, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		a, _ := req.RequireFloat("a")
		b, _ := req.RequireFloat("b")
		return mcplib.NewToolResultText(fmt.Sprintf("%g", a+b)), nil
	})

	app := gala.New(gala.WithServers(srv))
	if err := app.Run(); err != nil {
		panic(err)
	}
}
```

## 核心能力与进阶用法

### 1. 两种 HTTP 传输模式

| 模式 | 选项 | 说明 |
|---|---|---|
| **SSE（默认）** | `WithType(mcp.ServerTypeSSE)` | 经典 MCP HTTP+SSE 传输，可通过 `WithSSEOptions(...)` 透传 `mcp-go` 的 `SSEOption` |
| **Streamable HTTP** | `WithType(mcp.ServerTypeHTTP)` | 新版单端点 Streamable HTTP 传输，可通过 `WithHTTPOptions(...)` 透传路径、TLS、会话等 `StreamableHTTPOption` |

> 注：本模块面向网络传输服务，不暴露 `mcp-go` 的本地 `stdio` 模式。

### 2. HTTP 中间件与浏览器 Origin 防护

```go
srv := galamcp.NewServer(
	"ops-mcp",
	"1.0.0",
	galamcp.WithAddress("0.0.0.0:8000"),
	galamcp.WithType(galamcp.ServerTypeHTTP),
	galamcp.WithAllowedOrigins("https://console.example.com"),
	galamcp.WithMiddleware(bearerAuthMiddleware),
)
```

- `WithMiddleware` 对独立监听和外部挂载（`ServeHTTP`）均生效，按传入顺序由外向内执行。
- 收到携带 `Origin` 请求头的浏览器请求时，若不在 `WithAllowedOrigins` 白名单内（或为 `"null"` / 空值 / 多值），自动返回 `403 Forbidden`；不带 `Origin` 的非浏览器客户端（CLI、桌面 Agent、服务端调用）默认放行。

### 3. 透传 `mcp-go` 原生能力

通过 `WithSrvOptions(...)` 可直接透传 `mcpserver.WithToolCapabilities(...)`、`mcpserver.WithRecovery()`、`mcpserver.WithHooks(...)` 等全部 `mcp-go` 服务端选项。

## 多业务场景与调用示例

### 场景 1：带租户校验与调用方身份透传的远程 Streamable HTTP MCP 服务

```go
type callerKey struct{}

func callerCheckMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller := r.Header.Get("X-Caller-ID")
		if caller == "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		// 校验通过后将调用方身份注入 context，供 MCP Tool 处理器读取
		ctx := context.WithValue(r.Context(), callerKey{}, caller)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

srv := galamcp.NewServer(
	"ticket-mcp",
	"1.0.0",
	galamcp.WithAddress("127.0.0.1:8000"),
	galamcp.WithType(galamcp.ServerTypeHTTP),
	galamcp.WithAllowedOrigins("https://studio.example.com"),
	galamcp.WithMiddleware(callerCheckMiddleware),
)

// Tool 处理器中读取中间件注入的调用方身份
srv.AddTool(
	mcplib.NewTool("get_my_tickets", mcplib.WithDescription("查询当前用户的待处理工单")),
	func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		caller, _ := ctx.Value(callerKey{}).(string)
		return mcplib.NewToolResultText("tickets for " + caller), nil
	},
)
```

### 场景 2：同时暴露只读 Resource 与运维 Prompt 模板

```go
// 暴露只读系统状态 Resource
srv.AddResource(
	mcplib.NewResource("gala://status/health", "Service Health", mcplib.WithMIMEType("application/json")),
	func(ctx context.Context, req mcplib.ReadResourceRequest) ([]mcplib.ResourceContents, error) {
		return []mcplib.ResourceContents{
			mcplib.TextResourceContents{
				URI:      req.Params.URI,
				MIMEType: "application/json",
				Text:     `{"status":"healthy"}`,
			},
		}, nil
	},
)

// 暴露标准化排障 Prompt
srv.AddPrompt(
	mcplib.NewPrompt("diagnose_order", mcplib.WithPromptDescription("排查异常订单的标准步骤")),
	func(ctx context.Context, req mcplib.GetPromptRequest) (*mcplib.GetPromptResult, error) {
		return mcplib.NewGetPromptResult("排查指南", []mcplib.PromptMessage{
			mcplib.NewPromptMessage(mcplib.RoleUser, mcplib.NewTextContent("请先查询订单状态，再核对支付流水。")),
		}), nil
	},
)
```

### 场景 3：客户端接入端点说明与 `httptest` 本地联调

- **Streamable HTTP 模式**（`WithType(galamcp.ServerTypeHTTP)`）：默认接入路径为 `/mcp`，可通过 `WithHTTPOptions(mcpserver.WithEndpointPath("/custom-mcp"))` 自定义路径。
- **SSE 模式**（默认 `WithType(galamcp.ServerTypeSSE)`）：默认事件流路径为 `/sse`，客户端建立 SSE 连接后按返回的消息端点发起 JSON-RPC 调用。
- **本地单测直连**：由于 `Server` 实现了 `http.Handler`，可直接传给 `httptest.NewServer(srv)` 进行端到端 MCP 客户端测试，无需手工管理端口。

## 配置项速查

> 以下选项均同时提供 `With*` 形式与简写别名（如 `WithAddress` / `Address`、`WithType` / `Type`）。

| 选项 | 默认值 | 说明 |
|---|---|---|
| `WithAddress(addr)` | `"127.0.0.1:8000"` | 监听地址（默认仅监听回环地址） |
| `WithEndpoint(ep)` | 自动推导 | 显式覆盖 `Endpoint()` 对外注册地址（通配地址默认映射为 `127.0.0.1`） |
| `WithType(t)` | `ServerTypeSSE` | 传输模式：`ServerTypeSSE` 或 `ServerTypeHTTP` |
| `WithMiddleware(m)` | 无 | 追加外层 HTTP 中间件（`func(http.Handler) http.Handler`） |
| `WithToolAuthorizer(fn)` | 无 | 按注册顺序校验工具和参数，忽略 nil，首次拒绝即停止 |
| `WithAllowedOrigins(origins...)` | 空（拒绝所有带 `Origin` 的浏览器请求） | 允许的浏览器 `Origin` 白名单（含协议与端口） |
| `WithSrvOptions(opts...)` | 无 | 透传底层 `mcp-go` 的 `mcpserver.ServerOption` |
| `WithSSEOptions(opts...)` | 无 | 透传 SSE 传输选项（仅 `ServerTypeSSE` 生效） |
| `WithHTTPOptions(opts...)` | 无 | 透传 Streamable HTTP 选项（仅 `ServerTypeHTTP` 生效） |
| `WithMaxRequestBytes(n)` | `1 MiB` | POST 请求体最大字节数，超限返回 413 |
| `WithRequestReadTimeout(d)` | `15s` | 请求读取超时 |
| `WithReadHeaderTimeout(d)` | `5s` | 请求头读取超时 |
| `WithIdleTimeout(d)` | `60s` | 空闲连接超时 |
| `WithMaxHeaderBytes(n)` | `1 MiB` | 最大请求头字节数 |

## API 与属性/方法速查

### `Server` 结构体、内嵌属性与常量

- `Server` 内嵌 `*mcpserver.MCPServer`（`github.com/mark3labs/mcp-go/server`）：可直接调用 `AddTool`、`AddTools`、`DeleteTools`、`AddResource`、`AddResourceTemplate`、`AddPrompt` 等全部 `mcp-go` 服务端方法。
- `ServerType` 常量：`ServerTypeSSE`（`"sse"`，默认）与 `ServerTypeHTTP`（`"http"`，Streamable HTTP）。
- `MiddlewareFunc`：`func(http.Handler) http.Handler`。

### `Server` 方法

| 方法签名 | 说明 |
|---|---|
| `NewServer(name, version string, opts ...ServerOption) *Server` | 创建 MCP 传输服务（默认监听 `127.0.0.1:8000`，默认 `ServerTypeSSE`） |
| `(*Server).Start(ctx context.Context) error` | 绑定监听器并启动 HTTP/HTTPS 服务，直到 `Stop` 被调用或发生错误 |
| `(*Server).Stop(ctx context.Context) error` | 拒绝新请求（503）、断开空闲 SSE 长流并在 `ctx` 预算内等待在途 Tool/Resource/Prompt 处理器排空 |
| `(*Server).Close() error` | 立即取消请求上下文、关闭底层 HTTP 服务、传输层会话清理器与预绑定监听器 |
| `(*Server).Health() bool` | 返回服务是否健康运行 |
| `(*Server).Ready() <-chan struct{}` | 返回监听器就绪信号通道 |
| `(*Server).Endpoint() (*url.URL, error)` | 返回对外地址（`WithEndpoint` 优先；通配地址自动映射为 `127.0.0.1`；启用 TLS 时协议为 `https`） |
| `(*Server).ServeHTTP(res http.ResponseWriter, req *http.Request)` | 完整 HTTP 处理入口（含停机保护、Origin 白名单校验、POST 请求体大小/超时限制与中间件链） |

## 工具调用鉴权

用 `WithMiddleware` 注入已验证身份，再通过 `WithToolAuthorizer` 校验调用者、工具名和资源。每个鉴权函数收到独立参数副本。参数缺省时收到空对象，数字为 `json.Number`。整数 ID 要用 `Int64()` 检查，并在处理器中用 `BindArguments` 绑定同名的 `int64` 字段。身份或必需字段缺失时应明确拒绝。

**启用鉴权的工具必须显式声明允许的字段名。** 建议用 `mcplib.WithInputSchema[Input]()` 从处理器绑定的同一个结构体生成输入声明，策略按其 JSON 标签精确取值。声明 `label` 后，单独提交 `Label` 也会被拒绝。没有声明字段的工具只接受缺省参数或空对象。未配置鉴权时保持 SDK 原有行为。

字段检查覆盖 `properties`、数组 `items` 和指向根级 `#/$defs/名称` 的本地引用。未知字段、大小写等价的冲突声明，以及无法确定字段名的动态对象都会被拒绝。字段检查不代替类型、必填项、取值范围和业务权限校验。

原生任务工具通过 Gala 的 `srv.AddTaskTool` 或 `srv.AddTaskTools` 注册，确保创建任务前能按同一声明校验参数。直接调用内嵌 SDK 的 `srv.MCPServer.AddTaskTool` 不会登记鉴权所需的字段，带参数的请求会被拒绝。会话内同名工具优先采用会话自己的声明。

同步调用被拒绝会返回 `IsError=true` 的工具结果。带 `task` 对象的请求在创建任务前鉴权，拒绝时返回 JSON-RPC `INVALID_REQUEST`。两条路径都仅向调用者返回 `permission denied`。旧协议补参重入会再次鉴权。若补参改变资源目标，业务层须对最终目标另行校验。

开启鉴权时，在构造服务时注册可信 SDK 钩子和中间件。前置钩子只观察工具调用，用户中间件不得替换身份、工具、参数或任务模式。不要运行时替换 Hooks 或再安装能绕开检查的处理器。应用自行装配追踪传播器。HTTP 停机等待在途鉴权和同步处理器，已创建的异步任务由 SDK 管理。

## 生产注意事项

- **默认安全边界**：默认监听 `127.0.0.1:8000`；对外暴露到公网或内网时，务必配合 `WithMiddleware` 做好鉴权，并按需配置 `WithAllowedOrigins` 与 CORS 响应头。
- **优雅停机与在途工具排空**：`Stop(ctx)` 会立即拒绝新请求（返回 503）、主动断开空闲 SSE 长流，并在 `ctx` 预算内等待已在执行的 Tool/Resource/Prompt 处理器完成，避免长时间工具调用被粗暴中断。
- **Streamable HTTP TLS**：若通过 `WithHTTPOptions` 配置证书与私钥文件，必须同时提供 cert 与 key，否则启动时将显式报错，`Endpoint()` 也会自动切换为 `https://`。
