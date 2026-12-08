// Package cookie demonstrates production-ready Cookie + stateless JWT
// authentication in Gin using components/token.JwtManager and ginx.Context:
// HttpOnly token cookie, readable XSRF-TOKEN double-submit protection on
// state-changing requests, optional "remember me" session-only cookies, and
// transparent fallback to Authorization: Bearer for API clients.
// Package cookie 演示基于 components/token.JwtManager 与 ginx.Context 的生产级
// Cookie + 无状态 JWT 认证：HttpOnly 令牌 Cookie、改状态请求的双提交 XSRF 防护、
// 可选“记住我”会话级 Cookie，以及对 API 客户端 Authorization: Bearer 的无缝兼容。
package cookie

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/apus-run/gala/components/ginx"
	"github.com/apus-run/gala/components/token"
)

type claimsKey struct{}

// UserClaims carries business identity inside the signed JWT.
// UserClaims 在签名 JWT 中携带业务身份信息。
type UserClaims struct {
	Username string `json:"username"`
	Role     string `json:"role"`
}

// LoginReq is the login request payload | LoginReq 是登录请求体.
type LoginReq struct {
	Username   string `json:"username" binding:"required"`
	Password   string `json:"password" binding:"required"`
	RememberMe bool   `json:"remember_me"`
}

// PrefReq updates a non-sensitive UI preference cookie | PrefReq 更新非敏感偏好 Cookie.
type PrefReq struct {
	Theme string `json:"theme" binding:"required,oneof=light dark"`
}

// New builds a Gin engine with Cookie + stateless JWT authentication.
// Pass secure=true in production (HTTPS); secure=false is only for local HTTP tests.
// New 构建带 Cookie + 无状态 JWT 认证的 Gin 引擎。
// 生产环境（HTTPS）请传 secure=true；secure=false 仅用于本地 HTTP 测试。
func New(secret string, secure bool) *gin.Engine {
	jm := token.NewJwtManager[UserClaims](
		token.WithSecretKey(secret),
		token.WithIssuer("gala/cookie-example"),
		token.WithExpiry(2*time.Hour),
		token.WithCookieSecure(secure),
		token.WithSameSite(http.SameSiteLaxMode),
	)

	r := gin.New()

	// Public login route: issues JWT and writes HttpOnly token cookie + XSRF-TOKEN cookie.
	// 公开登录路由：签发 JWT 并写入 HttpOnly 令牌 Cookie 与可读 XSRF-TOKEN Cookie。
	login := func(browser bool) gin.HandlerFunc {
		return ginx.B(func(ctx *ginx.Context, req LoginReq) (ginx.Result, error) {
			// Replace with real user password verification in production.
			// 生产环境请替换为真实用户密码校验（如 bcrypt/argon2）。
			if req.Password != "secret" {
				return ginx.Result{Code: http.StatusUnauthorized, Msg: "invalid credentials"}, ginx.ErrUnauthorized
			}

			ctx.Header("Cache-Control", "no-store")
			data := UserClaims{Username: req.Username, Role: "member"}
			if !browser {
				raw, err := jm.GenerateToken(req.Username, data)
				if err != nil {
					return ginx.Result{}, err
				}
				return ginx.Result{Code: ginx.CodeOK, Msg: "ok", Data: gin.H{"access_token": raw}}, nil
			}
			var opts []token.SetOption
			if !req.RememberMe {
				opts = append(opts, token.WithSessionCookie())
			}

			claims, _, err := jm.Set(ctx.Writer, req.Username, data, opts...)
			if err != nil {
				return ginx.Result{}, err
			}

			return ginx.Result{
				Code: ginx.CodeOK,
				Msg:  "ok",
				Data: gin.H{
					"user": claims.Data.Username,
					"role": claims.Data.Role,
				},
			}, nil
		})
	}
	r.POST("/login", login(true))
	r.POST("/api/login", login(false))

	// Protected routes: verifies Bearer header or HttpOnly cookie + XSRF double-submit.
	// 受保护路由组：校验 Bearer 请求头或 HttpOnly Cookie + 改状态 XSRF 双提交。
	authed := r.Group("/")
	authed.Use(ginx.Handle(func(ctx *ginx.Context) {
		claims, _, err := jm.Get(ctx.Request)
		if err != nil {
			status := http.StatusUnauthorized
			if errors.Is(err, token.ErrXSRFMismatch) {
				status = http.StatusForbidden
			}
			ctx.AbortWithStatusJSON(status, ginx.Result{
				Code: status,
				Msg:  http.StatusText(status),
				Data: nil,
			})
			return
		}
		ctx.WithContext(context.WithValue(ctx.GetContext(), claimsKey{}, claims))
		ctx.Next()
	}))

	// Safe GET: cookie-authenticated browser requests work without X-XSRF-TOKEN.
	// 安全 GET：浏览器带 Cookie 即可访问，无需 X-XSRF-TOKEN。
	authed.GET("/me", ginx.Handle(func(ctx *ginx.Context) {
		claims, _ := ctx.GetContext().Value(claimsKey{}).(*token.Claims[UserClaims])
		theme := ctx.Cookie("theme").StringOrDefault("light")
		ctx.Success(gin.H{
			"user":  claims.Data.Username,
			"role":  claims.Data.Role,
			"theme": theme,
		})
	}))

	// State-changing POST: cookie clients MUST echo X-XSRF-TOKEN; Bearer clients pass directly.
	// 改状态 POST：Cookie 客户端必须回传 X-XSRF-TOKEN；Bearer 客户端直接通过。
	authed.POST("/preferences", ginx.B(func(ctx *ginx.Context, req PrefReq) (ginx.Result, error) {
		http.SetCookie(ctx.Writer, &http.Cookie{
			Name:     "theme",
			Value:    req.Theme,
			Path:     "/",
			MaxAge:   int((30 * 24 * time.Hour).Seconds()),
			HttpOnly: false,
			Secure:   secure,
			SameSite: http.SameSiteLaxMode,
		})
		return ginx.Result{
			Code: ginx.CodeOK,
			Msg:  "ok",
			Data: gin.H{"theme": req.Theme},
		}, nil
	}))

	// Logout clears both the HttpOnly token cookie and the XSRF-TOKEN cookie.
	// 登出同时清除 HttpOnly 令牌 Cookie 与 XSRF-TOKEN Cookie。
	authed.POST("/logout", ginx.Handle(func(ctx *ginx.Context) {
		jm.Reset(ctx.Writer)
		ctx.Success()
	}))

	return r
}
