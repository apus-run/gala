package ginx

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// callContext runs handler against a real gin engine so the writer keeps gin's
// wrapper (which supports flushing) and route parameters are populated.
// callContext 在真实 gin 引擎上运行 handler，保留 gin 的 writer 包装（支持 Flush），
// 并填充路由参数。
func callContext(t *testing.T, pattern, target string, handler func(*Context)) (*httptest.ResponseRecorder, *gin.Context) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	var captured *gin.Context
	engine := gin.New()
	engine.GET(pattern, func(c *gin.Context) {
		captured = c
		handler(&Context{Context: c})
	})
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, target, nil)
	r.AddCookie(&http.Cookie{Name: "session", Value: "abc"})
	engine.ServeHTTP(w, r)
	return w, captured
}

func TestContextAccessors(t *testing.T) {
	w, ginCtx := callContext(t, "/rooms/:room", "/rooms/lobby?count=7", func(ctx *Context) {
		assert.Equal(t, "lobby", ctx.Param("room").StringOrDefault("none"))
		assert.Equal(t, "7", ctx.Query("count").StringOrDefault("0"))
		assert.Equal(t, "abc", ctx.Cookie("session").StringOrDefault(""))

		// The relaxed accessor parses query strings; the strict one does not.
		// 宽松访问器解析字符串；严格访问器不解析。
		n, err := ctx.Query("count").AsInt()
		require.NoError(t, err)
		assert.Equal(t, 7, n)
		assert.Equal(t, 0, ctx.Query("count").IntOrDefault(0), "Int is a strict assertion over string values")

		// Missing input is reported as an error by Cookie, and as a default elsewhere.
		// 缺失时 Cookie 通过 error 表示，其余访问器走默认值。
		assert.Error(t, ctx.Cookie("absent").Error)
		assert.Equal(t, "", ctx.Param("absent").StringOrDefault(""))
	})

	assert.Equal(t, http.StatusOK, w.Code)
	assert.NotNil(t, ginCtx)
}

func TestContextRequestMetadata(t *testing.T) {
	callContext(t, "/rooms/:room", "/rooms/lobby?x=1", func(ctx *Context) {
		assert.Equal(t, http.MethodGet, ctx.Method())
		assert.Equal(t, "/rooms/:room", ctx.URLPath())
		assert.Equal(t, http.StatusOK, ctx.StatusCode())
		assert.NotNil(t, ctx.GetContext())

		// Request id round-trip, including the missing and wrong-type cases.
		// request id 往返，含缺失与类型不符。
		assert.Equal(t, "", ctx.GetRequestId())
		ctx.SetRequestId("req-1")
		assert.Equal(t, "req-1", ctx.GetRequestId())
		ctx.Set(requestIdFieldKey, 42)
		assert.Equal(t, "", ctx.GetRequestId(), "a non-string id must not panic")

		ctx.SetRequestId("req-2")
		ctx.Success(ctx.GetRequestId())
		assert.Equal(t, http.StatusOK, ctx.StatusCode())
		assert.Positive(t, ctx.BytesWritten(), "the response has been written")
	})
}

func TestContextCookieErrorPropagates(t *testing.T) {
	callContext(t, "/c", "/c", func(ctx *Context) {
		av := ctx.Cookie("absent")
		assert.Error(t, av.Error)
		// A held error short-circuits every accessor.
		// 持有错误时所有取值方法直接返回该错误。
		_, err := av.String()
		assert.ErrorIs(t, err, av.Error)
	})
}

