// Package page provides bounded Bun pagination and whitelisted sorting.
package page

import (
	"context"
	"errors"
	"math"
	"strings"

	"github.com/uptrace/bun"
)

// ErrOffsetOverflow signals a page that cannot be addressed by an int offset.
var ErrOffsetOverflow = errors.New("page: offset overflows int")

const (
	DefaultPage     = 1
	DefaultPageSize = 20
	MaxPageSize     = 100
)

// Request carries pagination and sort parameters from API/service layers.
//
//nolint:tagliatelle // Public pagination parameters use snake_case.
type Request struct {
	Page     int    `json:"page" form:"page"`
	PageSize int    `json:"page_size" form:"page_size"`
	SortBy   string `json:"sort_by" form:"sort_by"`
	SortDir  string `json:"sort_dir" form:"sort_dir"`
}

// Normalize bounds the page size and saturates an overflowing offset at math.MaxInt.
func (p Request) Normalize() (page, pageSize, offset int) {
	return p.NormalizeWithMax(MaxPageSize)
}

// NormalizeWithMax applies the custom bound even when using the default size.
func (p Request) NormalizeWithMax(maxPageSize int) (page, pageSize, offset int) {
	page, pageSize, offset, _ = p.normalize(maxPageSize)
	return page, pageSize, offset
}

func (p Request) normalize(maxPageSize int) (page, pageSize, offset int, err error) {
	if maxPageSize <= 0 {
		maxPageSize = MaxPageSize
	}
	page = max(p.Page, DefaultPage)
	pageSize = p.PageSize
	if pageSize <= 0 {
		pageSize = DefaultPageSize
	}
	pageSize = min(pageSize, maxPageSize)
	if page-1 > math.MaxInt/pageSize {
		return page, pageSize, math.MaxInt, ErrOffsetOverflow
	}
	return page, pageSize, (page - 1) * pageSize, nil
}

// Result is the standard paginated query response envelope.
//
//nolint:tagliatelle // Preserve the pagination response wire format.
type Result[T any] struct {
	Items      []T   `json:"items"`
	Total      int64 `json:"total"`
	Page       int   `json:"page"`
	PageSize   int   `json:"page_size"`
	TotalPages int   `json:"total_pages"`
}

// Map converts items in order, preserving pagination and an empty JSON array.
func (r *Result[T]) Map[U any](fn func(T) U) *Result[U] {
	items := make([]U, len(r.Items))
	for i, item := range r.Items {
		items[i] = fn(item)
	}
	return &Result[U]{
		Items:      items,
		Total:      r.Total,
		Page:       r.Page,
		PageSize:   r.PageSize,
		TotalPages: r.TotalPages,
	}
}

// SortWhitelist maps external API sort keys to trusted SQL column identifiers.
type SortWhitelist struct {
	Allowed map[string]string
	Default string
}

// ApplySort applies a whitelisted ORDER BY clause to q, falling back to Default
// whenever sortBy is absent or not in Allowed.
func ApplySort(q *bun.SelectQuery, sortBy, sortDir string, wl SortWhitelist) *bun.SelectQuery {
	if q == nil {
		return nil
	}
	if col, ok := wl.Allowed[strings.TrimSpace(sortBy)]; ok && col != "" {
		dir := "ASC"
		if strings.EqualFold(strings.TrimSpace(sortDir), "desc") {
			dir = "DESC"
		}
		return q.OrderExpr("? "+dir, bun.Ident(col))
	}
	if wl.Default != "" {
		return q.OrderExpr(wl.Default)
	}
	return q
}

// Paginate applies sorting and limits to a clone. A populated *[]T supplies
// WherePK input. For has-many relations, bind an empty *[]T and pass keys
// via Where and bun.List. Reuse queries with bound slices serially.
func Paginate[T any](ctx context.Context, q *bun.SelectQuery, req Request, wl SortWhitelist) (*Result[T], error) {
	if q == nil {
		return nil, errors.New("bdb: nil select query")
	}
	page, pageSize, offset, err := req.normalize(MaxPageSize)
	if err != nil {
		return nil, err
	}
	q = ApplySort(q.Clone(), req.SortBy, req.SortDir, wl).Limit(int64(pageSize)).Offset(int64(offset))

	items, total, err := scanPage[T](ctx, q)
	if err != nil {
		return nil, err
	}

	totalPages := 0
	if total > 0 {
		ps := int64(pageSize)
		totalPages = int(1 + (total-1)/ps)
	}
	return &Result[T]{
		Items:      items,
		Total:      total,
		Page:       page,
		PageSize:   pageSize,
		TotalPages: totalPages,
	}, nil
}

func scanPage[T any](ctx context.Context, q *bun.SelectQuery) (items []T, total int64, err error) {
	items = make([]T, 0)
	model := q.GetModel()
	if model == nil {
		total, err = q.Model(&items).ScanAndCount(ctx)
		return items, total, err
	}
	bound, ok := model.Value().(*[]T)
	if !ok || bound == nil {
		return nil, 0, errors.New("page: bind a pointer to a slice of the requested item type")
	}
	if len(*bound) > 0 {
		// WherePK reads the input slice for both SELECT and COUNT.
		total, err = q.ScanAndCount(ctx, &items)
		return items, total, err
	}
	// Bun needs the original model for has-many relations. Its clone shares
	// the destination, so give it fresh storage for this scan only.
	original := *bound
	defer func() { *bound = original }()
	*bound = items
	total, err = q.ScanAndCount(ctx)
	return *bound, total, err
}
