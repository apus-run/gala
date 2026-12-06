package timeutils_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/apus-run/gala/pkg/lang/timeutils"
)

func TestSleepWaitsFullDuration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const duration = 30 * time.Second
		start := time.Now()
		if err := timeutils.Sleep(t.Context(), duration); err != nil {
			t.Fatalf("Sleep returned %v, want nil", err)
		}
		if elapsed := time.Since(start); elapsed != duration {
			t.Fatalf("Sleep returned after %v, want %v", elapsed, duration)
		}
	})
}

func TestSleepReturnsCancellationCause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const cancelAfter = 2 * time.Second
		errDraining := errors.New("service is draining")
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)

		start := time.Now()
		time.AfterFunc(cancelAfter, func() { cancel(errDraining) })
		err := timeutils.Sleep(ctx, 30*time.Second)
		if elapsed := time.Since(start); elapsed != cancelAfter {
			t.Errorf("Sleep returned after %v, want %v", elapsed, cancelAfter)
		}
		if !errors.Is(err, context.Canceled) || !errors.Is(err, errDraining) {
			t.Errorf("Sleep returned %v, want both context.Canceled and %v", err, errDraining)
		}
	})
}
