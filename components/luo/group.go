// Package luo groups routes and applies middleware on top of http.ServeMux | 在 http.ServeMux 之上做路由分组与中间件.
//
// # Notes | 说明
//
// Luo is a grouping layer, not a router: matching stays with the stdlib mux
// (Go 1.22 "METHOD /path/{id}" patterns). Root-group middlewares run before
// routing — they see r.Pattern, but r.PathValue is empty there; middlewares on
// mounted groups run after routing with full path values. Global middlewares
// are compiled once on Freeze or first ServeHTTP (locking global config, while
// explicit Freeze locks all further route and middleware mutations). Custom
// NotFoundHandler and MethodNotAllowedHandler only cover true 404/405 responses;
// path-cleanup redirects stay with the mux.
// luo 是分组层而非路由器：匹配仍由标准库 mux 完成（Go 1.22 的
// "METHOD /path/{id}" 模式）。根组中间件在路由前执行——能看到 r.Pattern，
// 但 r.PathValue 为空；挂载组的中间件在路由后执行，可读路径参数。全局中间件
// 在 Freeze 或首次 ServeHTTP 时预编译一次并锁定全局配置，显式 Freeze 锁定全部路由与中间件修改。
// 自定义 NotFoundHandler 与 MethodNotAllowedHandler 只覆盖真 404/405，
// 路径清理重定向仍交给 mux。
//
// # Features | 功能
//
// - Mount/Host/Group/With scoped middleware stacks | Mount/Host/Group/With 作用域中间件
// - GET/POST/... method helpers and ANY | 各 HTTP 方法辅助与 ANY
// - HandleFiles and HandleRoot edge-case helpers | 静态目录与根路径辅助
// - NotFoundHandler, MethodNotAllowedHandler, AutoOptions | 自定义 404/405 与自动 OPTIONS
// - Freeze precompiled entry and Adapt error-returning handlers | 启动期冻结预编译与 Adapt 错误适配
//
// # Example | 示例
//
//	mux := http.NewServeMux()
//	g := luo.Mount(mux, "/api")
//	g.Use(auth)
//	g.GET("/users/{id}", getUser)
package luo

import (
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/apus-run/gala/pkg/chain"
)

// Group represents a set of routes with associated middleware.
// Group 表示一组路由及其关联的中间件。
type Group struct {
	mux         *http.ServeMux                    // the underlying mux to register the routes to | 注册路由的底层 mux
	host        string                            // optional host constraint for the group | 组的可选主机约束
	basePath    string                            // base path for the group | 组的基础路径
	middlewares []func(http.Handler) http.Handler // middlewares stack | 中间件栈

	// root-level handlers and options | 根级处理器与选项
	notFound         http.HandlerFunc
	methodNotAllowed http.HandlerFunc
	autoOptions      bool

	// precompiled serving entry on the root group | 根组上的预编译服务入口
	entryOnce   sync.Once
	entryLocked atomic.Bool
	frozen      atomic.Bool
	entry       http.Handler
	hasGlobalMW bool

	// root points to the root group for global middleware application.
	// for the root group, root == nil.
	// root 指向根组以应用全局中间件；根组的 root == nil。
	root *Group

	// routesLocked indicates that routes have been registered on this group
	// and no further middlewares may be added directly to it.
	// routesLocked 表示本组已注册路由，不能再直接添加中间件。
	routesLocked bool

	// rootCount captures how many root middlewares were present when this group
	// was created. Used to avoid double-applying root middlewares for per-route wrapping.
	// rootCount 记录创建本组时已有的根中间件数量，避免按路由包装时重复应用根中间件。
	rootCount int
}

// New creates a new Group.
// New 创建新的 Group。
func New(mux *http.ServeMux) *Group {
	return &Group{mux: mux}
}

// Mount creates a new group with a specified base path.
// Mount 以指定基础路径创建新组。
func Mount(mux *http.ServeMux, basePath string) *Group {
	return &Group{mux: mux, basePath: basePath}
}

