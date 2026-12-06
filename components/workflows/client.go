package workflows

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/apus-run/gala/components/workflows/internal/identifier"
	"github.com/apus-run/gala/components/workflows/store"
)

type Client struct {
	store store.ClientStore
	clientOptions
}

type clientOptions struct {
	env   Options
	queue string
}

// ClientOption configures a [Client] at construction time.
type ClientOption interface {
	applyClient(*clientOptions) error
}

type clientOptionFunc func(*clientOptions)

func (f clientOptionFunc) applyClient(o *clientOptions) error {
	f(o)
	return nil
}

// WithDefaultQueue sets the queue the client uses when starting a run without [WithQueue].
func WithDefaultQueue(queue string) ClientOption {
	return clientOptionFunc(func(o *clientOptions) { o.queue = queue })
}

// NewClient constructs a client for submitting and querying runs on s.
func NewClient(s store.ClientStore, opts ...ClientOption) (*Client, error) {
	if isNil(s) {
		return nil, fmt.Errorf("%w: client store is required", store.ErrInvalid)
	}
	o := clientOptions{env: *DefaultOptions(), queue: "default"}
	for _, opt := range opts {
		if isNil(opt) {
			continue
		}
		if err := opt.applyClient(&o); err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(o.queue) == "" {
		return nil, fmt.Errorf("%w: default queue is empty", store.ErrInvalid)
	}
	if err := o.env.Validate(); err != nil {
		return nil, err
	}
	return &Client{store: s, clientOptions: o}, nil
}

// WithStore returns a client with the same configuration bound to s.
// For a transaction-scoped store, use the returned client inside that transaction.
func (c *Client) WithStore(s store.ClientStore) (*Client, error) {
	if c == nil || c.store == nil || isNil(s) {
		return nil, fmt.Errorf("%w: initialized client and store are required", store.ErrInvalid)
	}
	bound := *c
	bound.store = s
	return &bound, nil
}

type Token[T any] string

type startOptions struct {
	queue      string
	delay      time.Duration
	tokens     []string
	attributes map[string]string
	purgeData  bool
}

func (o startOptions) createRequest(def DefinitionKey, codecID string, unique UniqueKey, now time.Time) store.CreateRequest {
	slices.Sort(o.tokens)
	return store.CreateRequest{
		RunID: RunID(identifier.NewUUIDv7()), Definition: def, Queue: o.queue, CodecID: codecID,
		CreatedAt: now, WakeAt: now.Add(o.delay), Tokens: slices.Compact(o.tokens),
		Unique: unique, Attributes: o.attributes, PurgeData: o.purgeData,
	}
}

// StartOption configures the new run in [Client.Start], [Client.StartOnce], and [Run.ContinueAsNew].
type StartOption func(*startOptions)

func (o *startOptions) apply(opts []StartOption) {
	for _, opt := range opts {
		if opt != nil {
			opt(o)
		}
	}
}

func WithQueue(name string) StartOption {
	return func(o *startOptions) { o.queue = name }
}

func WithDelay(delay time.Duration) StartOption {
	return func(o *startOptions) { o.delay = delay }
}

func WithClaim[T any](token Token[T]) StartOption {
	return WithClaimRaw(string(token))
}

// WithClaimRaw preclaims token names supplied by configuration or runtime data.
func WithClaimRaw(tokens ...string) StartOption {
	tokens = slices.Clone(tokens)
	return func(o *startOptions) { o.tokens = append(o.tokens, tokens...) }
}

// WithAttributes adds or overrides run attributes by key.
func WithAttributes(attrs map[string]string) StartOption {
	attrs = maps.Clone(attrs)
	return func(o *startOptions) {
		if len(attrs) > 0 && o.attributes == nil {
			o.attributes = make(map[string]string, len(attrs))
		}
		maps.Copy(o.attributes, attrs)
	}
}

func WithPurgeData() StartOption {
	return func(o *startOptions) { o.purgeData = true }
}

type Handle[Out any] struct {
	client *Client
	key    DefinitionKey
	id     RunID
}

type StartResult[Out any] struct {
	Run     Handle[Out]
	Created bool
}

func (c *Client) Start[In, Out any](ctx context.Context, ref Ref[In, Out], input In, opts ...StartOption) (Handle[Out], error) {
	result, err := c.start(ctx, ref.key, UniqueKey{}, input, opts)
	if err != nil {
		return Handle[Out]{}, err
	}
	return c.Attach(ref, result.Run.ID), nil
}

func (c *Client) StartOnce[In, Out any](
	ctx context.Context, ref Ref[In, Out], key UniqueKey, input In, opts ...StartOption,
) (StartResult[Out], error) {
	if strings.TrimSpace(key.Value) == "" {
		return StartResult[Out]{}, fmt.Errorf("%w: start once requires a unique key", store.ErrInvalid)
	}
	result, err := c.start(ctx, ref.key, key, input, opts)
	if err != nil {
		return StartResult[Out]{}, err
	}
	return StartResult[Out]{Run: c.Attach(ref, result.Run.ID), Created: result.Created}, nil
}

func (c *Client) start(ctx context.Context, key DefinitionKey, unique UniqueKey, input any, opts []StartOption) (store.CreateResult, error) {
	if err := ctx.Err(); err != nil {
		return store.CreateResult{}, err
	}
	options := startOptions{queue: c.queue}
	options.apply(opts)
	if options.delay < 0 {
		return store.CreateResult{}, fmt.Errorf("%w: start delay is negative", store.ErrInvalid)
	}
	req := options.createRequest(key, c.env.codec.ID(), unique, c.env.now())
	if err := req.Validate(); err != nil {
		return store.CreateResult{}, err
	}
	if c.env.propagator != nil {
		req.Metadata = c.env.propagator.Extract(ctx)
	}
	var err error
	req.Input, err = c.env.codec.Marshal(ctx, input)
	if err != nil {
		return store.CreateResult{}, fmt.Errorf("workflows: encode input for %s: %w", key, err)
	}
	result, err := c.store.Create(ctx, req)
	if err != nil {
		return store.CreateResult{}, err
	}
	if result.Run.Definition != key {
		return store.CreateResult{}, &store.UniqueConflictError{RunID: result.Run.ID, Definition: result.Run.Definition}
	}
	if result.Created {
		c.env.wake(ctx, c.store, result.Run)
	}
	return result, nil
}

func (c *Client) Attach[In, Out any](ref Ref[In, Out], id RunID) Handle[Out] {
	return Handle[Out]{client: c, key: ref.key, id: id}
}

func (h Handle[Out]) ID() RunID { return h.id }

func (h Handle[Out]) Result(ctx context.Context) (Out, error) {
	var value Out
	if h.client == nil || h.id == "" {
		return value, ErrNotFound
	}
	run, found, err := h.client.store.Find(ctx, h.id)
	if err != nil {
		return value, err
	}
	if !found {
		return value, ErrNotFound
	}
	if run.Definition != h.key {
		return value, fmt.Errorf("%w: run %s has %s, expected %s", ErrDefinition, h.id, run.Definition, h.key)
	}
	if run.ContinuedTo != "" {
		return value, &ContinuedError{RunID: h.id, NextRunID: run.ContinuedTo}
	}
	if run.Purged {
		return value, ErrPurged
	}
	switch run.Status {
	case StatusFailed, StatusCancelled:
		return value, &RunError{RunID: h.id, Status: run.Status, Message: run.Error}
	case StatusCompleted:
		codec, err := h.client.env.decoder(run.CodecID)
		if err != nil {
			return value, err
		}
		if err := codec.Unmarshal(ctx, run.Output, &value); err != nil {
			return value, fmt.Errorf("workflows: decode result for %s: %w", h.id, err)
		}
		return value, nil
	default:
		return value, ErrNotReady
	}
}

type Signal[T any] struct {
	RunID     RunID
	Token     Token[T]
	MessageID string
	Value     T
}

type SignalResult = store.SignalResult

const (
	SignalStored    = store.SignalStored
	SignalDuplicate = store.SignalDuplicate
	SignalNoOwner   = store.SignalNoOwner
)

func (c *Client) Signal[T any](ctx context.Context, signal Signal[T]) (SignalResult, error) {
	req := store.SignalRequest{
		RunID: signal.RunID, Token: string(signal.Token), MessageID: signal.MessageID, ReceivedAt: c.env.now(),
	}
	if err := req.Validate(); err != nil {
		return SignalResult{}, err
	}
	codecID, active, err := c.signalCodecID(ctx, req.RunID)
	if err != nil {
		return SignalResult{}, err
	}
	if !active {
		return SignalResult{Kind: SignalNoOwner}, nil
	}
	codec, err := c.env.decoder(codecID)
	if err != nil {
		return SignalResult{}, err
	}
	req.Payload, err = codec.Marshal(ctx, signal.Value)
	if err != nil {
		return SignalResult{}, fmt.Errorf("workflows: encode signal for %s: %w", req.RunID, err)
	}
	result, err := c.store.Signal(ctx, req)
	if err != nil {
		return SignalResult{}, err
	}
	if result.Ready {
		target := result.Run
		target.WakeAt = req.ReceivedAt
		c.env.wake(ctx, c.store, target)
	}
	return result, nil
}

func (c *Client) signalCodecID(ctx context.Context, id RunID) (string, bool, error) {
	if targets, ok := c.store.(store.SignalTargetStore); ok {
		return targets.SignalCodecID(ctx, id)
	}
	run, found, err := c.store.Find(ctx, id)
	return run.CodecID, found && !run.Status.Ended(), err
}

type WaitInfo = store.WaitRecord

func (c *Client) WaitingFor[T any](ctx context.Context, token Token[T]) (WaitInfo, bool, error) {
	return c.store.WaitingFor(ctx, string(token))
}

func (c *Client) Cancel(ctx context.Context, id RunID, reason string) (bool, error) {
	return c.store.Cancel(ctx, store.CancelRequest{RunID: id, Reason: reason, Now: c.env.now()})
}

func (c *Client) Retry(ctx context.Context, id RunID) (bool, error) {
	now := c.env.now()
	retried, err := c.store.Retry(ctx, store.RetryRequest{RunID: id, Now: now})
	if err != nil || !retried {
		return retried, err
	}
	if c.env.notifier != nil {
		run, found, lookupErr := c.store.Find(ctx, id)
		if lookupErr != nil {
			c.env.logger.WarnContext(ctx, "lookup failed after workflow retry", "run_id", id, "error", lookupErr)
		} else if found {
			target := run.Target()
			target.WakeAt = now
			c.env.wake(ctx, c.store, target)
		}
	}
	return true, nil
}
