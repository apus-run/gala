package mq

import (
	"slices"
	"strings"

	"github.com/apus-run/gala/components/mq"
	"github.com/apus-run/gala/pkg/encoding"
	_ "github.com/apus-run/gala/pkg/encoding/json"
	"github.com/apus-run/gala/server"
	"github.com/apus-run/gala/server/middleware"
)

// ConsumerBuilder builds an mq.Consumer from a ConsumerConfig.
// ConsumerBuilder 根据 ConsumerConfig 构造一个 mq.Consumer。
type ConsumerBuilder func(mq.ConsumerConfig) (mq.Consumer, error)

// ServerOption configures ServerOptions.
// ServerOption 用于配置 ServerOptions 的选项接口。
type ServerOption interface {
	apply(*ServerOptions)
}

// ServerOptionFunc adapts a plain function to ServerOption.
// ServerOptionFunc 将普通函数适配为 ServerOption。
type ServerOptionFunc func(*ServerOptions)

func (f ServerOptionFunc) apply(o *ServerOptions) {
	f(o)
}

// ServerOptions holds the configuration for constructing a [Server].
// ServerOptions 保存构造 [Server] 所需的配置选项。
type ServerOptions struct {
	builder         ConsumerBuilder
	codec           encoding.Codec
	codecName       string
	metadataHeaders []string
	middlewares     []middleware.Middleware
	disableScope    bool
	defaultCfg      mq.ConsumerConfig
}

// DefaultOptions returns a new ServerOptions with package defaults.
// DefaultOptions 返回包含包默认值的 ServerOptions。
func DefaultOptions() *ServerOptions {
	return &ServerOptions{
		codecName:       "json",
		metadataHeaders: slices.Clone(server.DefaultMetadataHeaders),
	}
}

// NewOptions builds ServerOptions from defaults and applies opts in order.
// NewOptions 从默认值出发按顺序应用 opts 构造 ServerOptions。
func NewOptions(opts ...ServerOption) *ServerOptions {
	o := DefaultOptions()
	o.Apply(opts...)
	return o
}

// Apply applies opts in place, ignoring any nil options.
// Apply 按顺序原地应用选项，自动忽略 nil 选项。
func (o *ServerOptions) Apply(opts ...ServerOption) {
	for _, opt := range opts {
		if opt != nil {
			opt.apply(o)
		}
	}
}

func resolveCodec(explicit encoding.Codec, name string) encoding.Codec {
	if explicit != nil {
		return explicit
	}
	if name != "" {
		return encoding.GetCodec(name)
	}
	return nil
}

// WithFactory injects an mq.Factory used to create consumers for registered
// subscriptions; nil is ignored.
// WithFactory 注入用于创建消费者的 mq.Factory（nil 忽略）。
func WithFactory(f mq.Factory) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		if f == nil {
			return
		}
		o.builder = f.NewConsumer
	})
}

// WithConsumerBuilder injects a custom ConsumerBuilder; nil is ignored.
// WithConsumerBuilder 注入自定义消费者构造函数（nil 忽略）。
func WithConsumerBuilder(fn ConsumerBuilder) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		if fn == nil {
			return
		}
		o.builder = fn
	})
}

// WithCodec sets the default encoding.Codec for typed subscribers; nil is ignored.
// WithCodec 设置泛型订阅的默认编解码器（nil 忽略）。
func WithCodec(c encoding.Codec) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		if c == nil {
			return
		}
		o.codec = c
		o.codecName = ""
	})
}

// WithCodecName selects a registered codec by name (default "json").
// WithCodecName 按注册名选择编解码器（默认 "json"）。
func WithCodecName(name string) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.codec = nil
		o.codecName = strings.ToLower(strings.TrimSpace(name))
	})
}

// WithMetadataHeaders configures message properties extracted into
// server.RequestMetadata. Passing no arguments disables automatic extraction.
// WithMetadataHeaders 设置自动提取到 server.RequestMetadata 的消息属性；不传参数即禁用。
func WithMetadataHeaders(headers ...string) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.metadataHeaders = slices.Clone(headers)
	})
}

// WithMiddlewares appends protocol-independent Gala middlewares executed from
// outermost to innermost for every delivered message. Nil entries are skipped.
// WithMiddlewares 追加 Gala 协议无关中间件，按传入顺序从外到内执行，自动跳过 nil。
func WithMiddlewares(mws ...middleware.Middleware) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		for _, mw := range mws {
			if mw != nil {
				o.middlewares = append(o.middlewares, mw)
			}
		}
	})
}

