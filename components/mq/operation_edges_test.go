package mq_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/apus-run/gala/components/mq"
)

func TestDeliveryOptions(t *testing.T) {
	body := []byte("payment")
	ordered := mq.NewOrderlyMessage("orders", "account-42", body).WithTag("paid")
	if ordered.Topic != "orders" || string(ordered.Body) != "payment" || ordered.PartitionKey != "account-42" || ordered.Tag != "paid" || ordered.DeferDuration != 0 {
		t.Fatalf("order metadata: %+v", ordered)
	}
	delayed := mq.NewDeferMessage("orders", 3*time.Second, body)
	if delayed.Topic != "orders" || string(delayed.Body) != "payment" || delayed.DeferDuration != 3*time.Second || delayed.PartitionKey != "" {
		t.Fatalf("delay metadata: %+v", delayed)
	}
}

func TestOperationRequiresMessageAndHandler(t *testing.T) {
	op := mq.Operation{ID: "refund-42"}
	if err := op.WriteTo(nil); err == nil {
		t.Fatal("accepted nil destination")
	}
	if _, err := mq.ReadOperation(nil); !errors.Is(err, mq.ErrMissingOperationID) {
		t.Fatalf("nil message: %v", err)
	}
	h := mq.OperationHandler{}
	if err := h.HandleMessage(t.Context(), nil); !errors.Is(err, mq.ErrMissingOperationID) {
		t.Fatalf("nil delivery: %v", err)
	}
	var message mq.MessageExt
	if err := op.WriteTo(&message.Message); err != nil {
		t.Fatal(err)
	}
	if err := h.HandleMessage(t.Context(), &message); err == nil || errors.Is(err, mq.ErrMissingOperationID) {
		t.Fatalf("missing handler: %v", err)
	}
}

func TestInvalidDeadlineCannotAuthorizeReplay(t *testing.T) {
	op := mq.Operation{ID: "order", EventID: "paid", CreatedAt: time.Now()}
	for _, tc := range []struct {
		op              mq.Operation
		namespace, step string
		scope           mq.StepScope
	}{
		{mq.Operation{}, "ns", "write", mq.PerOperation},
		{op, "", "write", mq.PerOperation},
		{op, "ns", "", mq.PerOperation},
		{op, "ns", "write", mq.StepScope(255)},
	} {
		if key, err := tc.op.StepKey(tc.namespace, tc.step, tc.scope); err == nil || key != "" {
			t.Errorf("key %q, err %v", key, err)
		}
	}
	key := mustStepKey(t, op, "billing", "charge", mq.PerEvent)
	parts := strings.Split(key, ".")
	for _, index := range []int{3, len(parts) - 1} {
		old := parts[index]
		parts[index] = "!"
		op.Deadlines = map[string]time.Time{strings.Join(parts, "."): time.Now()}
		if err := op.WriteTo(&mq.Message{}); err == nil {
			t.Fatalf("invalid key accepted at %d", index)
		}
		parts[index] = old
	}
	op.Deadlines = map[string]time.Time{key + ".extra": time.Now()}
	if err := op.WriteTo(&mq.Message{}); err == nil {
		t.Fatal("accepted extra step-key component")
	}
	good := mustStepKey(t, op, "billing", "receipt", mq.PerEvent)
	d := op.CreatedAt.Add(time.Hour)
	op.Deadlines = map[string]time.Time{key: d, good: d}
	var m mq.MessageExt
	if err := op.WriteTo(&m.Message); err != nil {
		t.Fatal(err)
	}
	m.Properties["gala.mq.deadline."+key] = "bad-clock"
	got, err := mq.ReadOperation(&m)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Deadlines) != 1 || !got.Deadlines[good].Equal(d) || (mq.ReplayPolicy{Retention: time.Hour}).CanStart(got, key) {
		t.Fatalf("corrupt deadline was not isolated: %v", got.Deadlines)
	}
}
