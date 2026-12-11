# transport/ws

基于 `gorilla/websocket` 的协议中立 WebSocket 传输服务，实现 `server.Server`、`server.Endpointer`、`server.Readier`、`io.Closer` 与 `http.Handler` 契约。

每个升级后的连接由独立的 `Session` 托管，内置单写者读/写泵、帧大小限制（含解压后校验）、心跳保活、会话表管理、非阻塞广播与无竞态优雅停机；`Endpoint()` 会自动将协议头规范为 `ws://` 或 `wss://`。

## 安装

```bash
go get github.com/apus-run/gala/plugins/transport/ws
```

## 适用场景

- **全双工实时通信**：即时通讯（IM）、在线协作编辑、多人房间/游戏状态同步。
- **双向控制通道**：设备/Agent 长连接指令下发与心跳上报、实时语音/二进制流传输。
- **低延迟高频交互**：客户端与服务端需要双向持续收发文本或二进制帧的场景。若只需服务端单向推送，优先使用更轻量的 `plugins/transport/sse`。

## 快速开始

```go
package main

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/apus-run/gala"
	galaws "github.com/apus-run/gala/plugins/transport/ws"
)

func main() {
	srv := galaws.NewServer(
		galaws.WithAddress("127.0.0.1:8080"),
		galaws.WithPath("/ws"),
		galaws.WithPingInterval(30*time.Second),
		galaws.WithSessionReadTimeout(75*time.Second),
		galaws.WithMaxSessions(10000),
		galaws.WithCheckOrigin(func(r *http.Request) bool { return true }), // 生产环境请校验白名单 Origin
		galaws.WithOnConnect(func(s *galaws.Session) error {
			slog.Info("connected", "session_id", s.ID())
			return s.Send(s.Context(), galaws.TextMessage, []byte("welcome"))
		}),
		galaws.WithOnMessage(func(s *galaws.Session, msgType int, data []byte) error {
			return s.Send(s.Context(), msgType, data) // Echo
		}),
		galaws.WithOnDisconnect(func(s *galaws.Session, err error) {
			slog.Info("disconnected", "session_id", s.ID(), "err", err)
		}),
	)

	app := gala.New(gala.WithServers(srv))
	if err := app.Run(); err != nil {
		panic(err)
	}
}
```

## 核心能力与进阶用法

### 1. 会话管理与点对点/广播发送

- **自定义会话 ID**：通过 `WithSessionIDGenerator(fn)` 将连接与业务 ID（如 `userID`、`deviceID`）绑定；若同 ID 已有旧会话，新连接会自动以 `CloseGoingAway` 顶掉旧连接。
- **查询与遍历**：`srv.Session(id)`、`srv.SessionCount()`、`srv.RangeSessions(fn)`。
- **发送方式**：
  - `srv.Send(ctx, id, msgType, data)` / `sess.Send(ctx, msgType, data)`：阻塞等待入队，响应 `ctx` 取消与会话关闭。
  - `srv.TrySend(id, msgType, data)` / `sess.TrySend(msgType, data)`：非阻塞入队，队列满返回 `ErrSendBufferFull`。
  - `srv.Broadcast(msgType, data)`：只克隆一次载荷并在各写泵间只读共享，非阻塞跳过慢消费者，返回成功入队的会话数。

### 2. 升级前鉴权与元数据透传

使用 `WithFilters` 在 WebSocket 握手升级前完成 JWT/Cookie 鉴权或限流；握手请求的 `server.RequestMetadata` 与外层 Filter 写入的 `context.Value` 会自动透传至 `sess.Context()`（并与 HTTP handler 结束时的取消信号解耦，直到会话关闭才取消）。

```go
srv := galaws.NewServer(
	galaws.WithFilters(authFilter),
	galaws.WithOnConnect(func(s *galaws.Session) error {
		// 可通过 s.Request() 只读访问握手时的 Header / Query / RemoteAddr
		// 通过 s.Context() 访问 RequestMetadata 与 Filter 注入的上下文值
		return nil
	}),
)
```

### 3. 生命周期回调语义

- `OnConnect` 返回非 nil 错误时，连接立即以 `CloseNormalClosure` 关闭，不会进入读泵。`OnConnect` 执行期间可通过 `s.Send` 发送欢迎消息，但直到回调成功后该会话才会对 `Session` / `Broadcast` 可见。
- `OnMessage` 返回非 nil 错误时自动关闭会话，并作为原因传给 `OnDisconnect`。
- `OnDisconnect` 保证每条成功建立的会话最多触发一次。所有用户回调均内置 `panic` 恢复与堆栈日志记录。

