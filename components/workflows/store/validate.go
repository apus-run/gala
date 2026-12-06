package store

import (
	"fmt"
	"strings"
)

func (r CreateRequest) Validate() error {
	if r.RunID == "" || !r.Definition.Valid() || strings.TrimSpace(r.Queue) == "" || r.CodecID == "" {
		return fmt.Errorf("%w: run ID, versioned definition, queue and codec are required", ErrInvalid)
	}
	if r.Unique.KeepAfterFinish && strings.TrimSpace(r.Unique.Value) == "" {
		return fmt.Errorf("%w: a retained key must have a value", ErrInvalid)
	}
	if r.Unique.Value != "" && strings.TrimSpace(r.Unique.Value) == "" {
		return fmt.Errorf("%w: unique key is empty", ErrInvalid)
	}
	for _, token := range r.Tokens {
		if strings.TrimSpace(token) == "" {
			return fmt.Errorf("%w: token is empty", ErrInvalid)
		}
	}
	return nil
}

func (r SignalRequest) Validate() error {
	if r.RunID == "" || strings.TrimSpace(r.Token) == "" || strings.TrimSpace(r.MessageID) == "" {
		return fmt.Errorf("%w: run ID, token and message ID are required", ErrInvalid)
	}
	return nil
}

func (r WaitRequest) Validate() error {
	if r.Key.ID == "" || r.Reader.ID == "" || strings.TrimSpace(r.Token) == "" || r.Sequence == 0 {
		return fmt.Errorf("%w: operation, reader, token and sequence are required", ErrInvalid)
	}
	switch r.Key.Kind {
	case OperationWait:
		if r.Key == r.Reader {
			return nil
		}
	case OperationInbox:
		if r.Reader.Kind == OperationInbox {
			return nil
		}
	}
	return fmt.Errorf("%w: incompatible wait operation and reader", ErrInvalid)
}

func (r WaitRequest) Matches(entry Entry) bool {
	return r.Key == entry.Key && r.Token == entry.Token && r.Reader == entry.Reader && r.Sequence == entry.Sequence
}

func (e Entry) ValidateRecord() error {
	if e.Key.ID == "" || e.Token != "" || (e.Status != EntryWaiting && e.Status != EntryComplete && e.Status != EntryFailed) {
		return fmt.Errorf("%w: incompatible journal entry", ErrInvalid)
	}
	switch e.Key.Kind {
	case OperationStep, OperationSleep, OperationClock, OperationID:
		return nil
	default:
		return fmt.Errorf("%w: use the operation's store method for %s", ErrInvalid, e.Key.Kind)
	}
}

func (o Outcome) Validate() error {
	if o.RetryBackoff && (o.Kind != OutcomeWaiting || o.WakeAt.IsZero()) {
		return fmt.Errorf("%w: retry backoff requires a waiting outcome and a wake time", ErrInvalid)
	}
	switch o.Kind {
	case OutcomeWaiting:
		if o.Next == nil && len(o.Output) == 0 && o.Error == "" {
			return nil
		}
	case OutcomeCompleted:
		if o.Next == nil && o.Error == "" && o.WakeAt.IsZero() {
			return nil
		}
	case OutcomeFailed:
		if o.Next == nil && len(o.Output) == 0 && o.WakeAt.IsZero() {
			return nil
		}
	case OutcomeContinued:
		if o.Next != nil && len(o.Output) == 0 && o.Error == "" && o.WakeAt.IsZero() {
			return o.Next.Validate()
		}
	}
	return fmt.Errorf("%w: incompatible finish outcome fields", ErrInvalid)
}
