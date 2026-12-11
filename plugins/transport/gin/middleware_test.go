package gin_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	galagin "github.com/apus-run/gala/plugins/transport/gin"
	"github.com/apus-run/gala/server"
	"github.com/apus-run/gala/server/middleware"
)

func TestFiltersOrderAndConsistency(t *testing.T) {
	var order []string
	reset := func() { order = order[:0] }

	f1 := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			order = append(order, "f1-before")
			w.Header().Set("X-Filter-1", "on")
			next.ServeHTTP(w, r)
			order = append(order, "f1-after")
		})
	}
	f2 := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			order = append(order, "f2-before")
			w.Header().Set("X-Filter-2", "on")
			next.ServeHTTP(w, r)
			order = append(order, "f2-after")
		})
	}
	nilReturnFilter := func(http.Handler) http.Handler { return nil }

	srv := galagin.NewServer(
		galagin.WithAddress("127.0.0.1:0"),
		galagin.WithFilters(nil, f1, nilReturnFilter, f2, nil),
	)
	srv.GET("/hello", func(c *gin.Context) {
		order = append(order, "handler")
		c.String(http.StatusOK, "hi")
	})

	wantOrder := []string{"f1-before", "f2-before", "handler", "f2-after", "f1-after"}

	// 1. Direct ServeHTTP
	reset()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/hello", nil)
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "hi" {
		t.Fatalf("ServeHTTP response = (%d, %q)", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Filter-1") != "on" || rec.Header().Get("X-Filter-2") != "on" {
		t.Fatalf("missing filter headers: %v", rec.Header())
	}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("ServeHTTP filter order = %v, want %v", order, wantOrder)
	}
	reset()
	mux := http.NewServeMux()
	mux.Handle("/hello", srv.Handler())
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !slices.Equal(order, wantOrder) {
		t.Fatalf("mounted handler response = %d, order = %v, want %v", rec.Code, order, wantOrder)
	}

	// 2. Real Start listener
	reset()
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Start(context.Background())
	}()
	select {
	case <-srv.Ready():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Ready()")
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Stop(stopCtx)
		<-errCh
	}()

	ep, err := srv.Endpoint()
	if err != nil {
		t.Fatalf("Endpoint() error = %v", err)
	}
	resp, err := http.Get(ep.String() + "/hello")
	if err != nil {
		t.Fatalf("GET /hello error = %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "hi" {
		t.Fatalf("Start response = (%d, %q)", resp.StatusCode, body)
	}
	if resp.Header.Get("X-Filter-1") != "on" || resp.Header.Get("X-Filter-2") != "on" {
		t.Fatalf("missing filter headers on live request: %v", resp.Header)
	}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("Start filter order = %v, want %v", order, wantOrder)
	}
}

func TestMiddlewareCoversExistingGroupOnEmptyEngine(t *testing.T) {
	engine := gin.New()
	group := engine.Group("/early")
	calls := 0
	srv := galagin.NewServer(galagin.WithEngine(engine), galagin.WithRequestTimeout(time.Second),
		galagin.WithMiddlewares(func(next middleware.Handler) middleware.Handler {
			return func(ctx context.Context, req any) (any, error) {
				calls++
				if _, ok := ctx.Deadline(); !ok {
					t.Error("middleware missing deadline")
				}
				return nil, errors.New("rejected")
			}
		}),
		galagin.WithErrorEncoder(func(w http.ResponseWriter, _ *http.Request, _ error) {
			w.WriteHeader(http.StatusForbidden)
		}))
	defer srv.Close()
	group.GET("/item", func(*gin.Context) { t.Error("rejected request reached route") })
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/early/item", nil))
	if rec.Code != http.StatusForbidden || calls != 1 {
		t.Fatalf("status=%d, middleware calls=%d", rec.Code, calls)
	}
}

