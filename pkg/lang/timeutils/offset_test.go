package timeutils

import (
	"testing"
	"time"
)

func TestTimeToOffsetUsesInstantAndLocation(t *testing.T) {
	for _, seconds := range []int{8 * 3600, -6 * 3600, 0} {
		ts := time.Unix(0, 0).In(time.FixedZone("CST", seconds))
		if got := TimeToOffset(ts); got != int64(seconds) {
			t.Fatalf("CST offset = %d, want %d", got, seconds)
		}
	}
}
