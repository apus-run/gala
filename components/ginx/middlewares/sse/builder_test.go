package sse

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sselib "github.com/apus-run/gala/components/sse"
)

type failingWriter struct {
	gin.ResponseWriter
	mu       sync.Mutex
	flushErr error
	writeErr error
}

func (w *failingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	err := w.writeErr
	w.mu.Unlock()
	if err != nil {
		return 0, err
	}
	return w.ResponseWriter.Write(p)
}

func (w *failingWriter) FlushError() error {
	w.mu.Lock()
	err := w.flushErr
	w.mu.Unlock()
	if err != nil {
		return err
	}
	w.ResponseWriter.Flush()
	return nil
}

func TestFromContextMissing(t *testing.T) {
	var nilCtx context.Context
	w, ok := FromContext(nilCtx)
	assert.False(t, ok)
	assert.Nil(t, w)

	w, ok = FromContext(context.Background())
	assert.False(t, ok)
	assert.Nil(t, w)
}

func TestBuildStreamsEventsAndDefaultWriteTimeout(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/events", NewBuilder().Build(), func(c *gin.Context) {
		sw, ok := FromContext(c.Request.Context())
		require.True(t, ok)
		assert.Equal(t, defaultWriteTimeout, sw.WriteTimeout)

		require.NoError(t, sw.Send(sselib.Event{ID: "1", Type: "msg", Data: []byte("hello")}))
		require.NoError(t, sw.Send(sselib.Event{ID: "2", Data: []byte("world")}))
	})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/events", nil))

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "text/event-stream", w.Header().Get("Content-Type"))
	assert.Equal(t, "no-cache", w.Header().Get("Cache-Control"))
	assert.Equal(t, "no", w.Header().Get("X-Accel-Buffering"))

	reader := sselib.NewReader(strings.NewReader(w.Body.String()))
	e1, err := reader.Next()
	require.NoError(t, err)
	assert.Equal(t, "1", e1.ID)
	assert.Equal(t, "msg", e1.Type)
	assert.Equal(t, "hello", string(e1.Data))

	e2, err := reader.Next()
	require.NoError(t, err)
	assert.Equal(t, "2", e2.ID)
	assert.Equal(t, "world", string(e2.Data))
}

func TestBuildRetryHint(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/events", NewBuilder().SetRetry(3*time.Second).Build(), func(c *gin.Context) {
		sw, ok := FromContext(c.Request.Context())
		require.True(t, ok)
		require.NoError(t, sw.Send(sselib.Event{Data: []byte("hi")}))
	})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/events", nil))

	assert.Equal(t, http.StatusOK, w.Code)
	assert.True(t, strings.HasPrefix(w.Body.String(), "retry: 3000\n\n"))
	assert.Contains(t, w.Body.String(), "data: hi\n\n")
}

func TestBuildHeartbeatAndCleanExit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/events", NewBuilder().SetHeartbeat(15*time.Millisecond, "ping").Build(), func(c *gin.Context) {
		sw, ok := FromContext(c.Request.Context())
		require.True(t, ok)
		time.Sleep(55 * time.Millisecond)
		require.NoError(t, sw.Send(sselib.Event{Data: []byte("done")}))
	})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/events", nil))

	assert.Equal(t, http.StatusOK, w.Code)
	body := w.Body.String()
	assert.Contains(t, body, ": ping\n\n")
	assert.Contains(t, body, "data: done\n\n")
}

func TestBuildHeartbeatFailureCancelsContext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fw := &failingWriter{writeErr: errors.New("broken pipe")}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		fw.ResponseWriter = c.Writer
		c.Writer = fw
		c.Next()
	})
	var ctxErr error
	r.GET("/events", NewBuilder().SetHeartbeat(10*time.Millisecond, "").Build(), func(c *gin.Context) {
		select {
		case <-c.Request.Context().Done():
			ctxErr = c.Request.Context().Err()
		case <-time.After(time.Second):
			t.Error("expected heartbeat failure to cancel request context")
		}
	})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/events", nil))

	assert.ErrorIs(t, ctxErr, context.Canceled)
}

func TestBuildMaxDurationCancelsContext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	var ctxErr error
	r.GET("/events", NewBuilder().SetMaxDuration(25*time.Millisecond).Build(), func(c *gin.Context) {
		select {
		case <-c.Request.Context().Done():
			ctxErr = c.Request.Context().Err()
		case <-time.After(time.Second):
			t.Error("expected max duration to cancel request context")
		}
	})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/events", nil))

	assert.ErrorIs(t, ctxErr, context.DeadlineExceeded)
}

func TestBuildShutdownContext(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("rejects new requests once canceled", func(t *testing.T) {
		shutdownCtx, cancel := context.WithCancel(context.Background())
		cancel()

		called := false
		r := gin.New()
		r.GET("/events", NewBuilder().SetShutdownContext(shutdownCtx).Build(), func(c *gin.Context) {
			called = true
		})

		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/events", nil))

		assert.False(t, called)
		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	})

	t.Run("cancels active stream on shutdown", func(t *testing.T) {
		shutdownCtx, cancel := context.WithCancel(context.Background())
		started := make(chan struct{})
		var ctxErr error

		r := gin.New()
		r.GET("/events", NewBuilder().SetShutdownContext(shutdownCtx).Build(), func(c *gin.Context) {
			close(started)
			select {
			case <-c.Request.Context().Done():
				ctxErr = c.Request.Context().Err()
			case <-time.After(time.Second):
				t.Error("expected shutdown context to cancel active stream")
			}
		})

		done := make(chan struct{})
		go func() {
			defer close(done)
			r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/events", nil))
		}()

		<-started
		cancel()
		<-done

		assert.ErrorIs(t, ctxErr, context.Canceled)
	})
}

