// Command examples demonstrates a wake-up queue and idempotent stock reservations.
// Run go run ./examples from the rdb module. All data stays in a private miniredis.
package main

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/apus-run/gala/components/rdb"
	"github.com/apus-run/gala/components/rdb/script"
)

//go:embed lua/*.lua
var files embed.FS

const (
	enqueue = "lua/enqueue.lua"
	dequeue = "lua/dequeue.lua"
	reserve = "lua/reserve.lua"
)

func options(addr string) *rdb.Options {
	return &rdb.Options{Addr: addr, MaxRetries: -1, DialerRetries: 1, ContextTimeoutEnabled: true}
}

// Resolve handles when preparing a version. Keep the old handle on any error.
func prepare(ctx context.Context, deploy rdb.Provider, set *script.Set, name string) (*rdb.Script, error) {
	node, ok := rdb.Unwrap(deploy)
	if !ok {
		return nil, rdb.ErrNilClient
	}
	sc, ok := set.Lookup(name)
	if !ok {
		return nil, fs.ErrNotExist
	}
	if err := set.Preload(ctx, node, []string{name}); err != nil {
		return nil, err
	}
	return sc, nil
}

// Only the standalone demo stops on the first unexpected error.
func must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server := must(miniredis.Run())
	defer server.Close()
	deploy := must(rdb.Connect(ctx, options(server.Addr())))
	defer deploy.Close()
	exec := must(rdb.Connect(ctx, options(server.Addr())))
	defer exec.Close()
	db := exec.DB(ctx)

	// Timestamps are logical Unix milliseconds. The queue stores hints only.
	base := must(script.LoadFS(files, enqueue, dequeue))
	push := must(prepare(ctx, deploy, base, enqueue))
	pop := must(prepare(ctx, deploy, base, dequeue))
	queue := []string{"demo:wakeups"}
	must(push.EvalSha(ctx, db, queue, 1000, "invoice-7").Int())
	must(push.EvalSha(ctx, db, queue, 2000, "invoice-7").Int())
	fmt.Println("提前领取", must(pop.EvalSha(ctx, db, queue, 999, 10).StringSlice()))

	// Replace only the consumer while maintenance is in progress.
	patch := must(script.LoadMap(map[string]string{dequeue: "return {}"}))
	paused := must(base.Override(patch))
	pop = must(prepare(ctx, deploy, paused, dequeue))
	must(push.EvalSha(ctx, db, queue, 1100, "invoice-8").Int())
	fmt.Println("暂停领取", must(pop.EvalSha(ctx, db, queue, 1100, 10).StringSlice()))
	pop = must(prepare(ctx, deploy, base, dequeue))
	fmt.Println("恢复领取", must(pop.EvalSha(ctx, db, queue, 1100, 10).StringSlice()))

	stock := must(script.LoadFS(files, reserve))
	book := must(prepare(ctx, deploy, stock, reserve))
	sku := []string{"demo:sale:tea"}
	must(db.HSet(ctx, sku[0], "available", 2).Result())
	for _, qty := range []int{1, 1, 2} {
		fmt.Println("订单 A", qty, must(book.EvalSha(ctx, db, sku, "A", qty).Text()))
	}
	fmt.Println("剩余库存", must(db.HGet(ctx, sku[0], "available").Int()))
}
