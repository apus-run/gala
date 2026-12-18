package luo

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAdaptErrorAndWriterIdentity(t *testing.T) {
	want := errors.New("domain error")
	for _, failure := range []error{nil, want} {
		t.Run(failureName(failure), func(t *testing.T) {
			w := httptest.NewRecorder()
			var seenRequest *http.Request
			calls := 0
			root := New(http.NewServeMux())
			root.Mount("/api").GET("/{id}", Adapt(func(writer http.ResponseWriter, r *http.Request) error {
				unwrapper, ok := writer.(interface{ Unwrap() http.ResponseWriter })
				if !ok || unwrapper.Unwrap() != w || r.PathValue("id") != "42" {
					t.Fatal("writer unwrap identity or path parameters lost")
				}
				seenRequest = r
				if failure == nil {
					writer.(http.Flusher).Flush()
				}
				return failure
			}, func(writer http.ResponseWriter, r *http.Request, err error) {
				calls++
				if writer != w || r != seenRequest || err != want {
					t.Fatal("error callback lost request, writer or error identity")
				}
				writer.WriteHeader(http.StatusConflict)
			}))
			root.ServeHTTP(w, httptest.NewRequest("GET", "/api/42", nil))
			if failure == nil {
				if calls != 0 || !w.Flushed {
					t.Fatalf("calls=%d flushed=%v", calls, w.Flushed)
				}
			} else if calls != 1 || w.Code != http.StatusConflict {
				t.Fatalf("calls=%d code=%d", calls, w.Code)
			}
		})
	}
}

