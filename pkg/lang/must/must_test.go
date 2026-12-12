package must

import (
	"errors"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
)

func TestMust_NoErrs(t *testing.T) {
	t.Parallel()

	assert.NotPanics(t, func() {
		Must()
	})
}

func TestMust_AllNilErrs(t *testing.T) {
	t.Parallel()

	assert.NotPanics(t, func() {
		Must(nil, nil, nil)
	})
}

func TestMustFirstError(t *testing.T) {
	// Isolate the delayed crash timer from the rest of the test binary.
	synctest.Test(t, func(t *testing.T) {
		assert.PanicsWithValue(t, "first", func() { Must(nil, errors.New("first"), errors.New("second")) })
	})
}

func TestShouldNoError(t *testing.T) {
	assert.NoError(t, ShouldErr(nil, nil))
	Should()
}
