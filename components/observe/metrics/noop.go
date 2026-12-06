package metrics

import (
	"context"
	"sync"
)

// NoopMeterProvider 返回什么都不做的 MeterProvider。
func NoopMeterProvider() MeterProvider { return noopProvider{} }

type noopProvider struct{}

func (noopProvider) Meter(string) Meter { return noopMeter{} }

type noopMeter struct{}

func (noopMeter) Counter(string, ...Option) Counter                          { return noopInst{} }
func (noopMeter) UpDownCounter(string, ...Option) UpDownCounter              { return noopInst{} }
func (noopMeter) Histogram(string, ...Option) Histogram                      { return noopInst{} }
func (noopMeter) Gauge(string, ...Option) Gauge                              { return noopInst{} }
func (noopMeter) ObservableGauge(string, Callback, ...Option) Registration   { return NoopRegistration }
func (noopMeter) ObservableCounter(string, Callback, ...Option) Registration { return NoopRegistration }

type noopInst struct{}

func (noopInst) Add(context.Context, float64, ...Attr)    {}
func (noopInst) Record(context.Context, float64, ...Attr) {}
func (noopInst) Set(context.Context, float64, ...Attr)    {}

// NoopRegistration 的 Unregister 什么都不做。适配器注册失败时返回它。
var NoopRegistration Registration = noopReg{}

type noopReg struct{}

func (noopReg) Unregister() {}

// NewRegistration 把注销函数包装成 Registration，保证 f 最多执行一次。供适配器使用。
func NewRegistration(f func()) Registration { return &onceReg{f: f} }

type onceReg struct {
	once sync.Once
	f    func()
}

func (r *onceReg) Unregister() { r.once.Do(r.f) }