func TestAdaptResponseStartedProtection(t *testing.T) {
	boom := errors.New("boom")

	t.Run("after Write discards onError writes", func(t *testing.T) {
		calls := 0
		h := Adapt(func(w http.ResponseWriter, _ *http.Request) error {
			_, _ = io.WriteString(w, "partial")
			return boom
		}, func(w http.ResponseWriter, _ *http.Request, err error) {
			calls++
			if !errors.Is(err, boom) {
				t.Fatalf("err = %v, want %v", err, boom)
			}
			w.Header().Set("X-Error", "1")
			http.Error(w, "failed", http.StatusInternalServerError)
		})

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if calls != 1 {
			t.Fatalf("onError calls = %d, want 1", calls)
		}
		if rec.Code != http.StatusOK || rec.Body.String() != "partial" {
			t.Fatalf("got %d %q, want 200 %q", rec.Code, rec.Body.String(), "partial")
		}
		if rec.Header().Get("X-Error") != "" {
			t.Fatalf("unexpected X-Error header: %q", rec.Header().Get("X-Error"))
		}
	})

	t.Run("after WriteHeader 200 discards onError writes", func(t *testing.T) {
		calls := 0
		h := Adapt(func(w http.ResponseWriter, _ *http.Request) error {
			w.WriteHeader(http.StatusAccepted)
			return boom
		}, func(w http.ResponseWriter, _ *http.Request, _ error) {
			calls++
			http.Error(w, "failed", http.StatusInternalServerError)
		})

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if calls != 1 || rec.Code != http.StatusAccepted || rec.Body.Len() != 0 {
			t.Fatalf("calls=%d code=%d body=%q", calls, rec.Code, rec.Body.String())
		}
	})

	t.Run("after 1xx Early Hints allows onError writes", func(t *testing.T) {
		calls := 0
		spy := &statusSpyWriter{header: make(http.Header)}
		h := Adapt(func(w http.ResponseWriter, _ *http.Request) error {
			w.WriteHeader(http.StatusEarlyHints)
			return boom
		}, func(w http.ResponseWriter, _ *http.Request, _ error) {
			calls++
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "upstream failed")
		})

		h.ServeHTTP(spy, httptest.NewRequest(http.MethodGet, "/", nil))
		if calls != 1 || len(spy.codes) != 2 || spy.codes[0] != http.StatusEarlyHints || spy.codes[1] != http.StatusBadGateway || spy.body.String() != "upstream failed" {
			t.Fatalf("calls=%d codes=%v body=%q", calls, spy.codes, spy.body.String())
		}
	})

	t.Run("after Flush discards onError writes", func(t *testing.T) {
		calls := 0
		h := Adapt(func(w http.ResponseWriter, _ *http.Request) error {
			w.(http.Flusher).Flush()
			return boom
		}, func(w http.ResponseWriter, _ *http.Request, _ error) {
			calls++
			http.Error(w, "failed", http.StatusInternalServerError)
		})

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if calls != 1 || !rec.Flushed || rec.Code != http.StatusOK || rec.Body.Len() != 0 {
			t.Fatalf("calls=%d flushed=%v code=%d body=%q", calls, rec.Flushed, rec.Code, rec.Body.String())
		}
	})

	t.Run("after ReadFrom discards onError writes", func(t *testing.T) {
		calls := 0
		h := Adapt(func(w http.ResponseWriter, _ *http.Request) error {
			// Wrap in struct{ io.Reader } so io.Copy invokes responseTracker.ReadFrom
			// instead of strings.Reader.WriteTo.
			_, _ = io.Copy(w, struct{ io.Reader }{strings.NewReader("streamed")})
			return boom
		}, func(w http.ResponseWriter, _ *http.Request, _ error) {
			calls++
			http.Error(w, "failed", http.StatusInternalServerError)
		})

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if calls != 1 || rec.Code != http.StatusOK || rec.Body.String() != "streamed" {
			t.Fatalf("calls=%d code=%d body=%q", calls, rec.Code, rec.Body.String())
		}
	})

	t.Run("after failing 0-byte ReadFrom allows onError writes", func(t *testing.T) {
		calls := 0
		h := Adapt(func(w http.ResponseWriter, _ *http.Request) error {
			_, err := io.Copy(w, errReader{err: boom})
			return err
		}, func(w http.ResponseWriter, _ *http.Request, _ error) {
			calls++
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "read failed")
		})

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if calls != 1 || rec.Code != http.StatusBadGateway || rec.Body.String() != "read failed" {
			t.Fatalf("calls=%d code=%d body=%q", calls, rec.Code, rec.Body.String())
		}
	})

	t.Run("after Hijack discards onError writes", func(t *testing.T) {
		calls := 0
		hw := &hijackableRecorder{ResponseRecorder: httptest.NewRecorder()}
		h := Adapt(func(w http.ResponseWriter, _ *http.Request) error {
			_, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Fatalf("Hijack failed: %v", err)
			}
			return boom
		}, func(w http.ResponseWriter, _ *http.Request, _ error) {
			calls++
			http.Error(w, "failed", http.StatusInternalServerError)
		})

		h.ServeHTTP(hw, httptest.NewRequest(http.MethodGet, "/", nil))
		if calls != 1 || !hw.hijacked || hw.Body.Len() != 0 {
			t.Fatalf("calls=%d hijacked=%v body=%q", calls, hw.hijacked, hw.Body.String())
		}
	})

	t.Run("nil arguments panic", func(t *testing.T) {
		assertPanics(t, func() { Adapt(nil, func(http.ResponseWriter, *http.Request, error) {}) })
		assertPanics(t, func() { Adapt(func(http.ResponseWriter, *http.Request) error { return nil }, nil) })
	})
}

