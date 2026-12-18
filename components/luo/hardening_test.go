package luo_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/apus-run/gala/components/luo"
)

func TestGlobalMiddlewarePrecompiledOnce(t *testing.T) {
	wrapCount := 0
	root := luo.New(http.NewServeMux())
	root.Use(func(next http.Handler) http.Handler {
		wrapCount++
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Pattern", r.Pattern)
			next.ServeHTTP(w, r)
		})
	})
	root.GET("/ping", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "pong")
	})

	root.Freeze()
	root.Freeze() // idempotent

	for range 5 {
		rec := httptest.NewRecorder()
		root.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ping", http.NoBody))
		if rec.Code != http.StatusOK || rec.Body.String() != "pong" || rec.Header().Get("X-Pattern") != "GET /ping" {
			t.Fatalf("got %d %q pattern=%q", rec.Code, rec.Body.String(), rec.Header().Get("X-Pattern"))
		}
	}
	if wrapCount != 1 {
		t.Fatalf("global middleware wrapped %d times, want 1", wrapCount)
	}
}

func TestFrozenRouterRejectsMutations(t *testing.T) {
	root := luo.New(http.NewServeMux())
	sub := root.Mount("/api")
	sub.GET("/ok", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	root.Freeze()

	mustPanic := func(name string, fn func()) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatalf("%s: expected panic after Freeze", name)
				}
			}()
			fn()
		})
	}

	noop := func(http.ResponseWriter, *http.Request) {}
	noopMW := func(next http.Handler) http.Handler { return next }

	mustPanic("root.Use", func() { root.Use(noopMW) })
	mustPanic("sub.Use", func() { sub.Use(noopMW) })
	mustPanic("root.Handle", func() { root.Handle("/late", http.HandlerFunc(noop)) })
	mustPanic("sub.HandleFunc", func() { sub.HandleFunc("/late", noop) })
	mustPanic("sub.HandleFiles", func() { sub.HandleFiles("/static/", http.FS(fstest.MapFS{})) })
	mustPanic("sub.HandleRoot", func() { sub.HandleRoot(http.MethodGet, http.HandlerFunc(noop)) })
	mustPanic("root.NotFoundHandler", func() { root.NotFoundHandler(noop) })
	mustPanic("sub.MethodNotAllowedHandler", func() { sub.MethodNotAllowedHandler(noop) })
	mustPanic("root.AutoOptions", func() { root.AutoOptions(true) })
}

func TestFirstRequestLocksGlobalConfiguration(t *testing.T) {
	root := luo.New(http.NewServeMux())
	sub := root.Mount("/api")
	root.NotFoundHandler(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "original", http.StatusNotFound)
	})
	sub.GET("/ok", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	root.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/ok", nil))

	for _, tc := range []struct {
		name   string
		mutate func()
	}{
		{"Use", func() { root.Use(func(next http.Handler) http.Handler { return next }) }},
		{"NotFoundHandler", func() { sub.NotFoundHandler(nil) }},
		{"MethodNotAllowedHandler", func() { root.MethodNotAllowedHandler(nil) }},
		{"AutoOptions", func() { sub.AutoOptions(true) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("expected panic after the first request")
				}
			}()
			tc.mutate()
		})
	}

	rec := httptest.NewRecorder()
	root.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/missing", nil))
	if rec.Code != http.StatusNotFound || rec.Body.String() != "original\n" {
		t.Fatalf("got %d %q, want 404 with the original handler", rec.Code, rec.Body.String())
	}
}

