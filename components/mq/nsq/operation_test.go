package nsq

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/apus-run/gala/components/mq"
	nsqclient "github.com/nsqio/go-nsq"
)

func TestOperationInNSQPayload(t *testing.T) {
	c, _, ctx := testConsumer()
	defer c.Close()
	now := time.Now().UTC()
	op := mq.Operation{ID: "payment", EventID: "E1", CreatedAt: now}
	charge, err := op.StepKey("billing", "charge", mq.PerOperation)
	if err != nil {
		t.Fatal(err)
	}
	op.Deadlines = map[string]time.Time{charge: now.Add(time.Hour)}
	type payload struct {
		Order     string
		Operation mq.Operation
	}
	body, err := json.Marshal(payload{"order-42", op})
	if err != nil {
		t.Fatal(err)
	}
	p, sdk := testProducer()
	defer p.Close()
	msg := mq.NewMessage("events", body)
	done, err := p.send(ctx, []*mq.Message{msg}, nil)
	if err != nil {
		t.Fatal(err)
	}
	call := <-sdk.calls
	wire := call.bodies[0]
	call.ack <- &nsqclient.ProducerTransaction{}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	calls := 0
	h := mq.OperationHandler{Extract: func(_ context.Context, m *mq.MessageExt) (mq.Operation, error) {
		var event payload
		err := json.Unmarshal(m.Body, &event)
		return event.Operation, err
	}, Handle: func(_ context.Context, m *mq.MessageExt, got mq.Operation) error {
		calls++
		if !reflect.DeepEqual(got, op) {
			t.Fatalf("op %v", got)
		}
		return nil
	}}
	c.RegisterHandler(h)
	for _, s := range []string{"0000000000000001", "0000000000000002"} {
		var id nsqclient.MessageID
		copy(id[:], s)
		if err := c.handle(ctx, nsqclient.NewMessage(id, wire)); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.handle(ctx, nsqclient.NewMessage(nsqclient.MessageID{}, []byte("{}"))); !errors.Is(err, mq.ErrMissingOperationID) || calls != 2 {
		t.Fatalf("legacy %v calls %d", err, calls)
	}
	if err := op.WriteTo(msg); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Send(ctx, msg); !errors.Is(err, mq.ErrUnsupported) {
		t.Fatal("expected unsupported properties", err)
	}
}
