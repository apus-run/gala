package main

import (
	"context"
	"net/url"

	"github.com/apus-run/gala/components/db/jsonexpr"
	"github.com/apus-run/gala/components/db/page"
	"github.com/apus-run/gala/components/db/store"
	"github.com/apus-run/gala/components/db/where"
	"github.com/apus-run/gala/pkg/sqljson"
)

type Member struct {
	ID       uint
	TenantID string
	Name     string
	Active   bool
	Tags     sqljson.Array[string] `gorm:"type:json;not null"`
}

type MemberView struct {
	ID   uint   `json:"id"`
	Name string `json:"name"`
}

// tenantID 来自认证层，q 是请求的 r.URL.Query()。
func listActive(ctx context.Context, members *store.Store[Member], tenantID string, q url.Values) (page.Page[MemberView], error) {
	var empty page.Page[MemberView]
	if tenantID == "" {
		return empty, where.ErrEmptyTenant
	}
	window, err := page.ParsePagination(q)
	if err != nil {
		return empty, err
	}
	// 同名时按主键排，避免同一批成员在翻页时出现重复或遗漏。
	sort := "id"
	if field := q.Get("sort"); field != "" {
		sort = field + ",id"
	}
	columns, err := (where.Sortable{"id": "id", "name": "name"}).Parse(sort)
	if err != nil {
		return empty, err
	}
	opts := where.F("tenant_id", tenantID, "active", true).
		O(window.Offset).L(window.Limit).S(columns...)
	if tag := q.Get("tag"); tag != "" {
		opts.C(jsonexpr.At("tags").Contains(tag))
	}
	total, rows, err := members.List(ctx, opts)
	if err != nil {
		return empty, err
	}
	return page.NewPage(rows, total, window).Map(func(m *Member) MemberView {
		return MemberView{ID: m.ID, Name: m.Name}
	}), nil
}

func disable(ctx context.Context, members *store.Store[Member], tenantID string, id uint) error {
	if tenantID == "" {
		return where.ErrEmptyTenant
	}
	filter := where.F("tenant_id", tenantID, "id", id)
	return members.UpdateFields(ctx, filter, map[string]any{"active": false})
}
