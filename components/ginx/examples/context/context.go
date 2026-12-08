// Package context demonstrates core ginx capabilities: typed request accessors
// (HeaderValue, Pagination, GetClientLocale, GetClientTimezoneOffset,
// GetRequestId), request context propagation (WithContext), handler wrappers
// (W, B), envelope vs raw JSON responses, and in-memory file downloads.
// Package context 演示 ginx 根包的核心能力：类型化取参（HeaderValue、Pagination、
// GetClientLocale、GetClientTimezoneOffset、GetRequestId）、请求上下文传递
// （WithContext）、处理器包装（W、B）、信封与原生 JSON 响应以及内存文件下载。
package context

import (
	stdctx "context"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/apus-run/gala/components/ginx"
	"github.com/apus-run/gala/components/ginx/middlewares/requstid"
)

type tenantKey struct{}

// CreateItemReq is the request body bound by ginx.B | CreateItemReq 是 ginx.B 绑定的请求体.
type CreateItemReq struct {
	Name string `json:"name" binding:"required"`
}

// New builds a demo engine showcasing ginx.Context and W/B wrappers.
// New 构建演示 ginx.Context 与 W/B 包装器的示例引擎。
func New() *gin.Engine {
	r := gin.New()
	r.Use(requstid.RequestID())

	// Propagate tenant ID into request context via HeaderValue + WithContext.
	// 用 HeaderValue 与 WithContext 把租户 ID 注入请求上下文。
	r.Use(ginx.Handle(func(ctx *ginx.Context) {
		if tenant := ctx.HeaderValue("X-Tenant-ID").StringOrDefault(""); tenant != "" {
			ctx.WithContext(stdctx.WithValue(ctx.GetContext(), tenantKey{}, tenant))
		}
		ctx.Next()
	}))

	// List endpoint: Pagination + metadata helpers + Success envelope.
	// 列表接口：分页参数防呆 + 客户端元信息读取 + Success 信封响应。
	r.GET("/items", ginx.Handle(func(ctx *ginx.Context) {
		page, pageSize, offset := ctx.Pagination(20, 100)
		tz, _ := ctx.GetClientTimezoneOffset()
		tenant, _ := ctx.GetContext().Value(tenantKey{}).(string)

		ctx.Success(gin.H{
			"page":       page,
			"page_size":  pageSize,
			"offset":     offset,
			"tenant":     tenant,
			"locale":     ctx.GetClientLocale(),
			"tz_offset":  tz,
			"request_id": ctx.GetRequestId(),
		})
	}))

	// Create endpoint: B[Req] binds & validates JSON without leaking raw errors.
	// 创建接口：B[Req] 自动绑定与校验 JSON，失败时不泄露底层校验细节。
	r.POST("/items", ginx.B(func(ctx *ginx.Context, req CreateItemReq) (ginx.Result, error) {
		return ginx.Result{
			Code: ginx.CodeOK,
			Msg:  "created",
			Data: gin.H{"name": req.Name, "request_id": ctx.GetRequestId()},
		}, nil
	}))

	// Export endpoint: in-memory CSV download with RFC 5987 UTF-8 filename.
	// 导出接口：内存 CSV 附件下载，自动做 RFC 5987 中文文件名编码。
	r.GET("/items/export", ginx.Handle(func(ctx *ginx.Context) {
		ctx.Download("商品列表.csv", "text/csv; charset=utf-8", []byte("id,name\n1,apple\n"))
	}))

	// Health endpoint: RawJSON bypasses the Result envelope.
	// 健康检查接口：RawJSON 绕过 Result 信封直接返回自定义结构。
	r.GET("/healthz", ginx.Handle(func(ctx *ginx.Context) {
		ctx.RawJSON(http.StatusOK, gin.H{"status": "ok"})
	}))

	return r
}
