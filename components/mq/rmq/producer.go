package rmq

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/apache/rocketmq-client-go/v2"
	"github.com/apache/rocketmq-client-go/v2/primitive"

	"github.com/apus-run/gala/components/mq"
)

// Producer publishes messages through a RocketMQ producer | Producer 通过 RocketMQ 生产者发布消息。
type Producer struct {
	producer rocketmq.Producer
}

// Start starts the underlying RocketMQ producer | Start 启动底层 RocketMQ 生产者。
func (p *Producer) Start() error {
	return p.producer.Start()
}

// Close shuts down the underlying producer | Close 关闭底层生产者。
func (p *Producer) Close() error {
	return p.producer.Shutdown()
}

// Send publishes one message synchronously | Send 同步发送一条消息。
func (p *Producer) Send(ctx context.Context, message *mq.Message) (mq.SendResponse, error) {
	if err := ctx.Err(); err != nil {
		return mq.SendResponse{}, err
	}
	msg, err := p.prepareMessage(message)
	if err != nil {
		return mq.SendResponse{}, fmt.Errorf("mq/rmq: %w", err)
	}
	return sendResponse(p.producer.SendSync(ctx, msg))
}

// SendBatch publishes a single-topic batch synchronously | SendBatch 同步发送同一主题的一批消息。
func (p *Producer) SendBatch(ctx context.Context, messages []*mq.Message) (mq.SendResponse, error) {
	if err := ctx.Err(); err != nil {
		return mq.SendResponse{}, err
	}
	if len(messages) == 0 {
		return mq.SendResponse{}, errors.New("mq/rmq: empty batch")
	}
	msgs := make([]*primitive.Message, 0, len(messages))
	for i, message := range messages {
		msg, err := p.prepareMessage(message)
		if err != nil {
			return mq.SendResponse{}, fmt.Errorf("mq/rmq: message %d: %w", i, err)
		}
		if message.Topic != messages[0].Topic {
			return mq.SendResponse{}, errors.New("mq/rmq: batch messages must share a topic")
		}
		// The SDK drops the outer batch's delay and sharding properties.
		// SDK 会丢弃外层批量消息上的延迟与分片属性。
		if len(messages) > 1 && (message.DeferDuration > 0 || message.PartitionKey != "" ||
			message.Properties[primitive.PropertyDelayTimeLevel] != "" ||
			message.Properties[primitive.PropertyShardingKey] != "") {
			return mq.SendResponse{}, fmt.Errorf("mq/rmq: delayed or orderly batch: %w", mq.ErrUnsupported)
		}
		msgs = append(msgs, msg)
	}
	return sendResponse(p.producer.SendSync(ctx, msgs...))
}

// SendAsync publishes one message and reports the outcome via callback
// | SendAsync 异步发送一条消息，结果经回调报告。
func (p *Producer) SendAsync(ctx context.Context, callback mq.AsyncSendCallback, message *mq.Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if callback == nil {
		return errors.New("mq/rmq: callback is nil")
	}
	msg, err := p.prepareMessage(message)
	if err != nil {
		return fmt.Errorf("mq/rmq: %w", err)
	}
	return p.producer.SendAsync(ctx, func(ctx context.Context, result *primitive.SendResult, err error) {
		resp, err := sendResponse(result, err)
		callback(ctx, resp, err)
	}, msg)
}

func (p *Producer) prepareMessage(message *mq.Message) (*primitive.Message, error) {
	if message == nil {
		return nil, errors.New("message is nil")
	}
	if message.Topic == "" {
		return nil, errors.New("topic is empty")
	}
	if message.DeferDuration < 0 {
		return nil, errors.New("negative delay")
	}
	msg := p.convertMessage(message)
	id, hasID := message.Properties["gala.mq.operation_id"]
	_, hasEvent := message.Properties["gala.mq.event_id"]
	if !hasID && !hasEvent {
		return msg, nil
	}
	if id == "" {
		return nil, errors.New("missing operation ID")
	}
	// The SDK puts the delimiter-separated properties in a JSON header.
	// Check the bytes that will be sent after tag and sharding-key overrides.
	for key, value := range msg.GetProperties() {
		if !utf8.ValidString(key) || !utf8.ValidString(value) ||
			strings.ContainsAny(key, "\x01\x02") || strings.ContainsAny(value, "\x01\x02") {
			return nil, fmt.Errorf("unencodable operation message property %q", key)
		}
	}
	return msg, nil
}

// A non-OK result can still have a message ID; preserve it for reconciliation.
// 非 OK 的结果也可能带消息 id；保留它以便对账。
func sendResponse(result *primitive.SendResult, err error) (mq.SendResponse, error) {
	var resp mq.SendResponse
	if result != nil {
		resp.MessageID = result.MsgID
		resp.Offset = result.QueueOffset
	}
	if err != nil {
		return resp, err
	}
	if result == nil {
		return resp, errors.New("mq/rmq: missing send result")
	}
	if result.Status != primitive.SendOK {
		return resp, fmt.Errorf("mq/rmq: send status %d", result.Status)
	}
	return resp, nil
}

func (p *Producer) convertMessage(message *mq.Message) *primitive.Message {
	msg := primitive.NewMessage(message.Topic, bytes.Clone(message.Body))
	if len(message.Properties) > 0 {
		msg.WithProperties(maps.Clone(message.Properties))
	}
	// Explicit fields take precedence over conflicting transport properties.
	// 显式字段优先于冲突的传输属性。
	if message.Tag != "" {
		msg.WithTag(message.Tag)
	}
	if message.PartitionKey != "" {
		msg.WithShardingKey(message.PartitionKey)
	}
	if message.DeferDuration > 0 {
		msg.WithDelayTimeLevel(p.toDelayLevel(message.DeferDuration))
	}
	return msg
}

// delayLevels maps RocketMQ's default delay levels to their durations in
// seconds | delayLevels 对应 RocketMQ 默认延迟级别的秒数。
var delayLevels = [...]int{
	1,    // level 1: 1s
	5,    // level 2: 5s
	10,   // level 3: 10s
	30,   // level 4: 30s
	60,   // level 5: 1m
	120,  // level 6: 2m
	180,  // level 7: 3m
	240,  // level 8: 4m
	300,  // level 9: 5m
	360,  // level 10: 6m
	420,  // level 11: 7m
	480,  // level 12: 8m
	540,  // level 13: 9m
	600,  // level 14: 10m
	1200, // level 15: 20m
	1800, // level 16: 30m
	3600, // level 17: 1h
	7200, // level 18: 2h
}

func (p *Producer) toDelayLevel(d time.Duration) int {
	// Find the first level greater than or equal to the target duration
	// 找到第一个大于等于目标值的级别
	for i, level := range delayLevels {
		if d <= time.Duration(level)*time.Second {
			// levels start at 1
			// 级别从 1 开始
			return i + 1
		}
	}

	// Beyond the largest level, clamp to the largest
	// 超过最大级别返回最大值
	return len(delayLevels)
}
