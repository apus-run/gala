package sse

import (
	"slices"
	"strconv"
	"sync"
	"time"

	csse "github.com/apus-run/gala/components/sse"
)

type stampedEvent struct {
	event csse.Event
	at    time.Time
}

type subscriber struct {
	ch        chan stampedEvent
	closeOnce sync.Once
}

func newSubscriber(bufSize int) *subscriber {
	return &subscriber{
		ch: make(chan stampedEvent, bufSize),
	}
}

func (s *subscriber) close() {
	s.closeOnce.Do(func() {
		close(s.ch)
	})
}

// stream manages subscribers and optional bounded replay for a single stream ID
// without spawning per-stream background goroutines.
// stream 管理单个流 ID 的订阅者集合与可选有界重放日志，不启动按流后台 goroutine。
type stream struct {
	mu           sync.Mutex
	closed       bool
	seq          uint64
	bufferSize   int
	backpressure BackpressurePolicy
	replaySize   int
	eventTTL     time.Duration
	autoCreated  bool
	subscribers  map[*subscriber]struct{}
	history      []stampedEvent
}

func newStream(opts *ServerOptions, autoCreated bool) *stream {
	return &stream{
		bufferSize:   opts.bufferSize,
		backpressure: opts.backpressure,
		replaySize:   opts.replaySize,
		eventTTL:     opts.eventTTL,
		autoCreated:  autoCreated,
		subscribers:  make(map[*subscriber]struct{}),
	}
}

// subscribe attaches a new subscriber and enqueues any matching replay events
// for lastEventID. The server holds its lock to keep the stream registered.
func (st *stream) subscribe(lastEventID string, now time.Time) *subscriber {
	st.mu.Lock()
	defer st.mu.Unlock()

	sub := newSubscriber(st.bufferSize)
	st.subscribers[sub] = struct{}{}

	if st.replaySize > 0 && lastEventID != "" && len(st.history) > 0 {
		start := 0
		for i := range st.history {
			if st.history[i].event.ID == lastEventID {
				start = i + 1
				break
			}
		}
		for i := start; i < len(st.history); i++ {
			item := st.history[i]
			if st.eventTTL > 0 && now.After(item.at.Add(st.eventTTL)) {
				continue
			}
			// Replay is best-effort and bounded by subscriber buffer size;
			// never block subscribe.
			select {
			case sub.ch <- item:
			default:
			}
		}
	}

	return sub
}

// unsubscribe detaches sub and returns the remaining subscriber count.
func (st *stream) unsubscribe(sub *subscriber) int {
	st.mu.Lock()
	defer st.mu.Unlock()

	if _, ok := st.subscribers[sub]; ok {
		delete(st.subscribers, sub)
		sub.close()
	}
	return len(st.subscribers)
}

// publish fans out ev to all current subscribers using the configured
// non-blocking backpressure policy.
func (st *stream) publish(ev csse.Event, now time.Time) bool {
	// Defensive copy so caller mutations to ev.Data never race with readers.
	ev.Data = slices.Clone(ev.Data)
	return st.publishCloned(ev, now)
}

func (st *stream) publishCloned(ev csse.Event, now time.Time) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		return false
	}

	if st.replaySize > 0 && ev.ID == "" {
		st.seq++
		ev.ID = strconv.FormatUint(st.seq, 10)
	}

	item := stampedEvent{event: ev, at: now}
	if st.replaySize > 0 {
		st.history = append(st.history, item)
		if len(st.history) > st.replaySize {
			// Shift into a fresh slice head to avoid retaining evicted arrays.
			excess := len(st.history) - st.replaySize
			copy(st.history, st.history[excess:])
			clear(st.history[st.replaySize:])
			st.history = st.history[:st.replaySize]
		}
	}

	for sub := range st.subscribers {
		select {
		case sub.ch <- item:
		default:
			switch st.backpressure {
			case BackpressureDropOldest:
				select {
				case <-sub.ch:
				default:
				}
				select {
				case sub.ch <- item:
				default:
				}
			case BackpressureDisconnect:
				delete(st.subscribers, sub)
				sub.close()
			default: // BackpressureDropNewest
			}
		}
	}
	return true
}

func (st *stream) subscriberCount() int {
	st.mu.Lock()
	defer st.mu.Unlock()
	return len(st.subscribers)
}

func (st *stream) close() {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		return
	}
	st.closed = true
	for sub := range st.subscribers {
		delete(st.subscribers, sub)
		sub.close()
	}
	st.history = nil
}
