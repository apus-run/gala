package http

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/apus-run/gala/server"
)

// TestServeHTTP_ExtractsRequestMetadata verifies standard header extraction and absent values.
// TestServeHTTP_ExtractsRequestMetadata 验证标准请求头提取以及缺失值的处理。
func TestServeHTTP_ExtractsRequestMetadata(t *testing.T) {
	var gotTrace, gotUser, gotColor string
	srv := NewServer(WithHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTrace = server.GetTraceID(r.Context())
		gotUser = server.GetUserID(r.Context())
		gotColor = server.GetColorTag(r.Context())
		w.WriteHeader(http.StatusOK)
	})))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/ping", http.NoBody)
	req.Header.Set("X-App-Trace-Id", "trace-123")
	req.Header.Set("X-App-User-Id", "user-7")
	srv.ServeHTTP(httptest.NewRecorder(), req)

	if gotTrace != "trace-123" || gotUser != "user-7" || gotColor != "" {
		t.Fatalf("got trace=%q user=%q color=%q", gotTrace, gotUser, gotColor)
	}
}

// TestServeHTTP_WithMetadataHeadersDisableAndCustom verifies disabled and custom header extraction.
// TestServeHTTP_WithMetadataHeadersDisableAndCustom 验证禁用提取和自定义请求头提取。
func TestServeHTTP_WithMetadataHeadersDisableAndCustom(t *testing.T) {
	var hasMD bool
	disabled := NewServer(
		WithMetadataHeaders(),
		WithHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, hasMD = server.RequestMetadataFromContext(r.Context())
		})),
	)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
	req.Header.Set(server.HeaderTraceID, "t-1")
	disabled.ServeHTTP(httptest.NewRecorder(), req)
	if hasMD {
		t.Fatal("expected metadata extraction to be disabled")
	}

	custom := NewServer(
		WithMetadataHeaders("X-Tenant-ID"),
		WithHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got := server.GetRequestMetadataValues(r.Context(), "X-Tenant-ID"); !slices.Equal(got, []string{"acme", "", "acme"}) {
				t.Errorf("tenant values = %q", got)
			}
			for _, key := range []string{"X-Tenant-ID", "x-tenant-id", "X-TENANT-ID"} {
				if got := server.GetRequestMetadata(r.Context(), key); got != "acme" {
					t.Errorf("metadata[%q] = %q, want acme", key, got)
				}
			}
			if got := server.GetRequestMetadata(r.Context(), "APP.KEY"); got != "" {
				t.Errorf("unexpected case-insensitive application key: %q", got)
			}
			if got := server.GetRequestMetadata(r.Context(), "app.key"); got != "local" {
				t.Errorf("lost application metadata: %q", got)
			}
		})),
	)
	req2 := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
	req2 = req2.WithContext(server.WithRequestMetadataValues(req2.Context(), "app.key", "local"))
	req2.Header.Add("X-Tenant-ID", "acme")
	req2.Header.Add("X-Tenant-ID", "")
	req2.Header.Add("X-Tenant-ID", "acme")
	custom.ServeHTTP(httptest.NewRecorder(), req2)
}

// TestHeaderAndApplicationKeys verifies exact-key precedence and isolation between derived contexts.
// TestHeaderAndApplicationKeys 验证精确键名优先，以及派生上下文之间的隔离。
func TestHeaderAndApplicationKeys(t *testing.T) {
	srv := NewServer(WithMetadataHeaders("X-Tenant-ID"), WithHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if got := server.GetRequestMetadata(ctx, "X-Tenant-ID"); got != "local" {
			t.Fatalf("exact application key = %q, want local", got)
		}
		replaced := server.WithRequestMetadataValues(ctx, "x-tenant-id", "new")
		if got := server.GetRequestMetadata(replaced, "X-TENANT-ID"); got != "" {
			t.Errorf("application replacement inherited header casing: %q", got)
		}
		removed := server.WithoutRequestMetadata(ctx, "x-tenant-id")
		if got := server.GetRequestMetadata(removed, "X-TENANT-ID"); got != "" {
			t.Errorf("removed header = %q", got)
		}
		if got := server.GetRequestMetadata(ctx, "X-TENANT-ID"); got != "wire" {
			t.Errorf("parent header = %q, want wire", got)
		}
	})))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
	req.Header.Set("X-Tenant-ID", "wire")
	srv.ServeHTTP(httptest.NewRecorder(), req.WithContext(server.WithRequestMetadataValues(req.Context(), "X-Tenant-ID", "local")))
}
