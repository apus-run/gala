// Command members 演示按租户筛选和停用成员。
package main

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"log"
	"net/url"

	"gorm.io/driver/sqlite"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/db/store"
)

func main() {
	if err := run(context.Background()); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	p, err := db.NewDB(sqlite.Open(":memory:"))
	if err != nil {
		return err
	}
	defer p.Close()
	if err := p.DB(ctx).AutoMigrate(&Member{}); err != nil {
		return err
	}
	members := store.NewStore[Member](p)
	rows := []Member{
		{TenantID: "north", Name: "周宁", Active: true, Tags: []string{"go"}},
		{TenantID: "south", Name: "李云", Active: true, Tags: []string{"go"}},
		{TenantID: "north", Name: "林溪", Active: true, Tags: []string{"db", "go"}},
		{TenantID: "north", Name: "陈晨", Active: true, Tags: []string{"db"}},
	}
	if err := members.CreateBatch(ctx, rows); err != nil {
		return err
	}

	const tenantID = "north"
	q := url.Values{"tag": {"go"}, "sort": {"-id"}, "limit": {"1"}}
	show := func(label string) error {
		result, err := listActive(ctx, members, tenantID, q)
		if err != nil {
			return err
		}
		data, err := json.Marshal(result)
		if err != nil {
			return err
		}
		fmt.Printf("%s %s\n", label, data)
		return nil
	}
	if err := show("停用前"); err != nil {
		return err
	}
	if err := disable(ctx, members, tenantID, rows[2].ID); err != nil {
		return err
	}
	return show("停用后")
}
