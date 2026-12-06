// Package db wraps gorm in a context-first Provider for database sessions and transactions | db 包装 gorm，提供以 ctx 贯穿的 Provider 会话与事务抽象.
//
// # Notes | 说明
//
// NewDB accepts any gorm Dialector and always enables TranslateError, so
// driver errors surface as gorm.ErrDuplicatedKey and friends regardless of
// the database in use. DB(ctx) returns a session bound to the caller's
// context. TX uses GORM transactions and nested savepoints by default.
// Pass WithMaster to DB when a read needs the latest committed data.
// NewDB 接受任意 gorm Dialector 并强制开启 TranslateError，驱动错误统一翻译为
// gorm.ErrDuplicatedKey 等，与具体数据库无关。DB(ctx) 返回绑定调用方 context
// 的会话。TX 使用 GORM 事务，嵌套调用默认使用保存点。需要写后读主时，
// 业务可用 DB(ctx, WithMaster()) 显式选择写库。
//
// This module includes store for model CRUD and registry for model migrations.
// Separate modules provide pagination (page), GORM filters (where) and a
// chainable repository (repo).
// store 和 registry 随 db 发布，分别负责模型读写和迁移注册。
// page、where、repo 是独立模块，分别提供分页、GORM 查询条件和链式仓储接口。
//
// # Features | 功能
//
// - Provider: DB / TX / Close, ctx propagation for tracing | Provider：DB / TX / Close，ctx 贯穿用于链路追踪
// - Per-call options: WithMaster, WithTransaction, WithDeleted, WithSelectForUpdate, Debug | 每次调用可选：WithMaster、WithTransaction、WithDeleted、WithSelectForUpdate、Debug
// - Unwrap recovers the underlying *gorm.DB | Unwrap 取回底层 *gorm.DB
//
// # Example | 示例
//
//	p, err := db.NewDB(mysql.Open(dsn)) // driver chosen by the caller | 驱动由调用方选择
//	defer p.Close()
//	err = p.TX(ctx, func(ctx context.Context) error {
//		return p.DB(ctx).Create(&User{Name: "a"}).Error
//	})
package db
