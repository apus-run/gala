# Cookie + 无状态 JWT 认证示例

本示例演示如何在 Gin 中结合 `components/ginx` 与 `components/token.JwtManager[T]` 落地生产级 **Cookie + 无状态 JWT** 认证方案，同时兼容浏览器（Cookie + XSRF 双提交）与 API 客户端（`Authorization: Bearer`）。

## 适用场景与边界

*   **适用：** 希望免查会话存储、追求低延迟的 Web/API 服务，且能接受令牌在过期前不可主动吊销（或令牌有效期较短）。
*   **不适用：** 需要“立即踢人下线 / 强制单点登出 / Refresh Token 轮换”的业务——请使用 [examples/session](../session)（Cookie + 服务端 Session + JWT 双令牌）。

## 安全机制

1.  **HttpOnly 令牌 Cookie：** `jm.Set(...)` 自动将 JWT 写入 `HttpOnly` Cookie，阻止前端脚本读取（防 XSS 窃取）。
2.  **Double-Submit XSRF 防护：** 登录时同步写入可读的 `XSRF-TOKEN` Cookie；浏览器发起 `POST`/`PUT`/`DELETE` 等改状态请求时，前端需读取该 Cookie 并回填到 `X-XSRF-TOKEN` 请求头，`jm.Get(r)` 校验不通过返回 `403 Forbidden`。
3.  **记住我（Session Cookie vs 持久化 Cookie）：** `remember_me: false` 时传入 `token.WithSessionCookie()`，不设 `Max-Age`，关闭浏览器即失效。
4.  **Bearer 客户端免 CSRF：** 当请求携带 `Authorization: Bearer <token>` 时，优先级高于 Cookie 且无需 `X-XSRF-TOKEN`。
5.  **生产环境 HTTPS：** 调用 `cookie.New(secret, true)` 开启 `Secure: true` 与 `SameSite=Lax`。

## 路由一览

| 方法与路径 | 认证要求 | 说明 |
| :--- | :--- | :--- |
| `POST /login` | 公开 | 校验用户名密码，下发 `HttpOnly` JWT Cookie、`XSRF-TOKEN` Cookie，响应体返回用户信息 |
| `POST /api/login` | 用户名密码 | 为 Bearer 客户端返回 JSON `access_token` |
| `GET /me` | Cookie 或 Bearer | 返回当前用户信息，并演示 `ctx.Cookie("theme")` 读取非敏感偏好 Cookie |
| `POST /preferences` | Cookie+XSRF 或 Bearer | 更新 `theme` 偏好 Cookie（验证跨站无 `X-XSRF-TOKEN` 返回 `403`） |
| `POST /logout` | Cookie+XSRF 或 Bearer | 调用 `jm.Reset(w)` 清除 JWT 与 XSRF Cookie |

## 调用示例

```bash
# 1. 登录并保存 Cookie
curl -i -c cookies.txt -X POST http://localhost:8080/login \
  -H "Content-Type: application/json" \
  -d '{"username":"alice","password":"secret","remember_me":true}'

# 2. 安全 GET 直接带 Cookie 访问
curl -b cookies.txt http://localhost:8080/me

# 3. 改状态 POST 需从 cookies.txt 取出 XSRF-TOKEN 回填到 X-XSRF-TOKEN
XSRF=$(awk '$6=="XSRF-TOKEN" {print $7}' cookies.txt)
curl -b cookies.txt -c cookies.txt -X POST http://localhost:8080/preferences \
  -H "Content-Type: application/json" \
  -H "X-XSRF-TOKEN: ${XSRF}" \
  -d '{"theme":"dark"}'

# 4. 登出清除 Cookie
curl -b cookies.txt -c cookies.txt -X POST http://localhost:8080/logout \
  -H "X-XSRF-TOKEN: ${XSRF}"
```