## 多业务场景与调用示例

### 场景 1：单点登录 / 设备长连接指令下发（同 ID 自动顶号）

```go
srv := galaws.NewServer(
	galaws.WithAddress(":8080"),
	galaws.WithPath("/ws/device"),
	galaws.WithPingInterval(25*time.Second),
	galaws.WithSessionReadTimeout(60*time.Second),
	// 用业务 device_id 作为 Session ID：同一设备重连时自动以 CloseGoingAway 关闭旧会话
	galaws.WithSessionIDGenerator(func(r *http.Request) string {
		return r.URL.Query().Get("device_id")
	}),
	galaws.WithOnMessage(func(s *galaws.Session, msgType int, data []byte) error {
		slog.Info("device telemetry", "device_id", s.ID(), "bytes", len(data))
		return nil
	}),
)

// 业务侧按 deviceID 定向下发控制指令
func pushCommand(ctx context.Context, srv *galaws.Server, deviceID string, cmd []byte) error {
	if err := srv.Send(ctx, deviceID, galaws.TextMessage, cmd); errors.Is(err, galaws.ErrSessionNotFound) {
		return fmt.Errorf("device %s offline", deviceID)
	} else {
		return err
	}
}
```

### 场景 2：房间聊天室（自定义房间路由 + 非阻塞广播）

```go
type RoomHub struct {
	mu    sync.RWMutex
	rooms map[string]map[string]struct{} // roomID -> set of sessionID
}

func (h *RoomHub) BroadcastRoom(srv *galaws.Server, roomID string, payload []byte) {
	h.mu.RLock()
	members := slices.Collect(maps.Keys(h.rooms[roomID]))
	h.mu.RUnlock()

	for _, sid := range members {
		// 非阻塞投递：慢客户端返回 ErrSendBufferFull 时跳过，不阻塞同房间其他人
		if err := srv.TrySend(sid, galaws.TextMessage, payload); errors.Is(err, galaws.ErrSendBufferFull) {
			slog.Warn("drop message for slow session", "session_id", sid, "room_id", roomID)
		}
	}
}
```

### 场景 3：Go 客户端调用示例（`gorilla/websocket`）

