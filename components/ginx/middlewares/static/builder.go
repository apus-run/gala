// Package static serves local files from a gin router, aborting the chain
// when a file matches | static 在 gin 路由上提供本地文件，命中文件即中止链.
//
// # Notes | 说明
//
// Builder defaults to serving ./static at "/"; only existing files (or
// directories honoring the index rule) are handled, everything else falls
// through to later routes. Use SetURLPrefix, SetRoot, and SetIndexes to
// customize the behavior. [LocalFile] builds the underlying [ServeFileSystem];
// indexes=false forbids directory listings.
// Builder 默认在 "/" 提供 ./static；只有存在的文件（或遵守 index 规则的目录）
// 会被处理，其余请求继续走后续路由。可通过 SetURLPrefix、SetRoot 和 SetIndexes
// 自定义行为。[LocalFile] 构建底层 [ServeFileSystem]；indexes=false 禁止目录列表。
//
// # Example | 示例
//
//	r.Use(static.NewBuilder().Build())
package static

import (
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/gin-gonic/gin"
)

// Builder assembles the static-file middleware | Builder 组装静态文件中间件.
type Builder struct {
	urlPrefix string
	root      string
	indexes   bool
}

// NewBuilder creates a Builder serving ./static at "/" | NewBuilder 创建在 "/" 提供 ./static 的 Builder。
func NewBuilder() *Builder {
	return &Builder{
		urlPrefix: "/",
		root:      "./static",
	}
}

// SetURLPrefix sets the URL prefix served by the middleware
// | SetURLPrefix 设置中间件服务的 URL 前缀。
func (b *Builder) SetURLPrefix(prefix string) *Builder {
	b.urlPrefix = prefix
	return b
}

// SetRoot sets the local directory root to serve
// | SetRoot 设置提供静态文件的本地根目录。
func (b *Builder) SetRoot(root string) *Builder {
	b.root = root
	return b
}

// SetIndexes controls whether directory listings are allowed
// | SetIndexes 控制是否允许目录列表。
func (b *Builder) SetIndexes(indexes bool) *Builder {
	b.indexes = indexes
	return b
}

// Build returns the middleware serving files under root; requests hitting a
// file abort the chain | Build 返回提供 root 下文件的中间件；命中文件的请求会中止链。
func (b *Builder) Build() gin.HandlerFunc {
	urlPrefix := b.urlPrefix
	fs := LocalFile(b.root, b.indexes)
	fileServer := http.FileServer(fs)
	if urlPrefix != "" {
		fileServer = http.StripPrefix(urlPrefix, fileServer)
	}
	return func(c *gin.Context) {
		if fs.Exists(urlPrefix, c.Request.URL.Path) {
			fileServer.ServeHTTP(c.Writer, c.Request)
			c.Abort()
		}
	}
}

// INDEX is the directory index file name | INDEX 是目录索引文件名.
const INDEX = "index.html"

// ServeFileSystem is a FileSystem that can test existence
// | ServeFileSystem 是能判断文件是否存在的 FileSystem.
type ServeFileSystem interface {
	http.FileSystem
	Exists(prefix string, path string) bool
}

type localFileSystem struct {
	http.FileSystem
	root    string
	indexes bool
}

// LocalFile creates a filesystem rooted at root | LocalFile 创建以 root 为根的文件系统。
func LocalFile(root string, indexes bool) *localFileSystem {
	return &localFileSystem{
		FileSystem: gin.Dir(root, indexes),
		root:       root,
		indexes:    indexes,
	}
}

// Exists reports whether a file exists under prefix, honoring the index rule
// for directories and rejecting path traversal or symlink escape outside root
// | Exists 判断 prefix 下文件是否存在；目录需遵守 index 规则，并拒绝越出 root 的路径穿越与符号链接逃逸。
func (l *localFileSystem) Exists(prefix string, requestPath string) bool {
	p, ok := trimURLPrefix(requestPath, prefix)
	if !ok {
		return false
	}
	clean := path.Clean("/" + p)
	relPath := strings.TrimPrefix(clean, "/")
	absRoot, err := filepath.Abs(l.root)
	if err != nil {
		return false
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return false
	}
	name := filepath.Join(realRoot, filepath.FromSlash(relPath))
	if !isWithinRoot(realRoot, name) {
		return false
	}
	realName, err := filepath.EvalSymlinks(name)
	if err != nil || !isWithinRoot(realRoot, realName) {
		return false
	}
	stats, err := os.Stat(realName)
	if err != nil {
		return false
	}
	if stats.IsDir() {
		if !l.indexes {
			index := filepath.Join(realName, INDEX)
			realIndex, err := filepath.EvalSymlinks(index)
			if err != nil || !isWithinRoot(realRoot, realIndex) {
				return false
			}
			if _, err := os.Stat(realIndex); err != nil {
				return false
			}
		}
	}
	return true
}

func trimURLPrefix(requestPath, prefix string) (string, bool) {
	if prefix == "" || prefix == "/" {
		if !strings.HasPrefix(requestPath, "/") {
			return "", false
		}
		return strings.TrimPrefix(requestPath, "/"), true
	}
	trimmed := strings.TrimSuffix(prefix, "/")
	if requestPath == trimmed {
		return "", true
	}
	if strings.HasPrefix(requestPath, trimmed+"/") {
		return strings.TrimPrefix(requestPath, trimmed), true
	}
	return "", false
}

func isWithinRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
