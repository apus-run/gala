// 订单服务组合 OTel tracing、Prometheus 指标和带 trace ID 的日志。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"

	"github.com/apus-run/gala/components/observe/adapters/oteltrace"
	"github.com/apus-run/gala/components/observe/adapters/prommetric"
	"github.com/apus-run/gala/components/observe/examples/cache"
	"github.com/apus-run/gala/components/observe/examples/http/metricshttp"
	"github.com/apus-run/gala/components/observe/examples/http/order"
	"github.com/apus-run/gala/components/observe/examples/http/tracinghttp"
	"github.com/apus-run/gala/components/observe/metrics"
	"github.com/apus-run/gala/components/observe/tracing"
)

const service = "order-svc"

func main() {
	if err := run(context.Background(), ":8080"); err != nil {
		slog.Error("exit", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, addr string) error {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	defer ln.Close()
	return serveOrders(ctx, ln)
}

func serveOrders(ctx context.Context, ln net.Listener) error {
	slog.SetDefault(slog.New(tracing.NewLogHandler(slog.NewJSONHandler(os.Stdout, nil))))

	tp, err := setupTracing(ctx)
	if err != nil {
		return err
	}
	defer func() {
		flush, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := tp.Shutdown(flush); err != nil {
			slog.Error("flush spans", "err", err)
		}
	}()
	reg := prometheus.NewRegistry()
	metrics.SetMeterProvider(prommetric.New(reg,
		prommetric.WithConstLabels(prometheus.Labels{"service": service}),
		prommetric.WithTraceIDFunc(tracing.SampledTraceID),
	))

	repo := observeRepo(order.NewMemRepo(), tracing.GlobalTracerProvider(), metrics.GlobalMeterProvider())
	if err := repo.Save(ctx, order.Order{ID: "demo", Amount: 9.9}); err != nil {
		return err
	}
	hot := cache.New("orders")
	defer hot.Close()

	srv := &http.Server{Handler: routes(repo, hot, reg), ReadHeaderTimeout: 5 * time.Second}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	slog.Info("listening", "addr", ln.Addr().String())
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdown)
	}
}

func routes(repo order.Repo, hot *cache.Cache, reg *prometheus.Registry) http.Handler {
	getOrder := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, id := r.Context(), r.PathValue("id")
		value, hit := hot.Get(ctx, id)
		if !hit {
			o, err := repo.Get(ctx, id)
			if errors.Is(err, order.ErrNotFound) {
				slog.InfoContext(ctx, "order not found", "id", id)
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			if err != nil {
				slog.ErrorContext(ctx, "load order", "id", id, "err", err)
				http.Error(w, "could not load order", http.StatusInternalServerError)
				return
			}
			hot.Set(ctx, id, o)
			value = o
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(value); err != nil {
			slog.WarnContext(ctx, "write order", "err", err)
		}
	})
	mux := http.NewServeMux()
	mux.Handle("GET /orders/{id}", tracinghttp.Handler(metricshttp.Handler(getOrder)))
	mux.Handle("GET /metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{EnableOpenMetrics: true}))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	return mux
}

func setupTracing(ctx context.Context) (*sdktrace.TracerProvider, error) {
	opts := []sdktrace.TracerProviderOption{
		sdktrace.WithResource(resource.NewWithAttributes(semconv.SchemaURL, semconv.ServiceName(service))),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(0.1))),
	}
	if os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != "" || os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" {
		exp, err := otlptracegrpc.New(ctx)
		if err != nil {
			return nil, err
		}
		opts = append(opts, sdktrace.WithBatcher(exp))
	}
	tp := sdktrace.NewTracerProvider(opts...)
	tracing.SetTracerProvider(oteltrace.New(tp))
	tracing.SetPropagator(oteltrace.NewPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{}, propagation.Baggage{})))
	return tp, nil
}
