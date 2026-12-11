package kafka

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/apus-run/gala/components/mq"
	"github.com/twmb/franz-go/pkg/kgo"
)

func TestOperationSurvivesDeadLetterAndRepublish(t *testing.T) {
	now := time.Now().UTC()
	op := mq.Operation{ID: "pay-1", EventID: "event-1", CreatedAt: now}
	charge, err := op.StepKey("billing", "charge", mq.PerOperation)
	if err != nil {
		t.Fatal(err)
	}
	op.Deadlines = map[string]time.Time{charge: now.Add(time.Hour)}
	m := mq.NewOrderlyMessage("payments", "order-42", nil)
	if err := op.WriteTo(m); err != nil {
		t.Fatal(err)
	}
	r, err := toRecord(m)
	if err != nil {
		t.Fatal(err)
	}
	delivery := fromRecord(r)
	var dead []*kgo.Record
	var commits []int64
	c := Consumer{client: poisonClient(&commits, func(rs ...*kgo.Record) error { dead = append(dead, rs...); return nil }), maxRetries: 1, deadLetter: "payments.dlq"}
	failed := errors.New("retry")
	first, firstErr := c.skip(t.Context(), r, failed)
	second, secondErr := c.skip(t.Context(), r, failed)
	if first || firstErr != nil || !second || secondErr != nil || len(dead) != 1 {
		t.Fatal("did not dead-letter on retry")
	}
	replay := fromRecord(dead[0])
	if replay.MsgID == delivery.MsgID || replay.PartitionKey != delivery.PartitionKey {
		t.Fatal("expected fresh delivery of the same partition key")
	}
	for _, msg := range []*mq.MessageExt{delivery, replay} {
		got, err := mq.ReadOperation(msg)
		if err != nil || !reflect.DeepEqual(got, op) {
			t.Fatalf("operation %v, err %v", got, err)
		}
	}
}

func TestKafkaRejectsInvalidForwardedOperationIDs(t *testing.T) {
	const eventID = "gala.mq.event_id"
	for _, tc := range []struct {
		name       string
		properties map[string]string
	}{
		{"operation/invalid-utf8", map[string]string{mq.OperationIDProperty: "bad\xff"}},
		{"operation/U+0001", map[string]string{mq.OperationIDProperty: "part\x01one"}},
		{"operation/U+0002", map[string]string{mq.OperationIDProperty: "part\x02one"}},
		{"event/invalid-utf8", map[string]string{mq.OperationIDProperty: "payment", eventID: "bad\xff"}},
		{"event/U+0001", map[string]string{mq.OperationIDProperty: "payment", eventID: "part\x01one"}},
		{"event/U+0002", map[string]string{mq.OperationIDProperty: "payment", eventID: "part\x02one"}},
		{"event/without-operation", map[string]string{eventID: "orphan"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := new(fakeProducer)
			p := &Producer{client: client}
			msg := mq.NewMessage("events", nil).WithProperties(tc.properties)
			if _, err := p.Send(t.Context(), msg); err == nil || len(client.records) != 0 {
				t.Fatalf("sent %d records, err %v", len(client.records), err)
			}
		})
	}
}
