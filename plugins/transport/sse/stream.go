package sse

import (
	"crypto/rand"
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
	done      chan struct{}
	replay    []stampedEvent
	detached  bool // guarded by the server mutex
	closeOnce sync.Once
}

func newSubscriber(bufSize int) *subscriber {
	return &subscriber{
		ch:   make(chan stampedEvent, bufSize),
		done: make(chan struct{}),
	}
}

func (s *subscriber) close() {
	s.closeOnce.Do(func() {
		close(s.done)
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
	idPrefix     string
	bufferSize   int
	backpressure BackpressurePolicy
	replaySize   int
	eventTTL     time.Duration
	autoCreated  bool
	idleTimer    *time.Timer // guarded by the server mutex
	subscribers  map[*subscriber]struct{}
	history      []stampedEvent
}

func newStream(opts *ServerOptions, autoCreated bool) *stream {
	st := &stream{
		bufferSize:   opts.bufferSize,
		backpressure: opts.backpressure,
		replaySize:   opts.replaySize,
		eventTTL:     opts.eventTTL,
		autoCreated:  autoCreated,
		subscribers:  make(map[*subscriber]struct{}),
	}
	if st.replaySize > 0 {
		st.idPrefix = rand.Text() + "-"
	}
	return st
}

// subscribe attaches a live queue and snapshots replay under the same lock.
// The handler sends the snapshot before reading the live queue.
func (st *stream) subscribe(lastEventID string, now time.Time) (*subscriber, error) {
	st.mu.Lock()
	defer st.mu.Unlock()

	sub := newSubscriber(st.bufferSize)
	if st.replaySize > 0 && lastEventID != "" {
		index := slices.IndexFunc(st.history, func(item stampedEvent) bool { return item.event.ID == lastEventID })
		if index == -1 {
			return nil, ErrReplayUnavailable
		}
		for _, item := range st.history[index+1:] {
			if item.expired(now, st.eventTTL) {
				return nil, ErrReplayUnavailable
			}
		}
		sub.replay = slices.Clone(st.history[index+1:])
	}

	st.subscribers[sub] = struct{}{}
	return sub, nil
}

func (item stampedEvent) expired(now time.Time, ttl time.Duration) bool {
	return ttl > 0 && now.After(item.at.Add(ttl))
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
		ev.ID = st.idPrefix + strconv.FormatUint(st.seq, 10)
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
