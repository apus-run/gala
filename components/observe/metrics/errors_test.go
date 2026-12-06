package metrics_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/apus-run/gala/components/observe/metrics"
)

type quotaError struct{ error }

func (quotaError) ErrorType() string { return "quota" }
func (e quotaError) Unwrap() error   { return e.error }

func TestErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"success", nil, ""},
		{"business code takes precedence", fmt.Errorf("upload: %w", quotaError{context.Canceled}), "quota"},
		{"wrapped cancellation", fmt.Errorf("query: %w", context.Canceled), "canceled"},
		{"deadline", context.DeadlineExceeded, "timeout"},
		{"network timeout", &net.OpError{Op: "read", Err: os.ErrDeadlineExceeded}, "timeout"},
		{"other network error", &net.OpError{Op: "dial", Err: errors.New("host-42")}, "*net.OpError"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := metrics.ErrorType(tc.err); got != tc.want {
				t.Errorf("ErrorType(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

func TestDefaultErrorHandlerRestored(t *testing.T) {
	var buf bytes.Buffer
	w := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() {
		log.SetOutput(w)
		metrics.SetErrorHandler(nil)
	})
	var calls int
	metrics.SetErrorHandler(func(error) { calls++ })
	metrics.HandleError(nil)
	metrics.HandleError(errors.New("custom"))
	metrics.SetErrorHandler(nil)
	metrics.HandleError(errors.New("duplicate descriptor"))
	if calls != 1 || !strings.Contains(buf.String(), "metrics: duplicate descriptor") || strings.Contains(buf.String(), "custom") {
		t.Fatalf("custom handler calls=%d, log=%q", calls, buf.String())
	}
}