func TestMethodNotAllowedAndAutoOptions(t *testing.T) {
	t.Run("custom MethodNotAllowed preserves Allow", func(t *testing.T) {
		root := luo.New(http.NewServeMux())
		api := root.Mount("/api")
		api.MethodNotAllowedHandler(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusMethodNotAllowed)
			_, _ = io.WriteString(w, "custom 405")
		})
		api.GET("/items", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "items")
		})

		rec := httptest.NewRecorder()
		root.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/items", http.NoBody))
		if rec.Code != http.StatusMethodNotAllowed || rec.Body.String() != "custom 405" {
			t.Fatalf("got %d %q", rec.Code, rec.Body.String())
		}
		if allow := rec.Header().Get("Allow"); !strings.Contains(allow, "GET") {
			t.Fatalf("Allow = %q, want GET", allow)
		}

		// 404 is not intercepted by MethodNotAllowedHandler
		nf := httptest.NewRecorder()
		root.ServeHTTP(nf, httptest.NewRequest(http.MethodGet, "/api/missing", http.NoBody))
		if nf.Code != http.StatusNotFound {
			t.Fatalf("404 status = %d, want 404", nf.Code)
		}
	})

	t.Run("AutoOptions answers 204 and keeps explicit OPTIONS priority", func(t *testing.T) {
		root := luo.New(http.NewServeMux())
		root.AutoOptions(true)
		root.GET("/users", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "users")
		})
		root.GET("/explicit", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "get")
		})
		root.OPTIONS("/explicit", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "explicit-options")
		})

		// Auto OPTIONS -> 204 with Allow including OPTIONS
		opt := httptest.NewRecorder()
		root.ServeHTTP(opt, httptest.NewRequest(http.MethodOptions, "/users", http.NoBody))
		if opt.Code != http.StatusNoContent {
			t.Fatalf("OPTIONS /users status = %d, want 204", opt.Code)
		}
		if allow := opt.Header().Get("Allow"); allow != "GET, HEAD, OPTIONS" {
			t.Fatalf("Allow = %q, want %q", allow, "GET, HEAD, OPTIONS")
		}

		// Non-OPTIONS 405 also advertises OPTIONS
		del := httptest.NewRecorder()
		root.ServeHTTP(del, httptest.NewRequest(http.MethodDelete, "/users", http.NoBody))
		if del.Code != http.StatusMethodNotAllowed {
			t.Fatalf("DELETE /users status = %d, want 405", del.Code)
		}
		if allow := del.Header().Get("Allow"); allow != "GET, HEAD, OPTIONS" {
			t.Fatalf("DELETE Allow = %q, want %q", allow, "GET, HEAD, OPTIONS")
		}

		// Explicit OPTIONS still wins
		exp := httptest.NewRecorder()
		root.ServeHTTP(exp, httptest.NewRequest(http.MethodOptions, "/explicit", http.NoBody))
		if exp.Code != http.StatusOK || exp.Body.String() != "explicit-options" {
			t.Fatalf("explicit OPTIONS got %d %q", exp.Code, exp.Body.String())
		}

		// 405 on route that already has explicit OPTIONS does not duplicate OPTIONS in Allow
		expDel := httptest.NewRecorder()
		root.ServeHTTP(expDel, httptest.NewRequest(http.MethodDelete, "/explicit", http.NoBody))
		if expDel.Code != http.StatusMethodNotAllowed {
			t.Fatalf("DELETE /explicit status = %d, want 405", expDel.Code)
		}
		if count := strings.Count(expDel.Header().Get("Allow"), "OPTIONS"); count != 1 {
			t.Fatalf("Allow = %q, want single OPTIONS", expDel.Header().Get("Allow"))
		}
	})
}

