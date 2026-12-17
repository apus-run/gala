package webhooks

import (
	"encoding/json/v2"
	"fmt"
	"regexp"
	"time"
	"uuid"
)

// MaxPayloadBytes limits an event and is the default inbound body limit.
const MaxPayloadBytes = 256 << 10

var eventTypePattern = regexp.MustCompile(`^[a-zA-Z0-9_]+(\.[a-zA-Z0-9_]+)*$`)

// NewEvent creates a JSON envelope with a fresh ID and UTC timestamp.
// For idempotent publication, persist the resulting event and reuse it intact.
func NewEvent(tenant, eventType string, data any) (Event, error) {
	if !eventTypePattern.MatchString(eventType) {
		return Event{}, ErrInvalidEvent
	}
	body, err := json.Marshal(struct {
		Type      string    `json:"type"`
		Timestamp time.Time `json:"timestamp"`
		Data      any       `json:"data"`
	}{eventType, time.Now().UTC(), data})
	if err != nil {
		return Event{}, fmt.Errorf("%w: cannot encode data: %w", ErrInvalidEvent, err)
	}
	ev := Event{ID: "evt_" + uuid.NewV7().String(), Tenant: tenant, Type: eventType, Payload: body}
	if err := ev.Validate(); err != nil {
		return Event{}, err
	}
	return ev, nil
}
