package db

import (
	"slices"

	"gorm.io/gorm"
)

// effectSavepoint records the lengths of the pending lists. Hooks and distinct
// write trackers are appended, so rollback can restore both lists by truncation.
// 保存点仅记录两个长度。同一追踪器只登记一次，因此回滚会保留保存点之前已有的写入标记。
type effectSavepoint struct {
	name          string
	hooks, writes int
}

type savepointDriver interface {
	gorm.Dialector
	gorm.SavePointerDialectorInterface
}

// savepointDialector observes GORM's SavePoint and RollbackTo calls, including
// implicit savepoints in CreateInBatches. Each instance belongs to one TX node.
// 适配器只记录当前事务层通过 GORM 接口创建的保存点，包括批量写入的隐式保存点。
type savepointDialector struct {
	savepointDriver
	node *txNode
}

func (d *savepointDialector) Translate(err error) error {
	if translator, ok := d.savepointDriver.(gorm.ErrorTranslator); ok {
		return translator.Translate(err)
	}
	return err
}

// The SQLite and PostgreSQL drivers can leave the SQL error on the session
// while returning nil. An initialized session lets us check both error paths.
// 只有驱动调用和会话都成功，且实际执行了 SQL，才能更新内存中的保存点。
func (d *savepointDialector) exec(tx *gorm.DB, name string, op func(*gorm.DB, string) error) error {
	session := tx.Session(&gorm.Session{Initialized: true})
	session.Dialector = d.savepointDriver
	if err := op(session, name); err != nil {
		return err
	}
	return session.Error
}

func (d *savepointDialector) SavePoint(tx *gorm.DB, name string) error {
	if err := d.exec(tx, name, d.savepointDriver.SavePoint); err != nil || tx.DryRun {
		return err
	}
	n := d.node
	n.mu.Lock()
	defer n.mu.Unlock()
	if e := n.effects; e != nil {
		n.savepoints = append(n.savepoints, effectSavepoint{name, len(e.hooks), len(e.writes)})
	}
	return nil
}

func (d *savepointDialector) RollbackTo(tx *gorm.DB, name string) error {
	if err := d.exec(tx, name, d.savepointDriver.RollbackTo); err != nil || tx.DryRun {
		return err
	}
	n := d.node
	n.mu.Lock()
	defer n.mu.Unlock()
	for i := len(n.savepoints) - 1; i >= 0; i-- {
		sp := n.savepoints[i]
		if sp.name == name {
			e := n.effects
			e.hooks = slices.Delete(e.hooks, sp.hooks, len(e.hooks))
			e.writes = slices.Delete(e.writes, sp.writes, len(e.writes))
			// The target remains valid for another ROLLBACK TO.
			// 数据库保留目标保存点，后建的保存点随此次回滚一起失效。
			n.savepoints = slices.Delete(n.savepoints, i+1, len(n.savepoints))
			break
		}
	}
	return nil
}
