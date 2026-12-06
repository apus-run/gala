// Package order 是业务代码：只定义业务接口和实现，不 import 任何观测相关的包。
package order

import (
	"context"
	"errors"
	"sync"
)

type Order struct {
	ID     string  `json:"id"`
	Amount float64 `json:"amount"`
}

var ErrNotFound = errors.New("order not found")

// Repo 是业务接口。
type Repo interface {
	Get(ctx context.Context, id string) (Order, error)
	Save(ctx context.Context, o Order) error
}

// MemRepo 是业务实现。
type MemRepo struct {
	mu sync.RWMutex
	m  map[string]Order
}

func NewMemRepo() *MemRepo { return &MemRepo{m: map[string]Order{}} }

func (r *MemRepo) Get(_ context.Context, id string) (Order, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	o, ok := r.m[id]
	if !ok {
		return Order{}, ErrNotFound
	}
	return o, nil
}

func (r *MemRepo) Save(_ context.Context, o Order) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.m[o.ID] = o
	return nil
}
