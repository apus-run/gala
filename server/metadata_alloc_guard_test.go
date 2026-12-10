//go:build !race

// Allocation counts are only meaningful without the race detector, which adds
// bookkeeping allocations of its own. The guard is excluded from race builds
// rather than loosened to a tolerance that would hide regressions.

package server

import (
	"context"
	"net/http"
	"testing"
)

// Exact allocation counts pinned on Go 1.27 for the metadata hot paths.
// If a toolchain upgrade changes these baselines, re-measure and update in the
// same commit after verifying no package regression occurred.
const (
	wantGetRequestMetadataEmptyCtxAllocs   = 0
	wantExtractRequestHeadersNoMatchAllocs = 3
	wantExtractRequestHeadersMatchesAllocs = 8
)

func TestMetadataHotPathAllocationsDoNotRegress(t *testing.T) {
	ctx := context.Background()

	gotEmpty := testing.AllocsPerRun(300, func() {
		_ = GetRequestMetadata(ctx, "X-App-Trace-Id")
	})
	if gotEmpty != wantGetRequestMetadataEmptyCtxAllocs {
		t.Errorf("GetRequestMetadata(empty ctx) allocates %.0f objects, want exactly %d",
			gotEmpty, wantGetRequestMetadataEmptyCtxAllocs)
	}

	noMatchHdr := http.Header{"Accept": {"application/json"}}
	gotNoMatch := testing.AllocsPerRun(300, func() {
		_, _ = ExtractRequestHeaders(ctx, DefaultMetadataHeaders, noMatchHdr.Values)
	})
	if gotNoMatch != wantExtractRequestHeadersNoMatchAllocs {
		t.Errorf("ExtractRequestHeaders(no match) allocates %.0f objects, want exactly %d",
			gotNoMatch, wantExtractRequestHeadersNoMatchAllocs)
	}

	matchHdr := http.Header{
		"X-App-Trace-Id":  {"trace-123"},
		"X-App-User-Id":   {"user-456"},
		"X-App-Color-Tag": {"canary"},
	}
	gotMatch := testing.AllocsPerRun(300, func() {
		_, _ = ExtractRequestHeaders(ctx, DefaultMetadataHeaders, matchHdr.Values)
	})
	if gotMatch != wantExtractRequestHeadersMatchesAllocs {
		t.Errorf("ExtractRequestHeaders(three matches) allocates %.0f objects, want exactly %d",
			gotMatch, wantExtractRequestHeadersMatchesAllocs)
	}
}
