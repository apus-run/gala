package recovery

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestRecoveryReturns500JSON(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(NewBuilder().Build())
	r.GET("/panic", func(c *gin.Context) {
		panic("boom")
	})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/panic", nil))

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", w.Code)
	}
	if !strings.Contains(w.Body.String(), `"server inner error"`) {
		t.Fatalf("unexpected body: %q", w.Body.String())
	}
}

func TestRecoveryBrokenPipeWritesNoBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(NewBuilder().Build())
	r.GET("/pipe", func(c *gin.Context) {
		panic(&net.OpError{
			Op:  "write",
			Err: os.NewSyscallError("write", syscall.EPIPE),
		})
	})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/pipe", nil))

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", w.Code)
	}
	if w.Body.Len() != 0 {
		t.Fatalf("expected empty body for broken pipe, got %q", w.Body.String())
	}
}

func TestRecoveryDoesNotAppendAfterResponseWritten(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(NewBuilder().Build())
	r.GET("/written", func(c *gin.Context) {
		c.String(http.StatusOK, "partial")
		panic(errors.New("late failure"))
	})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/written", nil))

	if w.Code != http.StatusOK || w.Body.String() != "partial" {
		t.Fatalf("got %d %q, want 200 \"partial\"", w.Code, w.Body.String())
	}
}
