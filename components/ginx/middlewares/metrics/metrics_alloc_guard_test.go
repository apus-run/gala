//go:build !race

// Allocation counts are only meaningful without the race detector, which adds
// bookkeeping allocations of its own. The guard is excluded from race builds
// rather than loosened to a tolerance that would hide regressions.

package metrics

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

type discardResponseWriter struct {
	h http.Header
}

func (d *discardResponseWriter) Header() http.Header       { return d.h }
func (*discardResponseWriter) Write(b []byte) (int, error) { return len(b), nil }
func (*discardResponseWriter) WriteHeader(int)             {}

// Exact allocation counts pinned on Go 1.27 for the metrics middleware hot paths.
// If a toolchain or gin/prometheus upgrade changes these baselines, re-measure
// and update in the same commit after verifying no package regression occurred.
const (
	wantMatchedRouteAllocs   = 2
	wantUnmatchedRouteAllocs = 2
)

func TestMetricsHotPathAllocationsDoNotRegress(t *testing.T) {
	gin.SetMode(gin.ReleaseMode)
	t.Cleanup(func() { gin.SetMode(gin.TestMode) })

	r := gin.New()
	r.Use(Metrics(r))
	r.GET("/ping", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	w := &discardResponseWriter{h: make(http.Header, 4)}
	matchedReq := httptest.NewRequest(http.MethodGet, "/ping", nil)
	unmatchedReq := httptest.NewRequest("CUSTOM_SCAN", "/does-not-exist", nil)

	// Warm gin context pool and Prometheus label caches so measured runs see steady state.
	for range 5 {
		r.ServeHTTP(w, matchedReq)
		r.ServeHTTP(w, unmatchedReq)
	}

	gotMatched := testing.AllocsPerRun(300, func() {
		r.ServeHTTP(w, matchedReq)
	})
	t.Logf("matched route allocations: %.0f", gotMatched)
	if gotMatched != wantMatchedRouteAllocs {
		t.Errorf("matched route allocates %.0f objects, want exactly %d", gotMatched, wantMatchedRouteAllocs)
	}

	gotUnmatched := testing.AllocsPerRun(300, func() {
		r.ServeHTTP(w, unmatchedReq)
	})
	t.Logf("unmatched route allocations: %.0f", gotUnmatched)
	if gotUnmatched != wantUnmatchedRouteAllocs {
		t.Errorf("unmatched route allocates %.0f objects, want exactly %d", gotUnmatched, wantUnmatchedRouteAllocs)
	}
}
