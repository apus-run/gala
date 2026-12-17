package main

import (
	"context"
	"errors"
	"testing"

	"github.com/apus-run/gala/components/observe/examples/http/order"
	"go.opentelemetry.io/otel/codes"
)

func TestDecoratedRepo(t *testing.T) {
	tr, mr := newTraceRecorder(), newMetricRecorder()
	repo := observeRepo(order.NewMemRepo(), tr, mr)
	ctx := context.Background()

	if err := repo.Save(ctx, order.Order{ID: "A1", Amount: 9.9}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Get(ctx, "missing"); !errors.Is(err, order.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	const m = "order.repo.operation.duration"
	remaining := map[string]string{"OrderRepo.Save": "", "OrderRepo.Get": "not_found"}
	for _, p := range mr.Points(m) {
		op := p.Attrs["operation"]
		want, ok := remaining[op]
		if !ok {
			t.Fatalf("unexpected or duplicate operation %q", op)
		}
		delete(remaining, op)
		if p.Attrs["error.type"] != want {
			t.Fatalf("error.type for %s = %q, want %q", op, p.Attrs["error.type"], want)
		}
		if _, leaked := p.Attrs["order.id"]; leaked {
			t.Fatal("high-cardinality order.id leaked into metric labels")
		}
	}
	if len(remaining) != 0 {
		t.Fatalf("missing operation metrics: %v", remaining)
	}
	get, ok := tr.SpanByName("OrderRepo.Get")
	if !ok || get.Status().Code != codes.Error || spanAttr(get, "order.id") != "missing" {
		t.Fatalf("span: %+v", get)
	}
	save, ok := tr.SpanByName("OrderRepo.Save")
	if !ok || spanAttr(save, "order.amount") != "9.9" {
		t.Fatalf("save span: %+v", save)
	}
}
