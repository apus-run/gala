package kafka

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/apus-run/gala/components/mq"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
)

type consumerClient interface {
	PollRecords(context.Context, int) kgo.Fetches
	CommitRecords(context.Context, ...*kgo.Record) error
	SetOffsets(map[string]map[int32]kgo.EpochOffset)
	AllowRebalance()
	CloseAllowingRebalance()
	ProduceSync(context.Context, ...*kgo.Record) kgo.ProduceResults
}

// Consumer consumes a topic through a franz-go consumer group, one record at
// a time, committing each record only after its handler succeeds.
// Consumer 通过 franz-go 消费组消费主题：一次处理一条记录，
// 处理器成功后才提交该记录。
type Consumer struct {
	client      consumerClient
	timeout     time.Duration
	mu          sync.Mutex
	handler     mq.ConsumerHandler
	cancelPoll  context.CancelFunc
	cancelWork  context.CancelFunc
	done        chan struct{}
	exited      chan struct{}
	ready       <-chan struct{}
	closed      bool
	err         error
	closeClient sync.Once

	maxRetries int
	deadLetter string
	// failing/attempts track the record currently being retried. Records are
	// processed one at a time, so a single slot is enough.
	// failing/attempts 记录当前正在重试的记录。记录逐条处理，单个槽位足够。
	failing  string
	attempts int
}

// RegisterHandler sets the handler for the next Start. The running loop keeps
// its snapshot.
// RegisterHandler 设置下一次 Start 使用的处理器。运行中的循环继续用其快照。
func (c *Consumer) RegisterHandler(handler mq.ConsumerHandler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.handler = handler
}

// Start launches the background polling loop | Start 启动后台轮询循环。
func (c *Consumer) Start() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClosed
	}
	if c.done != nil {
		return nil
	}
	if c.handler == nil {
		return errors.New("mq/kafka: handler not set")
	}
	pollCtx, cancelPoll := context.WithCancel(context.Background())
	workCtx, cancelWork := context.WithCancel(context.Background())
	c.cancelPoll, c.cancelWork = cancelPoll, cancelWork
	c.done = make(chan struct{})
	c.exited = make(chan struct{})
	go c.run(pollCtx, workCtx, c.handler)
	return nil
}

// Close cancels polling/processing and waits for the handler to return.
// Handlers must honor their context and must not call Close on their own
// consumer.
// Close 取消轮询与处理，并等待处理器返回。处理器必须尊重其 context，
// 且不得在自己的消费者上调用 Close。
func (c *Consumer) Close() error {
	return c.close(nil)
}

// Drain stops polling and allows an in-flight handler and its offset commit
// to finish. Canceling ctx cancels that work. Drain waits for client cleanup.
func (c *Consumer) Drain(ctx context.Context) error {
	return c.close(ctx)
}

func (c *Consumer) close(grace context.Context) error {
	c.mu.Lock()
	c.closed = true
	if c.cancelPoll != nil {
		c.cancelPoll()
	}
	if c.cancelWork != nil {
		if grace == nil || grace.Err() != nil {
			c.cancelWork()
		} else {
			stop := context.AfterFunc(grace, c.cancelWork)
			defer stop()
		}
	}
	done := c.done
	c.mu.Unlock()
	if done != nil {
		<-done
	}
	c.closeClient.Do(c.client.CloseAllowingRebalance)
	if grace != nil && grace.Err() != nil {
		return errors.Join(grace.Err(), c.Err())
	}
	return c.Err()
}

// Err reports a terminal fetch error or a commit failure during shutdown.
// Err 返回导致终止的拉取错误或停机期间的位点提交错误。
func (c *Consumer) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Done returns a channel that closes when the polling loop exits. It is nil
// until Start succeeds. Err reports the reason for a terminal failure.
func (c *Consumer) Done() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.exited
}

// WaitReady waits for the initial Kafka group assignment after Start, including
// a successful empty assignment when other members own all the partitions.
func (c *Consumer) WaitReady(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	done := c.Done()
	if done == nil {
		return ErrClosed
	}
	select {
	case <-c.ready:
		return c.Err()
	case <-done:
		if err := c.Err(); err != nil {
			return err
		}
		return ErrClosed
	case <-ctx.Done():
		return fmt.Errorf("kafka: waiting for group assignment: %w", ctx.Err())
	}
}

