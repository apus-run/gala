package kafka

import (
	"crypto/tls"
	"errors"
	"testing"
	"time"

	"github.com/apus-run/gala/components/mq"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl"
	"github.com/twmb/franz-go/pkg/sasl/plain"
	"github.com/twmb/franz-go/pkg/sasl/scram"
)

func TestFactoryClientSecurity(t *testing.T) {
	addr := []string{"127.0.0.1:1"}
	for _, tc := range []struct {
		name string
		tls  bool
		auth sasl.Mechanism
	}{
		{name: "default"},
		{name: "TLS", tls: true},
		{name: "SASL", auth: scram.Auth{User: "test"}.AsSha256Mechanism()},
		{name: "SASL over TLS", tls: true, auth: plain.Auth{User: "test"}.AsMechanism()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &tls.Config{ServerName: "broker.test"}
			var opts []Option
			if tc.tls {
				opts = append(opts, WithTLSConfig(cfg))
			}
			if tc.auth != nil {
				opts = append(opts, WithSASL(tc.auth))
			}
			factory := NewFactory(opts...)
			cfg.ServerName = "changed.test"
			p, err := factory.NewProducer(mq.ProducerConfig{Addr: addr})
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			c, err := factory.NewConsumer(mq.ConsumerConfig{Addr: addr, Topic: "events", ConsumerGroup: "test"})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			for _, client := range []*kgo.Client{p.(*Producer).client.(*kgo.Client), c.(*Consumer).client.(*kgo.Client)} {
				got := client.OptValue(kgo.DialTLSConfig).(*tls.Config)
				if (got != nil) != tc.tls || got != nil && got.ServerName != "broker.test" {
					t.Fatal("unexpected TLS configuration")
				}
				mechs := client.OptValue(kgo.SASL).([]sasl.Mechanism)
				if tc.auth == nil && len(mechs) != 0 || tc.auth != nil && (len(mechs) != 1 || mechs[0].Name() != tc.auth.Name()) {
					t.Fatal("unexpected SASL mechanism")
				}
			}
		})
	}
}

func TestFactoryRequiresTLSForPlain(t *testing.T) {
	f := NewFactory(WithSASL(plain.Auth{User: "test"}.AsMechanism()))
	addr := []string{"127.0.0.1:1"}
	if _, err := f.NewProducer(mq.ProducerConfig{Addr: addr}); err == nil {
		t.Fatal("producer accepted PLAIN without TLS")
	}
	if _, err := f.NewConsumer(mq.ConsumerConfig{Addr: addr, Topic: "events", ConsumerGroup: "test"}); err == nil {
		t.Fatal("consumer accepted PLAIN without TLS")
	}
}

func TestFactoryRejectsUnsupportedConfig(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cfg         mq.ConsumerConfig
		unsupported bool
	}{
		{"missing", mq.ConsumerConfig{}, false},
		{"negative_timeout", mq.ConsumerConfig{Addr: []string{"127.0.0.1:1"}, Topic: "events", ConsumerGroup: "test", ConsumeTimeout: -time.Second}, false},
		{"concurrency", mq.ConsumerConfig{Addr: []string{"127.0.0.1:1"}, Topic: "events", ConsumerGroup: "test", ConsumeGoroutineNums: 2}, true},
		{"tag_filter", mq.ConsumerConfig{Addr: []string{"127.0.0.1:1"}, Topic: "events", ConsumerGroup: "test", TagExpression: "tag"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewFactory().NewConsumer(tc.cfg)
			if c != nil || err == nil {
				t.Fatalf("consumer=%v err=%v", c, err)
			}
			if tc.unsupported && !errors.Is(err, mq.ErrUnsupported) {
				t.Fatalf("error=%v", err)
			}
		})
	}
	for _, tc := range []struct {
		name string
		cfg  mq.ProducerConfig
	}{
		{"missing", mq.ProducerConfig{}},
		{"negative_retries", mq.ProducerConfig{Addr: []string{"127.0.0.1:1"}, RetryTimes: -1}},
		{"compression", mq.ProducerConfig{Addr: []string{"127.0.0.1:1"}, Compression: mq.CompressionCodec(42)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := NewFactory().NewProducer(tc.cfg)
			if p != nil || err == nil {
				t.Fatalf("producer=%v err=%v", p, err)
			}
		})
	}
}
