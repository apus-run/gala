package main

import (
	"context"
	"errors"
	"testing"

	"github.com/apus-run/gala/components/observe/examples/http/order"
	"github.com/apus-run/gala/components/observe/metrics/metricstest"
	"github.com/apus-run/gala/components/observe/tracing"
	"github.com/apus-run/gala/components/observe/tracing/tracingtest"
)

func TestDecoratedRepo(t *testing.T) {
	tr, mr := tracingtest.New(), metricstest.New()
	repo := observeRepo(order.NewMemRepo(), tr, mr)
	ctx := context.Background()

	if err := repo.Save(ctx, order.Order{ID: "A1", Amount: 9.9}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Get(ctx, "missing"); !errors.Is(err, order.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	const m = "order.repo.operation.duration"
	if len(mr.Points(m)) != 2 {
		t.Fatalf("points: %+v", mr.Points(m))
	}
	for _, p := range mr.Points(m) {
		want := map[string]string{"OrderRepo.Save": "", "OrderRepo.Get": "not_found"}[p.Attrs["operation"]]
		if p.Attrs["error.type"] != want {
			t.Fatalf("error.type for %s = %q, want %q", p.Attrs["operation"], p.Attrs["error.type"], want)
		}
		if _, leaked := p.Attrs["order.id"]; leaked {
			t.Fatal("high-cardinality order.id leaked into metric labels")
		}
	}
	get, _ := tr.SpanByName("OrderRepo.Get")
	if get.Status != tracing.StatusError || get.Attrs["order.id"] != "missing" {
		t.Fatalf("span: %+v", get)
	}
	save, _ := tr.SpanByName("OrderRepo.Save")
	if save.Attrs["order.amount"] != "9.9" {
		t.Fatalf("save span: %+v", save)
	}
}
