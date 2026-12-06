package metrics

import (
	"context"
	"sync"
)

type collectionKey struct{}

type collection struct {
	mu      sync.Mutex
	pending []func()
	closed  bool
}

// RunDuringCollection 供持采集锁的后端执行回调。通过回调 ctx 首次使用的全局同步指标
// 会在回调返回后异步绑定并记录，最早在下次采集时可见。
func (cb Callback) RunDuringCollection(ctx context.Context, o Observer) error {
	c := &collection{}
	defer func() {
		c.mu.Lock()
		pending := c.pending
		c.closed, c.pending = true, nil
		c.mu.Unlock()
		if len(pending) > 0 {
			go func() {
				for _, record := range pending {
					record()
				}
			}()
		}
	}()
	return cb(context.WithValue(ctx, collectionKey{}, c), o)
}

func (c *collection) deferRecord(f func()) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	c.pending = append(c.pending, f)
	return true
}
