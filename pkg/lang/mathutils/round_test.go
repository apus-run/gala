package mathutils_test

import (
	"testing"

	"github.com/apus-run/gala/pkg/lang/mathutils"
)

func TestRoundToDecimal(t *testing.T) {
	for _, tc := range []struct {
		in     float64
		digits int
		want   float64
	}{
		{1.125, 2, 1.13}, {-1.125, 2, -1.13}, {4.5, 0, 5}, {145, -1, 150}, {0, 3, 0},
	} {
		if got := mathutils.RoundToDecimal(tc.in, tc.digits); got != tc.want {
			t.Errorf("RoundToDecimal(%v, %d) = %v, want %v", tc.in, tc.digits, got, tc.want)
		}
	}
}
