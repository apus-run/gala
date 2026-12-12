package timeutils

import "time"

// TimeToOffset returns the UTC offset in seconds at t, including daylight saving.
// TimeToOffset 计算并返回 t 所在时区的 UTC 偏移秒数。
func TimeToOffset(t time.Time) int64 {
	_, offset := t.Zone()
	return int64(offset)
}
