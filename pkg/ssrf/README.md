# pkg/ssrf

纯标准库实现的出站 HTTP 访问控制包，针对 SSRF、DNS Rebinding、重定向绕过与超大响应体提供四层纵深防护。`Guard` 内部复用单个并发安全的连接池，可作为 Webhook、WASI 沙箱等出站组件的统一安全底座。

> 注意：应用层地址过滤是对网络层 Egress 控制（防火墙 / VPC / Service Mesh）的补充，不能替代基础设施级出口隔离。

## 安装

```bash
go get github.com/apus-run/gala/pkg/ssrf
```

## 快速开始

```go
guard, err := ssrf.New(
	ssrf.WithAllowedHosts("api.example.org", "*.hooks.example.org"),
	ssrf.WithMaxRedirects(0),
)
if err != nil {
	return err
}

client := guard.Client()
defer client.CloseIdleConnections()

resp, err := client.Get("https://api.example.org/v1/health")
if err != nil {
	return err
}
defer resp.Body.Close()

body, err := ssrf.ReadBody(resp.Body, 1<<20) // 最多读取 1 MiB
```

## 四层防护机制

1. **发送前请求预检（`CheckURL` / `RoundTrip`）**：仅允许绝对 HTTP(S) URL（默认仅 HTTPS）；拒绝用户信息、opaque URL、非 ASCII 主机名、非法标签/端口及与 URL 冲突的 `Request.Host` 覆盖；预检失败时主动关闭非空请求体且不触发拨号。
2. **建连时实际地址控制（`DialContext` / `CheckAddr`）**：显式禁用代理（`Proxy: nil`），仅允许 TCP 网络，在 `net.Dialer.Control` 中逐个校验解析出的真实候选 IP；自动 `Unmap()` IPv4 映射地址，拒绝无效地址、带 Zone 的 IPv6、非全局单播、私网（RFC 1918 / ULA）、CGNAT（`100.64.0.0/10`）及自定义禁止前缀。
3. **重定向跳数与每跳复检（`Client`）**：默认最多跟随 5 次重定向（`WithMaxRedirects(0)` 禁止跟随），每一跳均重新执行 `CheckURL`。
4. **响应体限量读取（`ReadBody`）**：默认上限 10 MiB（`maxBytes <= 0` 时启用），安全处理 `math.MaxInt64` 防溢出，超出上限立即返回 `nil, ErrResponseTooLarge`（调用方仍负责关闭 `resp.Body`）。

## 配置项与导出错误

| 选项 | 默认值 | 说明 |
| --- | --- | --- |
| `WithAllowedHosts(hosts...)` | 空（允许公网主机） | 限制精确主机或 `*.domain` 真子域（ASCII/punycode）；重复调用覆盖前值 |
| `WithAllowedSchemes(schemes...)` | `["https"]` | 允许 `http`、`https` 或两者；重复调用覆盖前值 |
| `WithAllowedPorts(ports...)` | 协议默认端口（443 / 80） | 指定允许的目标端口集合（1–65535）；重复调用覆盖前值 |
| `WithBlockedPrefixes(prefixes...)` | `100.64.0.0/10` | 在强制内网限制基础上追加禁止的 CIDR 前缀（拒绝 IPv4-mapped 前缀） |
| `WithMaxRedirects(n)` | `5` | `Client()` 最大重定向次数；`0` 禁止跟随，负数报错 |

可用 `errors.Is` 区分 `ErrSchemeNotAllowed`、`ErrHostNotAllowed`、`ErrPortNotAllowed`、`ErrIPBlocked`、`ErrTooManyRedirects` 与 `ErrResponseTooLarge`。