```go
conn, _, err := websocket.DefaultDialer.Dial("ws://127.0.0.1:8080/ws/device?device_id=dev-01", nil)
if err != nil {
	panic(err)
}
defer conn.Close()

_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"action":"ping"}`))
_, reply, err := conn.ReadMessage()
fmt.Printf("recv: %s (err=%v)\n", reply, err)
```

## 配置项速查

| 选项 | 默认值 | 说明 |
|---|---|---|
| `WithAddress(addr)` | `":0"` | 监听地址（另支持 `WithNetwork` / `WithListener` / `WithTLSConfig` / `WithEndpoint`） |
| `WithPath(path)` | `"/ws"` | WebSocket 升级路由路径 |
| `WithFilters(filters...)` | 无 | 升级前执行的外层 HTTP Filter |
| `WithCheckOrigin(fn)` | gorilla 默认同源策略 | 升级时的 `Origin` 校验回调 |
| `WithSubprotocols(protos...)` | 无 | 支持的 WebSocket 子协议列表 |
| `WithUpgrader(u)` | 默认 Upgrader | 自定义底层 `*websocket.Upgrader`（浅拷贝） |
| `WithHandshakeTimeout(d)` | `10s` | WebSocket 握手超时 |
| `WithEnableCompression(b)` | `false` | 启用 `permessage-deflate` 压缩 |
| `WithReadLimit(bytes)` | `1 MiB` | 单条入站消息最大字节数（同时限制解压后大小），`<= 0` 不限制 |
| `WithSessionReadTimeout(d)` | `0`（关闭） | 会话空闲读超时；每次收到数据帧、Ping 或 Pong 自动续期 |
| `WithWriteWait(d)` | `10s` | 写泵单次写帧/控制帧超时 |
| `WithPingInterval(d)` | `0`（关闭） | 服务端主动发送 Ping 心跳的周期 |
| `WithSendBufferSize(n)` | `256` | 单会话出站缓冲队列容量 |
| `WithMaxSessions(n)` | `0`（不限制） | 最大活跃连接数，超限时新升级返回 503 |
| `WithSessionIDGenerator(fn)` | 16 字节随机 hex | 自定义会话 ID 生成器 |
| `WithOnConnect` / `WithOnMessage` / `WithOnDisconnect` / `WithOnError` | `nil` | 会话生命周期与升级错误回调 |

## API 与属性/方法速查

### 常量、回调类型与哨兵错误

| 符号 | 说明 |
|---|---|
| `TextMessage` / `BinaryMessage` | 透传自 `gorilla/websocket` 的文本/二进制帧类型常量 |
| `FilterFunc` (`func(http.Handler) http.Handler`) | 升级前外层 HTTP Filter |
| `ConnectHandler` (`func(s *Session) error`) | 会话建立回调；返回非 nil 错误立即关闭连接，回调成功后会话才对查询与广播可见 |
| `MessageHandler` (`func(s *Session, msgType int, data []byte) error`) | 入站帧处理回调；返回非 nil 错误自动关闭会话 |
| `DisconnectHandler` (`func(s *Session, err error)`) | 会话断开回调（每条成功建立的会话最多触发一次） |
| `ErrorHandler` (`func(err error)`) | 非致命传输错误回调（如升级失败） |
| `SessionIDGenerator` (`func(r *http.Request) string`) | 自定义会话 ID 生成器 |
| `ErrSessionClosed` / `ErrSessionNotFound` / `ErrSendBufferFull` | 哨兵错误：会话已关闭 / 会话不存在 / 非阻塞写队列已满 |

### `Server` 方法

| 方法签名 | 说明 |
|---|---|
| `NewServer(opts ...ServerOption) *Server` | 构造 WebSocket 传输服务 |
| `(*Server).Start(ctx context.Context) error` | 启动监听并阻塞 |
| `(*Server).Stop(ctx context.Context) error` | 拒绝新升级（503）、关闭 HTTP 服务、向全部会话发送 `CloseGoingAway` 并在 `ctx` 预算内等待读写泵排空 |
| `(*Server).Close() error` | 立即释放 HTTP 服务与所有活跃会话，不等待读写泵退出 |
| `(*Server).Health() bool` / `Ready() <-chan struct{}` | 健康状态与就绪通道 |
| `(*Server).Endpoint() (*url.URL, error)` | 返回对外地址，自动将 `http`/`https` 规范为 `ws`/`wss` |
| `(*Server).ServeHTTP(w, r)` / `HTTPServer() *http.Server` | 完整请求链路入口与底层 `*http.Server` 访问 |
| `(*Server).Session(id string) (*Session, bool)` | 按 ID 查询已就绪的活跃会话 |
| `(*Server).SessionCount() int` | 返回当前活跃会话总数 |
| `(*Server).RangeSessions(fn func(*Session) bool)` | 遍历活跃会话快照，`fn` 返回 `false` 提前结束 |
| `(*Server).Send(ctx context.Context, id string, msgType int, data []byte) error` | 向指定会话阻塞发送消息（响应 `ctx` 取消与会话关闭） |
| `(*Server).TrySend(id string, msgType int, data []byte) error` | 向指定会话非阻塞发送，队列满返回 `ErrSendBufferFull` |
| `(*Server).Broadcast(msgType int, data []byte) int` | 仅克隆一次载荷并向所有活跃会话非阻塞广播，返回成功入队数 |

### `Session` 方法

| 方法签名 | 说明 |
|---|---|
| `(*Session).ID() string` | 返回当前会话唯一标识 |
| `(*Session).Context() context.Context` | 返回携带握手期 `RequestMetadata` 与 Filter 值的会话上下文（会话关闭时自动取消） |
| `(*Session).Request() *http.Request` | 只读访问升级时的原始 HTTP 请求（Header、Query、RemoteAddr 等） |
| `(*Session).Send(ctx context.Context, msgType int, data []byte) error` | 防御性拷贝 `data` 后阻塞入队发送 |
| `(*Session).TrySend(msgType int, data []byte) error` | 非阻塞入队发送，满时返回 `ErrSendBufferFull` |
| `(*Session).Close() error` | 幂等关闭会话并尽力发送 `CloseNormalClosure` 控制帧 |

## 生产注意事项

- **心跳与读超时搭配**：建议同时开启 `WithPingInterval(30s)` 与 `WithSessionReadTimeout(75s)`（读超时设为心跳周期的 2~2.5 倍），及时清理半开僵尸连接。
- **压缩与内存防护**：若开启 `WithEnableCompression(true)`，务必保持合理的 `WithReadLimit`（默认 1 MiB）；本模块会在解压后再次限流，防止压缩炸弹耗尽内存。
- **跨站安全**：不要在生产环境无条件返回 `CheckOrigin = true`，请显式校验受信任的域名白名单。
- **优雅停机**：`Stop(ctx)` 会拒绝新升级（返回 503），向所有活跃会话发送 `CloseGoingAway` 关闭帧，并在 `ctx` 预算内等待全部读写泵 goroutine 排空退出。
