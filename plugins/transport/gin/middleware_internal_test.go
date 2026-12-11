package gin

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/apus-run/gala/server/middleware"
)

func TestBridgeMiddlewaresNilEncoderFallsBackToDefault(t *testing.T) {
	failMW := func(middleware.Handler) middleware.Handler {
		return func(context.Context, any) (any, error) {
			return nil, errors.New("boom")
		}
	}

	t.Run("bridgeHTTPMiddlewares", func(t *testing.T) {
		h := bridgeHTTPMiddlewares(http.NotFoundHandler(), []middleware.Middleware{failMW}, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
	})

	t.Run("bridgeMiddlewares", func(t *testing.T) {
		engine := gin.New()
		engine.Use(bridgeMiddlewares([]middleware.Middleware{failMW}, nil))
		engine.GET("/", func(c *gin.Context) { c.Status(http.StatusOK) })
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
	})
}