func TestMiddlewareWithPreRegisteredEngine(t *testing.T) {
	type markerKey struct{}
	engine := gin.New()
	handler := func(c *gin.Context) {
		if _, ok := c.Request.Context().Deadline(); !ok {
			t.Error("route did not receive request deadline")
		}
		if got := c.Request.Context().Value(markerKey{}); got != "mediated" {
			t.Errorf("route context value = %v, want mediated", got)
		}
		c.Status(http.StatusNoContent)
	}
	engine.GET("/existing", handler)
	stop := errors.New("handler skipped")
	gate := func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			if _, ok := ctx.Deadline(); !ok {
				t.Error("middleware did not receive request deadline")
			}
			switch req.(*http.Request).URL.Path {
			case "/stopped":
				return nil, stop
			case "/existing":
				_, err := next(context.WithValue(ctx, markerKey{}, "mediated"), req)
				if err != nil {
					return nil, err
				}
				return nil, errors.New("post-response error")
			default:
				return next(context.WithValue(ctx, markerKey{}, "mediated"), req)
			}
		}
	}
	srv := galagin.NewServer(
		galagin.WithEngine(engine),
		galagin.WithMiddlewares(gate),
		galagin.WithRequestTimeout(time.Second),
		galagin.WithErrorEncoder(func(w http.ResponseWriter, _ *http.Request, err error) {
			if !errors.Is(err, stop) {
				t.Errorf("encoder invoked after the response committed: %v", err)
			}
			w.WriteHeader(http.StatusConflict)
		}),
	)
	srv.GET("/added", handler)
	srv.GET("/stopped", func(*gin.Context) { t.Error("short-circuited route was called") })
	for _, tt := range []struct {
		name string
		path string
		code int
	}{
		{"existing route", "/existing", http.StatusNoContent},
		{"new route", "/added", http.StatusNoContent},
		{"short circuit", "/stopped", http.StatusConflict},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tt.path, nil))
			if rec.Code != tt.code {
				t.Fatalf("status = %d, want %d", rec.Code, tt.code)
			}
		})
	}
}

func TestMiddlewaresOrderContextPropagationAndRoutePattern(t *testing.T) {
	if _, ok := galagin.RoutePatternFromContext(nil); ok {
		t.Fatal("RoutePatternFromContext(nil) = true, want false")
	}
	if _, ok := galagin.RoutePatternFromContext(context.Background()); ok {
		t.Fatal("RoutePatternFromContext(empty) = true, want false")
	}

	var order []string
	var mw1Pattern, mw2Pattern, handlerPattern string
	var mw2User, handlerUser, handlerColor string

	mw1 := func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			order = append(order, "mw1-before")
			mw1Pattern, _ = galagin.RoutePatternFromContext(ctx)
			ctx = server.WithUserID(ctx, "user-42")
			resp, err := next(ctx, req)
			order = append(order, "mw1-after")
			return resp, err
		}
	}
	mw2 := func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			order = append(order, "mw2-before")
			mw2Pattern, _ = galagin.RoutePatternFromContext(ctx)
			mw2User = server.GetUserID(ctx)
			ctx = server.WithColorTag(ctx, "canary")
			resp, err := next(ctx, req)
			order = append(order, "mw2-after")
			return resp, err
		}
	}

	srv := galagin.NewServer(
		galagin.WithMiddlewares(nil, mw1, nil, mw2),
	)
	srv.GET("/users/:id", func(c *gin.Context) {
		order = append(order, "handler")
		ctx := c.Request.Context()
		handlerPattern, _ = galagin.RoutePatternFromContext(ctx)
		handlerUser = server.GetUserID(ctx)
		handlerColor = server.GetColorTag(ctx)
		c.String(http.StatusOK, c.Param("id"))
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/users/99", nil)
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || rec.Body.String() != "99" {
		t.Fatalf("unexpected response: status=%d body=%q", rec.Code, rec.Body.String())
	}
	wantOrder := []string{"mw1-before", "mw2-before", "handler", "mw2-after", "mw1-after"}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("middleware order = %v, want %v", order, wantOrder)
	}
	if mw1Pattern != "/users/:id" || mw2Pattern != "/users/:id" || handlerPattern != "/users/:id" {
		t.Fatalf("route patterns = (%q, %q, %q), want /users/:id", mw1Pattern, mw2Pattern, handlerPattern)
	}
	if mw2User != "user-42" || handlerUser != "user-42" || handlerColor != "canary" {
		t.Fatalf("propagated ctx values = (mw2User=%q, handlerUser=%q, handlerColor=%q)", mw2User, handlerUser, handlerColor)
	}
}

