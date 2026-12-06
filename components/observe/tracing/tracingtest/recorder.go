// Package tracingtest 提供内存中的 TracerProvider + Propagator，用于单元测试。
//
//	rec := tracingtest.New()
//	svc := mypkg.New(mypkg.WithTracerProvider(rec))
//	... 调用 ...
//	span, _ := rec.SpanByName("mypkg.Do")
package tracingtest

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apus-run/gala/components/observe/tracing"
)

// SpanData 是一个已结束 span 的快照。
type SpanData struct {
	Scope      string
	Name       string
	Kind       tracing.SpanKind
	TraceID    string
	SpanID     string
	ParentID   string
	Attrs      map[string]string
	Events     []string
	Status     tracing.StatusCode
	StatusDesc string
	Errors     []error
	Links      []tracing.Link
	StartTime  time.Time
	Ended      bool
}

// Recorder 实现 tracing.TracerProvider 和 tracing.Propagator，在内存中记录所有创建的 span。
// 根 span 默认采样，使用序列生成的 TraceID。沿用父级 TraceID 时继承采样位和随机位。
type Recorder struct {
	mu    sync.Mutex
	spans []SpanData
}

var (
	_ tracing.TracerProvider = (*Recorder)(nil)
	_ tracing.Propagator     = (*Recorder)(nil)
)

func New() *Recorder { return &Recorder{} }

// Spans 返回已结束的 span（按结束顺序）。
func (r *Recorder) Spans() []SpanData {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := slices.Clone(r.spans)
	for i := range out {
		s := &out[i]
		s.Attrs = maps.Clone(s.Attrs)
		s.Events = slices.Clone(s.Events)
		s.Errors = slices.Clone(s.Errors)
		s.Links = cloneLinks(s.Links)
	}
	return out
}

func cloneLinks(links []tracing.Link) []tracing.Link {
	out := slices.Clone(links)
	for i := range out {
		out[i].Attrs = slices.Clone(out[i].Attrs)
	}
	return out
}

// Reset 清空已记录的 span。
func (r *Recorder) Reset() {
	r.mu.Lock()
	r.spans = nil
	r.mu.Unlock()
}

// SpanByName 返回第一个同名 span。
func (r *Recorder) SpanByName(name string) (SpanData, bool) {
	for _, s := range r.Spans() {
		if s.Name == name {
			return s, true
		}
	}
	return SpanData{}, false
}

// 各 Recorder 共享进程内的 ID 序列。随机起点降低了不同进程序列重叠的概率。
var idSequence atomic.Uint64

func init() {
	var seed [8]byte
	_, _ = rand.Read(seed[:]) // Go 1.24 起，Read 保证填满缓冲区。
	idSequence.Store(binary.BigEndian.Uint64(seed[:]))
}

func newID() string {
	id := idSequence.Add(1)
	if id == 0 { // W3C 保留全零 ID，计数器回绕时跳过。
		id = idSequence.Add(1)
	}
	return fmt.Sprintf("%016x", id)
}

func (r *Recorder) Tracer(scope string) tracing.Tracer { return tracer{r, scope} }

type tracer struct {
	r     *Recorder
	scope string
}

func (t tracer) Start(ctx context.Context, name string, opts ...tracing.SpanOption) (context.Context, tracing.Span) {
	cfg := tracing.NewSpanConfig(opts...)
	parent := tracing.SpanFromContext(ctx).SpanContext()
	s := &span{r: t.r, data: SpanData{
		Scope: t.scope, Name: name, Kind: cfg.Kind,
		SpanID: newID(), Attrs: map[string]string{},
		Links: cloneLinks(cfg.Links), StartTime: time.Now(),
	}}
	if parent.IsValid() && !cfg.NewRoot {
		s.data.TraceID, s.data.ParentID = parent.TraceID, parent.SpanID
		s.sampled = parent.Sampled
		s.randomTraceID = parent.RandomTraceID
		if s.data.SpanID == parent.SpanID {
			s.data.SpanID = newID()
		}
	} else {
		s.data.TraceID = newID() + newID()
		s.sampled = true
	}
	s.SetAttributes(cfg.Attrs...)
	return tracing.ContextWithSpan(ctx, s), s
}

