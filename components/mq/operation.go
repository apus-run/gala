package mq

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"
	"unicode/utf8"
)

// OperationIDProperty is the producer's business identity across deliveries.
const OperationIDProperty = "gala.mq.operation_id"
const eventIDProperty = "gala.mq.event_id"
const createdAtProperty = "gala.mq.created_at"
const deadlinePrefix = "gala.mq.deadline."

var ErrMissingOperationID = errors.New("mq: missing business operation ID")
var ErrMissingEventID = errors.New("mq: missing stable event ID")

// Operation is created once by the producer and persisted with the business record.
// Deadlines holds the original latest start time for each fully qualified StepKey.
// A missing deadline sends that step to reconciliation.
type Operation struct {
	ID        string
	EventID   string
	CreatedAt time.Time
	Deadlines map[string]time.Time
}

// ValidateIDs checks identities before encoding them into transport properties or a
// custom message body. RocketMQ reserves two separators and JSON requires UTF-8.
func (op Operation) ValidateIDs() error {
	if op.ID == "" {
		return ErrMissingOperationID
	}
	for _, id := range []string{op.ID, op.EventID} {
		if !utf8.ValidString(id) || strings.ContainsAny(id, "\x01\x02") {
			return errors.New("mq: operation and event IDs must be UTF-8 without U+0001 or U+0002")
		}
	}
	return nil
}

// WriteTo adds operation metadata to a message without mutating a shared properties
// map. After the first write the entire set of operation properties is immutable.
func (op Operation) WriteTo(m *Message) error {
	if err := op.ValidateIDs(); err != nil {
		return err
	}
	if m == nil {
		return errors.New("mq: nil message")
	}
	fields := map[string]string{OperationIDProperty: op.ID}
	if op.EventID != "" {
		fields[eventIDProperty] = op.EventID
	}
	if !op.CreatedAt.IsZero() {
		fields[createdAtProperty] = op.CreatedAt.UTC().Format(time.RFC3339Nano)
	}
	for key, d := range op.Deadlines {
		if !op.ownsStepKey(key) {
			return fmt.Errorf("mq: invalid deadline step key %q", key)
		}
		if !d.IsZero() {
			fields[deadlinePrefix+key] = d.UTC().Format(time.RFC3339Nano)
		}
	}
	existing := 0
	for key, value := range m.Properties {
		if key != OperationIDProperty && key != eventIDProperty && key != createdAtProperty && !strings.HasPrefix(key, deadlinePrefix) {
			continue
		}
		if want, ok := fields[key]; !ok || want != value {
			return fmt.Errorf("mq: conflicting operation property %q", key)
		}
		existing++
	}
	if existing > 0 && existing != len(fields) {
		return errors.New("mq: cannot add metadata to an existing operation")
	}
	props := maps.Clone(m.Properties)
	if props == nil {
		props = fields
	} else {
		maps.Copy(props, fields)
	}
	m.Properties = props
	return nil
}

// ReadOperation reads properties used by Kafka, Redis Streams and RocketMQ.
// Unparseable timestamps are left unset. A step needs its original deadline to run.
func ReadOperation(m *MessageExt) (Operation, error) {
	if m == nil {
		return Operation{}, ErrMissingOperationID
	}
	op := Operation{ID: m.Properties[OperationIDProperty], EventID: m.Properties[eventIDProperty]}
	if err := op.ValidateIDs(); err != nil {
		return Operation{}, err
	}
	op.CreatedAt, _ = time.Parse(time.RFC3339Nano, m.Properties[createdAtProperty])
	for key, value := range m.Properties {
		step, ok := strings.CutPrefix(key, deadlinePrefix)
		if !ok || !op.ownsStepKey(step) {
			continue
		}
		d, err := time.Parse(time.RFC3339Nano, value)
		if err != nil {
			continue
		}
		if op.Deadlines == nil {
			op.Deadlines = make(map[string]time.Time)
		}
		op.Deadlines[step] = d
	}
	return op, nil
}

// OperationHandler opts a consumer into business identity. Extract can read an
// NSQ payload or recover original metadata from an authoritative legacy record.
type OperationHandler struct {
	Extract func(context.Context, *MessageExt) (Operation, error)
	Handle  func(context.Context, *MessageExt, Operation) error
}

func (h OperationHandler) HandleMessage(ctx context.Context, m *MessageExt) error {
	if m == nil {
		return ErrMissingOperationID
	}
	var op Operation
	var err error
	if h.Extract == nil {
		op, err = ReadOperation(m)
	} else {
		op, err = h.Extract(ctx, m)
		if err == nil {
			err = op.ValidateIDs()
		}
	}
	if err != nil {
		return err
	}
	if h.Handle == nil {
		return errors.New("mq: missing operation handler")
	}
	return h.Handle(ctx, m, op)
}
