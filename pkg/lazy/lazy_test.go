package lazy_test

import (
	"testing"

	"github.com/apus-run/gala/pkg/lazy"
)

func TestValueRebuildsAfterSet(t *testing.T) {
	source := lazy.NewGlobal([]string{"A"})
	builds := 0
	value := lazy.New(source, func(items []string) string {
		builds++
		return items[0]
	})
	if builds != 0 {
		t.Fatal("New called build before Get")
	}
	for range 2 {
		if got := value.Get(); got != "A" {
			t.Fatalf("Get() = %q, want A", got)
		}
	}

	next := []string{"B"}
	source.Set(next)
	if got := source.Load()[0]; got != "B" || builds != 1 {
		t.Fatalf("after Set: source = %q, builds = %d, want B and 1", got, builds)
	}
	if got := value.Get(); got != "B" || builds != 2 {
		t.Fatalf("after Get: value = %q, builds = %d, want B and 2", got, builds)
	}
	source.Set(next)
	if got := value.Get(); got != "B" || builds != 3 {
		t.Fatalf("after setting the same source: value = %q, builds = %d, want B and 3", got, builds)
	}
}

func TestSetInvalidatesZeroSizedSource(t *testing.T) {
	source := lazy.NewGlobal(struct{}{})
	builds := 0
	value := lazy.New(source, func(struct{}) int {
		builds++
		return builds
	})
	if got := value.Get(); got != 1 {
		t.Fatalf("initial Get() = %d, want 1", got)
	}

	for set := 1; set <= 3; set++ {
		source.Set(struct{}{})
		if builds != set {
			t.Fatalf("Set #%d triggered a build", set)
		}
		for range 2 {
			if got := value.Get(); got != set+1 {
				t.Fatalf("Get() after Set #%d = %d, want %d", set, got, set+1)
			}
		}
	}
}

func TestLookupBindsOriginalSourceAfterSet(t *testing.T) {
	source := lazy.NewGlobal("A")
	builds := 0
	value := lazy.New(source, func(s string) string { builds++; return s })
	_, bind := value.Lookup()
	if bind == nil || builds != 0 {
		t.Fatal("cold lookup must leave binding to the caller")
	}
	source.Set("B")
	if got := value.Get(); got != "B" {
		t.Fatal(got)
	}
	if got := bind(); got != "A" {
		t.Fatalf("delayed binding = %q", got)
	}
	if got, bind := value.Lookup(); got != "B" || bind != nil || builds != 2 {
		t.Fatalf("new cache overwritten by delayed binding: value=%q builds=%d", got, builds)
	}
}

func TestSetDuringBuild(t *testing.T) {
	source := lazy.NewGlobal("A")
	started, resume := make(chan struct{}), make(chan struct{})
	value := lazy.New(source, func(s string) string {
		if s == "A" {
			close(started)
			<-resume
		}
		return s
	})

	done := make(chan struct{})
	go func() {
		value.Get()
		close(done)
	}()
	<-started
	source.Set("B")
	close(resume)
	<-done

	if got := value.Get(); got != "B" {
		t.Fatalf("Get() after the old build finished = %q, want B", got)
	}
}
