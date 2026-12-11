package ws

import (
	"context"
	"testing"
)

func BenchmarkSessionTrySend(b *testing.B) {
	s := &Session{
		send: make(chan outboundFrame, 1024),
		done: make(chan struct{}),
	}
	payload := []byte("benchmark-payload")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.TrySend(TextMessage, payload); err == ErrSendBufferFull {
			<-s.send
			_ = s.TrySend(TextMessage, payload)
		}
	}
}

func BenchmarkServerBroadcast(b *testing.B) {
	srv := NewServer()
	const numSessions = 64
	for i := range numSessions {
		id := defaultSessionID(nil)
		s := &Session{
			id:   id,
			send: make(chan outboundFrame, 1024),
			done: make(chan struct{}),
		}
		srv.sessions[id] = s
		_ = i
	}
	payload := []byte("broadcast-payload")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		srv.Broadcast(TextMessage, payload)
		for _, s := range srv.sessions {
			select {
			case <-s.send:
			default:
			}
		}
	}
}

func BenchmarkSessionSend(b *testing.B) {
	s := &Session{
		send: make(chan outboundFrame, 1),
		done: make(chan struct{}),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range s.send {
		}
	}()

	ctx := context.Background()
	payload := []byte("send-payload")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.Send(ctx, TextMessage, payload); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	close(s.send)
	<-done
}
