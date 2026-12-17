# WASI JSON 执行器

用 Go 1.27 编译带 `_start` 的 WASI Preview 1 命令。例如在本模块目录运行以下命令，生成测试用的回显程序。

```sh
GOOS=wasip1 GOARCH=wasm go build -o /tmp/gala-echo.wasm ./testdata/command
```

宿主读取字节码后复用一个 Runtime，关闭时显式等待清理。

```go
runtime, err := wasm.New(ctx, wasm.Config{})
if err != nil {
    return err
}
defer runtime.Close(context.Background())
out, err := runtime.Run(ctx, code, json.RawMessage(`{"order":42}`))
```

`Run` 的 stdin 和 stdout 各包含一个 JSON 值。输入必须是有效 UTF-8，输出禁止重复键和多余值。每次调用都创建匿名实例，默认不挂载宿主文件系统，不传环境变量或网络权限。stdout 默认限制 1 MiB，stderr 单独限制 64 KiB 并丢弃内容。每实例线性内存默认上限 64 MiB，默认执行期限 10 秒。调用方还应按部署资源限制上传的字节码大小和并发调用数。

缓存默认最多容纳 32 份不同的编译产物。缓存未命中时先复制字节码，再开始共享编译。调用期间请勿修改输入，调用返回后即可复用缓冲区。单次调用取消只退出自身等待。编译协程捕获到可恢复的 panic 后会清理失败条目、唤醒等待者并返回 `ErrModule`，后续调用可重试。全部条目正在使用时，新代码等待空位或上下文取消。关闭开始后拒绝新调用，取消在途执行并回收资源。若 `Close(ctx)` 等待超时，可再次调用等待同一轮清理。

## 受控联网

只有创建时设置非空 `FetchHosts`，并在调用时选择 `RunWithFetch`，才会启用扩展。`Run` 始终离线。该协议使用逐行 JSON，每帧结尾写换行并刷新。以下示例按顺序展示一次完整交换。

| 方向 | 帧 |
| --- | --- |
| 宿主向 stdin 写入 | `{"type":"input","value":"fetch"}` |
| 程序向 stdout 写入 | `{"type":"host_fetch","url":"https://one.test/data"}` |
| 宿主向 stdin 写入 | `{"type":"fetch_result","status":200,"body":"b2s="}` |
| 程序向 stdout 写入 | `{"type":"result","value":"ok"}` |

响应正文使用标准 Base64。程序必须先读完响应再发送下一帧。宿主只发 HTTPS GET，不转发凭据，不跟随重定向。收到 HTTP 101 协议升级响应时立即关闭连接并返回 `ErrFetch`。单次执行最多 8 次请求，每次响应正文最多 1 MiB，累计最多 4 MiB。配额按正文的实际字节数统计。超限、协议错误、网络失败均终止本次调用。

可用 `errors.Is` 区分 [错误类型](runtime.go) 及上下文取消、超时。参考 [集成测试](integration/runtime_test.go) 将相同的程序接入 `workflows.Step` 或 MCP 工具。集成示例中的模拟身份头仅用于本地测试。
