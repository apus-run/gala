package metrics_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/apus-run/gala/components/observe/metrics"
	"github.com/apus-run/gala/components/observe/metrics/metricstest"
)

type observableProvider struct {
	*metricstest.Recorder
	onRegister, onUnregister func()
}

func (p observableProvider) Meter(scope string) metrics.Meter {
	return observableMeter{p.Recorder.Meter(scope), p}
}

type observableMeter struct {
	metrics.Meter
	provider observableProvider
}

func (m observableMeter) ObservableGauge(name string, cb metrics.Callback, opts ...metrics.Option) metrics.Registration {
	if f := m.provider.onRegister; f != nil {
		f()
	}
	reg := m.Meter.ObservableGauge(name, cb, opts...)
	if f := m.provider.onUnregister; f != nil {
		return metrics.NewRegistration(func() {
			reg.Unregister()
			f()
		})
	}
	return reg
}

func observeOne(_ context.Context, o metrics.Observer) error {
	o.Observe(1)
	return nil
}

func TestGlobalObservableReentrantBackend(t *testing.T) {
	a, b, c := metricstest.New(), metricstest.New(), metricstest.New()
	var reg metrics.Registration
	metrics.SetMeterProvider(observableProvider{Recorder: a, onRegister: func() {
		metrics.SetMeterProvider(observableProvider{Recorder: b, onUnregister: func() { reg.Unregister() }})
	}})
	t.Cleanup(func() { metrics.SetMeterProvider(nil) })

	reg = metrics.GetMeter("test").ObservableGauge("depth", observeOne)
	t.Cleanup(reg.Unregister)
	if a.Sum("depth") != 0 || b.Sum("depth") != 1 {
		t.Fatal("a provider switch during registration must leave one callback on B")
	}
	metrics.SetMeterProvider(observableProvider{Recorder: c, onRegister: func() {
		t.Error("registered on C after B's unregister removed the callback")
	}})
	if b.Sum("depth") != 0 || c.Sum("depth") != 0 {
		t.Fatal("a callback removed during the switch must stay unregistered")
	}
}

func TestGlobalObservableRegistrationPanic(t *testing.T) {
	a, b := metricstest.New(), metricstest.New()
	metrics.SetMeterProvider(observableProvider{Recorder: a, onRegister: func() {
		metrics.SetMeterProvider(b)
		panic("registration failed")
	}})
	t.Cleanup(func() { metrics.SetMeterProvider(nil) })
	func() {
		defer func() {
			if p := recover(); p != "registration failed" {
				t.Errorf("panic = %v, want registration failed", p)
			}
		}()
		metrics.GetMeter("test").ObservableGauge("depth", observeOne)
	}()
	if b.Sum("depth") != 0 {
		t.Error("callback on B survived the failed registration")
	}
	metrics.SetMeterProvider(a)
	if a.Sum("depth") != 0 {
		t.Error("failed registration was rebound to the next provider")
	}
}

func TestGlobalObservableInFlightRegistration(t *testing.T) {
	for _, action := range []string{"switch", "set same provider", "unregister"} {
		t.Run(action, func(t *testing.T) {
			a, b, c := metricstest.New(), metricstest.New(), metricstest.New()
			metrics.SetMeterProvider(a)
			t.Cleanup(func() { metrics.SetMeterProvider(nil) })
			reg := metrics.GetMeter("test").ObservableGauge("depth", observeOne)
			t.Cleanup(reg.Unregister)

			entered, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			slow := observableProvider{Recorder: b, onRegister: func() {
				if calls.Add(1) == 1 {
					close(entered)
					<-resume
				}
			}}
			go func() {
				metrics.SetMeterProvider(slow)
				close(done)
			}()
			<-entered
			var wantB, wantC float64
			switch action {
			case "switch":
				metrics.SetMeterProvider(c)
				wantC = 1
			case "set same provider":
				metrics.SetMeterProvider(slow)
				wantB = 1
			case "unregister":
				reg.Unregister()
			}
			close(resume)
			<-done

			if gotA, gotB, gotC := a.Sum("depth"), b.Sum("depth"), c.Sum("depth"); gotA != 0 || gotB != wantB || gotC != wantC {
				t.Errorf("callbacks on A/B/C = %v/%v/%v, want 0/%v/%v", gotA, gotB, gotC, wantB, wantC)
			}
			reg.Unregister()
			reg.Unregister()
			if b.Sum("depth") != 0 || c.Sum("depth") != 0 {
				t.Fatal("callback leaked after unregister")
			}
		})
	}
}
