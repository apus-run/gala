package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestHeaderAndDefaultMetadataAnnotator(t *testing.T) {
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/items", http.NoBody)
	req.Header.Set("X-App-Trace-Id", "trace-1")
	req.Header.Set("X-App-User-Id", "user-42")
	// x-app-color-tag intentionally omitted to verify empty headers are skipped.

	md := DefaultMetadataAnnotator(context.Background(), req)
	if got := md.Get("x-app-trace-id"); len(got) != 1 || got[0] != "trace-1" {
		t.Fatalf("x-app-trace-id = %v, want [trace-1]", got)
	}
	if got := md.Get("x-app-user-id"); len(got) != 1 || got[0] != "user-42" {
		t.Fatalf("x-app-user-id = %v, want [user-42]", got)
	}
	if got := md.Get("x-app-color-tag"); len(got) != 0 {
		t.Fatalf("empty header must be skipped, got %v", got)
	}

	// Nil request and empty header names do not panic.
	if got := HeaderAnnotator("", "X-Custom")(context.Background(), nil); len(got) != 0 {
		t.Fatalf("expected empty metadata for nil request, got %v", got)
	}
}

func TestParalusGatewayAnnotator(t *testing.T) {
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/projects/demo", http.NoBody)
	req.Header.Set(GatewayAPIKey, "sess-token")
	req.Header.Set(APIKey, "key-1")
	req.Header.Set("User-Agent", "gala-test/1.0")
	// APIKeyToken intentionally omitted to verify empty headers are skipped.

	md := ParalusGatewayAnnotator(context.Background(), req)
	checks := map[string]string{
		GatewayRequest: "true",
		GatewayURL:     "/v1/projects/demo",
		GatewayAPIKey:  "sess-token",
		APIKey:         "key-1",
		GatewayMethod:  http.MethodPost,
		UserAgent:      "gala-test/1.0",
		Host:           req.Host,
		RemoteAddr:     req.RemoteAddr,
	}
	for k, want := range checks {
		if got := md.Get(k); len(got) != 1 || got[0] != want {
			t.Fatalf("%s = %v, want [%s]", k, got, want)
		}
	}
	if got := md.Get(APIKeyToken); len(got) != 0 {
		t.Fatalf("empty %s must be skipped, got %v", APIKeyToken, got)
	}

	// Nil request does not panic.
	if got := ParalusGatewayAnnotator(context.Background(), nil); len(got) != 0 {
		t.Fatalf("expected empty metadata for nil request, got %v", got)
	}

	// Nil URL does not panic.
	nilURLReq := &http.Request{Method: http.MethodGet}
	mdNilURL := ParalusGatewayAnnotator(context.Background(), nilURLReq)
	if got := mdNilURL.Get(GatewayURL); len(got) != 0 {
		t.Fatalf("expected empty %s for nil URL, got %v", GatewayURL, got)
	}
	if got := mdNilURL.Get(GatewayRequest); len(got) != 1 || got[0] != "true" {
		t.Fatalf("%s = %v, want [true]", GatewayRequest, got)
	}
}

// TestHeaderAnnotatorRetainsValues verifies order, ownership and repeated configuration.
// TestHeaderAnnotatorRetainsValues 验证值序、切片隔离，以及重复配置同一请求头时的行为。
func TestHeaderAnnotatorRetainsValues(t *testing.T) {
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
	for _, v := range []string{"", "one,two", "one,two"} {
		req.Header.Add("X-Tag", v)
	}
	md := HeaderAnnotator("X-Tag", "x-tag")(t.Context(), req)
	req.Header.Values("X-Tag")[1] = "changed"
	if got := md.Get("x-tag"); !slices.Equal(got, []string{"", "one,two", "one,two"}) {
		t.Fatalf("forwarded values = %q", got)
	}
}
