package mongo

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/mongo"
)

// BufferedWriter defines the interface for writes and flush
// | BufferedWriter 定义写入与刷新的接口。
type BufferedWriter interface {
	Write(rec any) error
	Flush() error
	Close() error
}

// BufferedWriterMongo collects records in a local buffer and flushes as it
// fills, thread safe, using the db and collection passed at construction.
// The collection can be customized with WithCollection and an optional flush
// duration with WithAutoFlush.
// BufferedWriterMongo 把记录收集到本地缓冲，写满即刷新，线程安全；
// 默认使用构造时传入的 db 与 collection。集合可用 WithCollection 定制，
// 可选的定时刷新用 WithAutoFlush 设置。
type BufferedWriterMongo struct {
	client         *mongo.Client
	bufferSize     int
	db, collection string
	flushDuration  time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	buffer        []any
	lock          sync.Mutex
	lastWriteTime time.Time
	once          sync.Once
}

// NewBufferedWriter makes a batch writer for the given size and connection
// | NewBufferedWriter 按给定容量与连接创建批量写入器。
func NewBufferedWriter(client *mongo.Client, db, collection string, size int) *BufferedWriterMongo {
	if size <= 0 {
		size = 1
	}
	return &BufferedWriterMongo{
		bufferSize: size,
		db:         db,
		collection: collection,
		buffer:     make([]any, 0, size+1),
		client:     client,
	}
}

// WithCollection sets a custom collection for the writer
// | WithCollection 为写入器设置自定义集合。
func (bw *BufferedWriterMongo) WithCollection(collection string) *BufferedWriterMongo {
	_ = bw.synced(func() error {
		bw.collection = collection
		return nil
	})
	return bw
}

// WithAutoFlush sets the auto-flush duration | WithAutoFlush 设置定时刷新间隔。
func (bw *BufferedWriterMongo) WithAutoFlush(duration time.Duration) *BufferedWriterMongo {
	_ = bw.synced(func() error {
		bw.flushDuration = duration
		return nil
	})
	// duration > 0 activates the background auto-flush
	// duration > 0 时激活后台定时刷新
	if duration > 0 {
		bw.once.Do(func() {
			ctx, cancel := context.WithCancel(context.Background())
			_ = bw.synced(func() error {
				bw.ctx = ctx
				bw.cancel = cancel
				return nil
			})
			ticker := time.NewTicker(duration)
			bw.wg.Add(1)
			go func() {
				defer bw.wg.Done()
				defer ticker.Stop()
				defer cancel()
				for {
					select {
					case <-ticker.C:
						var shouldFlush bool
						_ = bw.synced(func() error {
							shouldFlush = bw.flushDuration > 0 && time.Now().After(bw.lastWriteTime.Add(bw.flushDuration)) && len(bw.buffer) > 0
							return nil
						})
						if shouldFlush {
							if err := bw.Flush(); err != nil {
								log.Printf("[WARN] flush failed, %s", err)
							}
						}
					case <-ctx.Done():
						return
					}
				}
			}()
		})
	}
	return bw
}

// Write appends to the buffer and, once filled, to mongo. When flushDuration
// is set, automatic flushing is checked.
// Write 写入缓冲，写满即写入 mongo。设置了 flushDuration 时会检查自动刷新。
func (bw *BufferedWriterMongo) Write(rec any) error {
	return bw.synced(func() error {
		bw.lastWriteTime = time.Now()
		bw.buffer = append(bw.buffer, rec)
		if len(bw.buffer) >= bw.bufferSize {
			if err := bw.writeBuffer(); err != nil {
				return fmt.Errorf("mongo: failed to write to %s/%s, %v", bw.db, bw.collection, err)
			}
			bw.buffer = bw.buffer[0:0]
		}
		return nil
	})
}

// Flush writes everything left in the buffer to mongo | Flush 把缓冲中剩余数据写入 mongo。
func (bw *BufferedWriterMongo) Flush() error {
	err := bw.synced(func() error {
		if err := bw.writeBuffer(); err != nil {
			// Keep the buffer so the caller can retry; clearing it would
			// silently drop the whole batch
			// 保留 buffer，调用方可以重试；清空会让整批数据静默丢失
			return err
		}
		bw.buffer = bw.buffer[0:0]
		return nil
	})
	if err != nil {
		return fmt.Errorf("mongo: failed to flush to %s/%s, %v", bw.db, bw.collection, err)
	}
	return nil
}

// Close flushes all in-flight records and terminates the background
// auto-flusher | Close 刷新全部在途数据并终止后台定时刷新。
func (bw *BufferedWriterMongo) Close() error {
	var cancel context.CancelFunc
	err := bw.synced(func() error {
		writeErr := bw.writeBuffer()
		if writeErr == nil {
			bw.buffer = bw.buffer[0:0]
		}
		cancel = bw.cancel
		return writeErr
	})
	if cancel != nil {
		cancel()
		bw.wg.Wait()
	}
	return err
}

// writeBuffer sends all collected records to mongo | writeBuffer 把已收集的记录写入 mongo。
func (bw *BufferedWriterMongo) writeBuffer() (err error) {

	if len(bw.buffer) == 0 {
		return nil
	}

	ctx := bw.ctx
	// Only WithAutoFlush initializes ctx
	// 只有 WithAutoFlush 才会初始化 ctx
	if ctx == nil {
		ctx = context.Background()
	}
	coll := bw.client.Database(bw.db).Collection(bw.collection)
	_, err = coll.InsertMany(ctx, bw.buffer)
	return err
}

func (bw *BufferedWriterMongo) synced(fn func() error) error {
	bw.lock.Lock()
	defer bw.lock.Unlock()
	return fn()
}
