package memory_test

import (
	"testing"
	"time"

	"github.com/apus-run/gala/components/workflows/memory"
	"github.com/apus-run/gala/components/workflows/storetest"
)

func TestStoreContract(t *testing.T) {
	storetest.Run(t, func(_ *testing.T, now func() time.Time) storetest.Store {
		return memory.New(memory.WithSystemClock(now))
	})
}
