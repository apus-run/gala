package main

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/plugin/dbresolver"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/db/store"
	"github.com/apus-run/gala/components/db/where"
)

func Example() {
	if err := run(context.Background()); err != nil {
		panic(err)
	}
	// Output:
	// 会员 7 收到确认，报名号 1
	// 会员 8 未报名，活动没有可用名额
	// 已报名 1 人，剩余 0 个名额
}

func openDB(t *testing.T, dsn string) db.Provider {
	t.Helper()
	p, err := db.NewDB(sqlite.Open(dsn))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	return p
}

func newEvent(t *testing.T, p db.Provider, seats int) Event {
	t.Helper()
	require.NoError(t, migrate(t.Context(), p))
	event := Event{Remaining: seats}
	require.NoError(t, store.NewStore[Event](p).Create(t.Context(), &event))
	return event
}

func TestLastSeat(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "booking.db")
	p := openDB(t, file+"?_journal_mode=WAL&_txlock=immediate&_busy_timeout=0")
	event := newEvent(t, p, 1)

	// 通知方用另一个连接池读取，只能看见已提交的报名。
	reader := openDB(t, file)
	bookings := store.NewStore[Booking](reader)
	var attempts [8]struct {
		id        uint
		confirmed *Booking
		err       error
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range attempts {
		wg.Go(func() {
			<-start
			a := &attempts[i]
			a.id, a.err = book(db.TrackWrites(ctx), p, event.ID, uint(i+1), func(readCtx context.Context, id uint) error {
				var err error
				a.confirmed, err = bookings.Get(readCtx, where.F("id", id))
				return err
			})
		})
	}
	close(start)
	wg.Wait()

	var winner *Booking
	for i, a := range attempts {
		if a.err != nil {
			require.ErrorIs(t, a.err, errNoSeats)
			require.Zero(t, a.id)
			require.Nil(t, a.confirmed)
			continue
		}
		require.Nil(t, winner, "最后一个名额被重复分配")
		require.NotZero(t, a.id)
		winner = &Booking{ID: a.id, EventID: event.ID, MemberID: uint(i + 1)}
		require.Equal(t, winner, a.confirmed)
	}
	require.NotNil(t, winner)

	saved, err := store.NewStore[Event](reader).Get(ctx, where.F("id", event.ID))
	require.NoError(t, err)
	require.Zero(t, saved.Remaining)
	total, rows, err := bookings.List(ctx, where.F("event_id", event.ID))
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Equal(t, []*Booking{winner}, rows)
}

func TestGroupBookingRollback(t *testing.T) {
	ctx := t.Context()
	p := openDB(t, ":memory:")
	event := newEvent(t, p, 1)
	// 两人要求一起参加。第一人的报名成功后，仍要等整组提交才能发通知。
	notify := func(context.Context, uint) error {
		t.Fatal("整组报名失败，不应发出确认")
		return nil
	}
	var firstID uint
	err := p.TX(ctx, func(txCtx context.Context) error {
		var err error
		firstID, err = book(txCtx, p, event.ID, 7, notify)
		if err != nil {
			return err
		}
		_, err = book(txCtx, p, event.ID, 8, notify)
		return err
	}, db.WithMaster())
	require.ErrorIs(t, err, errNoSeats)
	require.NotZero(t, firstID)
	saved, err := store.NewStore[Event](p).Get(ctx, where.F("id", event.ID))
	require.NoError(t, err)
	require.Equal(t, 1, saved.Remaining)
	total, err := store.NewStore[Booking](p).Count(ctx, where.F("event_id", event.ID))
	require.NoError(t, err)
	require.Zero(t, total)
}

func TestConfirmationBeforeReplicaCatchesUp(t *testing.T) {
	ctx := t.Context()
	p := openDB(t, ":memory:")
	event := newEvent(t, p, 1)
	// 独立的只读副本只有表结构，尚未同步本次报名。
	replica := openDB(t, ":memory:")
	require.NoError(t, migrate(ctx, replica))
	pool, err := replica.DB(ctx).DB()
	require.NoError(t, err)
	require.NoError(t, p.DB(ctx).Use(dbresolver.Register(dbresolver.Config{
		Replicas: []gorm.Dialector{sqlite.Dialector{Conn: pool}},
	})))

	bookings := store.NewStore[Booking](p)
	var confirmed *Booking
	id, err := book(db.TrackWrites(ctx), p, event.ID, 7, func(readCtx context.Context, id uint) error {
		var err error
		confirmed, err = bookings.Get(readCtx, where.F("id", id))
		return err
	})
	require.NoError(t, err)
	require.Equal(t, &Booking{ID: id, EventID: event.ID, MemberID: 7}, confirmed)
	// 独立请求默认走副本，实时汇总需要显式读主。
	found, err := bookings.Exists(db.TrackWrites(ctx), where.F("id", id))
	require.NoError(t, err)
	require.False(t, found)
	total, err := bookings.Count(db.ReadFromWriter(ctx), where.F("event_id", event.ID))
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
}

func TestRetryAfterNotificationFailure(t *testing.T) {
	ctx := t.Context()
	p := openDB(t, ":memory:")
	event := newEvent(t, p, 2)

	offline := errors.New("通知服务不可用")
	var pending uint
	id, err := book(ctx, p, event.ID, 7, func(_ context.Context, id uint) error {
		pending = id
		return offline
	})
	require.ErrorIs(t, err, db.ErrAfterCommit)
	require.ErrorIs(t, err, offline)
	require.Zero(t, id)
	row, err := store.NewStore[Booking](p).Get(ctx, where.F("event_id", event.ID, "member_id", 7))
	require.NoError(t, err)
	require.Equal(t, pending, row.ID)

	// 即使客户端重发了报名请求，也不能重复扣减或再次发送通知。
	_, err = book(ctx, p, event.ID, 7, func(context.Context, uint) error {
		t.Fatal("重复报名触发了通知")
		return nil
	})
	require.ErrorIs(t, err, gorm.ErrDuplicatedKey)
	saved, err := store.NewStore[Event](p).Get(ctx, where.F("id", event.ID))
	require.NoError(t, err)
	require.Equal(t, 1, saved.Remaining)
}
