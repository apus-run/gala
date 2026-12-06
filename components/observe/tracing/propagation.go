package tracing

import "context"

// Carrier 是跨进程传播的载体（HTTP header、消息头……）。
// 方法集与 OpenTelemetry 的 propagation.TextMapCarrier 相同，可直接传给它。
type Carrier interface {
	Get(key string) string
	Set(key, value string)
	Keys() []string
}

// Propagator 把当前链路注入到 Carrier，或从 Carrier 中恢复链路。
type Propagator interface {
	Inject(ctx context.Context, carrier Carrier)
	Extract(ctx context.Context, carrier Carrier) context.Context
}

// MapCarrier 是基于 map 的 Carrier，适合消息队列的 header。
type MapCarrier map[string]string

func (c MapCarrier) Get(k string) string { return c[k] }
func (c MapCarrier) Set(k, v string)     { c[k] = v }
func (c MapCarrier) Keys() []string {
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	return keys
}
