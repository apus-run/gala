package static

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestStaticMiddlewareServesFilesAndFallsThrough(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	r := gin.New()
	r.Use(NewBuilder().SetURLPrefix("/static").SetRoot(dir).Build())
	r.GET("/api", func(c *gin.Context) { c.String(http.StatusOK, "api") })

	// Existing file is served and aborts chain.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/static/hello.txt", nil))
	if w.Code != http.StatusOK || w.Body.String() != "hello" {
		t.Fatalf("got %d %q, want 200 \"hello\"", w.Code, w.Body.String())
	}

	// Non-matching path falls through to routes.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api", nil))
	if w.Code != http.StatusOK || w.Body.String() != "api" {
		t.Fatalf("got %d %q, want 200 \"api\"", w.Code, w.Body.String())
	}

	// Directory without index.html does not match when indexes=false.
	fs := LocalFile(dir, false)
	if fs.Exists("/static", "/static/sub") {
		t.Fatal("expected directory without index.html to return false when indexes=false")
	}
}

func TestLocalFileRejectsPathTraversal(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "public")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "secret.txt"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	fs := LocalFile(root, false)
	if fs.Exists("/", "/../secret.txt") {
		t.Fatal("path traversal outside root must not match")
	}
	// Prefix boundary: /static must not match /static2/hello.txt.
	if err := os.WriteFile(filepath.Join(root, "2", "hello.txt"), []byte("x"), 0o644); err == nil {
		if fs.Exists("/static", "/static2/hello.txt") {
			t.Fatal("prefix boundary mismatch must not match")
		}
	}
	// Symlink pointing outside root must be rejected.
	linkPath := filepath.Join(root, "escape.txt")
	if err := os.Symlink(filepath.Join(parent, "secret.txt"), linkPath); err == nil {
		if fs.Exists("/", "/escape.txt") {
			t.Fatal("symlink escaping root must not match")
		}
	}
}
