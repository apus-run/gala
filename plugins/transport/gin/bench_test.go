package gin_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	galagin "github.com/apus-run/gala/plugins/transport/gin"
	"github.com/apus-run/gala/server/middleware"
)

type discardResponseWriter struct {
	header http.Header
	status int
}

func (w *discardResponseWriter) Header() http.Header         { return w.header }
func (w *discardResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *discardResponseWriter) WriteHeader(code int)        { w.status = code }

func BenchmarkServeHTTP_Plain(b *testing.B) {
	srv := galagin.NewServer()
	srv.GET("/health", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	w := &discardResponseWriter{header: make(http.Header)}
	b.ReportAllocs()
	for b.Loop() {
		w.status = 0
		srv.ServeHTTP(w, req)
	}
}

func BenchmarkServeHTTP_WithMiddlewareAndMetadata(b *testing.B) {
	noopMW := func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			return next(ctx, req)
		}
	}
	noopFilter := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r)
		})
	}

	srv := galagin.NewServer(
		galagin.WithFilters(noopFilter),
		galagin.WithMiddlewares(noopMW, noopMW),
	)
	srv.GET("/users/:id", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/users/42", nil)
	req.Header.Set("X-App-Trace-Id", "trace-123")
	req.Header.Set("X-App-User-Id", "user-456")
	req.Header.Set("X-App-Color-Tag", "canary")
	w := &discardResponseWriter{header: make(http.Header)}
	b.ReportAllocs()
	for b.Loop() {
		w.status = 0
		srv.ServeHTTP(w, req)
	}
}
