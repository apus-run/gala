// Package session demonstrates a production-ready Cookie + Server-Side Session
// + JWT Access/Refresh Token architecture in Gin, combining components/ginx,
// components/ginx/middlewares/auth, and components/authn.SessionAuth.
//
// Highlights:
//   - Short-lived JWT access token + single-use rotating refresh token bound to
//     a server-side session generation (Redis / Postgres / MySQL in production).
//   - HttpOnly cookies + double-submit XSRF-TOKEN protection for browsers via
//     authn.CookieCarrier.
//   - Seamless Authorization: Bearer support for mobile/API clients on the same
//     routes without CSRF overhead.
//   - Immediate session revocation on logout and absolute session TTL caps.
//
// Package session 演示基于 components/ginx、middlewares/auth 与
// authn.SessionAuth 的生产级 Cookie + 服务端 Session + JWT 双令牌轮换架构：
//   - 短寿命 Access JWT + 一次性轮换 Refresh JWT，绑定服务端会话代次（生产接 Redis/DB）。
//   - 浏览器侧通过 authn.CookieCarrier 下发 HttpOnly Cookie 与双提交 XSRF 防护。
//   - 同一套路由无缝兼容移动端/API 客户端的 Authorization: Bearer（免 CSRF）。
//   - 支持登出立即全端吊销与绝对会话上限（WithAbsoluteTTL）。
package session

import (
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/apus-run/gala/components/authn"
	"github.com/apus-run/gala/components/authn/store"
	"github.com/apus-run/gala/components/ginx"
	"github.com/apus-run/gala/components/ginx/middlewares/auth"
	"github.com/apus-run/gala/components/token"
)

// LoginReq is the login request body | LoginReq 是登录请求体.
type LoginReq struct {
	Username string `json:"username" binding:"required"`
	Password string `json:"password" binding:"required"`
}

// CreateOrderReq demonstrates a state-changing endpoint protected by CSRF + SessionAuth.
// CreateOrderReq 演示受 CSRF 与 SessionAuth 双重保护的改状态接口请求体。
type CreateOrderReq struct {
	Item string `json:"item" binding:"required"`
}

// Config configures the session + cookie + JWT example engine.
// Config 配置 Session + Cookie + JWT 示例引擎。
type Config struct {
	// Store backs live session generations (use store/redis, store/postgres, or store/mysql in production).
	// Store 保存活跃会话代次（生产环境请传 store/redis、store/postgres 或 store/mysql）。
	Store store.SessionStorer
	// Secret signs JWT access and refresh tokens (use >= 32 bytes from env/KMS in production).
	// Secret 用于签名 JWT 访问与刷新令牌（生产环境请从环境变量或 KMS 注入 >= 32 字节密钥）。
	Secret string
	// Secure enables the Secure cookie attribute (always true in production HTTPS).
	// Secure 开启 Cookie 的 Secure 属性（生产 HTTPS 必须为 true）。
	Secure bool
	// AccessTTL defaults to 15m; RefreshTTL defaults to 7d; AbsoluteTTL defaults to 30d.
	AccessTTL   time.Duration
	RefreshTTL  time.Duration
	AbsoluteTTL time.Duration
}

