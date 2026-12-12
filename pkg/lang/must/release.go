//go:build release

package must

// ShouldErr returns the first error in release builds.
// Development builds panic on that error instead.
func ShouldErr(errs ...error) error { return firstError(errs) }

func hardPanic(v any) { panic(v) }
