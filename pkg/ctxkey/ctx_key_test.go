package ctxkey

import (
	"context"
	"testing"
)

type Info struct {
	ID   int64
	Name string
}

var infoKey = NewContextKey[*Info]()

func Name(ctx context.Context) string {
	info, ok := infoKey.FromContext(ctx)
	if !ok || info == nil {
		return ""
	}
	return info.Name
}

func WithInfo(ctx context.Context, id int64, name string) context.Context {
	return infoKey.NewContext(ctx, &Info{
		ID:   id,
		Name: name,
	})
}

func TestCtxCache(t *testing.T) {
	ctx := context.Background()
	ctx = WithInfo(ctx, 1, "test")

	if Name(ctx) != "test" {
		t.Fatalf("expect test, got %s", Name(ctx))
	}
	t.Logf("info: %+v", Name(ctx))
}

func TestFromContextNilAndDistinctKeys(t *testing.T) {
	var nilCtx context.Context
	if v, ok := infoKey.FromContext(nilCtx); ok || v != nil {
		t.Fatalf("expect (nil, false) for nil ctx, got (%v, %v)", v, ok)
	}

	k1 := NewContextKey[string]()
	k2 := NewContextKey[string]()
	ctx := k1.NewContext(context.Background(), "v1")

	if v, ok := k1.FromContext(ctx); !ok || v != "v1" {
		t.Fatalf("expect (v1, true), got (%q, %v)", v, ok)
	}
	if v, ok := k2.FromContext(ctx); ok || v != "" {
		t.Fatalf("distinct key must not collide: got (%q, %v)", v, ok)
	}
}
