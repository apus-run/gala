package server

import (
	"net/http"
	"testing"
)

func BenchmarkGetRequestMetadata_EmptyCtx(b *testing.B) {
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		_ = GetRequestMetadata(ctx, "X-App-Trace-Id")
	}
}

func BenchmarkExtractRequestHeaders_NoMatch(b *testing.B) {
	ctx := b.Context()
	hdr := http.Header{"Accept": {"application/json"}}
	b.ReportAllocs()
	for b.Loop() {
		_, _ = ExtractRequestHeaders(ctx, DefaultMetadataHeaders, hdr.Values)
	}
}

func BenchmarkExtractRequestHeaders_ThreeMatches(b *testing.B) {
	ctx := b.Context()
	hdr := http.Header{
		"X-App-Trace-Id":  {"trace-123"},
		"X-App-User-Id":   {"user-456"},
		"X-App-Color-Tag": {"canary"},
	}
	b.ReportAllocs()
	for b.Loop() {
		_, _ = ExtractRequestHeaders(ctx, DefaultMetadataHeaders, hdr.Values)
	}
}