func TestMiddlewareShortCircuitAbortAndErrorEncoder(t *testing.T) {
	t.Run("default error encoder hides internal error", func(t *testing.T) {
		handlerCalled := false
		denyMW := func(next middleware.Handler) middleware.Handler {
			return func(ctx context.Context, req any) (any, error) {
				return nil, errors.New("secret database failure")
			}
		}

		srv := galagin.NewServer(galagin.WithMiddlewares(denyMW))
		srv.GET("/secret", func(c *gin.Context) {
			handlerCalled = true
			c.String(http.StatusOK, "should-not-run")
		})

		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/secret", nil))

		if handlerCalled {
			t.Fatal("handler executed despite middleware short-circuit")
		}
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		if strings.Contains(rec.Body.String(), "secret database failure") {
			t.Fatalf("default error encoder leaked internal error: %q", rec.Body.String())
		}
	})

	t.Run("custom error encoder", func(t *testing.T) {
		handlerCalled := false
		var encoderPattern string
		errUnauth := errors.New("unauthorized")
		denyMW := func(next middleware.Handler) middleware.Handler {
			return func(ctx context.Context, req any) (any, error) {
				return nil, errUnauth
			}
		}

		srv := galagin.NewServer(
			galagin.WithMiddlewares(denyMW),
			galagin.WithErrorEncoder(func(w http.ResponseWriter, r *http.Request, err error) {
				encoderPattern, _ = galagin.RoutePatternFromContext(r.Context())
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte("denied:" + err.Error()))
			}),
		)
		srv.GET("/private/:id", func(c *gin.Context) {
			handlerCalled = true
			c.String(http.StatusOK, "ok")
		})

		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/private/42", nil))

		if handlerCalled {
			t.Fatal("handler executed despite middleware short-circuit")
		}
		if encoderPattern != "/private/:id" {
			t.Fatalf("ErrorEncoder route pattern = %q, want /private/:id", encoderPattern)
		}
		if rec.Code != http.StatusUnauthorized || rec.Body.String() != "denied:unauthorized" {
			t.Fatalf("unexpected response: status=%d body=%q", rec.Code, rec.Body.String())
		}
	})

	t.Run("short-circuit with nil error still aborts", func(t *testing.T) {
		handlerCalled := false
		silentStop := func(next middleware.Handler) middleware.Handler {
			return func(ctx context.Context, req any) (any, error) {
				return nil, nil
			}
		}

		srv := galagin.NewServer(galagin.WithMiddlewares(silentStop))
		srv.GET("/stop", func(c *gin.Context) {
			handlerCalled = true
			c.String(http.StatusOK, "should-not-run")
		})

		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stop", nil))

		if handlerCalled {
			t.Fatal("handler executed despite short-circuit with nil error")
		}
	})
}

func TestMiddlewareErrorDoesNotDoubleWrite(t *testing.T) {
	t.Run("downstream already wrote response", func(t *testing.T) {
		encoderCalled := false
		afterErrMW := func(next middleware.Handler) middleware.Handler {
			return func(ctx context.Context, req any) (any, error) {
				_, _ = next(ctx, req)
				return nil, errors.New("post-processing failed")
			}
		}

		srv := galagin.NewServer(
			galagin.WithMiddlewares(afterErrMW),
			galagin.WithErrorEncoder(func(w http.ResponseWriter, _ *http.Request, _ error) {
				encoderCalled = true
				w.WriteHeader(http.StatusBadGateway)
			}),
		)
		srv.GET("/created", func(c *gin.Context) {
			c.String(http.StatusCreated, "created")
		})

		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/created", nil))

		if encoderCalled {
			t.Fatal("ErrorEncoder was called even though response was already written")
		}
		if rec.Code != http.StatusCreated || rec.Body.String() != "created" {
			t.Fatalf("unexpected response: status=%d body=%q", rec.Code, rec.Body.String())
		}
	})

	t.Run("downstream did not write response", func(t *testing.T) {
		encoderCalled := false
		afterErrMW := func(next middleware.Handler) middleware.Handler {
			return func(ctx context.Context, req any) (any, error) {
				_, _ = next(ctx, req)
				return nil, errors.New("post-processing failed")
			}
		}

		srv := galagin.NewServer(
			galagin.WithMiddlewares(afterErrMW),
			galagin.WithErrorEncoder(func(w http.ResponseWriter, _ *http.Request, _ error) {
				encoderCalled = true
				w.WriteHeader(http.StatusBadGateway)
			}),
		)
		srv.GET("/empty", func(c *gin.Context) {
			// Intentionally write nothing.
		})

		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/empty", nil))

		if !encoderCalled {
			t.Fatal("ErrorEncoder was not called when response was unwritten")
		}
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502", rec.Code)
		}
	})
}

