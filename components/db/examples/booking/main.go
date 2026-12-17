// Command booking 演示活动报名、原子扣减名额和提交后确认。
package main

import (
	"context"
	"errors"
	"fmt"
	"log"

	"gorm.io/driver/sqlite"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/db/store"
	"github.com/apus-run/gala/components/db/where"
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
	if err := migrate(ctx, p); err != nil {
		return err
	}

	events := store.NewStore[Event](p)
	bookings := store.NewStore[Booking](p)
	event := Event{Remaining: 1}
	if err := events.Create(ctx, &event); err != nil {
		return err
	}

	notify := func(readCtx context.Context, id uint) error {
		row, err := bookings.Get(readCtx, where.F("id", id))
		if err != nil {
			return err
		}
		fmt.Printf("会员 %d 收到确认，报名号 %d\n", row.MemberID, row.ID)
		return nil
	}
	for _, memberID := range []uint{7, 8} {
		// 每个请求单独跟踪写入，确认回调也可以读到本次提交。
		_, err := book(db.TrackWrites(ctx), p, event.ID, memberID, notify)
		switch {
		case errors.Is(err, db.ErrAfterCommit):
			return fmt.Errorf("会员 %d 已报名，只需补发通知: %w", memberID, err)
		case errors.Is(err, errNoSeats):
			fmt.Printf("会员 %d 未报名，%v\n", memberID, err)
		case err != nil:
			return err
		}
	}

	// 汇总是独立请求，需要立即看见前面的报名结果。
	readCtx := db.ReadFromWriter(ctx)
	total, err := bookings.Count(readCtx, where.F("event_id", event.ID))
	if err != nil {
		return err
	}
	saved, err := events.Get(readCtx, where.F("id", event.ID))
	if err != nil {
		return err
	}
	fmt.Printf("已报名 %d 人，剩余 %d 个名额\n", total, saved.Remaining)
	return nil
}