// Freeze precompiles the global middleware chain and locks the entire router
// against further route, middleware, or handler mutations. Calling Freeze at
// startup is optional; ServeHTTP also precompiles the global entry once on the
// first request and locks global configuration.
// Freeze 预编译全局中间件链并彻底锁定路由器，禁止后续修改路由、中间件或全局处理器。
// 启动时显式调用是可选的；ServeHTTP 也会在首次请求时预编译一次入口并锁定全局配置。
func (g *Group) Freeze() {
	root := g.rootGroup()
	root.frozen.Store(true)
	root.entryOnce.Do(root.compileEntry)
}

func (g *Group) compileEntry() {
	g.entryLocked.Store(true)
	g.hasGlobalMW = len(g.middlewares) > 0

	var base http.Handler = g.mux
	if g.notFound != nil || g.methodNotAllowed != nil || g.autoOptions {
		base = http.HandlerFunc(g.dispatch)
	}
	if g.hasGlobalMW {
		g.entry = chain.Chain(g.middlewares[0], g.middlewares[1:]...)(base)
	} else {
		g.entry = base
	}
}

// ServeHTTP implements the http.Handler interface.
// ServeHTTP 实现 http.Handler 接口。
func (g *Group) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	root := g.rootGroup()
	root.entryOnce.Do(root.compileEntry)

	// When global middlewares exist, pre-populate r.Pattern on a shallow copy
	// so they can inspect the matched pattern before calling next.ServeHTTP.
	// 存在全局中间件时，在浅拷贝上预填 r.Pattern，使其在调用 next 前即可读取匹配模式。
	if root.hasGlobalMW {
		if _, pattern := root.mux.Handler(r); pattern != "" {
			r2 := *r
			r2.Pattern = pattern
			r = &r2
		}
	}

	root.entry.ServeHTTP(w, r)
}

