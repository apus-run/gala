// Package page defines pagination parameters, normalization and results.
// Package page 定义分页参数、归一规则与查询结果。
//
// where, repo and store share this single set of rules: defaults, the cap and
// offset overflow handling are defined only here. The package itself does not
// depend on gorm.
// where、repo、store 共用这一份规则，默认值、上限与偏移溢出只在这里定义。
// 包本身不依赖 gorm。
//
// [NewPage], [NewSimplePage] and both Map methods return a non-nil Items slice.
// [encoding/json] encodes []string items as an array and []byte items as a
// Base64 string. On empty pages these encode as [] and "" respectively.
// NewPage、NewSimplePage 和两个 Map 方法返回的 Items 都是非 nil 切片。
// encoding/json 将 []string 编码为数组，空页的 items 是 []。
// []byte 编码为 Base64 字符串，空字节页的 items 是 ""。
package page

import (
	"errors"
	"math"
)

const (
	// DefaultLimit is used when no positive limit is given | DefaultLimit 是未指定正条数时使用的默认值。
	DefaultLimit = 20
	// MaxLimit is the maximum number of rows per page | MaxLimit 是分页条数的上限。
	MaxLimit = 100

	// DefaultSize preserves the page-size name | DefaultSize 保留原页大小常量名称。
	DefaultSize = DefaultLimit
	// MaxSize preserves the page-size name | MaxSize 保留原页大小上限常量名称。
	MaxSize = MaxLimit
)

// Pagination describes a bounded offset-based query. Normalize it before use.
// Pagination 表示按偏移量读取有限条记录的查询参数，使用前调用 Normalize。
type Pagination struct {
	Offset int `json:"offset"`
	Limit  int `json:"limit"`
}

// Normalize returns a copy with a nonnegative offset and a limit in [1, MaxLimit].
// A nonpositive limit uses DefaultLimit; zero never means an unbounded query.
// Normalize 返回归一后的副本：负偏移取 0，非正条数取默认值，超过上限的条数截断。
// 条数为零不表示无限制查询。
func (p Pagination) Normalize() Pagination {
	if p.Offset < 0 {
		p.Offset = 0
	}
	switch {
	case p.Limit <= 0:
		p.Limit = DefaultLimit
	case p.Limit > MaxLimit:
		p.Limit = MaxLimit
	}
	return p
}

// FromPage converts a one-based page number and size into normalized pagination.
// Page numbers below 1 use page 1; size follows Normalize. Offset overflow returns
// an error and a zero Pagination. HTTP callers should validate explicit input
// before calling this function when invalid values must be rejected.
// FromPage 将页码和条数转换成归一后的分页参数：页码小于 1 按第 1 页处理，条数
// 遵循 Normalize；偏移溢出时返回错误和零值。HTTP 层按需先校验显式输入。
func FromPage(page, size int) (Pagination, error) {
	p := (Pagination{Limit: size}).Normalize()
	if page <= 1 {
		return p, nil
	}
	if page-1 > math.MaxInt/p.Limit {
		return Pagination{}, errors.New("page: offset overflows int")
	}
	p.Offset = (page - 1) * p.Limit
	return p, nil
}

// Page contains one page of items and the total number of matching records.
// Total is a count, not a sentinel for an uncounted query.
// Page 包含一页数据和全部匹配记录的总数；Total 不用于表示未执行计数。
type Page[T any] struct {
	Items  []T   `json:"items"`
	Total  int64 `json:"total"`
	Offset int   `json:"offset"`
	Limit  int   `json:"limit"`
}

// NewPage assembles a result using the pagination actually used by the query.
// It preserves the count and pagination, converts nil items to an empty slice,
// and uses non-nil slices as supplied.
// NewPage 使用查询实际使用的分页参数组装结果，保留总数和分页值。
// nil 数据转为空切片，已有切片按原样复用。
func NewPage[T any](items []T, total int64, p Pagination) Page[T] {
	if items == nil {
		items = []T{}
	}
	return Page[T]{
		Items:  items,
		Total:  total,
		Offset: p.Offset,
		Limit:  p.Limit,
	}
}

// Map applies fn to each item in order and returns a new page with the same
// total, offset and limit. An empty result has a non-nil Items slice.
// Map 按原顺序转换每一项，保留总数、偏移和条数。空页的 Items 为空切片。
func (p Page[T]) Map[U any](fn func(T) U) Page[U] {
	return Page[U]{
		Items:  mapItems(p.Items, fn),
		Total:  p.Total,
		Offset: p.Offset,
		Limit:  p.Limit,
	}
}

// SimplePage holds one page and reports whether another matching row follows.
// SimplePage 包含当前页的数据和是否还有下一页的标记。
type SimplePage[T any] struct {
	Items   []T  `json:"items"`
	Offset  int  `json:"offset"`
	Limit   int  `json:"limit"`
	HasMore bool `json:"has_more"`
}

