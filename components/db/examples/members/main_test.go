package main

import (
	"context"
	"net/url"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/db/page"
	"github.com/apus-run/gala/components/db/store"
	"github.com/apus-run/gala/components/db/where"
)

func Example() {
	if err := run(context.Background()); err != nil {
		panic(err)
	}
	// Output:
	// 停用前 {"items":[{"id":3,"name":"林溪"}],"total":2,"offset":0,"limit":1}
	// 停用后 {"items":[{"id":1,"name":"周宁"}],"total":1,"offset":0,"limit":1}
}

func seedMembers(t *testing.T, rows []Member) *store.Store[Member] {
	t.Helper()
	p, err := db.NewDB(sqlite.Open(":memory:"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	require.NoError(t, p.DB(t.Context()).AutoMigrate(&Member{}))
	members := store.NewStore[Member](p)
	require.NoError(t, members.CreateBatch(t.Context(), rows))
	return members
}

func TestMemberPages(t *testing.T) {
	ctx := t.Context()
	rows := []Member{
		{TenantID: "north", Name: "Chen", Active: true, Tags: []string{"go"}},
		{TenantID: "north", Name: "Lin", Active: true, Tags: []string{"db", "go"}},
		{TenantID: "south", Name: "Yang", Active: true, Tags: []string{"go"}},
		{TenantID: "north", Name: "Lin", Active: true, Tags: []string{"go"}},
		{TenantID: "north", Name: "Wu", Active: false, Tags: []string{"go"}},
		{TenantID: "north", Name: "Ye", Active: true, Tags: []string{"golang"}},
	}
	members := seedMembers(t, rows)
	// 租户来自已认证的身份，即使请求里给出另一个租户也不会改变范围。
	q := url.Values{"tenant_id": {"south"}, "tag": {"go"}, "sort": {"-name"}, "limit": {"1"}}
	for offset, want := range [][]MemberView{
		{{ID: rows[1].ID, Name: "Lin"}},
		{{ID: rows[3].ID, Name: "Lin"}},
		{{ID: rows[0].ID, Name: "Chen"}},
		{},
	} {
		q.Set("offset", strconv.Itoa(offset))
		got, err := listActive(ctx, members, "north", q)
		require.NoError(t, err)
		require.Equal(t, page.Page[MemberView]{Items: want, Total: 3, Offset: offset, Limit: 1}, got)
	}
}

func TestRejectInvalidMemberQueries(t *testing.T) {
	members := seedMembers(t, []Member{{TenantID: "north", Name: "Chen", Active: true}})
	for _, tc := range []struct {
		tenant string
		query  url.Values
		want   error
	}{
		{"", nil, where.ErrEmptyTenant},
		{"north", url.Values{"sort": {"name desc"}}, where.ErrInvalidSort},
		{"north", url.Values{"sort": {"tenant_id"}}, where.ErrInvalidSort},
		{"north", url.Values{"offset": {"-1"}}, page.ErrInvalidPagination},
		{"north", url.Values{"limit": {"101"}}, page.ErrInvalidPagination},
	} {
		_, err := listActive(t.Context(), members, tc.tenant, tc.query)
		require.ErrorIs(t, err, tc.want, "tenant=%q query=%s", tc.tenant, tc.query.Encode())
	}
}

func TestDisableOnlyOwnMember(t *testing.T) {
	ctx := t.Context()
	rows := []Member{
		{TenantID: "north", Name: "陈晨", Active: true, Tags: []string{"go"}},
		{TenantID: "south", Name: "陈晨", Active: true, Tags: []string{"db"}},
	}
	members := seedMembers(t, rows)
	require.ErrorIs(t, disable(ctx, members, "", rows[0].ID), where.ErrEmptyTenant)
	// UpdateFields 未匹配时也返回 nil，必须读回数据验证归属条件。
	require.NoError(t, disable(ctx, members, "north", rows[1].ID))
	require.NoError(t, disable(ctx, members, "north", rows[0].ID))
	rows[0].Active = false
	for _, row := range rows {
		got, err := members.Get(ctx, where.F("tenant_id", row.TenantID, "id", row.ID))
		require.NoError(t, err)
		require.Equal(t, row, *got)
	}
}