func TestContextResponses(t *testing.T) {
	t.Run("JSON", func(t *testing.T) {
		w, _ := callContext(t, "/", "/", func(ctx *Context) {
			ctx.JSON(http.StatusCreated, Result{Code: CodeErr, Msg: "bad", Data: assert.AnError})
		})
		assert.Equal(t, http.StatusCreated, w.Code)
		assert.JSONEq(t, `{"code":1,"msg":"bad","data":null}`, w.Body.String())
		assert.NotContains(t, w.Body.String(), assert.AnError.Error())
	})

	t.Run("RawJSON", func(t *testing.T) {
		w, _ := callContext(t, "/health", "/health", func(ctx *Context) {
			ctx.RawJSON(http.StatusOK, gin.H{"status": "up"})
		})
		assert.Equal(t, http.StatusOK, w.Code)
		assert.JSONEq(t, `{"status":"up"}`, w.Body.String())
	})

	t.Run("JSONOK with data", func(t *testing.T) {
		w, _ := callContext(t, "/", "/", func(ctx *Context) { ctx.JSONOK("ok", gin.H{"id": 1}) })
		assert.Contains(t, w.Body.String(), `"code":0`)
		assert.Contains(t, w.Body.String(), `"id":1`)
	})

	t.Run("JSONOK with error and nil", func(t *testing.T) {
		w, _ := callContext(t, "/", "/", func(ctx *Context) {
			ctx.JSONOK("failed", assert.AnError)
		})
		assert.JSONEq(t, `{"code":0,"msg":"failed","data":null}`, w.Body.String())
		assert.NotContains(t, w.Body.String(), assert.AnError.Error())

		w, _ = callContext(t, "/", "/", func(ctx *Context) { ctx.JSONOK("none", nil) })
		assert.JSONEq(t, `{"code":0,"msg":"none","data":null}`, w.Body.String())
	})

	t.Run("Success", func(t *testing.T) {
		w, _ := callContext(t, "/", "/", func(ctx *Context) { ctx.Success("payload") })
		assert.JSONEq(t, `{"code":0,"msg":"ok","data":"payload"}`, w.Body.String())

		w, _ = callContext(t, "/", "/", func(ctx *Context) { ctx.Success() })
		assert.JSONEq(t, `{"code":0,"msg":"ok","data":null}`, w.Body.String())

		w, _ = callContext(t, "/", "/", func(ctx *Context) { ctx.Success(assert.AnError) })
		assert.JSONEq(t, `{"code":0,"msg":"ok","data":null}`, w.Body.String())
		assert.NotContains(t, w.Body.String(), assert.AnError.Error())
	})

	t.Run("JSONE", func(t *testing.T) {
		w, _ := callContext(t, "/", "/", func(ctx *Context) { ctx.JSONE(7, "boom", assert.AnError) })
		assert.JSONEq(t, `{"code":7,"msg":"boom","data":null}`, w.Body.String())
		assert.NotContains(t, w.Body.String(), assert.AnError.Error())

		w, _ = callContext(t, "/", "/", func(ctx *Context) { ctx.JSONE(CodeOK, "fallback", nil) })
		assert.JSONEq(t, `{"code":1,"msg":"fallback","data":null}`, w.Body.String())

		w, _ = callContext(t, "/", "/", func(ctx *Context) { ctx.JSONE(8, "nil", nil) })
		assert.JSONEq(t, `{"code":8,"msg":"nil","data":null}`, w.Body.String())

		// Non-error, non-nil data passes through unchanged.
		// 非 error 且非 nil 的 data 原样写出。
		w, _ = callContext(t, "/", "/", func(ctx *Context) { ctx.JSONE(9, "data", gin.H{"id": 2}) })
		assert.JSONEq(t, `{"code":9,"msg":"data","data":{"id":2}}`, w.Body.String())
	})

	t.Run("NotFound", func(t *testing.T) {
		w, _ := callContext(t, "/", "/", func(ctx *Context) { ctx.NotFound() })
		assert.Equal(t, http.StatusNotFound, w.Code)
		assert.Contains(t, w.Body.String(), "the route not found")
	})
}

func TestContextHeaderHelpers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var locale string
	var offset int16
	var offsetErr error
	engine := gin.New()
	engine.GET("/", func(c *gin.Context) {
		ctx := &Context{Context: c}
		locale = ctx.GetClientLocale()
		offset, offsetErr = ctx.GetClientTimezoneOffset()
	})

	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set(AcceptLanguageHeaderName, "zh-CN,zh;q=0.9,en;q=0.8")
	r.Header.Set(ClientTimezoneOffsetHeaderName, "480")
	engine.ServeHTTP(httptest.NewRecorder(), r)

	assert.Equal(t, "zh-CN", locale)
	assert.Equal(t, int16(480), offset)
	assert.NoError(t, offsetErr)

	// Out-of-range timezone offset is rejected.
	// 超出合法范围的时区偏移返回错误。
	badTZ := httptest.NewRequest(http.MethodGet, "/", nil)
	badTZ.Header.Set(ClientTimezoneOffsetHeaderName, "30000")
	engine.ServeHTTP(httptest.NewRecorder(), badTZ)
	assert.Error(t, offsetErr)
	assert.Zero(t, offset)

	// A missing or malformed header surfaces as an error, not a silent zero.
	// 缺失或非法的头返回错误，而不是静默的零值。
	engine.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	assert.Error(t, offsetErr)
	assert.Zero(t, offset)
}

