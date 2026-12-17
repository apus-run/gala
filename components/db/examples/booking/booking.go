package main

import (
	"context"
	"errors"

	"gorm.io/gorm"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/db/registry"
	"github.com/apus-run/gala/components/db/store"
)

type Event struct {
	ID        uint
	Remaining int
}

type Booking struct {
	ID       uint
	EventID  uint `gorm:"uniqueIndex:event_member"`
	MemberID uint `gorm:"uniqueIndex:event_member"`
}

func migrate(ctx context.Context, p db.Provider) error {
	models := registry.NewRegistry()
	models.Register(&Event{})
	models.Register(&Booking{})
	return models.Migrate(p.DB(ctx))
}

var errNoSeats = errors.New("活动没有可用名额")

func book(ctx context.Context, p db.Provider, eventID, memberID uint, notify func(context.Context, uint) error) (uint, error) {
	return db.TxValue(ctx, p, func(txCtx context.Context) (uint, error) {
		// 先写入唯一业务键，即使活动刚好满员，重发请求也能识别为重复报名。
		row := Booking{EventID: eventID, MemberID: memberID}
		if err := store.NewStore[Booking](p).Create(txCtx, &row); err != nil {
			return 0, err
		}

		// 检查余量和扣减由同一条 SQL 完成。未抢到名额时，刚插入的报名也会回滚。
		result := p.DB(txCtx).Model(&Event{}).
			Where("id = ? AND remaining > 0", eventID).
			Update("remaining", gorm.Expr("remaining - 1"))
		if result.Error != nil {
			return 0, result.Error
		}
		if result.RowsAffected == 0 {
			return 0, errNoSeats
		}

		err := db.AfterCommit(txCtx, func(readCtx context.Context) error {
			return notify(readCtx, row.ID)
		})
		return row.ID, err
	}, db.WithMaster())
}
