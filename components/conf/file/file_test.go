package file_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/apus-run/gala/components/conf/file"
)

func TestFile(t *testing.T) {
	dir := t.TempDir()
	const data = `{"port":8080}`
	path := filepath.Join(dir, "app.json")
	for _, name := range []string{path, filepath.Join(dir, ".ignored.json")} {
		if err := os.WriteFile(name, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{path, dir} {
		entries, err := file.NewSource(source).Load()
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 {
			t.Fatalf("Load(%q) returned %d files, want only app.json", source, len(entries))
		}
		got := entries[0]
		if got.Key != "app.json" || got.Format != "json" || got.Path != path || string(got.Value) != data {
			t.Errorf("Load(%q) = %+v", source, got)
		}
	}
}