func TestContextExtensions(t *testing.T) {
	t.Run("BytesWritten returns 0 before write", func(t *testing.T) {
		callContext(t, "/", "/", func(ctx *Context) {
			assert.Equal(t, int64(0), ctx.BytesWritten())
		})
	})

	t.Run("GetRequestId falls back to request_id and X-Request-ID", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		r := gin.New()
		r.GET("/", func(c *gin.Context) {
			ctx := &Context{Context: c}
			assert.Equal(t, "hdr-id", ctx.GetRequestId())
			c.Set("request_id", "mw-id")
			assert.Equal(t, "mw-id", ctx.GetRequestId())
			ctx.SetRequestId("explicit-id")
			assert.Equal(t, "explicit-id", ctx.GetRequestId())
		})
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Request-ID", "hdr-id")
		r.ServeHTTP(httptest.NewRecorder(), req)

		// Nil Request returns empty string without panicking.
		// Request 为 nil 时返回空串且不 panic。
		emptyCtx := &Context{Context: &gin.Context{}}
		assert.Equal(t, "", emptyCtx.GetRequestId())
	})

	t.Run("WithContext and HeaderValue", func(t *testing.T) {
		type ctxKey struct{}
		gin.SetMode(gin.TestMode)
		r := gin.New()
		r.GET("/", func(c *gin.Context) {
			ctx := &Context{Context: c}
			n, err := ctx.HeaderValue("X-Tenant-ID").AsInt()
			require.NoError(t, err)
			assert.Equal(t, 99, n)

			orig := ctx.GetContext()
			ctx.WithContext(nil)
			assert.Equal(t, orig, ctx.GetContext(), "nil context must be ignored")

			ctx.WithContext(context.WithValue(orig, ctxKey{}, "tenant-99"))
			assert.Equal(t, "tenant-99", ctx.GetContext().Value(ctxKey{}))
		})
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Tenant-ID", "99")
		r.ServeHTTP(httptest.NewRecorder(), req)
	})

	t.Run("Pagination clamps bounds and defaults", func(t *testing.T) {
		callContext(t, "/items", "/items", func(ctx *Context) {
			p, s, off := ctx.Pagination(20, 100)
			assert.Equal(t, 1, p)
			assert.Equal(t, 20, s)
			assert.Equal(t, 0, off)

			// Non-positive defaults/maxSize and defaultSize > maxSize fall back safely.
			// 非正数参数与 defaultSize > maxSize 时安全兜底。
			p, s, off = ctx.Pagination(0, 0)
			assert.Equal(t, 1, p)
			assert.Equal(t, 20, s)
			assert.Equal(t, 0, off)

			p, s, off = ctx.Pagination(50, 10)
			assert.Equal(t, 1, p)
			assert.Equal(t, 10, s)
			assert.Equal(t, 0, off)
		})
		callContext(t, "/items", "/items?page=2&page_size=25", func(ctx *Context) {
			p, s, off := ctx.Pagination(20, 100)
			assert.Equal(t, 2, p)
			assert.Equal(t, 25, s)
			assert.Equal(t, 25, off)
		})
		callContext(t, "/items", "/items?page=3&page_size=500", func(ctx *Context) {
			p, s, off := ctx.Pagination(20, 100)
			assert.Equal(t, 3, p)
			assert.Equal(t, 100, s)
			assert.Equal(t, 200, off)
		})
		callContext(t, "/items", "/items?page=-2&page_size=0", func(ctx *Context) {
			p, s, off := ctx.Pagination(15, 50)
			assert.Equal(t, 1, p)
			assert.Equal(t, 15, s)
			assert.Equal(t, 0, off)
		})
	})

	t.Run("Pagination keeps the offset representable", func(t *testing.T) {
		for _, size := range []int{1, 2, 100} {
			target := "/items?page=" + strconv.Itoa(math.MaxInt) + "&page_size=" + strconv.Itoa(size)
			callContext(t, "/items", target, func(ctx *Context) {
				page, pageSize, offset := ctx.Pagination(20, 100)
				wantPage := math.MaxInt
				if size > 1 {
					wantPage = math.MaxInt/size + 1
				}
				assert.Equal(t, wantPage, page)
				assert.Equal(t, size, pageSize)
				assert.Equal(t, (wantPage-1)*size, offset)
			})
		}
	})

	t.Run("Download sets RFC 5987 header and nosniff", func(t *testing.T) {
		w, _ := callContext(t, "/export", "/export", func(ctx *Context) {
			ctx.Download("报表.csv", "", []byte("a,b\n1,2\n"))
		})
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "application/octet-stream", w.Header().Get("Content-Type"))
		assert.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"))
		assert.Contains(t, w.Header().Get("Content-Disposition"), "filename*=utf-8''%E6%8A%A5%E8%A1%A8.csv")
		assert.Equal(t, "a,b\n1,2\n", w.Body.String())

		w, _ = callContext(t, "/export", "/export", func(ctx *Context) {
			ctx.Download("data.csv", "text/csv", []byte("x"))
		})
		assert.Equal(t, "text/csv", w.Header().Get("Content-Type"))
	})

	t.Run("GetClientLocale handles empty header", func(t *testing.T) {
		callContext(t, "/", "/", func(ctx *Context) {
			assert.Equal(t, "", ctx.GetClientLocale())
		})
	})
}

func TestWrapContextAndHandle(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var method, path string
	var size int64
	engine := gin.New()
	engine.GET("/", Handle(func(ctx *Context) {
		method, path = ctx.Method(), ctx.URLPath()
		ctx.String(http.StatusTeapot, "hello")
		size = ctx.BytesWritten()
	}))
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	assert.Equal(t, http.StatusTeapot, w.Code)
	assert.Equal(t, "hello", w.Body.String())
	assert.Equal(t, http.MethodGet, method)
	assert.Equal(t, "/", path)
	assert.Equal(t, int64(len("hello")), size)
}