func TestHostGroup(t *testing.T) {
	root := luo.New(http.NewServeMux())
	admin := root.Host("admin.test")
	admin.GET("/dashboard", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "admin-dashboard")
	})

	api := admin.Mount("/api")
	api.HandleRootFunc(http.MethodGet, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "admin-api-root")
	})
	api.HandleFiles("/assets/", http.FS(fstest.MapFS{
		"app.js": &fstest.MapFile{Data: []byte("console.log(1)")},
	}))

	for _, tc := range []struct {
		host   string
		path   string
		status int
		body   string
	}{
		{"admin.test", "/dashboard", http.StatusOK, "admin-dashboard"},
		{"other.test", "/dashboard", http.StatusNotFound, ""},
		{"admin.test", "/api", http.StatusOK, "admin-api-root"},
		{"other.test", "/api", http.StatusNotFound, ""},
		{"admin.test", "/api/assets/app.js", http.StatusOK, "console.log(1)"},
		{"other.test", "/api/assets/app.js", http.StatusNotFound, ""},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, tc.path, http.NoBody)
		req.Host = tc.host
		root.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Errorf("%s%s: status = %d, want %d", tc.host, tc.path, rec.Code, tc.status)
		}
		if tc.body != "" && rec.Body.String() != tc.body {
			t.Errorf("%s%s: body = %q, want %q", tc.host, tc.path, rec.Body.String(), tc.body)
		}
	}

	for _, bad := range []string{"", "a/b", "a b", "a{x}"} {
		t.Run("invalid host "+bad, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatalf("Host(%q): expected panic", bad)
				}
			}()
			root.Host(bad)
		})
	}
}

func TestNilMiddlewareAndSliceIsolation(t *testing.T) {
	t.Run("nil middleware panics", func(t *testing.T) {
		noopMW := func(next http.Handler) http.Handler { return next }
		noop := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})

		for _, tc := range []struct {
			name string
			fn   func()
		}{
			{"Use first nil", func() { luo.New(http.NewServeMux()).Use(nil) }},
			{"Use variadic nil", func() { luo.New(http.NewServeMux()).Use(noopMW, nil) }},
			{"With first nil", func() { luo.New(http.NewServeMux()).With(nil) }},
			{"With variadic nil", func() { luo.New(http.NewServeMux()).With(noopMW, nil) }},
			{"Wrap first nil", func() { luo.Wrap(noop, nil) }},
			{"Wrap variadic nil", func() { luo.Wrap(noop, noopMW, nil) }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				defer func() {
					if recover() == nil {
						t.Fatalf("%s: expected panic", tc.name)
					}
				}()
				tc.fn()
			})
		}
	})

	t.Run("sibling groups do not share middleware slice backing array", func(t *testing.T) {
		tag := func(name string) func(http.Handler) http.Handler {
			return func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Add("X-Tag", name)
					next.ServeHTTP(w, r)
				})
			}
		}

		root := luo.New(http.NewServeMux())
		api := root.Mount("/api")
		api.Use(tag("api"))

		a := api.Mount("/a")
		b := api.Mount("/b")
		a.Use(tag("a"))
		b.Use(tag("b"))

		a.GET("/x", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
		b.GET("/x", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

		recA := httptest.NewRecorder()
		root.ServeHTTP(recA, httptest.NewRequest(http.MethodGet, "/api/a/x", http.NoBody))
		if got := strings.Join(recA.Header().Values("X-Tag"), ","); got != "api,a" {
			t.Fatalf("a tags = %q, want api,a", got)
		}

		recB := httptest.NewRecorder()
		root.ServeHTTP(recB, httptest.NewRequest(http.MethodGet, "/api/b/x", http.NoBody))
		if got := strings.Join(recB.Header().Values("X-Tag"), ","); got != "api,b" {
			t.Fatalf("b tags = %q, want api,b", got)
		}
	})
}

func BenchmarkServeHTTP(b *testing.B) {
	b.Run("plain", func(b *testing.B) {
		root := luo.New(http.NewServeMux())
		root.GET("/api/v1/users/{id}", func(http.ResponseWriter, *http.Request) {})
		root.Freeze()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/users/42", http.NoBody)
		w := httptest.NewRecorder()
		b.ReportAllocs()
		for b.Loop() {
			root.ServeHTTP(w, req)
		}
	})

	b.Run("with_global_middleware", func(b *testing.B) {
		root := luo.New(http.NewServeMux())
		root.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r)
			})
		})
		root.GET("/api/v1/users/{id}", func(http.ResponseWriter, *http.Request) {})
		root.Freeze()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/users/42", http.NoBody)
		w := httptest.NewRecorder()
		b.ReportAllocs()
		for b.Loop() {
			root.ServeHTTP(w, req)
		}
	})
}
