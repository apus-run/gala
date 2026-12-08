package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/apus-run/gala/components/authn"
	"github.com/apus-run/gala/components/ginx"
)

func testAuthFunc(_ context.Context, r *http.Request) (*authn.SessionClaims, error) {
	token, ok := authn.TokenFromHeader(r)
	if !ok {
		return nil, authn.ErrMissingToken
	}
	if token == "storage-down" {
		return nil, errors.New("storage unavailable")
	}
	if token != "good" {
		return nil, authn.ErrTokenInvalid
	}
	return &authn.SessionClaims{}, nil
}

func TestBuilderWhitelist(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(NewBuilder(testAuthFunc).
		IgnorePaths("/login").
		IgnorePrefix("/public").
		Build())
	ok := func(c *gin.Context) { c.Status(http.StatusNoContent) }
	r.POST("/login", ok)
	r.GET("/admin/login-history", ok)
	r.GET("/public", ok)
	r.GET("/public/:name", ok)
	r.GET("/publicity", ok)

	tests := []struct {
		name string
		path string
		want int
	}{
		{name: "exact path", path: "/login", want: http.StatusNoContent},
		{name: "exact path does not match suffix", path: "/admin/login-history", want: http.StatusUnauthorized},
		{name: "prefix path itself", path: "/public", want: http.StatusNoContent},
		{name: "prefix child", path: "/public/a", want: http.StatusNoContent},
		{name: "prefix requires segment boundary", path: "/publicity", want: http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			method := http.MethodGet
			if tt.path == "/login" {
				method = http.MethodPost
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(method, tt.path, nil))
			if w.Code != tt.want {
				t.Fatalf("want %d for %s, got %d", tt.want, tt.path, w.Code)
			}
		})
	}
}

func TestBuilderAuthenticationAndIdentity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(NewBuilder(testAuthFunc).Build())
	r.GET("/profile", func(c *gin.Context) {
		claims, ok := authn.FromContext[*authn.SessionClaims](c.Request.Context())
		if !ok || claims == nil {
			c.Status(http.StatusInternalServerError)
			return
		}
		c.Status(http.StatusNoContent)
	})

	tests := []struct {
		name      string
		header    string
		want      int
		challenge string
		wantBody  string
	}{
		{name: "missing", want: http.StatusUnauthorized, challenge: "Bearer", wantBody: `{"code":401,"msg":"Unauthorized","data":null}`},
		{name: "invalid", header: "Bearer bad", want: http.StatusUnauthorized, challenge: `Bearer error="invalid_token"`, wantBody: `{"code":401,"msg":"Unauthorized","data":null}`},
		{name: "storage failure", header: "Bearer storage-down", want: http.StatusServiceUnavailable, wantBody: `{"code":503,"msg":"Service Unavailable","data":null}`},
		{name: "valid", header: "Bearer good", want: http.StatusNoContent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/profile", nil)
			if tt.header != "" {
				req.Header.Set("Authorization", tt.header)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != tt.want {
				t.Fatalf("want %d, got %d: %s", tt.want, w.Code, w.Body.String())
			}
			if got := w.Header().Get("WWW-Authenticate"); got != tt.challenge {
				t.Fatalf("want challenge %q, got %q", tt.challenge, got)
			}
			if tt.wantBody != "" && w.Body.String() != tt.wantBody {
				t.Fatalf("want body %s, got %s", tt.wantBody, w.Body.String())
			}
		})
	}
}

func TestBuilderEdgeCases(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("nil auth func returns 503", func(t *testing.T) {
		r := gin.New()
		r.Use(NewBuilder[*authn.SessionClaims](nil).Build())
		r.GET("/any", func(c *gin.Context) { c.Status(http.StatusNoContent) })

		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/any", nil))
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("want 503, got %d", w.Code)
		}
	})

	t.Run("empty whitelist entries, root prefix, and unmatched route", func(t *testing.T) {
		r := gin.New()
		r.Use(NewBuilder(testAuthFunc).
			IgnorePaths("", "/health").
			IgnorePrefix("", "///").
			Build())

		// Unmatched route has empty FullPath, so skipped falls back to URL.Path.
		// 未匹配路由的 FullPath 为空，skipped 回退到 URL.Path。
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))
		if w.Code != http.StatusNotFound {
			t.Fatalf("expected whitelisted unmatched path to reach 404, got %d", w.Code)
		}

		// Root prefix "/" exempts all paths.
		// 根前缀 "/" 豁免所有路径。
		r2 := gin.New()
		r2.Use(NewBuilder(testAuthFunc).IgnorePrefix("/").Build())
		r2.GET("/anything", func(c *gin.Context) { c.Status(http.StatusNoContent) })
		w2 := httptest.NewRecorder()
		r2.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/anything", nil))
		if w2.Code != http.StatusNoContent {
			t.Fatalf("want 204 for root prefix, got %d", w2.Code)
		}
	})

	t.Run("abortUnauthenticated falls back on unknown status text", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		abortUnauthenticated(&ginx.Context{Context: c}, 599)
		if w.Code != 599 {
			t.Fatalf("want 599, got %d", w.Code)
		}
		if got := w.Body.String(); got != `{"code":599,"msg":"Unauthorized","data":null}` {
			t.Fatalf("unexpected body: %s", got)
		}
	})
}