// New builds a production-ready Gin engine combining Cookie, Session, and JWT tokens.
// New 构建结合 Cookie、Session 与 JWT 令牌的生产级 Gin 引擎。
func New(cfg Config) (*gin.Engine, error) {
	accessTTL := cfg.AccessTTL
	if accessTTL <= 0 {
		accessTTL = authn.AccessTokenTTL
	}
	refreshTTL := cfg.RefreshTTL
	if refreshTTL <= 0 {
		refreshTTL = authn.RefreshTokenTTL
	}
	absoluteTTL := cfg.AbsoluteTTL
	if absoluteTTL <= 0 {
		absoluteTTL = 30 * 24 * time.Hour
	}

	sa, err := authn.NewSessionAuth(cfg.Store,
		authn.WithJWTOptions(
			token.WithSecretKey(cfg.Secret),
			token.WithIssuer("gala/session-example"),
		),
		authn.WithSessionTTL(accessTTL, refreshTTL),
		authn.WithAbsoluteTTL(absoluteTTL),
	)
	if err != nil {
		return nil, err
	}

	// CookieCarrier writes HttpOnly access_token + refresh_token cookies and a
	// readable XSRF-TOKEN cookie rotated on every login, refresh, and logout.
	// CookieCarrier 写入 HttpOnly 的 access_token / refresh_token Cookie，
	// 以及在每次登录、刷新、登出时自动轮换的可读 XSRF-TOKEN Cookie。
	carrier := &authn.CookieCarrier{
		Secure:   cfg.Secure,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(refreshTTL.Seconds()),
	}

	// Header takes precedence over cookie; a bad Authorization header fails
	// immediately and never falls back to an ambient browser cookie.
	// Protect enforces constant-time double-submit CSRF on cookie-authenticated
	// state-changing requests while leaving pure Bearer API calls unaffected.
	// 请求头优先于 Cookie；非法 Authorization 头立即失败，绝不回退到浏览器 Cookie。
	// Protect 对 Cookie 认证的改状态请求强制做常数时间双提交 CSRF 校验，纯 Bearer 调用不受影响。
	authFn := carrier.Protect(sa.AuthFunc(authn.TokenFromHeader, carrier.AccessSource()))

	r := gin.New()
	r.Use(auth.NewBuilder(authFn).
		IgnorePaths("/login", "/refresh", "/api/login", "/api/refresh").
		Build())

	// Browser routes deliver credentials in HttpOnly cookies. API routes require
	// credentials in the request body or Authorization header and return JSON.
	login := func(browser bool) gin.HandlerFunc {
		return ginx.B(func(ctx *ginx.Context, req LoginReq) (ginx.Result, error) {
			if req.Password != "secret" {
				return ginx.Result{Code: http.StatusUnauthorized, Msg: "invalid credentials"}, ginx.ErrUnauthorized
			}
			pair, err := sa.Issue(ctx.GetContext(), req.Username)
			if err != nil {
				return ginx.Result{}, err
			}
			ctx.Header("Cache-Control", "no-store")
			if browser {
				carrier.Inject(ctx.Writer, pair)
				return ginx.Result{Code: ginx.CodeOK, Msg: "ok"}, nil
			}
			return ginx.Result{Code: ginx.CodeOK, Msg: "ok", Data: pair}, nil
		})
	}
	refresh := func(browser bool, source authn.TokenSource) gin.HandlerFunc {
		return ginx.Handle(func(ctx *ginx.Context) {
			if browser {
				if err := carrier.VerifyCSRF(ctx.Request); err != nil {
					ctx.JSON(http.StatusForbidden, ginx.Result{Code: http.StatusForbidden, Msg: http.StatusText(http.StatusForbidden)})
					return
				}
			}
			raw, ok := source(ctx.Request)
			if !ok {
				ctx.JSON(http.StatusUnauthorized, ginx.Result{Code: http.StatusUnauthorized, Msg: http.StatusText(http.StatusUnauthorized)})
				return
			}
			pair, err := sa.Refresh(ctx.GetContext(), raw)
			if err != nil {
				code, _ := authn.StatusOf(err)
				if browser && errors.Is(err, authn.ErrSessionInvalid) {
					carrier.Clear(ctx.Writer)
				}
				ctx.JSON(code, ginx.Result{Code: code, Msg: http.StatusText(code)})
				return
			}
			ctx.Header("Cache-Control", "no-store")
			if browser {
				carrier.Inject(ctx.Writer, pair)
				ctx.Success()
				return
			}
			ctx.Success(pair)
		})
	}
	r.POST("/login", login(true))
	r.POST("/refresh", refresh(true, carrier.RefreshSource()))
	r.POST("/api/login", login(false))
	r.POST("/api/refresh", refresh(false, authn.TokenFromHeader))

	// 3. Protected GET: reads verified SessionClaims from request context.
	// 3. 受保护 GET：从请求上下文读取已校验的 SessionClaims。
	r.GET("/me", ginx.Handle(func(ctx *ginx.Context) {
		claims, ok := authn.FromContext[*authn.SessionClaims](ctx.GetContext())
		if !ok {
			ctx.JSON(http.StatusUnauthorized, ginx.Result{
				Code: http.StatusUnauthorized,
				Msg:  http.StatusText(http.StatusUnauthorized),
				Data: nil,
			})
			return
		}
		ctx.Success(gin.H{
			"user":       claims.Subject,
			"session_id": claims.SessionID,
			"generation": claims.Generation,
			"login_at":   claims.LoginAt,
		})
	}))

	// 4. Protected state-changing POST: guarded by SessionAuth + CSRF.
	// 4. 受保护改状态 POST：同时经过 SessionAuth 代次校验与 CSRF 双提交校验。
	r.POST("/orders", ginx.B(func(ctx *ginx.Context, req CreateOrderReq) (ginx.Result, error) {
		claims, _ := authn.FromContext[*authn.SessionClaims](ctx.GetContext())
		return ginx.Result{
			Code: ginx.CodeOK,
			Msg:  "created",
			Data: gin.H{
				"owner":      claims.Subject,
				"session_id": claims.SessionID,
				"item":       req.Item,
			},
		}, nil
	}))

	// 5. Logout: revokes the entire server-side session immediately and clears
	// all auth/XSRF cookies. Both access and refresh tokens become invalid at once.
	// 5. 登出：立即吊销整条服务端会话并清除全部认证/XSRF Cookie，旧 access/refresh 同步失效。
	r.POST("/logout", ginx.Handle(func(ctx *ginx.Context) {
		raw, ok := authn.TokenFromHeader(ctx.Request)
		if !ok {
			raw, ok = carrier.AccessSource()(ctx.Request)
		}
		if ok {
			if err := sa.Logout(ctx.GetContext(), raw); err != nil {
				code, _ := authn.StatusOf(err)
				ctx.JSON(code, ginx.Result{
					Code: code,
					Msg:  http.StatusText(code),
					Data: nil,
				})
				return
			}
		}
		carrier.Clear(ctx.Writer)
		ctx.Success()
	}))

	return r, nil
}
