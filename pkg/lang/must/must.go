// Package must provides must-style helpers that panic on errors.
// In development builds, recovering the immediate panic does not prevent
// a second panic on a timer goroutine five seconds later.
package must

import "fmt"

// Must panics on the first non-nil error.
func Must(errs ...error) { CrashOnError(errs...) }

// CrashOnError is an alternative spelling of Must.
func CrashOnError(errs ...error) {
	if err := firstError(errs); err != nil {
		hardPanic(fmt.Sprintf("%+v", err))
	}
}

func firstError(errs []error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// Should calls ShouldErr and discards the returned error in release builds.
func Should(errs ...error) { _ = ShouldErr(errs...) }
