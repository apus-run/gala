package nsq

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/apus-run/gala/components/mq"
	nsqclient "github.com/nsqio/go-nsq"
)

func TestFactoryClientConfiguration(t *testing.T) {
	f := NewFactory()
	if c, err := f.NewConsumer(mq.ConsumerConfig{Topic: "orders", ConsumerGroup: "billing"}); err == nil || c != nil {
		t.Fatal("missing nsqd addresses accepted")
	}
	cfg := mq.ProducerConfig{Addr: []string{"127.0.0.1:4150"}, ProducerGroup: new("billing"), ProduceTimeout: time.Millisecond}
	if p, err := f.NewProducer(cfg); err == nil || p != nil {
		t.Fatal("accepted timeout below SDK minimum")
	}
	cfg.ProduceTimeout = time.Second
	p, err := f.NewProducer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestConsumerRejectsInvalidDelivery(t *testing.T) {
	c, _, ctx := testConsumer()
	defer c.Close()
	msg := nsqclient.NewMessage(nsqclient.MessageID{}, nil)
	if err := c.handle(ctx, msg); err == nil {
		t.Fatal("missing handler acknowledged")
	}
	c.RegisterHandler(handlerFunc(func(context.Context, *mq.MessageExt) error { t.Fatal("unexpected delivery"); return nil }))
	if err := c.handle(ctx, nil); err == nil {
		t.Fatal("nil message acknowledged")
	}
	c.cancel()
	if err := c.handle(ctx, msg); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled delivery: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.handle(ctx, msg); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed delivery: %v", err)
	}
}

type connectingConsumer struct {
	*fakeConsumer
	entered chan struct{}
	release chan struct{}
}

func (c *connectingConsumer) ConnectToNSQDs([]string) error {
	close(c.entered)
	<-c.release
	return nil
}

func TestBusyWhileConnecting(t *testing.T) {
	c, fake, _ := testConsumer()
	client := &connectingConsumer{fake, make(chan struct{}), make(chan struct{})}
	c.client = client
	c.RegisterHandler(handlerFunc(func(context.Context, *mq.MessageExt) error { return nil }))
	done := make(chan error, 1)
	go func() { done <- c.Start() }()
	<-client.entered
	if err := c.Start(); !errors.Is(err, ErrBusy) {
		t.Errorf("overlapping start: %v", err)
	}
	if err := c.Close(); !errors.Is(err, ErrBusy) {
		t.Errorf("overlapping close: %v", err)
	}
	close(client.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil || fake.stops != 1 {
		t.Fatalf("shutdown: %v, stopped %d times", err, fake.stops)
	}
}

func TestBatchWaitsForBrokerOrCancellation(t *testing.T) {
	for _, mode := range []string{"ack", "failure", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, client := testProducer()
				defer p.Close()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() {
					_, err := p.SendBatch(ctx, []*mq.Message{mq.NewMessage("orders", []byte("a")), mq.NewMessage("orders", []byte("b"))})
					done <- err
				}()
				call := <-client.calls
				synctest.Wait()
				if len(done) != 0 || call.kind != "MPUB" {
					t.Fatalf("unexpected publish: %s, completed=%t", call.kind, len(done) != 0)
				}
				var want error
				if mode == "cancel" {
					cancel()
					want = context.Canceled
				} else {
					if mode == "failure" {
						want = errors.New("rejected")
					}
					call.ack <- &nsqclient.ProducerTransaction{Error: want}
				}
				if err := <-done; !errors.Is(err, want) {
					t.Fatalf("send returned %v, want %v", err, want)
				}
				if mode == "cancel" {
					if len(p.slots) != 1 {
						t.Fatal("unacknowledged send released its slot")
					}
					call.ack <- &nsqclient.ProducerTransaction{}
				}
				synctest.Wait()
				if len(p.slots) != 0 {
					t.Fatal("publish slot leaked")
				}
			})
		})
	}
}
