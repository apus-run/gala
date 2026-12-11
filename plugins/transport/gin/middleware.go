package gin

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/apus-run/gala/server/middleware"
)

type routePatternKey struct{}

// RoutePatternFromContext returns the matched Gin route template (e.g.
// "/users/:id") stored by the bridged middleware layer. An injected engine
// with pre-registered routes runs Gala middleware before route matching.
// RoutePatternFromContext 返回桥接中间件层写入的低基数 Gin 路由模板（如 "/users/:id"）。
func RoutePatternFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	pattern, ok := ctx.Value(routePatternKey{}).(string)
	if !ok || pattern == "" {
		return "", false
	}
	return pattern, true
}

// DefaultErrorEncoder writes a safe 500 Internal Server Error response without
// exposing internal error details.
// DefaultErrorEncoder 返回安全的 500 Internal Server Error 响应，不泄露内部错误细节。
func DefaultErrorEncoder(w http.ResponseWriter, _ *http.Request, _ error) {
	http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
}

func requestTimeoutMiddleware(timeout time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), timeout)
		defer cancel()
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

func requestTimeoutHandler(next http.Handler, timeout time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func bridgeHTTPMiddlewares(handler http.Handler, mws []middleware.Middleware, enc ErrorEncoder) http.Handler {
	chain := middleware.Chain(mws[0], mws[1:]...)
	if enc == nil {
		enc = DefaultErrorEncoder
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		invoked := false
		next := func(ctx context.Context, _ any) (any, error) {
			invoked = true
			handler.ServeHTTP(w, r.WithContext(ctx))
			return nil, nil
		}
		// Gin has already committed the response once its ServeHTTP returns.
		if _, err := chain(next)(r.Context(), r); err != nil && !invoked {
			enc(w, r, err)
		}
	})
}

func bridgeMiddlewares(mws []middleware.Middleware, enc ErrorEncoder) gin.HandlerFunc {
	chain := middleware.Chain(mws[0], mws[1:]...)
	if enc == nil {
		enc = DefaultErrorEncoder
	}
	return func(c *gin.Context) {
		ctx := c.Request.Context()
		if pattern := c.FullPath(); pattern != "" {
			ctx = context.WithValue(ctx, routePatternKey{}, pattern)
			c.Request = c.Request.WithContext(ctx)
		}

		invoked := false
		next := func(ctx context.Context, _ any) (any, error) {
			invoked = true
			c.Request = c.Request.WithContext(ctx)
			c.Next()
			return nil, nil
		}

		_, err := chain(next)(ctx, c.Request)
		if !invoked {
			c.Abort()
		}
		if err != nil {
			_ = c.Error(err)
			if !c.Writer.Written() {
				enc(c.Writer, c.Request, err)
			}
		}
	}
}
