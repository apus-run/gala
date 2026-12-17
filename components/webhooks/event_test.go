package webhooks_test

import (
	"encoding/json/v2"
	"errors"
	"strings"
	"testing"
	"time"

	w "github.com/apus-run/gala/components/webhooks"
)

func TestNewEvent(t *testing.T) {
	ev, err := w.NewEvent("shop", "invoice.paid", 42)
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		Type      string    `json:"type"`
		Timestamp time.Time `json:"timestamp"`
		Data      int       `json:"data"`
	}
	if err := json.Unmarshal(ev.Payload, &env); err != nil || env.Type != ev.Type || env.Timestamp.IsZero() || env.Data != 42 || !strings.HasPrefix(ev.ID, "evt_") {
		t.Fatal("bad envelope", err)
	}
	for _, typ := range []string{"", ".bad", "bad..type", "bad type", "x."} {
		if _, err := w.NewEvent("shop", typ, 1); !errors.Is(err, w.ErrInvalidEvent) {
			t.Error("accepted type", typ)
		}
	}
	for _, data := range []any{make(chan int), strings.Repeat("x", w.MaxPayloadBytes)} {
		if _, err := w.NewEvent("shop", "type", data); !errors.Is(err, w.ErrInvalidEvent) {
			t.Fatal("accepted invalid payload", err)
		}
	}
	for _, key := range []string{"", "invalid", "whsec_aaaa", w.GenerateSecret() + "\n"} {
		if w.ValidateSecret(key) == nil {
			t.Fatal("accepted invalid secret")
		}
	}
	if w.ValidateSecret(w.GenerateSecret()) != nil {
		t.Fatal("generated invalid key")
	}
}
