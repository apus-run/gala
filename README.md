# Gala

轻量级 Golang 多模块应用搭建脚手架（Go Workspace 架构，按需引入独立子模块，根模块保持零可选依赖）。

## 核心安全与扩展模块

| 模块 | 说明 |
| --- | --- |
| [`pkg/crypt`](pkg/crypt/README.md) | AES-256-GCM 字符串加密、密钥轮换、AAD 上下文绑定与 HKDF-SHA256 作用域子密钥派生 |
| [`pkg/ssrf`](pkg/ssrf/README.md) | 出站 HTTP 四层 SSRF 防护（请求预检、建连地址控制、重定向策略与限量读取） |
| [`plugins/transport/mcp`](plugins/transport/mcp/README.md) | MCP（SSE / Streamable HTTP）传输插件，支持 Origin 防护、工具级鉴权与优雅停机 |
| [`components/wasm`](components/wasm/README.md) | 基于 wazero 的 WASI Preview 1 JSON 沙箱，支持资源限额、编译缓存与可选受控联网 |
| [`components/webhooks`](components/webhooks/README.md) | Standard Webhooks 签名投递与验签，支持内存、SQLite、PostgreSQL 存储和 MQ、Redis 唤醒 |

## 发布

```bash
#先整理依赖并提交，保持工作区干净
make tidy 
git status

# 0. 日常
./scripts/release.sh v0.18.0 --dry-run # 预演检查标签列表
./scripts/release.sh v0.18.0 --yes # 正式打标并推送

# 查看帮助
./scripts/release.sh -h
./scripts/release.sh --help

# 1. 全仓预演 / 正式发布
./scripts/release.sh v0.18.0 --dry-run
./scripts/release.sh v0.18.0 -n
./scripts/release.sh v0.18.0                     # 交互确认
./scripts/release.sh v0.18.0 --yes               # 跳过确认
./scripts/release.sh v0.18.0 -y

# 2. 仅发布根模块
./scripts/release.sh v0.18.0 -m . --dry-run
./scripts/release.sh v0.18.0 -m . --yes

# 3. 单独发布某一个子模块（两种写法等价）
./scripts/release.sh v0.18.0 -m components/db --dry-run
./scripts/release.sh v0.18.0 --module=components/db --dry-run
./scripts/release.sh v0.18.0 -m components/db --yes

# 4. 同时发布多个指定模块
./scripts/release.sh v0.18.0 -m . -m components/db -m pkg/errcode --dry-run
./scripts/release.sh v0.18.0 -m components/db -m pkg/errcode --yes

# 5. 按子树批量发布（Go 风格 /... 后缀）
./scripts/release.sh v0.18.0 -m components/db/... --dry-run
./scripts/release.sh v0.18.0 -m components/db/... --yes
./scripts/release.sh v0.18.0 -m components/ginx/... --dry-run
./scripts/release.sh v0.18.0 -m ... --dry-run    # 等价全仓

# 6. 发布 v2+ 主版本模块（自动隔离 v0/v1 模块）
./scripts/release.sh v2.0.0 -m components/conf/v2 --dry-run
./scripts/release.sh v2.0.0 -m components/conf/v2 --yes
./scripts/release.sh v2.0.0-rc.3 -m components/conf/v2 --yes

# 7. 发布预发布版本（RC / Beta / Alpha）
./scripts/release.sh v0.18.1-rc.1 -m components/db --dry-run
./scripts/release.sh v0.18.1-rc.1 -m components/db --yes

# 8. 指定推送到非 origin 远端仓库（两种写法等价）
./scripts/release.sh v0.18.0 -r upstream --dry-run
./scripts/release.sh v0.18.0 --remote=upstream --yes
./scripts/release.sh v0.18.0 -m components/db --remote=upstream --yes

```

## 使用

```bash
go get github.com/apus-run/gala/components/db@v0.17.2
```

## 标签

- **根模块**: `v0.17.2`
- **子模块**: `components/db/v0.17.2`

---

[VERSIONING.md](VERSIONING.md)

