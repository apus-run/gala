package db_test

import (
	"context"
	"fmt"

	"github.com/apus-run/gala/components/db"
	"gorm.io/driver/sqlite"
)

func ExampleAfterCommit() {
	type User struct {
		ID   uint
		Name string
	}

	p, err := db.NewDB(sqlite.Open("file:signup-example?mode=memory&cache=shared"))
	if err != nil {
		panic(err)
	}
	defer p.Close()

	ctx := db.TrackWrites(context.Background())
	if err := p.DB(ctx).AutoMigrate(&User{}); err != nil {
		panic(err)
	}
	err = p.TX(ctx, func(txCtx context.Context) error {
		user := User{Name: "林溪"}
		if err := p.DB(txCtx).Create(&user).Error; err != nil {
			return err
		}
		return db.AfterCommit(txCtx, func(readCtx context.Context) error {
			var saved User
			if err := p.DB(readCtx).First(&saved, user.ID).Error; err != nil {
				return err
			}
			fmt.Println("已提交用户:", saved.Name)
			return nil
		})
	})
	if err != nil {
		panic(err)
	}

	// Output:
	// 已提交用户: 林溪
}

func ExampleTxValue() {
	type User struct {
		ID   uint
		Name string
	}
	p, err := db.NewDB(sqlite.Open(":memory:"))
	if err != nil {
		panic(err)
	}
	defer p.Close()

	ctx := context.Background()
	if err := p.DB(ctx).AutoMigrate(&User{}); err != nil {
		panic(err)
	}

	id, err := db.TxValue(ctx, p, func(txCtx context.Context) (uint, error) {
		user := User{Name: "林溪"}
		if err := p.DB(txCtx).Create(&user).Error; err != nil {
			return 0, err
		}
		return user.ID, nil
	}, db.WithMaster())
	if err != nil {
		panic(err)
	}
	fmt.Println("用户 ID:", id)

	// Output:
	// 用户 ID: 1
}