func (c *Consumer) run(pollCtx, workCtx context.Context, handler mq.ConsumerHandler) {
	defer close(c.done)
	defer c.closeClient.Do(c.client.CloseAllowingRebalance)
	defer c.cancelPoll()
	defer c.cancelWork()
	defer close(c.exited)
	var retryErr error
	defer func() {
		commit, ok := errors.AsType[*offsetCommitError](retryErr)
		if !ok || pollCtx.Err() == nil {
			return
		}
		c.mu.Lock()
		c.err = errors.Join(c.err, fmt.Errorf("record %s: %w", commit.id, commit))
		c.mu.Unlock()
		slog.ErrorContext(pollCtx, "kafka offset commit failed during shutdown", "message_id", commit.id, "error", commit.err)
	}()
	for pollCtx.Err() == nil {
		fetches := c.client.PollRecords(pollCtx, 1)
		if pollCtx.Err() != nil {
			return
		}
		var terminal error
		fetches.EachError(func(topic string, partition int32, err error) {
			if recoverableFetchError(err) {
				slog.WarnContext(pollCtx, "kafka consumer will continue polling", "topic", topic, "partition", partition, "error", err)
			} else if terminal == nil {
				terminal = err
			}
		})
		if terminal != nil {
			c.mu.Lock()
			c.err, c.closed = terminal, true
			c.mu.Unlock()
			slog.ErrorContext(pollCtx, "kafka consumer stopped", "error", terminal)
			return
		}
		var failed bool
		for _, record := range fetches.Records() {
			retryErr = c.process(workCtx, handler, record)
			if retryErr != nil {
				if pollCtx.Err() != nil {
					break // Leave unsuccessful deliveries uncommitted on shutdown.
				}
				skipped, commitErr := c.skip(pollCtx, record, retryErr)
				if skipped {
					retryErr = nil
					continue
				}
				if commitErr != nil {
					retryErr = commitErr
				}
				if pollCtx.Err() != nil {
					break
				}
				// Rewind while rebalance is blocked and no commit is in flight.
				// Never poll past a failed record and later commit over its offset.
				// 在 rebalance 被阻塞且没有进行中的提交时回退位移。
				// 绝不越过失败记录继续拉取，避免后续提交覆盖它的位移。
				c.client.SetOffsets(map[string]map[int32]kgo.EpochOffset{
					record.Topic: {record.Partition: {Epoch: record.LeaderEpoch, Offset: record.Offset}},
				})
				if pollCtx.Err() == nil {
					slog.ErrorContext(pollCtx, "kafka message will retry", "message_id", recordID(record), "error", retryErr)
				}
				failed = true
				break
			}
		}
		c.client.AllowRebalance()
		if failed {
			timer := time.NewTimer(100 * time.Millisecond)
			select {
			case <-pollCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}
}

func recoverableFetchError(err error) bool {
	if _, ok := errors.AsType[*kgo.ErrDataLoss](err); ok {
		return true // franz-go resets the offset and resumes polling.
	}
	if _, ok := errors.AsType[*kgo.ErrGroupSession](err); ok {
		return !errors.Is(err, kerr.GroupAuthorizationFailed) &&
			!errors.Is(err, kerr.TopicAuthorizationFailed) &&
			!errors.Is(err, kerr.ClusterAuthorizationFailed) &&
			!errors.Is(err, kerr.SaslAuthenticationFailed)
	}
	if brokerErr, ok := errors.AsType[*kerr.Error](err); ok {
		return brokerErr.Retriable
	}
	return kgo.IsRetryableBrokerErr(err)
}

// skip reports whether a failed record has used up its retries and was moved
// aside (dead-lettered or dropped) and committed. On false the caller retries
// it.
// skip 判断失败记录是否已耗尽重试并被移开（转死信或丢弃）且已提交。
// 返回 false 时调用方继续重试该记录。
func (c *Consumer) skip(ctx context.Context, record *kgo.Record, cause error) (bool, error) {
	// Shutdown is not the record's fault
	// 关闭不是这条记录的问题
	if c.maxRetries <= 0 || ctx.Err() != nil {
		return false, nil
	}
	id := recordID(record)
	if id != c.failing {
		c.failing, c.attempts = id, 0
	}
	if c.attempts++; c.attempts <= c.maxRetries {
		return false, nil
	}
	if c.deadLetter != "" {
		dead := &kgo.Record{Topic: c.deadLetter, Key: record.Key, Value: record.Value,
			Headers: append(append([]kgo.RecordHeader(nil), record.Headers...),
				kgo.RecordHeader{Key: "dlq-source", Value: []byte(id)},
				kgo.RecordHeader{Key: "dlq-error", Value: []byte(cause.Error())})}
		if err := c.client.ProduceSync(ctx, dead).FirstErr(); err != nil {
			slog.ErrorContext(ctx, "kafka dead-letter failed, will retry", "message_id", id, "error", err)
			return false, nil
		}
	}
	if err := c.commit(ctx, record); err != nil {
		return false, err
	}
	slog.WarnContext(ctx, "kafka message skipped after retries", "message_id", id, "dead_letter", c.deadLetter, "error", cause)
	c.failing = ""
	return true, nil
}

type offsetCommitError struct {
	id  string
	err error
}

func (e *offsetCommitError) Error() string { return "kafka: commit: " + e.err.Error() }
func (e *offsetCommitError) Unwrap() error { return e.err }

func (c *Consumer) commit(ctx context.Context, record *kgo.Record) error {
	if err := c.client.CommitRecords(ctx, record); err != nil {
		return &offsetCommitError{id: recordID(record), err: err}
	}
	return nil
}

func (c *Consumer) process(ctx context.Context, handler mq.ConsumerHandler, record *kgo.Record) (err error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	// skip persists this diagnostic in dlq-error. Keep its wire spelling stable.
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("panic occurred, reason=%v", v)
			slog.ErrorContext(ctx, "kafka handler panicked", "error", err, "stacktrace", string(debug.Stack()))
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := handler.HandleMessage(ctx, fromRecord(record)); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.commit(ctx, record)
}