func TestRequestTimeoutMiddleware(t *testing.T) {
	t.Run("disabled by default", func(t *testing.T) {
		var hasDeadline bool
		srv := galagin.NewServer()
		srv.GET("/no-timeout", func(c *gin.Context) {
			_, hasDeadline = c.Request.Context().Deadline()
			c.Status(http.StatusOK)
		})

		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/no-timeout", nil))
		if hasDeadline {
			t.Fatal("default server unexpectedly attached a request deadline")
		}
	})

	t.Run("enabled via WithRequestTimeout", func(t *testing.T) {
		var hasDeadline bool
		var timedOut bool
		srv := galagin.NewServer(galagin.WithRequestTimeout(30 * time.Millisecond))
		srv.GET("/timeout", func(c *gin.Context) {
			_, hasDeadline = c.Request.Context().Deadline()
			select {
			case <-c.Request.Context().Done():
				timedOut = errors.Is(c.Request.Context().Err(), context.DeadlineExceeded)
			case <-time.After(time.Second):
			}
			c.Status(http.StatusGatewayTimeout)
		})

		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/timeout", nil))
		if !hasDeadline || !timedOut {
			t.Fatalf("hasDeadline=%v timedOut=%v, want true/true", hasDeadline, timedOut)
		}
	})
}

func TestMetadataHeaders(t *testing.T) {
	t.Run("default headers available in middleware and handler", func(t *testing.T) {
		var mwTrace, handlerTrace, handlerUser string
		mw := func(next middleware.Handler) middleware.Handler {
			return func(ctx context.Context, req any) (any, error) {
				mwTrace = server.GetTraceID(ctx)
				return next(ctx, req)
			}
		}

		srv := galagin.NewServer(galagin.WithMiddlewares(mw))
		srv.GET("/meta", func(c *gin.Context) {
			ctx := c.Request.Context()
			handlerTrace = server.GetTraceID(ctx)
			handlerUser = server.GetUserID(ctx)
			c.Status(http.StatusOK)
		})

		req := httptest.NewRequest(http.MethodGet, "/meta", nil)
		req.Header.Set("X-App-Trace-Id", "trace-123")
		req.Header.Set("X-App-User-Id", "user-456")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)

		if mwTrace != "trace-123" || handlerTrace != "trace-123" || handlerUser != "user-456" {
			t.Fatalf("metadata = (mwTrace=%q handlerTrace=%q handlerUser=%q)", mwTrace, handlerTrace, handlerUser)
		}
	})

	t.Run("disabled with empty WithMetadataHeaders", func(t *testing.T) {
		var gotTrace string
		srv := galagin.NewServer(galagin.WithMetadataHeaders())
		srv.GET("/meta", func(c *gin.Context) {
			gotTrace = server.GetTraceID(c.Request.Context())
			c.Status(http.StatusOK)
		})

		req := httptest.NewRequest(http.MethodGet, "/meta", nil)
		req.Header.Set("X-App-Trace-Id", "trace-123")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)

		if gotTrace != "" {
			t.Fatalf("gotTrace = %q, want empty when extraction disabled", gotTrace)
		}
	})

	t.Run("custom metadata header", func(t *testing.T) {
		var gotTenant string
		srv := galagin.NewServer(galagin.WithMetadataHeaders("X-Tenant-Id"))
		srv.GET("/tenant", func(c *gin.Context) {
			gotTenant = server.GetRequestMetadata(c.Request.Context(), "x-tenant-id")
			c.Status(http.StatusOK)
		})

		req := httptest.NewRequest(http.MethodGet, "/tenant", nil)
		req.Header.Set("X-Tenant-Id", "acme")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)

		if gotTenant != "acme" {
			t.Fatalf("gotTenant = %q, want acme", gotTenant)
		}
	})
}
