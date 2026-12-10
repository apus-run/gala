package metrics

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
)

// A process may mount Metrics on more than one engine; the second call must
// not panic on duplicate registration nor leak another uptime goroutine.
func TestMetricsRegistrablePerEngine(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for range 2 {
		r := gin.New()
		r.Use(Metrics(r))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("want 200 from /metrics, got %d", w.Code)
		}
	}
}

func gatherRequestCountByPath(t *testing.T, targetPath string) map[string]float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	got := make(map[string]float64)
	for _, mf := range families {
		if mf.GetName() != "gin_http_request_count_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			var path, method string
			for _, lp := range m.GetLabel() {
				switch lp.GetName() {
				case "path":
					path = lp.GetValue()
				case "method":
					method = lp.GetValue()
				}
			}
			if path == targetPath {
				got[method] += m.GetCounter().GetValue()
			}
		}
	}
	return got
}

func TestMetrics_MethodCardinalityProtection(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		routePath  = "/cardinality-test"
		webdavPath = "/webdav-test"
	)
	beforeUnmatched := gatherRequestCountByPath(t, "unmatched")
	beforeRoute := gatherRequestCountByPath(t, routePath)
	beforeWebdav := gatherRequestCountByPath(t, webdavPath)
	r := gin.New()
	r.Use(Metrics(r))
	r.Any(routePath, func(c *gin.Context) {
		c.String(http.StatusOK, "ok")
	})
	// Explicitly registered custom method (e.g. WebDAV) is bounded by the route
	// table and recorded verbatim without any extra whitelist option.
	r.Handle("PROPFIND", webdavPath, func(c *gin.Context) {
		c.String(http.StatusOK, "ok")
	})

	// 100 distinct non-standard HTTP methods hitting an existing route or an
	// unknown route never match Gin's method trees -> path="unmatched", method="_OTHER".
	for i := range 100 {
		method := fmt.Sprintf("CUSTOM_%03d", i)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, routePath, nil))
		if w.Code != http.StatusNotFound {
			t.Fatalf("method %s: want 404, got %d", method, w.Code)
		}
	}

	// Standard GET on registered route passes through verbatim.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, routePath, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("method GET: want 200, got %d", w.Code)
	}

	// Explicitly registered PROPFIND passes through verbatim.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("PROPFIND", webdavPath, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("method PROPFIND: want 200, got %d", w.Code)
	}

	afterUnmatched := gatherRequestCountByPath(t, "unmatched")
	if delta := afterUnmatched["_OTHER"] - beforeUnmatched["_OTHER"]; delta != 100 {
		t.Fatalf("expected unmatched/_OTHER to increase by 100, got %v", delta)
	}
	if len(afterUnmatched) != 1 {
		t.Fatalf("expected only _OTHER under unmatched path, got %v", afterUnmatched)
	}

	routeCounts := gatherRequestCountByPath(t, routePath)
	if len(routeCounts) != 1 || routeCounts[http.MethodGet]-beforeRoute[http.MethodGet] != 1 {
		t.Fatalf("unexpected counts for %s: %v (before %v)", routePath, routeCounts, beforeRoute)
	}

	webdavCounts := gatherRequestCountByPath(t, webdavPath)
	if len(webdavCounts) != 1 || webdavCounts["PROPFIND"]-beforeWebdav["PROPFIND"] != 1 {
		t.Fatalf("unexpected counts for %s: %v (before %v)", webdavPath, webdavCounts, beforeWebdav)
	}
}

func TestMetrics_OptionsAndIgnoreFilters(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		customMetricsPath = "/custom-metrics"
		ignoredPath       = "/healthz-ignore"
		normalPath        = "/options-coverage"
	)
	beforeNormal := gatherRequestCountByPath(t, normalPath)

	r := gin.New()
	r.Use(Metrics(
		r,
		WithMetricsPath(customMetricsPath),
		WithIgnoreStatusCodes(http.StatusTeapot),
		WithIgnoreRequestPaths(ignoredPath),
		WithIgnoreRequestMethods("options"),
	))
	r.GET(ignoredPath, func(c *gin.Context) { c.String(http.StatusOK, "ignored") })
	r.GET(normalPath, func(c *gin.Context) { c.String(http.StatusTeapot, "teapot") })
	r.OPTIONS(normalPath, func(c *gin.Context) { c.Status(http.StatusNoContent) })
	r.POST(normalPath, func(c *gin.Context) { c.String(http.StatusCreated, "created") })

	// Custom metrics path serves Prometheus exposition format.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, customMetricsPath, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("custom metrics path status = %d, want 200", w.Code)
	}

	// Ignored path, ignored status code, and ignored method are skipped.
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodGet, ignoredPath, nil),
		httptest.NewRequest(http.MethodGet, normalPath, nil),
		httptest.NewRequest(http.MethodOptions, normalPath, nil),
	} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
	}

	// Recorded POST with headers and content length exercises calcRequestSize header/body loops.
	req := httptest.NewRequest(http.MethodPost, normalPath, nil)
	req.Header.Set("X-Test", "val")
	req.ContentLength = 12
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST status = %d, want 201", rec.Code)
	}

	if got := gatherRequestCountByPath(t, ignoredPath); len(got) != 0 {
		t.Fatalf("ignored path should not be recorded, got %v", got)
	}
	got := gatherRequestCountByPath(t, normalPath)
	if len(got) != 1 || got[http.MethodPost]-beforeNormal[http.MethodPost] != 1 {
		t.Fatalf("expected only POST delta=1 for %s, got %v (before %v)", normalPath, got, beforeNormal)
	}
}
