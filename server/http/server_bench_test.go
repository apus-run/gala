package http

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func BenchmarkServeHTTP_NoMetadataHeaders(b *testing.B) {
	srv := NewServer(WithHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})))
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	b.ReportAllocs()
	for b.Loop() {
		srv.ServeHTTP(rec, req)
	}
}

func BenchmarkServeHTTP_ThreeMetadataHeaders(b *testing.B) {
	srv := NewServer(WithHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})))
	req := httptest.NewRequest(http.MethodGet, "/api", nil)
	req.Header.Set("X-App-Trace-Id", "trace-123")
	req.Header.Set("X-App-User-Id", "user-456")
	req.Header.Set("X-App-Color-Tag", "canary")
	rec := httptest.NewRecorder()
	b.ReportAllocs()
	for b.Loop() {
		srv.ServeHTTP(rec, req)
	}
}