// NewSimplePage builds a page from rows fetched with a limit of p.Limit+1.
// Normalize request parameters before querying and pass the actual page window.
// A zero query limit produces an empty page.
// NewSimplePage 用额外读取的一行判断是否还有下一页。先归一请求参数，传入多取一行前的实际分页范围。
func NewSimplePage[T any](rows []T, p Pagination) SimplePage[T] {
	if rows == nil {
		rows = []T{}
	}
	n := min(len(rows), max(0, p.Limit))
	return SimplePage[T]{
		Items:   rows[:n:n],
		Offset:  p.Offset,
		Limit:   p.Limit,
		HasMore: p.Limit > 0 && len(rows) > p.Limit,
	}
}

// NextCursor calls position once on the last visible item when another page follows.
// Empty and final pages return the zero value of C and false without calling position.
// NextCursor 在有下一页时对最后一条可见记录调用一次 position。空页或末页返回 C 的零值和 false。
func (p SimplePage[T]) NextCursor[C any](position func(T) C) (C, bool) {
	if !p.HasMore || len(p.Items) == 0 {
		var zero C
		return zero, false
	}
	return position(p.Items[len(p.Items)-1]), true
}

// Map applies fn to the visible items in order and returns a new page with the
// same offset, limit and HasMore. An empty result has a non-nil Items slice.
// Map 按原顺序转换可见记录，保留偏移、条数和查询得到的 HasMore。空页的 Items 为空切片。
func (p SimplePage[T]) Map[U any](fn func(T) U) SimplePage[U] {
	return SimplePage[U]{
		Items:   mapItems(p.Items, fn),
		Offset:  p.Offset,
		Limit:   p.Limit,
		HasMore: p.HasMore,
	}
}

func mapItems[T, U any](items []T, fn func(T) U) []U {
	mapped := make([]U, len(items))
	for i, item := range items {
		mapped[i] = fn(item)
	}
	return mapped
}

// Params holds the page parameters.
//
// The zero value is valid: Page=0 and Size=0 are treated as page 1 with
// DefaultSize rows. Normalization happens inside Limit, Offset and NewMeta,
// so callers never need to normalize first; there is no "an unnormalized
// Params is unusable" precondition.
// Params 是页码参数。
//
// 零值合法：Page=0、Size=0 按第 1 页、DefaultSize 条处理。归一发生在 Limit、
// Offset、NewMeta 内部，调用方不需要先归一，也不存在「未归一的 Params 不可用」
// 这种前置条件。
type Params struct {
	Page int
	Size int
}

// Limit returns the normalized per-page size: Size<1 becomes DefaultSize and
// Size>MaxSize becomes MaxSize.
// Limit 返回归一后的每页条数：Size<1 取 DefaultSize，Size>MaxSize 取 MaxSize。
func (p Params) Limit() int {
	return (Pagination{Limit: p.Size}).Normalize().Limit
}

// Pagination returns the offset and limit used by queries. An overflowing
// offset saturates at math.MaxInt. Use FromPage to report overflow to a caller.
func (p Params) Pagination() Pagination {
	result, err := FromPage(p.Page, p.Size)
	if err != nil {
		return Pagination{Offset: math.MaxInt, Limit: p.Limit()}
	}
	return result
}

// Offset returns the normalized offset.
//
// When the page number is large enough to overflow the multiplication, it
// saturates at math.MaxInt, which means "past the last page" instead of a
// negative offset.
// Offset 返回归一后的偏移量。
//
// 页码大到乘法会溢出时饱和到 math.MaxInt，等价于「超出末页」，不会变成负偏移。
func (p Params) Offset() int {
	return p.Pagination().Offset
}

// Meta is the pagination metadata; its JSON shape matches the former
// repo.PaginationMeta.
// Meta 是分页元数据，JSON 形状与原来的 repo.PaginationMeta 一致。
type Meta struct {
	Page       int   `json:"page"`
	PerPage    int   `json:"per_page"`
	Total      int64 `json:"total"`
	TotalPages int   `json:"total_pages"`
	HasNext    bool  `json:"has_next"`
	HasPrev    bool  `json:"has_prev"`
}

// NewMeta builds metadata from the page parameters and the total count.
//
// TotalPages rounds up; HasNext is Page < TotalPages, so the last page never
// reports a next page by mistake.
// NewMeta 按页码参数与总数生成元数据。
//
// TotalPages 向上取整；HasNext 是 Page < TotalPages，末页不会误报有下一页。
func NewMeta(p Params, total int64) Meta {
	if total < 0 {
		total = 0
	}

	current := p.Page
	if current < 1 {
		current = 1
	}
	size := p.Limit()

	var totalPages int
	if total > 0 {
		pages := 1 + (total-1)/int64(size)
		totalPages = int(min(pages, int64(math.MaxInt)))
	}

	return Meta{
		Page:       current,
		PerPage:    size,
		Total:      total,
		TotalPages: totalPages,
		HasNext:    current < totalPages,
		HasPrev:    current > 1,
	}
}
