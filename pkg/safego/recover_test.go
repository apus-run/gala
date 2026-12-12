package safego

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRecover(t *testing.T) {
	t.Run("normal return preserves error", func(t *testing.T) {
		original := errors.New("unchanged")
		err := original
		func() { defer Recover(t.Context(), &err) }()
		assert.ErrorIs(t, err, original)
	})

	t.Run("recover from panic", func(t *testing.T) {
		ctx := context.Background()
		var err error

		func() {
			defer Recover(ctx, &err)
			panic("test panic")
		}()

		assert.Error(t, err)
		assert.Contains(t, err.Error(), "panic occurred")
	})

	t.Run("recover with existing error", func(t *testing.T) {
		ctx := context.Background()
		originalErr := errors.New("original error")
		err := originalErr

		func() {
			defer Recover(ctx, &err)
			panic("test panic")
		}()

		assert.Error(t, err)
		assert.Contains(t, err.Error(), "panic occurred")
		assert.Contains(t, err.Error(), originalErr.Error())
	})
}

func TestRecovery(t *testing.T) {
	t.Run("nil context", func(t *testing.T) {
		defer Recovery(nil)
		panic("no context")
	})

	t.Run("recover from panic", func(t *testing.T) {
		ctx := context.Background()

		func() {
			defer Recovery(ctx)
			panic("test panic")
		}()
		// No assertion needed as Recovery only logs the error
	})
}