func (g *Group) dispatch(w http.ResponseWriter, r *http.Request) {
	handler, currentPattern := g.mux.Handler(r)
	if currentPattern != "" {
		g.mux.ServeHTTP(w, r)
		return
	}

	// No route matched; probe the synthetic handler once to distinguish 404, 405, and redirects.
	// 未匹配路由；用合成 handler 探测一次，区分真 404、405 与路径重定向。
	probe := &statusRecorder{header: make(http.Header), status: http.StatusOK}
	handler.ServeHTTP(probe, r)

	switch probe.status {
	case http.StatusNotFound:
		if g.notFound != nil {
			g.notFound.ServeHTTP(w, r)
			return
		}
	case http.StatusMethodNotAllowed:
		allow := probe.header.Get("Allow")
		if g.autoOptions {
			if allow == "" {
				allow = http.MethodOptions
			} else if !hasAllowMethod(allow, http.MethodOptions) {
				allow += ", " + http.MethodOptions
			}
			if r.Method == http.MethodOptions {
				w.Header().Set("Allow", allow)
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		if g.methodNotAllowed != nil {
			if allow != "" {
				w.Header().Set("Allow", allow)
			}
			g.methodNotAllowed.ServeHTTP(w, r)
			return
		}
		if g.autoOptions {
			w.Header().Set("Allow", allow)
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}
	}

	// Let the mux handle default 404, default 405, or path-cleanup redirects.
	// 默认 404、默认 405 及路径清理重定向仍交给 mux 处理。
	g.mux.ServeHTTP(w, r)
}

// Group creates a new group with the same middleware stack as the original on top of the existing group.
// Group 在现有组之上创建继承原中间件栈的新组。
func (g *Group) Group() *Group {
	return g.clone()
}

// Mount creates a new group with a specified base path on top of the existing group.
// Mount 在现有组之上以指定基础路径创建新组。
func (g *Group) Mount(basePath string) *Group {
	ng := g.clone()
	ng.basePath += basePath
	return ng
}

// Host creates a child group whose routes only match requests for the given host.
// Host 创建仅匹配指定主机的子组。
func (g *Group) Host(host string) *Group {
	if host == "" || strings.ContainsAny(host, "/ \t\r\n{}") {
		panic("luo: invalid host " + host)
	}
	ng := g.clone()
	ng.host = host
	return ng
}

// Use adds middleware(s) to the Group.
// Middlewares are executed in the order they are added.
// Note: Root-level middlewares (added to the root group) have access to the matched
// route pattern via r.Pattern, but execute before path parameters are parsed.
// Therefore, r.PathValue() will return empty strings in root middlewares.
// Middlewares on mounted groups execute after routing and have full access to path values.
// Use 向组添加中间件，按添加顺序执行。注意：根级中间件可通过 r.Pattern 看到
// 匹配的路由模式，但在路径参数解析之前执行，因此 r.PathValue() 在根中间件中
// 返回空串；挂载组的中间件在路由后执行，可读取全部路径值。
func (g *Group) Use(middleware func(http.Handler) http.Handler, more ...func(http.Handler) http.Handler) {
	if g.root == nil {
		g.ensureGlobalMutable()
	} else {
		g.ensureMutable()
	}
	// disallow adding middlewares after any routes have been registered on this group.
	// 该组注册过路由后不允许再加中间件。
	if g.routesLocked {
		panic("luo: Use called after routes were registered on this group; add middlewares before registering routes or use Group/With for scoped middleware")
	}
	checkMiddlewares(middleware, more)
	g.middlewares = append(g.middlewares, middleware)
	g.middlewares = append(g.middlewares, more...)
}

// With adds new middleware(s) to the Group and returns a new Group with the updated middleware stack.
// The With method is similar to Use, but instead of modifying the current Group,
// it returns a new Group instance with the added middleware(s).
// This allows for creating chain of middleware without affecting the original Group.
// With 向组添加新中间件并返回携带更新后中间件栈的新组。与 Use 类似，但不是
// 修改当前组，而是返回新增中间件后的新组实例，便于构建中间件链而不影响原组。
func (g *Group) With(middleware func(http.Handler) http.Handler, more ...func(http.Handler) http.Handler) *Group {
	checkMiddlewares(middleware, more)
	newMiddlewares := make([]func(http.Handler) http.Handler, len(g.middlewares), len(g.middlewares)+len(more)+1)
	copy(newMiddlewares, g.middlewares)
	newMiddlewares = append(newMiddlewares, middleware)
	newMiddlewares = append(newMiddlewares, more...)
	// preserve root pointer and rootCount | 保留 root 指针与 rootCount
	ng := &Group{
		mux:         g.mux,
		host:        g.host,
		basePath:    g.basePath,
		middlewares: newMiddlewares,
		root:        g.root,
		rootCount:   g.rootCount,
	}
	if ng.root == nil {
		// g is the root, so all g's middlewares are root middlewares
		// g 即根组，其所有中间件都是根中间件
		ng.root = g
		ng.rootCount = len(g.middlewares)
	}
	return ng
}

// Handle adds a new route to the Group's mux, applying all middlewares to the handler.
// Handle 向组的 mux 注册新路由，并给 handler 应用全部中间件。
func (g *Group) Handle(pattern string, handler http.Handler) {
	g.ensureMutable()
	g.lockRoot() // lock group on first route registration | 首次注册路由时锁定本组

	// for file server paths (ending with /), preserve the pattern as-is
	// 对文件服务路径（以 / 结尾）原样保留模式
	if strings.HasSuffix(pattern, "/") {
		fullPath := g.host + g.basePath + pattern
		if matches := reGo122.FindStringSubmatch(pattern); len(matches) > 2 {
			fullPath = matches[1] + " " + g.host + g.basePath + matches[2]
		}
		g.mux.Handle(fullPath, g.wrapMiddleware(handler))
		return
	}
	g.register(pattern, handler.ServeHTTP)
}

// HandleFiles is a helper to serve static files from a directory.
// HandleFiles 是从目录提供静态文件的辅助函数。
func (g *Group) HandleFiles(pattern string, root http.FileSystem) {
	g.ensureMutable()
	g.lockRoot() // lock group on first route registration | 首次注册路由时锁定本组

	// the method part must stay out of the path that gets the mount prefix and is stripped
	// method 部分必须留在路径之外：该路径会被加上挂载前缀并被 strip
	var method string
	if matches := reGo122.FindStringSubmatch(pattern); len(matches) > 2 {
		method = matches[1] + " "
		pattern = matches[2]
	}

	// normalize pattern to always have trailing slash
	// 把模式规范成始终带尾斜杠
	if !strings.HasSuffix(pattern, "/") {
		pattern += "/"
	}

	// build the full path for registration (host stays out of StripPrefix)
	// 构建注册用的完整路径（host 不参与 StripPrefix）
	fullPath := g.basePath + pattern

	if pattern == "/" && g.basePath == "" {
		// root case - serve directly without stripping
		// 根路径场景——直接服务，不做 strip
		g.mux.Handle(method+g.host+"/", g.wrapMiddleware(http.FileServer(root)))
		return
	}

	// for both mounted groups and prefixed paths, strip the fullPath
	// 挂载组与前缀路径都需要 strip 掉 fullPath
	handler := http.StripPrefix(strings.TrimSuffix(fullPath, "/"), http.FileServer(root))
	g.mux.Handle(method+g.host+fullPath, g.wrapMiddleware(handler))
}

// HandleFunc registers the handler function for the given pattern to the Group's mux.
// The handler is wrapped with the Group's middlewares.
// HandleFunc 把处理函数按给定模式注册到组的 mux；handler 会被组的中间件包装。
func (g *Group) HandleFunc(pattern string, handler http.HandlerFunc) {
	g.register(pattern, handler)
}

// Handler returns the handler and the pattern that matches the request.
// It always returns a non-nil handler, see http.ServeMux.Handler documentation for details.
// Handler 返回匹配请求的处理器与模式；始终返回非 nil 处理器，
// 详见 http.ServeMux.Handler 文档。
func (g *Group) Handler(r *http.Request) (h http.Handler, pattern string) {
	return g.mux.Handler(r)
}

// DisableNotFoundHandler has no effect.
//
// Deprecated: this method has no effect.
// DisableNotFoundHandler 无任何效果。
//
// 已废弃：该方法没有效果。
func (g *Group) DisableNotFoundHandler() {}

// NotFoundHandler sets a custom handler for true 404 responses.
// Method mismatches and path-cleanup redirects are handled by http.ServeMux.
// NotFoundHandler 为真 404 响应设置自定义处理器；方法不匹配与路径清理重定向
// 仍由 http.ServeMux 处理。
func (g *Group) NotFoundHandler(handler http.HandlerFunc) {
	g.ensureGlobalMutable()
	// always set on the root group so custom 404 works regardless of which group serves.
	// 始终设置在根组上，保证无论哪个组服务都能生效。
	g.rootGroup().notFound = handler
}

// MethodNotAllowedHandler sets a custom handler for 405 Method Not Allowed responses.
// The Allow header is already populated before the handler is called.
// MethodNotAllowedHandler 为 405 响应设置自定义处理器；调用前已设置好 Allow 头。
func (g *Group) MethodNotAllowedHandler(handler http.HandlerFunc) {
	g.ensureGlobalMutable()
	g.rootGroup().methodNotAllowed = handler
}

// AutoOptions enables automatic 204 No Content responses with an Allow header
// for unmatched OPTIONS requests on existing paths. Explicit OPTIONS routes
// continue to take precedence.
// AutoOptions 为已有路径上未显式注册的 OPTIONS 请求自动返回 204 与 Allow 头；
// 显式注册的 OPTIONS 路由依然优先。
func (g *Group) AutoOptions(enabled bool) {
	g.ensureGlobalMutable()
	g.rootGroup().autoOptions = enabled
}

// matches non-space characters, spaces, then anything, i.e. "GET /path/to/resource"
// 匹配"非空白字符 + 空白 + 其余部分"，即 "GET /path/to/resource"
var reGo122 = regexp.MustCompile(`^(\S+)\s+(.+)$`)

func (g *Group) register(pattern string, handler http.HandlerFunc) {
	g.ensureMutable()
	g.lockRoot() // lock group on first route registration | 首次注册路由时锁定本组
	matches := reGo122.FindStringSubmatch(pattern)
	var path, method string
	if len(matches) > 2 { // path in the form "GET /path/to/resource" | 形如 "GET /path/to/resource" 的路径
		method = matches[1]
		path = matches[2]
		pattern = method + " " + g.host + g.basePath + path
	} else { // path is just "/path/to/resource" | 路径仅为 "/path/to/resource"
		path = pattern
		pattern = g.host + g.basePath + pattern
		// method is not set intentionally here, the request pattern had no method part
		// 有意不设置 method：请求模式本身没有方法部分
	}
	// if the pattern is the root path on / change it to /{$}
	// this keeps handling the root request without becoming a catch-all
	// 根路径 / 改写成 /{$}：既继续处理根请求，又不会变成全捕获
	if path == "/" {
		if method != "" { // preserve the method part if it was set | 有方法部分则保留
			pattern = method + " " + g.host + g.basePath + "/{$}"
		} else {
			pattern = g.host + g.basePath + "/{$}" // no method part, just the path | 无方法部分，仅路径
		}
	}
	g.mux.HandleFunc(pattern, g.wrapMiddleware(handler).ServeHTTP)
}

// Route allows for configuring the Group inside the configureFn function.
// When called on the root group, it automatically creates a new group to avoid
// accidentally modifying the root group's middleware stack.
// Route 在 configureFn 内配置组。在根组上调用时会自动创建子组，
// 避免误改根组的中间件栈。
func (g *Group) Route(configureFn func(*Group)) {
	// if called on root group, auto-create a group for better UX
	// 在根组上调用时自动创建子组，体验更好
	if g.root == nil {
		child := g.Group()
		configureFn(child)
		// if child registered routes, lock root too to prevent Use() after routes
		// 子组注册过路由则同样锁定根组，防止路由之后再 Use()
		if child.routesLocked {
			g.routesLocked = true
		}
		return
	}
	configureFn(g)
}

// HandleRoot adds a handler for the group's root path without trailing slash.
// This avoids the 301 redirect that would occur with a "/" pattern.
// Method parameter can be empty to register for all HTTP methods.
// HandleRoot 为组的根路径（无尾斜杠）添加处理器，避免 "/" 模式产生的 301 重定向。
// method 为空时对所有 HTTP 方法生效。
func (g *Group) HandleRoot(method string, handler http.Handler) {
	g.ensureMutable()
	g.lockRoot() // lock group on first route registration | 首次注册路由时锁定本组

	// Match only the root, including when the group has an empty base path.
	// 基础路径为空或为根路径时，仅匹配根路径。
	path := g.basePath
	if path == "" || path == "/" {
		path = "/{$}"
	}
	pattern := g.host + path

	// add method if specified
	// 指定了 method 则追加
	if method != "" {
		pattern = method + " " + pattern
	}

	g.mux.Handle(pattern, g.wrapMiddleware(handler))
}

// HandleRootFunc is like HandleRoot but takes a handler function.
// HandleRootFunc 与 HandleRoot 类似，但接收处理函数。
func (g *Group) HandleRootFunc(method string, handler http.HandlerFunc) {
	g.HandleRoot(method, handler)
}

// wrapMiddleware applies the registered middlewares to a handler.
// wrapMiddleware 给 handler 应用本组注册的中间件。
func (g *Group) wrapMiddleware(handler http.Handler) http.Handler {
	// root group: don't apply middlewares here, they're applied globally in ServeHTTP
	// 根组：此处不应用中间件，它们在 ServeHTTP 中全局应用
	if g.root == nil {
		return handler
	}

	// child group: apply only middlewares added after mounting (exclude inherited root middlewares)
	// Ensure start doesn't exceed bounds.
	// 子组：只应用挂载之后新增的中间件（排除继承的根中间件），并保证 start 不越界
	start := min(g.rootCount, len(g.middlewares))

	if start == len(g.middlewares) {
		return handler
	}
	return chain.Chain(g.middlewares[start], g.middlewares[start+1:]...)(handler)
}

func (g *Group) clone() *Group {
	// Clip forces copy-on-append on the child without mutating the parent.
	// Clip 让子组写时复制，同时不修改父组字段。
	ng := &Group{
		mux:         g.mux,
		host:        g.host,
		basePath:    g.basePath,
		middlewares: slices.Clip(g.middlewares),
		root:        g.root,
		rootCount:   g.rootCount,
	}
	if ng.root == nil {
		// g is the root, so all g's middlewares are root middlewares
		// g 即根组，其所有中间件都是根中间件
		ng.root = g
		ng.rootCount = len(g.middlewares)
	}
	return ng
}

// Wrap directly wraps the handler with the provided middleware(s).
// Wrap 直接用给定中间件包装 handler。
func Wrap(handler http.Handler, mw1 func(http.Handler) http.Handler, mws ...func(http.Handler) http.Handler) http.Handler {
	checkMiddlewares(mw1, mws)
	return chain.Chain(mw1, mws...)(handler)
}

func (g *Group) rootGroup() *Group {
	if g.root != nil {
		return g.root
	}
	return g
}

func (g *Group) ensureMutable() {
	if g.rootGroup().frozen.Load() {
		panic("luo: cannot modify frozen router")
	}
}

func (g *Group) ensureGlobalMutable() {
	root := g.rootGroup()
	if root.frozen.Load() || root.entryLocked.Load() {
		panic("luo: cannot modify global router configuration after serving has started")
	}
}

// lockRoot marks this group as having registered routes.
// lockRoot 标记该组已注册路由。
func (g *Group) lockRoot() { g.routesLocked = true }

func checkMiddlewares(first func(http.Handler) http.Handler, more []func(http.Handler) http.Handler) {
	if first == nil {
		panic("luo: nil middleware")
	}
	for _, mw := range more {
		if mw == nil {
			panic("luo: nil middleware")
		}
	}
}

func hasAllowMethod(allow, method string) bool {
	for part := range strings.SplitSeq(allow, ",") {
		if strings.TrimSpace(part) == method {
			return true
		}
	}
	return false
}

// statusRecorder is a minimal ResponseWriter that records status and headers.
// Used to probe what the mux would return without actually writing a response.
// statusRecorder 是只记录状态码与响应头的最小 ResponseWriter，
// 用于在不真正写出响应的情况下探测 mux 将返回的结果。
type statusRecorder struct {
	header http.Header
	status int
}

// Header implements http.ResponseWriter's Header | 实现 http.ResponseWriter 的 Header.
func (r *statusRecorder) Header() http.Header {
	return r.header
}

// Write implements http.ResponseWriter, discarding the bytes | 实现 http.ResponseWriter，丢弃写入的字节.
func (r *statusRecorder) Write(b []byte) (int, error) {
	return len(b), nil
}

// WriteHeader implements http.ResponseWriter, recording the status | 实现 http.ResponseWriter，记录状态码.
func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
}
