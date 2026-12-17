package main

import (
	"context"
	"errors"
	"time"

	broker "github.com/apus-run/gala/components/mq"
	"github.com/apus-run/gala/components/mq/rds"
	"github.com/apus-run/gala/components/rdb"
	"github.com/apus-run/gala/components/webhooks"
	"github.com/apus-run/gala/components/webhooks/provider/mq"
	whrdb "github.com/apus-run/gala/components/webhooks/provider/rdb"
)

// Register the engine's callback before running either consumer.
type wakeup struct {
	webhooks.Provider
	start func(context.Context) (func() error, error)
}

func newWakeup(cache rdb.Provider, topic, kind string) (wakeup, error) {
	const interval = 10 * time.Millisecond
	switch kind {
	case "redis":
		p, err := whrdb.New(cache, topic, interval)
		if err != nil {
			return wakeup{}, err
		}
		return wakeup{p, func(ctx context.Context) (func() error, error) {
			run, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() { done <- p.Run(run) }()
			return func() error {
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					return err
				}
				return nil
			}, nil
		}}, nil
	case "mq":
		// Gala MQ's Redis Streams driver requires a standalone client.
		client, ok := rdb.Unwrap(cache)
		if !ok {
			return wakeup{}, errors.New("mq: standalone Redis client required")
		}
		factory, err := rds.NewFactory(client, rds.WithPollInterval(interval))
		if err != nil {
			return wakeup{}, err
		}
		producer, err := factory.NewProducer(broker.ProducerConfig{})
		if err != nil {
			return wakeup{}, err
		}
		consumer, err := factory.NewConsumer(broker.ConsumerConfig{Topic: topic, ConsumerGroup: "demo"})
		if err != nil {
			producer.Close()
			return wakeup{}, err
		}
		p, err := mq.New(producer, consumer, topic)
		if err != nil {
			consumer.Close()
			producer.Close()
			return wakeup{}, err
		}
		return wakeup{p, func(context.Context) (func() error, error) {
			closeAll := func() error { return errors.Join(consumer.Close(), producer.Close()) }
			if err := producer.Start(); err != nil {
				return nil, errors.Join(err, closeAll())
			}
			if err := consumer.Start(); err != nil {
				return nil, errors.Join(err, closeAll())
			}
			return closeAll, nil
		}}, nil
	default:
		return wakeup{}, errors.New("provider must be redis or mq")
	}
}