func TestBuildMaxConnections(t *testing.T) {
	gin.SetMode(gin.TestMode)
	started := make(chan struct{})
	release := make(chan struct{})

	r := gin.New()
	r.GET("/events", NewBuilder().SetMaxConnections(1).Build(), func(c *gin.Context) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
	})

	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/events", nil))
		firstDone <- w
	}()

	<-started

	// Second concurrent connection must be rejected with 503 before SSE headers.
	// 第二个并发连接必须在写出 SSE 头之前返回 503。
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/events", nil))
	assert.Equal(t, http.StatusServiceUnavailable, w2.Code)
	assert.NotEqual(t, "text/event-stream", w2.Header().Get("Content-Type"))

	// Release first connection and verify slot is freed.
	// 释放首个连接并验证并发名额已归还。
	close(release)
	w1 := <-firstDone
	assert.Equal(t, http.StatusOK, w1.Code)

	w3 := httptest.NewRecorder()
	r.ServeHTTP(w3, httptest.NewRequest(http.MethodGet, "/events", nil))
	assert.Equal(t, http.StatusOK, w3.Code)
}

func TestBuildOpenFailureAbortsAndReleasesSlot(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("default error response", func(t *testing.T) {
		fw := &failingWriter{flushErr: http.ErrNotSupported}
		called := false

		r := gin.New()
		r.Use(func(c *gin.Context) {
			fw.ResponseWriter = c.Writer
			c.Writer = fw
			c.Next()
		})
		mw := NewBuilder().SetMaxConnections(1).Build()
		r.GET("/events", mw, func(c *gin.Context) {
			called = true
		})

		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/events", nil))
		assert.False(t, called)
		assert.Equal(t, http.StatusInternalServerError, w.Code)

		// Slot must have been released after opening failure.
		// 建流失败后并发名额必须被释放。
		fw.flushErr = nil
		w2 := httptest.NewRecorder()
		r.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/events", nil))
		assert.True(t, called)
		assert.Equal(t, http.StatusOK, w2.Code)
	})

	t.Run("custom OnError hook", func(t *testing.T) {
		fw := &failingWriter{flushErr: errors.New("flush failed")}
		called := false
		var gotErr error

		r := gin.New()
		r.Use(func(c *gin.Context) {
			fw.ResponseWriter = c.Writer
			c.Writer = fw
			c.Next()
		})
		mw := NewBuilder().SetOnError(func(c *gin.Context, err error) {
			gotErr = err
			c.String(http.StatusBadGateway, "custom")
		}).Build()
		r.GET("/events", mw, func(c *gin.Context) {
			called = true
		})

		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/events", nil))
		assert.False(t, called)
		assert.Error(t, gotErr)
		assert.Equal(t, http.StatusBadGateway, w.Code)
		assert.Equal(t, "custom", w.Body.String())
	})
}

func TestBuildSetterBoundsAndRetryFailure(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("negative and zero setters clamp cleanly", func(t *testing.T) {
		r := gin.New()
		mw := NewBuilder().
			SetWriteTimeout(-1).
			SetHeartbeat(time.Second, "ping").
			SetHeartbeat(0, "").
			SetMaxDuration(-1).
			SetRetry(-1).
			SetMaxConnections(-1).
			Build()
		r.GET("/events", mw, func(c *gin.Context) {
			sw, ok := FromContext(c.Request.Context())
			require.True(t, ok)
			assert.Zero(t, sw.WriteTimeout)
			require.NoError(t, sw.Send(sselib.Event{Data: []byte("ok")}))
		})

		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/events", nil))
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "data: ok\n\n", w.Body.String())
	})

	t.Run("retry write failure aborts before handler", func(t *testing.T) {
		fw := &failingWriter{writeErr: errors.New("client disconnected")}
		called := false

		r := gin.New()
		r.Use(func(c *gin.Context) {
			fw.ResponseWriter = c.Writer
			c.Writer = fw
			c.Next()
		})
		r.GET("/events", NewBuilder().SetRetry(time.Second).Build(), func(c *gin.Context) {
			called = true
		})

		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/events", nil))
		assert.False(t, called)
	})

	t.Run("heartbeat goroutine exits when streamCtx cancels", func(t *testing.T) {
		r := gin.New()
		mw := NewBuilder().
			SetHeartbeat(time.Hour, "ping").
			SetMaxDuration(15 * time.Millisecond).
			Build()
		r.GET("/events", mw, func(c *gin.Context) {
			<-c.Request.Context().Done()
			// Give heartbeat goroutine a moment to observe streamCtx.Done() before hbStop closes.
			// 让心跳 goroutine 先观察到 streamCtx.Done() 再结束 handler。
			time.Sleep(10 * time.Millisecond)
		})

		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/events", nil))
		assert.Equal(t, http.StatusOK, w.Code)
	})
}