func TestAdaptReadFrom(t *testing.T) {
	boom := errors.New("boom")
	for _, tc := range []struct {
		name   string
		body   string
		status int
		want   string
	}{
		{"empty", "", http.StatusBadGateway, "read failed"},
		{"nonempty", "streamed", http.StatusOK, "streamed"},
	} {
		for _, fastPath := range []bool{false, true} {
			name := tc.name + "/buffered"
			if fastPath {
				name = tc.name + "/reader_from"
			}
			t.Run(name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				var writer http.ResponseWriter = rec
				fast := &readerFromRecorder{ResponseRecorder: rec}
				if fastPath {
					writer = fast
				}
				calls := 0
				h := Adapt(func(w http.ResponseWriter, _ *http.Request) error {
					n, err := io.Copy(w, struct{ io.Reader }{strings.NewReader(tc.body)})
					if err != nil || n != int64(len(tc.body)) {
						t.Fatalf("io.Copy = %d, %v", n, err)
					}
					return boom
				}, func(w http.ResponseWriter, _ *http.Request, err error) {
					calls++
					if !errors.Is(err, boom) {
						t.Fatalf("err = %v, want %v", err, boom)
					}
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, "read failed")
				})
				h.ServeHTTP(writer, httptest.NewRequest(http.MethodGet, "/", nil))
				if calls != 1 || rec.Code != tc.status || rec.Body.String() != tc.want {
					t.Fatalf("calls=%d code=%d body=%q, want 1 %d %q", calls, rec.Code, rec.Body.String(), tc.status, tc.want)
				}
				if fastPath && fast.calls != 1 {
					t.Fatalf("underlying ReadFrom calls = %d, want 1", fast.calls)
				}
			})
		}
	}
}

func TestAdaptResponseControllerFlush(t *testing.T) {
	flushErr := errors.New("flush failed")
	for _, tc := range []struct {
		name    string
		writer  func(*httptest.ResponseRecorder) http.ResponseWriter
		wantErr error
	}{
		{
			name: "unsupported",
			writer: func(rec *httptest.ResponseRecorder) http.ResponseWriter {
				return struct{ http.ResponseWriter }{rec}
			},
			wantErr: http.ErrNotSupported,
		},
		{
			name: "underlying error",
			writer: func(rec *httptest.ResponseRecorder) http.ResponseWriter {
				return &failingFlushWriter{ResponseWriter: rec, err: flushErr}
			},
			wantErr: flushErr,
		},
		{
			name: "successful",
			writer: func(rec *httptest.ResponseRecorder) http.ResponseWriter {
				return rec
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			calls := 0
			h := Adapt(func(w http.ResponseWriter, _ *http.Request) error {
				err := http.NewResponseController(w).Flush()
				if !errors.Is(err, tc.wantErr) {
					t.Errorf("Flush() = %v, want %v", err, tc.wantErr)
				}
				return flushErr
			}, func(w http.ResponseWriter, _ *http.Request, _ error) {
				calls++
				http.Error(w, "failed", http.StatusBadGateway)
			})
			h.ServeHTTP(tc.writer(rec), httptest.NewRequest(http.MethodGet, "/", nil))
			if calls != 1 {
				t.Fatalf("onError calls = %d, want 1", calls)
			}
			if tc.wantErr == nil {
				if !rec.Flushed || rec.Code != http.StatusOK || rec.Body.Len() != 0 {
					t.Fatalf("flushed=%v code=%d body=%q", rec.Flushed, rec.Code, rec.Body.String())
				}
			} else if rec.Flushed || rec.Code != http.StatusBadGateway || rec.Body.String() != "failed\n" {
				t.Fatalf("flushed=%v code=%d body=%q", rec.Flushed, rec.Code, rec.Body.String())
			}
		})
	}
}

type readerFromRecorder struct {
	*httptest.ResponseRecorder
	calls int
}

func (r *readerFromRecorder) ReadFrom(src io.Reader) (int64, error) {
	r.calls++
	return io.Copy(r.ResponseRecorder, src)
}

type failingFlushWriter struct {
	http.ResponseWriter
	err error
}

func (w *failingFlushWriter) FlushError() error { return w.err }

type hijackableRecorder struct {
	*httptest.ResponseRecorder
	hijacked bool
}

func (h *hijackableRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h.hijacked = true
	return nil, nil, nil
}

type statusSpyWriter struct {
	header http.Header
	codes  []int
	body   strings.Builder
}

func (s *statusSpyWriter) Header() http.Header         { return s.header }
func (s *statusSpyWriter) WriteHeader(code int)        { s.codes = append(s.codes, code) }
func (s *statusSpyWriter) Write(b []byte) (int, error) { return s.body.Write(b) }

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func assertPanics(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic, got none")
		}
	}()
	fn()
}

func failureName(err error) string {
	if err == nil {
		return "success"
	}
	return "error"
}
