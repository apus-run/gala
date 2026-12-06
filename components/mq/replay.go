package mq

import (
	"encoding/base64"
	"errors"
	"strings"
	"time"
)

// ReplayPolicy describes the downstream's minimum retention and the time
// reserved for clock skew and transport. Missing guarantees require reconciliation.
type ReplayPolicy struct {
	Retention time.Duration
	Margin    time.Duration
}

// Deadline computes the latest safe start time. Persist it before first send.
// A business deadline can shorten the window. A zero result means no safe window.
func (p ReplayPolicy) Deadline(created, businessDeadline time.Time) time.Time {
	if created.IsZero() || p.Margin < 0 || p.Retention <= p.Margin {
		return time.Time{}
	}
	d := created.Add(p.Retention - p.Margin)
	if !businessDeadline.IsZero() && businessDeadline.Before(d) {
		return businessDeadline
	}
	return d
}

type StepScope uint8

const (
	PerOperation StepScope = iota
	PerEvent
)

const stepKeyPrefix = "gala.mq.v1."

// StepKey identifies a step in Deadlines. New integrations can also use it as
// the downstream idempotency key. Existing integrations keep their original key.
func (op Operation) StepKey(namespace, step string, scope StepScope) (string, error) {
	if err := op.ValidateIDs(); err != nil {
		return "", err
	}
	if namespace == "" || step == "" {
		return "", errors.New("mq: missing namespace or step")
	}
	fields := []string{namespace, op.ID}
	switch scope {
	case PerOperation:
		fields = append(fields, "operation")
	case PerEvent:
		if op.EventID == "" {
			return "", ErrMissingEventID
		}
		fields = append(fields, "event", op.EventID)
	default:
		return "", errors.New("mq: invalid step scope")
	}
	fields = append(fields, step)
	for i, s := range fields {
		fields[i] = base64.RawURLEncoding.EncodeToString([]byte(s))
	}
	return stepKeyPrefix + strings.Join(fields, "."), nil
}

// ownsStepKey also rejects the old name-only deadline format, which could refer
// to multiple consumers. Rebuilding the key checks namespace, scope and identity.
func (op Operation) ownsStepKey(key string) bool {
	suffix, ok := strings.CutPrefix(key, stepKeyPrefix)
	if !ok {
		return false
	}
	parts := strings.SplitN(suffix, ".", 6)
	scope := PerOperation
	switch len(parts) {
	case 4: // namespace, operation ID, scope, step
	case 5: // event scope also includes the event ID
		scope = PerEvent
	default:
		return false
	}
	namespace, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return false
	}
	name, err := base64.RawURLEncoding.DecodeString(parts[len(parts)-1])
	if err != nil {
		return false
	}
	want, err := op.StepKey(string(namespace), string(name), scope)
	return err == nil && key == want
}

// CanStart checks the persisted deadline and the current retention promise just
// before one downstream attempt. The handler owns its idempotency key and context.
func (p ReplayPolicy) CanStart(op Operation, stepKey string) bool {
	original := op.Deadlines[stepKey]
	if original.IsZero() || !op.ownsStepKey(stepKey) {
		return false
	}
	latest := p.Deadline(op.CreatedAt, original)
	return !latest.IsZero() && time.Now().Before(latest)
}
