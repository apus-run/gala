package main

import (
	"fmt"
	"io/fs"
	"sync"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/apus-run/gala/components/rdb"
	"github.com/apus-run/gala/components/rdb/script"
)

func Example() {
	main()
	// Output:
	// 提前领取 []
	// 暂停领取 []
	// 恢复领取 [invoice-7 invoice-8]
	// 订单 A 1 reserved
	// 订单 A 1 duplicate
	// 订单 A 2 conflict
	// 剩余库存 1
}

func connect(t *testing.T, opt *rdb.Options) rdb.Provider {
	t.Helper()
	p, err := rdb.Connect(t.Context(), opt)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	return p
}

func TestExamples(t *testing.T) {
	addr := miniredis.RunT(t).Addr()
	exercise(t, connect(t, options(addr)), connect(t, options(addr)))
}

func exercise(t *testing.T, deploy, exec rdb.Provider) {
	t.Helper()
	base, err := script.LoadFS(files, enqueue, dequeue, reserve)
	require.NoError(t, err)
	push, err := prepare(t.Context(), deploy, base, enqueue)
	require.NoError(t, err)
	pop, err := prepare(t.Context(), deploy, base, dequeue)
	require.NoError(t, err)
	book, err := prepare(t.Context(), deploy, base, reserve)
	require.NoError(t, err)
	db := exec.DB(t.Context())

	t.Run("Wakeups", func(t *testing.T) {
		ctx := t.Context()
		key := []string{"demo:queue"}

		for _, at := range []int{2000, 1000, 3000} {
			require.NoError(t, push.EvalSha(ctx, db, key, at, "a").Err())
		}
		require.NoError(t, push.EvalSha(ctx, db, key, 2000, "b").Err())
		require.NoError(t, push.EvalSha(ctx, db, key, 2000, "c").Err())
		claim := func(sc *rdb.Script, now, limit int) []string {
			t.Helper()
			ids, err := sc.EvalSha(ctx, db, key, now, limit).StringSlice()
			require.NoError(t, err)
			return ids
		}
		require.Empty(t, claim(pop, 999, 10))
		require.Equal(t, []string{"a"}, claim(pop, 1000, 10))
		for _, limit := range []int{-1, 0, 65} {
			require.ErrorContains(t, pop.EvalSha(ctx, db, key, 2000, limit).Err(), "INVALID_BATCH")
		}

		// A failed candidate must never replace the working consumer.
		replace := func(body string) (*rdb.Script, error) {
			t.Helper()
			patch, err := script.LoadMap(map[string]string{dequeue: body})
			require.NoError(t, err)
			candidate, err := base.Override(patch)
			require.NoError(t, err)
			return prepare(ctx, deploy, candidate, dequeue)
		}
		bad, err := replace("return (")
		require.Error(t, err)
		require.Nil(t, bad)
		require.Equal(t, []string{"b"}, claim(pop, 2000, 1))
		paused, err := replace("return {}")
		require.NoError(t, err)
		require.Empty(t, claim(paused, 2000, 10))
		restored, err := prepare(ctx, deploy, base, dequeue)
		require.NoError(t, err)
		require.Equal(t, []string{"c"}, claim(restored, 2000, 10))
		require.Empty(t, claim(restored, 3000, 10))
	})

	t.Run("CompetingConsumers", func(t *testing.T) {
		ctx := t.Context()
		key := []string{"demo:workers"}
		var want []string
		for i := range 32 {
			id := fmt.Sprintf("delivery-%02d", i)
			require.NoError(t, push.EvalSha(ctx, db, key, 1000, id).Err())
			want = append(want, id)
		}
		results := concurrent(t, func(int) ([]string, error) {
			return pop.EvalSha(ctx, db, key, 1000, 5).StringSlice()
		})
		var all []string
		for _, ids := range results {
			require.LessOrEqual(t, len(ids), 5)
			all = append(all, ids...)
		}
		require.ElementsMatch(t, want, all)
	})

	t.Run("Reservation", func(t *testing.T) {
		ctx := t.Context()
		key := []string{"demo:stock"}
		require.NoError(t, db.HSet(ctx, key[0], "available", 3).Err())
		order := func(id string, qty int) (string, error) {
			return book.EvalSha(ctx, db, key, id, qty).Text()
		}
		// Simulate a caller that committed the operation but did not persist its receipt.
		_, err := order("original", 2)
		require.NoError(t, err)
		for _, tc := range []struct {
			id   string
			qty  int
			want string
		}{
			{"original", 2, "duplicate"}, {"original", 1, "conflict"}, {"large", 2, "insufficient"},
		} {
			got, err := order(tc.id, tc.qty)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		}
		for _, qty := range []int{-1, 0} {
			_, err := order("invalid", qty)
			require.ErrorContains(t, err, "INVALID_ORDER")
		}
		left, err := db.HGet(ctx, key[0], "available").Int()
		require.NoError(t, err)
		require.Equal(t, 1, left)
		results := concurrent(t, func(i int) (string, error) {
			return order(fmt.Sprintf("order-%d", i), 1)
		})
		requireOneReservation(t, results, "insufficient")
		left, err = db.HGet(ctx, key[0], "available").Int()
		require.NoError(t, err)
		require.Zero(t, left)
	})

	t.Run("ConcurrentRetries", func(t *testing.T) {
		ctx := t.Context()
		key := []string{"demo:retries"}
		require.NoError(t, db.HSet(ctx, key[0], "available", 1).Err())
		results := concurrent(t, func(int) (string, error) {
			return book.EvalSha(ctx, db, key, "same-order", 1).Text()
		})
		requireOneReservation(t, results, "duplicate")
		left, err := db.HGet(ctx, key[0], "available").Int()
		require.NoError(t, err)
		require.Zero(t, left)
	})
}

func requireOneReservation(t *testing.T, results []string, other string) {
	t.Helper()
	winners := 0
	for _, result := range results {
		if result == "reserved" {
			winners++
		} else {
			require.Equal(t, other, result)
		}
	}
	require.Equal(t, 1, winners)
}

func concurrent[T any](t *testing.T, fn func(int) (T, error)) []T {
	t.Helper()
	var results [8]T
	var errs [8]error
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() {
			<-start
			results[i], errs[i] = fn(i)
		})
	}
	close(start)
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	return results[:]
}

func TestStartup(t *testing.T) {
	s, err := script.LoadFS(files, enqueue)
	require.NoError(t, err)
	ctx := t.Context()
	_, err = prepare(ctx, nil, s, enqueue)
	require.ErrorIs(t, err, rdb.ErrNilClient)
	p := connect(t, options(miniredis.RunT(t).Addr()))
	require.PanicsWithValue(t, fs.ErrNotExist, func() { must(prepare(ctx, p, s, dequeue)) })
}