// WithDisableScope controls whether handlers are automatically wrapped with
// mq.WithScope. By default (false), mq.WithScope is applied to every handler.
// WithDisableScope 控制是否禁用自动 mq.WithScope 包装（默认启用）。
func WithDisableScope(disable bool) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.disableScope = disable
	})
}

// WithDefaultConfig supplies default mq.ConsumerConfig fields merged into
// every factory-created subscription when the subscription leaves fields zero.
// WithDefaultConfig 为所有通过 Factory 注册的订阅提供默认配置字段。
func WithDefaultConfig(cfg mq.ConsumerConfig) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		cfg.Addr = slices.Clone(cfg.Addr)
		o.defaultCfg = cfg
	})
}

// SubOption configures a single subscription registration.
// SubOption 用于配置单条订阅的选项接口。
type SubOption interface {
	applySub(*subOptions)
}

// SubOptionFunc adapts a plain function to SubOption.
// SubOptionFunc 将普通函数适配为 SubOption。
type SubOptionFunc func(*subOptions)

func (f SubOptionFunc) applySub(o *subOptions) {
	f(o)
}

type subOptions struct {
	key         string
	codec       encoding.Codec
	codecName   string
	middlewares []middleware.Middleware
}

func applySubOptions(opts ...SubOption) subOptions {
	var o subOptions
	for _, opt := range opts {
		if opt != nil {
			opt.applySub(&o)
		}
	}
	return o
}

// WithSubKey explicitly sets the unique key identifying a subscription.
// When omitted, the key is derived from topic and consumer group.
// WithSubKey 显式指定订阅唯一键；未设置时由 topic 与 consumer group 自动推导。
func WithSubKey(key string) SubOption {
	return SubOptionFunc(func(o *subOptions) {
		o.key = key
	})
}

// WithSubCodec overrides the encoding.Codec for a single typed subscription;
// nil is ignored.
// WithSubCodec 覆盖单条泛型订阅的编解码器（nil 忽略）。
func WithSubCodec(c encoding.Codec) SubOption {
	return SubOptionFunc(func(o *subOptions) {
		if c == nil {
			return
		}
		o.codec = c
		o.codecName = ""
	})
}

// WithSubCodecName selects a registered encoding.Codec by name for a single
// typed subscription.
// WithSubCodecName 按注册名覆盖单条泛型订阅的编解码器。
func WithSubCodecName(name string) SubOption {
	return SubOptionFunc(func(o *subOptions) {
		o.codec = nil
		o.codecName = strings.ToLower(strings.TrimSpace(name))
	})
}

// WithSubMiddlewares appends middlewares for a single subscription, executed
// inside server-level middlewares. Nil entries are skipped.
// WithSubMiddlewares 为单条订阅追加额外中间件（位于 Server 级中间件内层）。
func WithSubMiddlewares(mws ...middleware.Middleware) SubOption {
	return SubOptionFunc(func(o *subOptions) {
		for _, mw := range mws {
			if mw != nil {
				o.middlewares = append(o.middlewares, mw)
			}
		}
	})
}

func mergeConsumerConfig(defaults, cfg mq.ConsumerConfig) mq.ConsumerConfig {
	if len(cfg.Addr) == 0 {
		cfg.Addr = defaults.Addr
	}
	cfg.Addr = slices.Clone(cfg.Addr)
	if cfg.Topic == "" {
		cfg.Topic = defaults.Topic
	}
	if cfg.ConsumerGroup == "" {
		cfg.ConsumerGroup = defaults.ConsumerGroup
	}
	if !cfg.Orderly {
		cfg.Orderly = defaults.Orderly
	}
	if cfg.TagExpression == "" {
		cfg.TagExpression = defaults.TagExpression
	}
	if cfg.ConsumeGoroutineNums == 0 {
		cfg.ConsumeGoroutineNums = defaults.ConsumeGoroutineNums
	}
	if cfg.ConsumeTimeout == 0 {
		cfg.ConsumeTimeout = defaults.ConsumeTimeout
	}
	return cfg
}

func deriveSubKey(explicit, topic, group string) string {
	if explicit != "" {
		return explicit
	}
	if topic == "" {
		return ""
	}
	if group != "" {
		return topic + "#" + group
	}
	return topic
}