type span struct {
	r             *Recorder
	sampled       bool
	randomTraceID bool
	mu            sync.Mutex
	data          SpanData
}

func (s *span) End() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data.Ended {
		return
	}
	s.data.Ended = true
	s.r.mu.Lock()
	s.r.spans = append(s.r.spans, s.data)
	s.r.mu.Unlock()
}

func (s *span) SetName(n string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.data.Ended {
		s.data.Name = n
	}
}

func (s *span) SetAttributes(attrs ...slog.Attr) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data.Ended {
		return
	}
	for _, a := range attrs {
		if a.Key == "" {
			continue
		}
		s.data.Attrs[a.Key] = a.Value.Resolve().String()
	}
}

func (s *span) AddEvent(n string, _ ...slog.Attr) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.data.Ended {
		s.data.Events = append(s.data.Events, n)
	}
}

func (s *span) RecordError(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data.Ended {
		return
	}
	s.data.Errors = append(s.data.Errors, err)
	s.data.Status, s.data.StatusDesc = tracing.StatusError, err.Error()
}

func (s *span) SetStatus(c tracing.StatusCode, d string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.data.Ended {
		s.data.Status, s.data.StatusDesc = c, d
	}
}

func (s *span) IsRecording() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.data.Ended
}

// 链路标识和传播位在 Start 时确定，可以并发读取。
func (s *span) SpanContext() tracing.SpanContext {
	return tracing.SpanContext{
		TraceID: s.data.TraceID, SpanID: s.data.SpanID,
		Sampled: s.sampled, RandomTraceID: s.randomTraceID,
	}
}

// ---- propagation（简化版 W3C traceparent）----

const (
	header      = "traceparent"
	sampledFlag = 0x01
	randomFlag  = 0x02
)

func (r *Recorder) Inject(ctx context.Context, c tracing.Carrier) {
	sc := tracing.SpanFromContext(ctx).SpanContext()
	if !sc.IsValid() {
		return
	}
	var flags byte
	if sc.Sampled {
		flags |= sampledFlag
	}
	if sc.RandomTraceID {
		flags |= randomFlag
	}
	c.Set(header, fmt.Sprintf("00-%s-%s-%02x", sc.TraceID, sc.SpanID, flags))
}

// Extract 从 traceparent 恢复父级。消息头缺失或格式无效时返回原 ctx。
func (r *Recorder) Extract(ctx context.Context, c tracing.Carrier) context.Context {
	parts := strings.SplitN(c.Get(header), "-", 5)
	if len(parts) < 4 {
		return ctx
	}
	version, traceID, spanID, flags := parts[0], parts[1], parts[2], parts[3]
	if !isLowerHex(version, 2) || version == "ff" || !isLowerHex(flags, 2) {
		return ctx
	}
	if !isLowerHex(traceID, 32) || strings.Trim(traceID, "0") == "" ||
		!isLowerHex(spanID, 16) || strings.Trim(spanID, "0") == "" {
		return ctx
	}
	bits, _ := strconv.ParseUint(flags, 16, 8)
	// OTel v1.44 的 00 版接受采样位和 TraceID 随机位，也允许单个尾随连字符。
	if version == "00" && (bits > 3 || len(parts) == 5 && parts[4] != "") {
		return ctx
	}
	sc := tracing.SpanContext{
		TraceID: traceID, SpanID: spanID,
		Sampled: bits&sampledFlag != 0, RandomTraceID: bits&randomFlag != 0,
	}
	return tracing.ContextWithSpan(ctx, remote{sc})
}

func isLowerHex(s string, width int) bool {
	if len(s) != width {
		return false
	}
	for _, c := range s {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}

// remote 表示从上游传来的 span，只携带标识。
type remote struct{ sc tracing.SpanContext }

func (remote) IsRecording() bool                    { return false }
func (remote) End()                                 {}
func (remote) SetName(string)                       {}
func (remote) SetAttributes(...slog.Attr)           {}
func (remote) AddEvent(string, ...slog.Attr)        {}
func (remote) RecordError(error)                    {}
func (remote) SetStatus(tracing.StatusCode, string) {}
func (r remote) SpanContext() tracing.SpanContext   { return r.sc }
